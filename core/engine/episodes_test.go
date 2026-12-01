package engine

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

// A show with two seasons; season 2's last episode hasn't aired.
func showEngine(t *testing.T) *Engine {
	t.Helper()
	tmdb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/tv/7":
			w.Write([]byte(`{"id":7,"name":"Love Story","first_air_date":"2026-01-01","seasons":[
				{"season_number":0,"name":"Specials","episode_count":2},
				{"season_number":1,"name":"Season 1","episode_count":3},
				{"season_number":2,"name":"Season 2","episode_count":2}]}`))
		case "/tv/7/season/1":
			w.Write([]byte(`{"episodes":[
				{"season_number":1,"episode_number":1,"name":"Pilot","air_date":"2026-01-01"},
				{"season_number":1,"episode_number":2,"name":"The Wedding","air_date":"2026-01-08"},
				{"season_number":1,"episode_number":3,"name":"Fallout","air_date":"2026-01-15"}]}`))
		case "/tv/7/season/2":
			w.Write([]byte(`{"episodes":[
				{"season_number":2,"episode_number":1,"name":"Back","air_date":"2026-06-01"},
				{"season_number":2,"episode_number":2,"name":"Later","air_date":"2999-01-01"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(tmdb.Close)
	dir := t.TempDir()
	e, err := Open(Options{DBPath: filepath.Join(dir, "lookee.db"), CacheDir: filepath.Join(dir, "cache"), TMDBBaseURL: tmdb.URL})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Close() })
	if err := e.SetSetting(context.Background(), KeyTMDBAPIKey, "k"); err != nil {
		t.Fatal(err)
	}
	return e
}

func TestShowGuideOpensOnTheNextEpisode(t *testing.T) {
	ctx := context.Background()
	e := showEngine(t)

	g, err := e.ShowGuide(ctx, 7)
	if err != nil {
		t.Fatal(err)
	}
	if len(g.Seasons) != 2 || g.Seasons[0].Number != 1 || g.Seasons[0].Episodes != 3 {
		t.Fatalf("specials and empty seasons left out: %+v", g.Seasons)
	}
	if g.Start != (EpisodeAt{1, 1}) || g.Last != nil {
		t.Fatalf("a new show opens on its first episode: %+v", g)
	}

	steps := []struct {
		season, episode int
		finished        bool
		want            EpisodeAt
	}{
		{1, 1, false, EpisodeAt{1, 1}}, // started, not finished: back to it
		{1, 1, true, EpisodeAt{1, 2}},  // finished: the next one
		{1, 3, true, EpisodeAt{2, 1}},  // the season's last: the next season
		{2, 2, true, EpisodeAt{2, 2}},  // the show's last: stays
	}
	for _, s := range steps {
		if err := e.RememberEpisode(ctx, 7, s.season, s.episode, s.finished); err != nil {
			t.Fatal(err)
		}
		g, err := e.ShowGuide(ctx, 7)
		if err != nil {
			t.Fatal(err)
		}
		if g.Start != s.want {
			t.Errorf("after S%dE%d (finished %v): opens on %+v, want %+v", s.season, s.episode, s.finished, g.Start, s.want)
		}
	}
}

func TestNextEpisode(t *testing.T) {
	ctx := context.Background()
	e := showEngine(t)
	cases := []struct {
		season, episode int
		want            string // name, "" for none
	}{
		{1, 1, "The Wedding"},
		{1, 3, "Back"}, // into the next season
		{2, 1, ""},     // announced, not aired
		{2, 2, ""},     // the end
	}
	for _, c := range cases {
		next, err := e.NextEpisode(ctx, 7, c.season, c.episode)
		if err != nil {
			t.Fatal(err)
		}
		got := ""
		if next != nil {
			got = next.Name
		}
		if got != c.want {
			t.Errorf("after S%dE%d: %q, want %q", c.season, c.episode, got, c.want)
		}
	}
	eps, err := e.SeasonEpisodes(ctx, 7, 2)
	if err != nil || len(eps) != 2 || !eps[0].Aired || eps[1].Aired {
		t.Fatalf("aired flags: %+v %v", eps, err)
	}
}
