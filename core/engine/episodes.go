package engine

import (
	"context"
	"errors"
	"time"

	"github.com/lucasbittar/lookee/core/db"
	"github.com/lucasbittar/lookee/core/metadata"
)

// ShowGuide is what Discover needs to list a show's streams by episode: its seasons, and the
// episode to open on.
type ShowGuide struct {
	Seasons []GuideSeason `json:"seasons"`
	// Start is the episode to open on: the one after the last one watched to the end, the
	// last one started, or the first.
	Start EpisodeAt `json:"start"`
	// Last is the episode streamed last, when there is one.
	Last *db.StreamedEpisode `json:"last,omitempty"`
}

// GuideSeason is one season of a show (specials and empty seasons are left out).
type GuideSeason struct {
	Number   int    `json:"number"`
	Name     string `json:"name"`
	Episodes int    `json:"episodes"`
}

// EpisodeAt names an episode by its numbers.
type EpisodeAt struct {
	Season  int `json:"season"`
	Episode int `json:"episode"`
}

// GuideEpisode is one episode of a season. Aired is false for one announced but not out yet.
type GuideEpisode struct {
	Season   int    `json:"season"`
	Episode  int    `json:"episode"`
	Name     string `json:"name"`
	Overview string `json:"overview"`
	StillURL string `json:"stillUrl"`
	AirDate  string `json:"airDate"`
	Aired    bool   `json:"aired"`
}

// ShowGuide lists a TMDB show's seasons and picks the episode to open on.
func (e *Engine) ShowGuide(ctx context.Context, tmdbID int64) (ShowGuide, error) {
	client, err := e.tmdb(ctx)
	if err != nil {
		return ShowGuide{}, err
	}
	d, err := client.Details(ctx, db.KindTV, tmdbID)
	if err != nil {
		return ShowGuide{}, err
	}
	g := ShowGuide{Seasons: guideSeasons(d.SeasonList)}
	last, err := e.store.StreamedEpisode(ctx, tmdbID)
	switch {
	case err == nil:
		g.Last = &last
	case !errors.Is(err, db.ErrNotFound):
		return ShowGuide{}, err
	}
	g.Start = startEpisode(g.Seasons, g.Last)
	return g, nil
}

func guideSeasons(list []metadata.SeasonSummary) []GuideSeason {
	out := []GuideSeason{}
	for _, s := range list {
		if s.Number > 0 && s.Episodes > 0 {
			out = append(out, GuideSeason{Number: s.Number, Name: s.Name, Episodes: s.Episodes})
		}
	}
	return out
}

// startEpisode is the episode after the last one finished, the last one started, or the
// first episode of the first season.
func startEpisode(seasons []GuideSeason, last *db.StreamedEpisode) EpisodeAt {
	if last == nil {
		if len(seasons) == 0 {
			return EpisodeAt{Season: 1, Episode: 1}
		}
		return EpisodeAt{Season: seasons[0].Number, Episode: 1}
	}
	at := EpisodeAt{Season: last.Season, Episode: last.Episode}
	if !last.Finished {
		return at
	}
	if next, ok := after(seasons, at); ok {
		return next
	}
	return at
}

// after is the episode following ref in the season list (false at the end of the show).
func after(seasons []GuideSeason, ref EpisodeAt) (EpisodeAt, bool) {
	for i, s := range seasons {
		if s.Number != ref.Season {
			continue
		}
		if ref.Episode < s.Episodes {
			return EpisodeAt{Season: s.Number, Episode: ref.Episode + 1}, true
		}
		if i+1 < len(seasons) {
			return EpisodeAt{Season: seasons[i+1].Number, Episode: 1}, true
		}
	}
	return EpisodeAt{}, false
}

// SeasonEpisodes lists one season of a TMDB show.
func (e *Engine) SeasonEpisodes(ctx context.Context, tmdbID int64, season int) ([]GuideEpisode, error) {
	client, err := e.tmdb(ctx)
	if err != nil {
		return nil, err
	}
	eps, err := client.Season(ctx, tmdbID, season)
	if err != nil {
		return nil, err
	}
	today := time.Now().UTC().Format(time.DateOnly)
	out := make([]GuideEpisode, 0, len(eps))
	for _, ep := range eps {
		out = append(out, GuideEpisode{
			Season: ep.Season, Episode: ep.Episode, Name: ep.Name, Overview: ep.Overview,
			StillURL: ep.StillURL, AirDate: ep.AirDate, Aired: ep.AirDate != "" && ep.AirDate <= today,
		})
	}
	return out, nil
}

// RememberEpisode records the show's episode streamed last; finished when watched to the end.
func (e *Engine) RememberEpisode(ctx context.Context, tmdbID int64, season, episode int, finished bool) error {
	if tmdbID <= 0 || season <= 0 || episode <= 0 {
		return errors.New("remember episode: tmdb id, season and episode are required")
	}
	return e.store.SetStreamedEpisode(ctx, db.StreamedEpisode{TMDBID: tmdbID, Season: season, Episode: episode, Finished: finished})
}

// NextEpisode is the aired episode after season/episode of a TMDB show, or nil when there is
// none yet.
func (e *Engine) NextEpisode(ctx context.Context, tmdbID int64, season, episode int) (*GuideEpisode, error) {
	g, err := e.ShowGuide(ctx, tmdbID)
	if err != nil {
		return nil, err
	}
	ref, ok := after(g.Seasons, EpisodeAt{Season: season, Episode: episode})
	if !ok {
		return nil, nil
	}
	eps, err := e.SeasonEpisodes(ctx, tmdbID, ref.Season)
	if err != nil {
		return nil, err
	}
	for _, ep := range eps {
		if ep.Episode == ref.Episode && ep.Aired {
			return &ep, nil
		}
	}
	return nil, nil
}
