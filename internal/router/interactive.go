package router

import (
	"bytes"
	"context"
	"crypto/rand"
	_ "embed"
	"fmt"
	"html/template"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/httproute"

	"github.com/Silo-Community/silo-plugins-requests-arr/internal/arr"
)

// HTTP calls carry no router connections. Keep only active manual targets,
// renewed by Silo's status checks and forgotten on restart.
type releasePicker struct {
	mu      sync.Mutex
	targets map[string]*pendingTarget
}

const targetLifetime = 15 * time.Minute

type pendingTarget struct {
	request  arr.Request
	instance arr.Instance
	quality  string
	expires  *time.Timer
	choices  map[string]arr.ReleaseRef
	viewer   int
	until    time.Time
}

func (p *releasePicker) track(r arr.Request, in arr.Instance, quality string, active bool) {
	id, err := strconv.Atoi(r.ExternalID)
	if err != nil || id <= 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for key, t := range p.targets {
		if t.instance.ID != in.ID || t.request.ExternalID != r.ExternalID || t.quality != quality || !slices.Equal(t.request.Seasons, r.Seasons) {
			continue
		}
		if active && slices.Equal(t.request.SeasonDetails, r.SeasonDetails) && t.instance.BaseURL == in.BaseURL && t.instance.APIKeyRef == in.APIKeyRef && t.expires.Reset(targetLifetime) {
			return
		}
		t.expires.Stop()
		delete(p.targets, key)
	}
	if !active {
		return
	}
	if p.targets == nil {
		p.targets = make(map[string]*pendingTarget)
	}
	key := rand.Text()
	t := &pendingTarget{request: r, instance: in, quality: quality}
	t.expires = time.AfterFunc(targetLifetime, func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		delete(p.targets, key)
	})
	p.targets[key] = t
}

type targetRow struct {
	Key, Title, Service, Quality, Seasons string
}

func (t *pendingTarget) row(key string) targetRow {
	row := targetRow{Key: key, Title: t.request.Title, Service: arr.KindLabel(t.instance.Kind), Quality: t.quality}
	if len(t.request.Seasons) > 0 {
		row.Seasons = fmt.Sprint("Seasons ", t.request.Seasons)
	}
	return row
}

type releaseRow struct {
	Token, Title, Indexer, Protocol, Quality, Size, Seeders string
}
type pickerPage struct {
	Targets        []targetRow
	Target         targetRow
	Scopes         []arr.SearchScope
	Scope, Message string
	Releases       []releaseRow
}

//go:embed interactive.html
var pickerHTML string
var pickerTemplate = template.Must(template.New("picker").Parse(pickerHTML))

func renderPicker(code int, page pickerPage) *pluginv1.HandleHTTPResponse {
	var out bytes.Buffer
	if err := pickerTemplate.Execute(&out, page); err != nil {
		return &pluginv1.HandleHTTPResponse{StatusCode: 500}
	}
	return &pluginv1.HandleHTTPResponse{StatusCode: int32(code), Headers: map[string]string{"Content-Type": "text/html; charset=utf-8", "Cache-Control": "no-store"}, Body: out.Bytes()}
}

func (s *Server) Handle(ctx context.Context, req *pluginv1.HandleHTTPRequest) (*pluginv1.HandleHTTPResponse, error) {
	viewer, ok := httproute.ViewerOf(req)
	if !ok || !viewer.Admin {
		return &pluginv1.HandleHTTPResponse{StatusCode: 403}, nil
	}
	if req.GetPath() != "/interactive" {
		return &pluginv1.HandleHTTPResponse{StatusCode: 404}, nil
	}
	p := &s.picker
	switch req.GetMethod() {
	case "GET":
		page := pickerPage{}
		p.mu.Lock()
		for key, t := range p.targets {
			page.Targets = append(page.Targets, t.row(key))
		}
		p.mu.Unlock()
		slices.SortFunc(page.Targets, func(a, b targetRow) int { return strings.Compare(a.Title, b.Title) })
		return renderPicker(200, page), nil
	case "POST":
		if len(req.GetBody()) > 1024 {
			return &pluginv1.HandleHTTPResponse{StatusCode: 413}, nil
		}
		form, err := url.ParseQuery(string(req.GetBody()))
		if err != nil {
			return &pluginv1.HandleHTTPResponse{StatusCode: 400}, nil
		}
		return p.act(ctx, viewer.UserID, form), nil
	default:
		return &pluginv1.HandleHTTPResponse{StatusCode: 405}, nil
	}
}

func expired() *pluginv1.HandleHTTPResponse {
	return renderPicker(409, pickerPage{Message: "This selection has expired. Open the request and search again."})
}

func (p *releasePicker) act(ctx context.Context, viewer int, form url.Values) *pluginv1.HandleHTTPResponse {
	key := form.Get("target")
	p.mu.Lock()
	t := p.targets[key]
	if t == nil {
		p.mu.Unlock()
		return expired()
	}
	if form.Has("grab") {
		ref, ok := t.choices[form.Get("grab")]
		if !ok || viewer != t.viewer || !time.Now().Before(t.until) {
			p.mu.Unlock()
			return expired()
		}
		// Consume every choice for this target before sending a non-idempotent
		// request. A lost response must never cause an automatic retry.
		delete(p.targets, key)
		t.expires.Stop()
		p.mu.Unlock()
		if err := ref.Grab(ctx, t.instance); err != nil {
			return renderPicker(502, pickerPage{Message: "Download could not be confirmed. Check the queue before searching again."})
		}
		return renderPicker(200, pickerPage{Message: "Release sent to " + arr.KindLabel(t.instance.Kind) + ". Follow progress in Silo requests."})
	}
	p.mu.Unlock()
	scopes, err := arr.SearchScopes(ctx, t.instance, t.request)
	if err != nil {
		return renderPicker(502, pickerPage{Message: "Could not load the title. Check the connection and try again."})
	}
	page := pickerPage{Target: t.row(key)}
	if len(scopes) == 0 {
		return renderPicker(200, pickerPage{Message: "No missing releases are ready to search for this title."})
	}
	selected := form.Get("scope")
	if selected == "" && t.request.MediaType == arr.MediaTypeSeries {
		page.Scopes = scopes
		return renderPicker(200, page)
	}
	i := slices.IndexFunc(scopes, func(s arr.SearchScope) bool { return s.Key == selected })
	if i < 0 {
		return expired()
	}
	page.Scope = scopes[i].Label
	releases, err := scopes[i].Search(ctx, t.instance, t.request)
	if err != nil {
		return renderPicker(502, pickerPage{Message: "Search failed. Check the indexers and try again."})
	}
	choices := map[string]arr.ReleaseRef{}
	for _, r := range releases {
		token := rand.Text()
		choices[token] = r.ReleaseRef
		seeds := "—"
		if r.Seeders != nil {
			seeds = strconv.Itoa(*r.Seeders)
		}
		page.Releases = append(page.Releases, releaseRow{Token: token, Title: r.Title, Indexer: r.Indexer, Protocol: r.Protocol, Quality: r.Quality.Quality.Name, Size: fmt.Sprintf("%.2f GiB", float64(r.Size)/(1<<30)), Seeders: seeds})
	}
	p.mu.Lock()
	if p.targets[key] != t {
		p.mu.Unlock()
		return expired()
	}
	t.choices, t.viewer, t.until = choices, viewer, time.Now().Add(5*time.Minute)
	p.mu.Unlock()
	return renderPicker(200, page)
}
