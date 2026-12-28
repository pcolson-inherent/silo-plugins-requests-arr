package router

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/Silo-Community/silo-plugins-requests-arr/internal/arr"
)

func servePicker(t *testing.T, s *Server, role, user, body string, want int32) string {
	t.Helper()
	method := "GET"
	if body != "" {
		method = "POST"
	}
	response, err := s.Handle(t.Context(), &pluginv1.HandleHTTPRequest{Method: method, Path: "/interactive", Body: []byte(body), Headers: map[string]string{"X-Silo-User-Role": role, "X-Silo-User-Id": user}})
	if err != nil || response.GetStatusCode() != want {
		t.Fatalf("picker: got %d, %v, want %d", response.GetStatusCode(), err, want)
	}
	html := string(response.GetBody())
	for _, private := range []string{"private-key", "private-guid", "private-url", "<script>"} {
		if strings.Contains(html, private) {
			t.Fatalf("unexpected %q in picker", private)
		}
	}
	return html
}

func formValue(t *testing.T, html, name string) string {
	t.Helper()
	m := regexp.MustCompile(`name="` + name + `" value="([^"]+)"`).FindStringSubmatch(html)
	if m == nil {
		t.Fatalf("missing %s", name)
	}
	return m[1]
}

func TestInteractiveSearch(t *testing.T) {
	for _, service := range []string{"sonarr", "radarr"} {
		t.Run(service, func(t *testing.T) {
			var adds, searches, grabs atomic.Int32
			media, idKey, scope, query := "movie", "tmdb", "movie", "movieId=72"
			if service == "sonarr" {
				media, idKey, scope, query = "series", "tvdb", "s2", "seriesId=72&seasonNumber=2"
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("X-Api-Key") != "private-key" {
					t.Error("missing key")
				}
				switch r.Method + " " + r.URL.Path {
				case "GET /api/v3/movie", "GET /api/v3/series", "GET /api/v3/queue/details":
					fmt.Fprint(w, "[]")
				case "GET /api/v3/movie/lookup/tmdb":
					fmt.Fprint(w, `{"tmdbId":44}`)
				case "GET /api/v5/settings/metadata":
					w.WriteHeader(http.StatusNotFound)
				case "GET /api/v3/series/lookup":
					fmt.Fprint(w, `[{"tvdbId":44,"seasons":[{"seasonNumber":2,"monitored":true}]}]`)
				case "POST /api/v3/" + media:
					var payload struct {
						Monitored       *bool
						MonitorNewItems string
						AddOptions      struct {
							Monitor                                                                string
							SearchForMovie, SearchForMissingEpisodes, SearchForCutoffUnmetEpisodes bool
						}
					}
					err := json.NewDecoder(r.Body).Decode(&payload)
					opt := payload.AddOptions
					if err != nil || payload.Monitored == nil || *payload.Monitored || opt.Monitor != "none" || opt.SearchForMovie || opt.SearchForMissingEpisodes || opt.SearchForCutoffUnmetEpisodes || (service == "sonarr" && payload.MonitorNewItems != "none") {
						t.Errorf("automatic add: %+v", payload)
					}
					adds.Add(1)
					fmt.Fprint(w, `{"id":72}`)
				case "GET /api/v3/series/72", "GET /api/v3/movie/72":
					fmt.Fprint(w, `{"id":72,"tvdbId":44,"tmdbId":44,"statistics":{"episodeCount":1,"episodeFileCount":1}}`)
				case "GET /api/v3/episode":
					fmt.Fprint(w, `[{"id":7,"seasonNumber":1,"episodeNumber":1,"airDate":"2020-01-01"},{"id":8,"seasonNumber":2,"episodeNumber":1,"airDate":"2021-01-01"},{"id":9,"seasonNumber":2,"episodeNumber":2,"airDate":"2021-01-02","hasFile":true}]`)
				case "GET /api/v3/release":
					if r.URL.RawQuery != query {
						t.Errorf("unexpected query %s", r.URL.RawQuery)
					}
					searches.Add(1)
					fmt.Fprint(w, `[
        {"title":"First Light <script>","indexerId":5,"guid":"private-guid","downloadUrl":"private-url","mappedMovieId":72,"mappedSeriesId":72,"mappedEpisodeInfo":[{"id":8}],"downloadAllowed":true},
        {"title":"Wrong scope","indexerId":5,"guid":"other","mappedMovieId":82,"mappedSeriesId":72,"mappedEpisodeInfo":[{"id":8},{"id":7}],"downloadAllowed":true},
        {"title":"Rejected release","indexerId":5,"guid":"denied","mappedMovieId":72,"mappedSeriesId":72,"mappedEpisodeInfo":[{"id":8}],"downloadAllowed":true,"rejected":true}]`)
				case "POST /api/v3/release":
					var post map[string]any
					if err := json.NewDecoder(r.Body).Decode(&post); err != nil || len(post) != 2 || post["guid"] != "private-guid" || post["indexerId"] != float64(5) {
						t.Error("wrong grab payload")
					}
					grabs.Add(1)
					w.WriteHeader(201)
				default:
					t.Errorf("unexpected %s %s", r.Method, r.URL)
					w.WriteHeader(400)
				}
			}))
			defer srv.Close()
			conn := sibConn("arr", map[string]any{"service_kind": service, "quality_profile_id": 1, "is_default": true, "interactive_search": true, "search_on_add": true})
			conn.BaseUrl, conn.ApiKey = srv.URL, "private-key"
			req := &pluginv1.FulfillRequest{Request: &pluginv1.RequestDescriptor{Title: "First Light", MediaType: media, ExternalIds: map[string]string{idKey: "44"}, Seasons: []int32{2}}, Qualities: []*pluginv1.RequestedQuality{{Id: "HD"}}, Connections: []*pluginv1.RouterConnection{conn}}
			s := New()
			out, err := s.Fulfill(t.Context(), req)
			if err != nil || len(out.GetTargets()) != 1 || out.Targets[0].ExternalId != "interactive:72" || adds.Load() != 1 {
				t.Fatalf("fulfill: %v %v", out, err)
			}
			servePicker(t, s, "user", "4", "", 403)
			servePicker(t, s, "admin", "", "", 403)
			page := servePicker(t, s, "admin", "1", "", 200)
			if !strings.Contains(page, "First Light") {
				t.Fatal("missing approved title")
			}
			// A rule enabled manual mode on a connection whose base setting is off.
			conn.Config.Fields["interactive_search"] = structpb.NewBoolValue(false)
			check := &pluginv1.CheckStatusRequest{Request: req.Request, Connections: req.Connections, Targets: []*pluginv1.TargetRef{{Quality: "HD", ConnectionId: "arr", ExternalId: out.Targets[0].ExternalId}}}
			for _, server := range []*Server{s, New()} {
				s = server
				st, err := s.CheckStatus(t.Context(), check)
				if err != nil || len(st.GetStatuses()) != 1 || st.Statuses[0].Status != "queued" {
					t.Fatalf("status: %v %v", st, err)
				}
				if !strings.Contains(servePicker(t, s, "admin", "1", "", 200), "First Light") {
					t.Fatal("manual request lost on refresh")
				}
			}
			target := "target=" + formValue(t, servePicker(t, s, "admin", "1", "", 200), "target")
			if service == "sonarr" {
				options := servePicker(t, s, "admin", "1", target, 200)
				if !strings.Contains(options, "S02E01") || strings.Contains(options, "S01E01") || strings.Contains(options, "S02E02") {
					t.Fatal("wrong episodes")
				}
				servePicker(t, s, "admin", "1", target+"&scope=e7", 409)
			}
			if searches.Load() != 0 || grabs.Load() != 0 {
				t.Fatal("unsolicited search or grab")
			}
			results := servePicker(t, s, "admin", "1", target+"&scope="+scope, 200)
			if !strings.Contains(results, "First Light &lt;script&gt;") || strings.Contains(results, "Wrong scope") || strings.Contains(results, "Rejected release") || searches.Load() != 1 || grabs.Load() != 0 {
				t.Fatal("unexpected search results or grab")
			}
			grab := target + "&grab=" + formValue(t, results, "grab")
			servePicker(t, s, "user", "1", grab, 403)
			servePicker(t, s, "admin", "2", grab, 409)
			servePicker(t, s, "admin", "1", target+"&grab=unknown", 409)
			servePicker(t, s, "admin", "1", grab, 200)
			servePicker(t, s, "admin", "1", grab, 409)
			if grabs.Load() != 1 {
				t.Fatalf("got %d grabs", grabs.Load())
			}
		})
	}
}

func TestPickerInvalidatesChoices(t *testing.T) {
	for _, reason := range []string{"expired", "rotated", "completed", "disabled"} {
		t.Run(reason, func(t *testing.T) {
			s := New()
			in := arr.Instance{ID: "arr", Interactive: true, APIKeyRef: "test"}
			req := arr.Request{ExternalID: "42", Title: "Test"}
			s.picker.trackBase(req, in, "HD", true)
			key := formValue(t, servePicker(t, s, "admin", "1", "", 200), "target")
			target := s.picker.targets[key]
			target.search = &releaseSearch{viewer: 1, choices: map[string]arr.Choice{"one": {}}, until: time.Now().Add(time.Minute), cancel: func() {}, done: make(chan struct{})}
			close(target.search.done)
			switch reason {
			case "expired":
				target.search.until = time.Now().Add(-time.Second)
			case "rotated":
				in.APIKeyRef = "replacement"
			case "disabled":
				in.Interactive = false
			}
			s.picker.trackBase(req, in, "HD", reason != "completed" && in.Interactive)
			servePicker(t, s, "admin", "1", "target="+key+"&grab=one", 409)
		})
	}
}

func (p *releasePicker) trackBase(req arr.Request, in arr.Instance, quality string, active bool) {
	call := p.begin(in, true)
	defer p.end(call)
	p.track(req, call, quality, active)
}
