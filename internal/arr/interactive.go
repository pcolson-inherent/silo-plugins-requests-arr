package arr

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/httpclient"
)

// Sonarr's season statistics skip missing, unmonitored episodes. Use the same
// selection for completeness, the picker, and release validation.
func selectedEpisodes(ctx context.Context, client *httpclient.Client, id int, req Request) ([]episodeResource, seasonSelection, error) {
	var episodes []episodeResource
	err := client.GetJSON(ctx, fmt.Sprintf("/api/v3/episode?seriesId=%d", id), &episodes)
	if err != nil {
		return nil, seasonSelection{}, err
	}
	selection := matchSeasons(episodes, req)
	episodes = slices.DeleteFunc(episodes, func(e episodeResource) bool {
		if len(req.Seasons) == 0 {
			return e.SeasonNumber == 0
		}
		return !selection.partial[e.ID] && !slices.Contains(selection.whole, e.SeasonNumber)
	})
	return episodes, selection, nil
}

func (movie movieStatusResource) matches(id int, req Request) bool {
	return movie.ID == id && req.TMDBID > 0 && movie.TMDBID == req.TMDBID
}

func (series seriesStatusResource) matches(id int, req Request) bool {
	return series.ID == id && req.TVDBID != nil && *req.TVDBID > 0 && series.TVDBID == *req.TVDBID
}

type SearchScope struct {
	Key, Label string
	query      string
	allowed    map[int]bool
}

// SearchScopes builds the only queries the admin can run for this target.
func SearchScopes(ctx context.Context, in Instance, req Request) ([]SearchScope, error) {
	id, err := strconv.Atoi(req.ExternalID)
	if err != nil || id <= 0 || !in.Interactive {
		return nil, fmt.Errorf("invalid interactive target")
	}
	client := httpclient.New(in.BaseURL, in.APIKeyRef, nil)
	if req.MediaType == MediaTypeMovie && in.Kind == "radarr" {
		movie, err := NewRadarrClient(nil).movieByID(ctx, client, id)
		if err != nil || !movie.matches(id, req) || movie.HasFile {
			return nil, err
		}
		return []SearchScope{{Key: "movie", Label: "Movie", query: fmt.Sprintf("movieId=%d", id)}}, nil
	}
	if req.MediaType != MediaTypeSeries || in.Kind != "sonarr" {
		return nil, fmt.Errorf("incompatible connection")
	}
	series, err := NewSonarrClient(nil).seriesByID(ctx, client, id)
	if err != nil || !series.matches(id, req) || series.AddOptions != nil {
		return nil, err
	}
	episodes, selection, err := selectedEpisodes(ctx, client, id, req)
	if err != nil {
		return nil, err
	}
	var scopes []SearchScope
	seasons := map[int]map[int]bool{}
	now := time.Now().UTC()
	for _, e := range episodes {
		if e.HasFile || !e.aired(now) || e.ID <= 0 {
			continue
		}
		n := e.SeasonNumber
		if len(req.Seasons) == 0 || slices.Contains(selection.whole, n) {
			if seasons[n] == nil {
				seasons[n] = map[int]bool{}
				scopes = append(scopes, SearchScope{Key: fmt.Sprintf("s%d", n), Label: fmt.Sprintf("Season %d", n), query: fmt.Sprintf("seriesId=%d&seasonNumber=%d", id, n), allowed: seasons[n]})
			}
			seasons[n][e.ID] = true
		}
		scopes = append(scopes, SearchScope{Key: fmt.Sprintf("e%d", e.ID), Label: fmt.Sprintf("S%02dE%02d", n, e.EpisodeNumber), query: fmt.Sprintf("episodeId=%d", e.ID), allowed: map[int]bool{e.ID: true}})
	}
	return scopes, nil
}

type ReleaseRef struct {
	Guid      string `json:"guid"`
	IndexerID int    `json:"indexerId"`
}

type Release struct {
	ReleaseRef
	Title, Indexer, Protocol                       string
	Size                                           int64
	Seeders                                        *int
	Quality                                        struct{ Quality struct{ Name string } }
	DownloadAllowed, Rejected, TemporarilyRejected bool
	MappedMovieID, MappedSeriesID                  int
	MappedEpisodeInfo                              []struct{ ID int }
}

func (r Release) matches(id int, scope SearchScope) bool {
	if !r.DownloadAllowed || r.Rejected || r.TemporarilyRejected || r.Guid == "" || r.IndexerID <= 0 {
		return false
	}
	if scope.Key == "movie" {
		return r.MappedMovieID == id
	}
	if r.MappedSeriesID != id || len(r.MappedEpisodeInfo) == 0 {
		return false
	}
	for _, e := range r.MappedEpisodeInfo {
		if !scope.allowed[e.ID] {
			return false
		}
	}
	return true
}

func (scope SearchScope) Search(ctx context.Context, in Instance, req Request) ([]Release, error) {
	id, err := strconv.Atoi(req.ExternalID)
	if err != nil || id <= 0 || scope.query == "" || !in.Interactive {
		return nil, fmt.Errorf("invalid release search")
	}
	client := httpclient.New(in.BaseURL, in.APIKeyRef, nil)
	var releases []Release
	if err := client.GetJSON(ctx, "/api/v3/release?"+scope.query, &releases); err != nil {
		return nil, err
	}
	return slices.DeleteFunc(releases, func(r Release) bool { return !r.matches(id, scope) }), nil
}

// Choice retains the episode mapping used to approve this result, never the
// indexer's download URL. Only ReleaseRef goes back to the service.
type Choice struct {
	ref      ReleaseRef
	scope    string
	episodes []int
}

func (r Release) Choice(scope string) Choice {
	choice := Choice{ref: r.ReleaseRef, scope: scope}
	if scope == "movie" {
		return choice
	}
	for _, e := range r.MappedEpisodeInfo {
		choice.episodes = append(choice.episodes, e.ID)
	}
	return choice
}

func (c Choice) StillMissing(ctx context.Context, in Instance, req Request) (bool, error) {
	scopes, err := SearchScopes(ctx, in, req)
	if err != nil {
		return false, err
	}
	i := slices.IndexFunc(scopes, func(s SearchScope) bool { return s.Key == c.scope })
	if i < 0 {
		return false, nil
	}
	for _, id := range c.episodes {
		if !scopes[i].allowed[id] {
			return false, nil
		}
	}
	id, _ := strconv.Atoi(req.ExternalID)
	client := httpclient.New(in.BaseURL, in.APIKeyRef, nil)
	var queue []QueueResource
	if req.MediaType == MediaTypeMovie {
		queue, err = NewRadarrClient(nil).queueDetails(ctx, client, id)
	} else {
		queue, err = NewSonarrClient(nil).queueDetails(ctx, client, id)
	}
	if err != nil {
		return false, err
	}
	// Only an explicit JSON array establishes queue state. A 204, empty
	// body or null can otherwise look like a successful empty queue.
	if queue == nil {
		return false, fmt.Errorf("missing queue response")
	}
	if req.MediaType == MediaTypeMovie {
		return len(queue) == 0, nil
	}
	for _, q := range queue {
		if q.EpisodeID == 0 || slices.Contains(c.episodes, q.EpisodeID) {
			return false, nil
		}
	}
	return true, nil
}

func (c Choice) Grab(ctx context.Context, in Instance) error {
	return httpclient.New(in.BaseURL, in.APIKeyRef, nil).PostJSON(ctx, "/api/v3/release", c.ref, nil)
}
