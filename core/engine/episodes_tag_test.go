package engine

import (
	"testing"

	"github.com/lucasbittar/lookee/core/torrent"
)

func TestTagEpisodes(t *testing.T) {
	cases := []struct {
		name       string
		season, ep int
		end        int
	}{
		{"Love Story 2026 S01E01 1080p WEB h264-DJT", 1, 1, 0},
		{"Love.Story.2026.S01.1080p.WEB.h264-DJT", 1, 0, 0},
		{"Love Story (2026) Season 2 Complete", 2, 0, 0},
		{"Love.Story.2026.S01E01-E03.1080p", 1, 1, 3},
		{"Heat (1995) 1080p", 0, 0, 0},
		{"Sisters 2015 720p", 0, 0, 0},
	}
	rs := make([]torrent.Result, len(cases))
	for i, c := range cases {
		rs[i].Title = c.name
	}
	tagEpisodes(rs)
	for i, c := range cases {
		if rs[i].Season != c.season || rs[i].Episode != c.ep || rs[i].EpisodeEnd != c.end {
			t.Errorf("%s: got S%d E%d-%d, want S%d E%d-%d", c.name, rs[i].Season, rs[i].Episode, rs[i].EpisodeEnd, c.season, c.ep, c.end)
		}
	}
}
