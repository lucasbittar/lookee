package engine

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// A typed search reaches Stremio add-ons: the words go to TMDB, its matches' IMDb ids to the
// add-on ("friends s05e08" means that episode), and the streams join the typed-search list.
func TestTypedSearchAsksStremioAddons(t *testing.T) {
	ctx := context.Background()
	tmdb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path + "?" + strings.ToLower(r.URL.Query().Get("query")) {
		case "/search/movie?heat":
			w.Write([]byte(`{"results":[{"id":949,"title":"Heat"},{"id":950,"title":"Heat 2"},{"id":951,"title":"Heat 3"}]}`))
		case "/search/tv?friends":
			w.Write([]byte(`{"results":[{"id":1668,"name":"Friends"},{"id":9999,"name":"Friends 2"}]}`))
		case "/movie/949/external_ids?":
			w.Write([]byte(`{"imdb_id":"tt0113277"}`))
		case "/movie/950/external_ids?":
			w.Write([]byte(`{"imdb_id":""}`))
		case "/movie/951/external_ids?":
			w.Write([]byte(`{"imdb_id":"tt9999951"}`))
		case "/tv/1668/external_ids?":
			w.Write([]byte(`{"imdb_id":"tt0108778"}`))
		default:
			w.Write([]byte(`{"results":[]}`))
		}
	}))
	defer tmdb.Close()
	var asked []string
	addon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.Path)
		switch r.URL.Path {
		case "/manifest.json":
			w.Write([]byte(`{"name":"Test Add-on","resources":["stream"],"types":["movie","series"],"idPrefixes":["tt"]}`))
		case "/stream/movie/tt0113277.json":
			w.Write([]byte(`{"streams":[{"title":"Heat.1995.1080p\n👤 40","infoHash":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}]}`))
		case "/stream/series/tt0108778:5:8.json":
			w.Write([]byte(`{"streams":[{"title":"Friends.S05E08.720p\n👤 12","infoHash":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}]}`))
		default:
			w.Write([]byte(`{"streams":[]}`))
		}
	}))
	defer addon.Close()

	dir := t.TempDir()
	e, err := Open(Options{DBPath: filepath.Join(dir, "lookee.db"), CacheDir: filepath.Join(dir, "cache"), TMDBBaseURL: tmdb.URL})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	e.SetSetting(ctx, KeyTMDBAPIKey, "k")
	e.SetSetting(ctx, KeyStremioAddons, addon.URL+"/manifest.json")

	res, err := e.SearchTorrentsText(ctx, "", "heat", TierAll)
	if err != nil || len(res.Results) != 1 || res.Results[0].Provider != "Test Add-on" || res.Results[0].Seeders != 40 {
		t.Fatalf("heat: %+v, err %v", res, err)
	}
	// The first two matches with an IMDb id are offered (the second match has none).
	streams := 0
	for _, p := range asked {
		if strings.HasPrefix(p, "/stream/") {
			streams++
		}
	}
	if streams != 2 || !slices.Contains(asked, "/stream/movie/tt9999951.json") {
		t.Fatalf("stream requests: %q", asked)
	}
	res, err = e.SearchTorrentsText(ctx, "", "friends s05e08", TierAll)
	if err != nil || len(res.Results) != 1 || res.Results[0].Title != "Friends.S05E08.720p" {
		t.Fatalf("episode: %+v, err %v", res, err)
	}
}
