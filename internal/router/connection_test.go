package router

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Community/silo-plugins-requests-arr/internal/arr"
	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

type pickerMovie struct {
	s     *Server
	d     *pluginv1.RequestDescriptor
	url   string
	posts atomic.Int32

	first   chan struct{}
	release chan struct{}
}

func movieConnection(url string, interactive bool) *pluginv1.RouterConnection {
	c := sibConn("base", map[string]any{"service_kind": "radarr", "interactive_search": interactive, "is_default": true, "quality_profile_id": 1})
	c.ApiKey = "fake"
	c.BaseUrl = url
	return c
}

func newPickerMovie(t *testing.T, block bool) *pickerMovie {
	f := &pickerMovie{s: New(), d: &pluginv1.RequestDescriptor{Title: "Film", MediaType: "movie", ExternalIds: map[string]string{"tmdb": "44"}}}

	if block {
		f.first = make(chan struct{})
		f.release = make(chan struct{})
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v3/movie":
			fmt.Fprint(w, `[{"id":21,"tmdbId":44}]`)
		case "GET /api/v3/movie/30":
			w.WriteHeader(503)
		case "GET /api/v3/movie/21":
			fmt.Fprint(w, `{"id":21,"tmdbId":44,"hasFile":false}`)
		case "GET /api/v3/release":
			fmt.Fprint(w, `[{"title":"Test","indexerId":5,"guid":"saved","mappedMovieId":21,"downloadAllowed":true}]`)
		case "GET /api/v3/queue/details":
			fmt.Fprint(w, "[]")
		case "POST /api/v3/release":
			if f.posts.Add(1) == 1 && block {
				close(f.first)
				select {
				case <-f.release:
				case <-time.After(4 * time.Second):
				}
			}
			w.WriteHeader(201)
		default:
			t.Errorf("unknown request: %s %s", r.Method, r.URL)
			w.WriteHeader(400)
		}
	}))
	t.Cleanup(srv.Close)
	f.url = srv.URL
	out, e := f.s.Fulfill(t.Context(), &pluginv1.FulfillRequest{Request: f.d, Qualities: []*pluginv1.RequestedQuality{{Id: "HD"}}, Connections: []*pluginv1.RouterConnection{movieConnection(f.url, true)}})
	if e != nil || len(out.GetTargets()) != 1 || out.Targets[0].ExternalId != "interactive:21" {
		t.Fatalf("fulfill: %v %v", out, e)
	}
	return f
}

func (f *pickerMovie) status(t *testing.T, base bool, url, id string) int {
	d := f.d
	if id == "30" {
		d = &pluginv1.RequestDescriptor{Title: "Other", MediaType: "movie", ExternalIds: map[string]string{"tmdb": "80"}}
	}
	out, e := f.s.CheckStatus(t.Context(), &pluginv1.CheckStatusRequest{Request: d, Connections: []*pluginv1.RouterConnection{movieConnection(url, base)}, Targets: []*pluginv1.TargetRef{{Quality: "HD", ConnectionId: "base", ExternalId: id}}})
	if e != nil {
		t.Fatal(e)
	}
	return len(out.GetStatuses())
}

func (f *pickerMovie) selectFilm(t *testing.T) string {
	target := "target=" + formValue(t, servePicker(t, f.s, "admin", "1", "", 200), "target")
	return target + "&grab=" + formValue(t, servePicker(t, f.s, "admin", "1", target+"&scope=movie", 200), "grab")
}

func (f *pickerMovie) click(t *testing.T, body string) int32 {
	out, _ := f.s.Handle(t.Context(), &pluginv1.HandleHTTPRequest{Method: "POST", Path: "/interactive", Body: []byte(body), Headers: map[string]string{"X-Silo-User-Role": "admin", "X-Silo-User-Id": "1"}})
	return out.GetStatusCode()
}

func TestFirstBaseRefreshPreservesManualOverride(t *testing.T) {
	f := newPickerMovie(t, false)
	old := f.selectFilm(t)
	f.status(t, false, f.url, "interactive:21")
	f.status(t, false, f.url, "interactive:21")
	if f.click(t, old) != 200 || f.posts.Load() != 1 {
		t.Fatal("base setting canceled a manual route")
	}
}

func TestConnectionChangeFromOtherTargetRevokesChoices(t *testing.T) {
	for _, id := range []string{"30", "interactive:21"} {
		f := newPickerMovie(t, false)
		old := f.selectFilm(t)
		next := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) }))
		t.Cleanup(next.Close)
		f.status(t, false, next.URL, id)
		if f.click(t, old) != 409 || f.posts.Load() != 0 {
			t.Fatalf("old server received a grab after status of %s", id)
		}
	}
}

func TestFailedFirstBaseRefreshRevokesUnconfirmedChoices(t *testing.T) {
	f := newPickerMovie(t, false)
	old := f.selectFilm(t)
	f.status(t, false, f.url, "interactive:30")
	if f.click(t, old) != 409 || f.posts.Load() != 0 {
		t.Fatal("unconfirmed override remained actionable")
	}
}

func TestStatusDuringGrab(t *testing.T) {
	f := newPickerMovie(t, true)
	old := f.selectFilm(t)
	done := make(chan int32, 1)
	go func() { done <- f.click(t, old) }()
	select {
	case <-f.first:
	case <-time.After(2 * time.Second):
		t.Fatal("missing grab")
	}
	f.status(t, true, f.url, "interactive:21")
	if f.click(t, old) != 409 {
		t.Error("selection accepted twice")
	}
	if strings.Contains(servePicker(t, f.s, "admin", "1", "", 200), "Film") {
		t.Error("refresh offered another selection during grab")
	}
	close(f.release)
	if <-done != 200 || f.posts.Load() != 1 {
		t.Fatal("expected exactly one successful POST")
	}
}

func TestMixedStatusAfterRestart(t *testing.T) {
	f := newPickerMovie(t, false)
	for _, base := range []bool{false, true} {
		f.s = New()
		if f.status(t, base, f.url, "21") != 1 || strings.Contains(servePicker(t, f.s, "admin", "1", "", 200), "Film") {
			t.Fatal("automatic target in picker")
		}
		if f.status(t, base, f.url, "interactive:21") != 1 || !strings.Contains(servePicker(t, f.s, "admin", "1", "", 200), "Film") {
			t.Fatal("manual target missing")
		}
	}
}

func TestLateStatusCannotBringBackPreviousServer(t *testing.T) {
	s := New()
	in := arr.Instance{ID: "c", BaseURL: "http://old.invalid", Kind: "radarr", Interactive: true}
	old := s.picker.begin(in, true)
	defer s.picker.end(old)
	in.BaseURL = "http://new.invalid"
	current := s.picker.begin(in, false)
	defer s.picker.end(current)
	s.picker.track(arr.Request{ExternalID: "21", Title: "Film"}, old, "HD", true)
	if strings.Contains(servePicker(t, s, "admin", "1", "", 200), "Film") {
		t.Fatal("stale status restored an old connection")
	}
}
