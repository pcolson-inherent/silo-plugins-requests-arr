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
	request         arr.Request
	instance        arr.Instance
	quality         string
	expires         *time.Timer
	baseInteractive bool
	search          *releaseSearch
	grabbing        bool
}

func (t *pendingTarget) sameTarget(r arr.Request, in arr.Instance, quality string) bool {
	return t.instance.ID == in.ID && t.request.ExternalID == r.ExternalID && t.quality == quality &&
		slices.Equal(t.request.Seasons, r.Seasons)
}

func (t *pendingTarget) compatible(r arr.Request, in arr.Instance) bool {
	return t.baseInteractive == in.Interactive && t.instance.BaseURL == in.BaseURL &&
		t.instance.APIKeyRef == in.APIKeyRef && t.instance.Kind == in.Kind &&
		t.request.MediaType == r.MediaType && t.request.TMDBID == r.TMDBID &&
		(t.request.TVDBID == r.TVDBID || t.request.TVDBID != nil && r.TVDBID != nil && *t.request.TVDBID == *r.TVDBID) &&
		slices.Equal(t.request.SeasonDetails, r.SeasonDetails)
}

// Called with p.mu held.
func (p *releasePicker) remove(key string) {
	if t := p.targets[key]; t != nil {
		if t.search != nil {
			t.search.cancel()
		}
		t.expires.Stop()
		delete(p.targets, key)
	}
}

// Revoke old actions before making a potentially slow or failing status call.
func (p *releasePicker) invalidateChanged(r arr.Request, base arr.Instance, quality string, present bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for key, t := range p.targets {
		if t.instance.ID != base.ID {
			continue
		}
		if !present || t.instance.BaseURL != base.BaseURL || t.instance.APIKeyRef != base.APIKeyRef ||
			t.instance.Kind != base.Kind ||
			t.sameTarget(r, base, quality) && !t.compatible(r, base) {
			p.remove(key)
		}
	}
}

func (p *releasePicker) track(r arr.Request, in arr.Instance, quality string, active bool) {
	id, err := strconv.Atoi(r.ExternalID)
	if err != nil || id <= 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for key, t := range p.targets {
		if !t.sameTarget(r, in, quality) {
			continue
		}
		if active && t.compatible(r, in) && t.expires.Reset(targetLifetime) {
			return
		}
		p.remove(key)
	}
	if !active {
		return
	}
	if p.targets == nil {
		p.targets = make(map[string]*pendingTarget)
	}
	key := rand.Text()
	t := &pendingTarget{request: r, instance: in, quality: quality, baseInteractive: in.Interactive}
	t.instance.Interactive = true
	t.expires = time.AfterFunc(targetLifetime, func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.remove(key)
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
	Targets              []targetRow
	Target               targetRow
	Scopes               []arr.SearchScope
	Scope, Message, Poll string
	Releases             []releaseRow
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

// A search outlives the host's HTTP deadline. Closing done publishes its
// immutable result to both the initial request and later result checks.
type releaseSearch struct {
	id      string
	viewer  int
	cancel  context.CancelFunc
	done    chan struct{}
	code    int
	page    pickerPage
	choices map[string]arr.Choice
	until   time.Time
}

func (p *releasePicker) act(ctx context.Context, viewer int, form url.Values) *pluginv1.HandleHTTPResponse {
	key := form.Get("target")
	p.mu.Lock()
	t := p.targets[key]
	if t == nil || t.grabbing {
		p.mu.Unlock()
		return expired()
	}
	job := t.search
	if form.Has("grab") || form.Has("poll") {
		if job == nil || job.viewer != viewer {
			p.mu.Unlock()
			return expired()
		}
		if form.Has("grab") {
			select {
			case <-job.done:
			default:
				p.mu.Unlock()
				return expired()
			}
			choice, ok := job.choices[form.Get("grab")]
			if !ok || !time.Now().Before(job.until) {
				p.mu.Unlock()
				return expired()
			}
			t.grabbing = true
			p.mu.Unlock()
			return p.grab(ctx, key, t, choice)
		}
		if form.Get("poll") != job.id {
			p.mu.Unlock()
			return expired()
		}
	} else {
		if job != nil {
			job.cancel()
		}
		searchCtx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		job = &releaseSearch{id: rand.Text(), viewer: viewer, cancel: cancel, done: make(chan struct{})}
		t.search = job
		selected := form.Get("scope")
		go func() {
			defer cancel()
			job.code, job.page = job.run(searchCtx, key, t, selected)
			job.until = time.Now().Add(5 * time.Minute)
			close(job.done)
		}()
	}
	p.mu.Unlock()
	select {
	case <-job.done:
		p.mu.Lock()
		current := p.targets[key] == t && t.search == job && !t.grabbing
		p.mu.Unlock()
		if !current || !time.Now().Before(job.until) {
			return expired()
		}
		return renderPicker(job.code, job.page)
	case <-time.After(1500 * time.Millisecond):
	case <-ctx.Done():
	}
	return renderPicker(202, pickerPage{Target: t.row(key), Poll: job.id})
}

func (p *releasePicker) grab(ctx context.Context, key string, t *pendingTarget, choice arr.Choice) *pluginv1.HandleHTTPResponse {
	missing, err := choice.StillMissing(ctx, t.instance, t.request)
	p.mu.Lock()
	if p.targets[key] != t {
		p.mu.Unlock()
		return expired()
	}
	// Consume every choice before the non-idempotent POST, even on failure.
	p.remove(key)
	p.mu.Unlock()
	if err != nil {
		return renderPicker(502, pickerPage{Message: "Could not verify the current files and queue. Nothing was sent."})
	}
	if !missing || !time.Now().Before(t.search.until) {
		return expired()
	}
	if err := choice.Grab(ctx, t.instance); err != nil {
		return renderPicker(502, pickerPage{Message: "Download could not be confirmed. Check the queue before searching again."})
	}
	return renderPicker(200, pickerPage{Message: "Release sent to " + arr.KindLabel(t.instance.Kind) + ". Follow progress in Silo requests."})
}

func (job *releaseSearch) run(ctx context.Context, key string, t *pendingTarget, selected string) (int, pickerPage) {
	scopes, err := arr.SearchScopes(ctx, t.instance, t.request)
	if err != nil {
		return 502, pickerPage{Message: "Could not load the title. Check the connection and try again."}
	}
	page := pickerPage{Target: t.row(key)}
	if len(scopes) == 0 {
		return 200, pickerPage{Message: "No matching title with missing releases is ready to search."}
	}

	if selected == "" && t.request.MediaType == arr.MediaTypeSeries {
		page.Scopes = scopes
		return 200, page
	}
	i := slices.IndexFunc(scopes, func(s arr.SearchScope) bool { return s.Key == selected })
	if i < 0 {
		return 409, pickerPage{Message: "This selection is no longer available."}
	}
	page.Scope = scopes[i].Label
	releases, err := scopes[i].Search(ctx, t.instance, t.request)
	if err != nil {
		return 502, pickerPage{Message: "Search failed. Check the indexers and try again."}
	}
	job.choices = map[string]arr.Choice{}
	for _, r := range releases {
		token := rand.Text()
		job.choices[token] = r.Choice(selected)
		seeds := "—"
		if r.Seeders != nil {
			seeds = strconv.Itoa(*r.Seeders)
		}
		page.Releases = append(page.Releases, releaseRow{Token: token, Title: r.Title, Indexer: r.Indexer, Protocol: r.Protocol, Quality: r.Quality.Quality.Name, Size: fmt.Sprintf("%.2f GiB", float64(r.Size)/(1<<30)), Seeders: seeds})
	}
	return 200, page
}
