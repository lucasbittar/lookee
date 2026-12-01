package torrent

import "testing"

func TestHoldsEpisode(t *testing.T) {
	cases := []struct {
		path       string
		season, ep int
		want       bool
	}{
		{"Love.Story.S01/Love.Story.S01E02.1080p.mkv", 1, 2, true},
		{"Love.Story.S01/Love.Story.S01E03.1080p.mkv", 1, 2, false},
		{"Pack/Show.S02E02.mkv", 1, 2, false},
		{"Pack/Show.S01E01-E03.mkv", 1, 2, true},
		{"Pack/Show 1x02.mkv", 0, 2, true},
		{"Pack/sample.mkv", 1, 2, false},
	}
	for _, c := range cases {
		if got := holdsEpisode(c.path, c.season, c.ep); got != c.want {
			t.Errorf("%s S%dE%d: %v, want %v", c.path, c.season, c.ep, got, c.want)
		}
	}
}
