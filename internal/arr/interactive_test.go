package arr

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestInteractivePartialSeason(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			t.Errorf("unexpected write: %s", r.URL)
		}
		switch r.URL.Path {
		case "/api/v3/series":
			fmt.Fprint(w, `[{"tvdbId":44,"id":72,"monitored":true}]`)
		case "/api/v3/series/72":
			fmt.Fprint(w, `{"id":72,"tvdbId":44}`)
		case "/api/v3/episode":
			fmt.Fprint(w, `[
        {"id":41,"seasonNumber":3,"episodeNumber":1,"airDate":"2021-01-01"},
        {"id":42,"seasonNumber":3,"episodeNumber":2,"airDate":"2021-01-02"},
        {"id":43,"seasonNumber":3,"episodeNumber":3,"airDate":"2021-01-03"}]`)
		case "/api/v3/release":
			if r.URL.RawQuery != "episodeId=42" {
				t.Errorf("unexpected search: %s", r.URL)
			}
			fmt.Fprint(w, `[{"indexerId":5,"guid":"full","mappedSeriesId":72,"mappedEpisodeInfo":[{"id":42},{"id":43}],"downloadAllowed":true}]`)
		default:
			t.Errorf("unexpected call: %s", r.URL)
		}
	}))
	defer srv.Close()
	id, profile := 44, 1
	in := Instance{Interactive: true, BaseURL: srv.URL, APIKeyRef: "test", Kind: "sonarr", QualityProfileID: &profile}
	req := Request{MediaType: MediaTypeSeries, TVDBID: &id, Seasons: []int{2}, SeasonDetails: []SeasonDetail{{Number: 2, FirstAirDate: "2021-01-02", EpisodeCount: 1}}}
	out, err := NewSonarrClient(nil).SubmitSeries(t.Context(), req, in)
	if err != nil || out.ExternalID != "72" {
		t.Fatalf("adopt: %v %v", out, err)
	}
	req.ExternalID = out.ExternalID
	scopes, err := SearchScopes(t.Context(), in, req)
	if err != nil || len(scopes) != 1 || scopes[0].Label != "S03E02" {
		t.Fatalf("scopes: %v %v", scopes, err)
	}
	results, err := scopes[0].Search(t.Context(), in, req)
	if err != nil || len(results) != 0 {
		t.Fatalf("out-of-scope release: %v %v", results, err)
	}
}
