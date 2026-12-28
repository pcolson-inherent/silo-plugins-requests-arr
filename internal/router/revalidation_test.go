package router

import (
	"context"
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

func TestPickerRechecksBeforeGrab(t *testing.T) {
	for _, kind := range []string{"sonarr", "radarr"} {
		for _, change := range []string{"imported", "queued", "identity", "connection failure", "204", "empty", "null"} {
			t.Run(kind+"/"+change, func(t *testing.T) {
				var changed atomic.Bool
				var posts atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method != "GET" {
						posts.Add(1)
						w.WriteHeader(400)
						return
					}
					id := 44
					if changed.Load() && change == "identity" {
						id = 999
					}
					imported := changed.Load() && change == "imported"
					switch r.URL.Path {
					case "/api/v3/series/72":
						fmt.Fprintf(w, `{"id":72,"tvdbId":%d}`, id)
					case "/api/v3/movie/72":
						fmt.Fprintf(w, `{"id":72,"tmdbId":%d,"hasFile":%t}`, id, imported)
					case "/api/v3/episode":
						fmt.Fprintf(w, `[{"id":8,"seasonNumber":2,"episodeNumber":1,"airDate":"2020-01-01","hasFile":%t},{"id":9,"seasonNumber":2,"episodeNumber":2,"airDate":"2020-01-02"}]`, imported)
					case "/api/v3/queue/details":
						if changed.Load() {
							switch change {
							case "connection failure":
								w.WriteHeader(503)
								return
							case "204":
								w.WriteHeader(204)
								return
							case "empty":
								return
							case "null":
								fmt.Fprint(w, "null")
								return
							}
						}
						if changed.Load() && change == "queued" {
							fmt.Fprint(w, `[{"movieId":72,"episodeId":8}]`)
							return
						}
						fmt.Fprint(w, "[]")
					case "/api/v3/release":
						if changed.Load() {
							t.Error("wrong title reached release search")
						}
						fmt.Fprint(w, `[{"guid":"g","indexerId":5,"mappedSeriesId":72,"mappedMovieId":72,"mappedEpisodeInfo":[{"id":8}],"downloadAllowed":true}]`)
					default:
						t.Errorf("unexpected call %s", r.URL)
					}
				}))
				defer srv.Close()
				s := New()
				in := arr.Instance{ID: "c", BaseURL: srv.URL, APIKeyRef: "test", Kind: kind, Interactive: true}
				req := arr.Request{MediaType: arr.MediaTypeMovie, TMDBID: 44, ExternalID: "72"}
				scope := "movie"
				if kind == "sonarr" {
					id := 44
					req.MediaType = arr.MediaTypeSeries
					req.TVDBID = &id
					req.Seasons = []int{2}
					scope = "s2"
				}
				s.picker.trackBase(req, in, "HD", true)
				target := "target=" + formValue(t, servePicker(t, s, "admin", "1", "", 200), "target")
				results := servePicker(t, s, "admin", "1", target+"&scope="+scope, 200)
				changed.Store(true)
				if kind == "sonarr" && change == "imported" {
					// The second episode still keeps the season open.
					conn := sibConn("c", map[string]any{"service_kind": kind, "interactive_search": true})
					conn.ApiKey, conn.BaseUrl = "test", srv.URL
					res, err := s.CheckStatus(t.Context(), &pluginv1.CheckStatusRequest{
						Request:     &pluginv1.RequestDescriptor{MediaType: "series", ExternalIds: map[string]string{"tvdb": "44", "tmdb": "44"}, Seasons: []int32{2}},
						Connections: []*pluginv1.RouterConnection{conn}, Targets: []*pluginv1.TargetRef{{ConnectionId: "c", Quality: "HD", ExternalId: "interactive:72"}},
					})
					if err != nil || len(res.GetStatuses()) != 1 || res.Statuses[0].Status != "queued" {
						t.Fatalf("status: %v %v", res, err)
					}
				}
				want := int32(409)
				if change == "connection failure" || change == "204" || change == "empty" || change == "null" {
					want = 502
				}
				servePicker(t, s, "admin", "1", target+"&grab="+formValue(t, results, "grab"), want)
				if change == "identity" {
					s.picker.trackBase(req, in, "HD", true)
					key := formValue(t, servePicker(t, s, "admin", "1", "", 200), "target")
					html := servePicker(t, s, "admin", "1", "target="+key+"&scope="+scope, 200)
					if strings.Contains(html, "name=\"grab\"") {
						t.Fatal("mismatched release offered")
					}
				}
				if posts.Load() != 0 {
					t.Fatal("unexpected grab")
				}
			})
		}
	}
}

func TestSlowSearchSurvivesHTTPDeadline(t *testing.T) {
	var searches atomic.Int32
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v3/movie/72":
			fmt.Fprint(w, `{"id":72,"tmdbId":44}`)
		case "/api/v3/release":
			searches.Add(1)
			select {
			case <-r.Context().Done():
				return
			case <-release:
			}
			fmt.Fprint(w, `[{"guid":"g","indexerId":5,"mappedMovieId":72,"downloadAllowed":true}]`)
		default:
			t.Errorf("unexpected %s", r.URL)
		}
	}))
	defer srv.Close()
	s := New()
	in := arr.Instance{ID: "c", Kind: "radarr", BaseURL: srv.URL, APIKeyRef: "test", Interactive: true}
	req := arr.Request{MediaType: arr.MediaTypeMovie, TMDBID: 44, ExternalID: "72"}
	s.picker.trackBase(req, in, "HD", true)
	defer s.picker.trackBase(req, in, "HD", false)
	target := "target=" + formValue(t, servePicker(t, s, "admin", "1", "", 200), "target")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	res, err := s.Handle(ctx, &pluginv1.HandleHTTPRequest{Method: "POST", Path: "/interactive", Body: []byte(target + "&scope=movie"), Headers: map[string]string{"X-Silo-User-Role": "admin", "X-Silo-User-Id": "1"}})
	if err != nil || res.GetStatusCode() != 202 || ctx.Err() != nil {
		t.Fatalf("no response before deadline: %v %v", res, err)
	}
	cancel()
	poll := target + "&poll=" + formValue(t, string(res.Body), "poll")
	servePicker(t, s, "admin", "2", poll, 409)
	close(release)
	results := servePicker(t, s, "admin", "1", poll, 200)
	if formValue(t, results, "grab") == "" || searches.Load() != 1 {
		t.Fatal("missing or repeated search")
	}
}

func TestConfigChangeRevokesSelectionBeforeProbe(t *testing.T) {
	s := New()
	var key string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.picker.mu.Lock()
		if s.picker.targets[key] != nil {
			t.Error("old target still active during probe")
		}
		s.picker.mu.Unlock()
		w.WriteHeader(503)
	}))
	defer srv.Close()
	req := arr.Request{MediaType: arr.MediaTypeMovie, TMDBID: 44, ExternalID: "72"}
	in := arr.Instance{ID: "c", BaseURL: srv.URL, Kind: "radarr", Interactive: true, APIKeyRef: "test"}
	s.picker.trackBase(req, in, "HD", true)
	key = formValue(t, servePicker(t, s, "admin", "1", "", 200), "target")
	conn := sibConn("c", map[string]any{"service_kind": "radarr", "interactive_search": false})
	conn.ApiKey, conn.BaseUrl = "test", srv.URL
	_, err := s.CheckStatus(t.Context(), &pluginv1.CheckStatusRequest{
		Request:     &pluginv1.RequestDescriptor{MediaType: "movie", ExternalIds: map[string]string{"tmdb": "44"}},
		Connections: []*pluginv1.RouterConnection{conn}, Targets: []*pluginv1.TargetRef{{ConnectionId: "c", Quality: "HD", ExternalId: "interactive:72"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	servePicker(t, s, "admin", "1", "target="+key+"&scope=movie", 409)
}
