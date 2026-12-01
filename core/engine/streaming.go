package engine

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/lucasbittar/lookee/core/db"
	"github.com/lucasbittar/lookee/core/metadata"
	"github.com/lucasbittar/lookee/core/scanner"
	"github.com/lucasbittar/lookee/core/torrent"
)

// ErrNoTorrentSources is returned when no indexer is configured.
var ErrNoTorrentSources = errors.New("no torrent sources configured: add one in Settings")

// Source tiers. YTS and EZTV answer fast JSON and come first; the rest (Torznab, Stremio
// add-ons, search pages) are slower and often down, so the UI asks for them alongside and
// adds what they find, without waiting on them before showing anything.
const (
	TierAll   = ""
	TierMain  = "main"
	TierExtra = "extra"
)

// sourcesFrom builds indexer clients from settings, split into tiers. None are built in:
// every URL is configured by the user, so the app ships neutral and survives indexers
// moving domains. Search pages answer free-text searches only (text): what they hold never
// appears among a TMDB title's sources.
func sourcesFrom(s map[string]string, text bool) (main, extra []torrent.Provider) {
	// YTS and EZTV accept several addresses, one per line: mirrors tried in order.
	var yts, eztv torrent.Mirrors
	for _, u := range lines(s[KeyYTSURL]) {
		yts = append(yts, torrent.YTS{BaseURL: u})
	}
	for _, u := range lines(s[KeyEZTVURL]) {
		eztv = append(eztv, torrent.EZTV{BaseURL: u})
	}
	if len(yts) > 0 {
		main = append(main, yts)
	}
	if len(eztv) > 0 {
		main = append(main, eztv)
	}
	for i, u := range lines(s[KeyTorznabURLs]) {
		extra = append(extra, torrent.Torznab{Label: fmt.Sprintf("torznab%d", i+1), URL: u})
	}
	for i, u := range lines(s[KeyStremioAddons]) {
		extra = append(extra, torrent.Stremio{Label: fmt.Sprintf("addon%d", i+1), BaseURL: u})
	}
	if !text {
		return main, extra
	}
	for i, u := range lines(s[KeySearchPages]) {
		// Results name the site they came from; it only ever shows on the user's own TV.
		label := fmt.Sprintf("page%d", i+1)
		if pu, err := url.Parse(strings.Replace(u, "{query}", "x", 1)); err == nil && pu.Hostname() != "" {
			label = strings.TrimPrefix(pu.Hostname(), "www.")
		}
		extra = append(extra, torrent.SearchPage{Label: label, Template: u})
	}
	return main, extra
}

// providersFrom is every source a TMDB title is looked up in.
func providersFrom(s map[string]string) []torrent.Provider {
	main, extra := sourcesFrom(s, false)
	return append(main, extra...)
}

// textProvidersFrom is every source typed words are looked up in.
func textProvidersFrom(s map[string]string) []torrent.Provider {
	main, extra := sourcesFrom(s, true)
	return append(main, extra...)
}

// ErrBadTier is returned for a source tier other than TierAll, TierMain or TierExtra.
var ErrBadTier = errors.New("tier must be \"\", \"main\" or \"extra\"")

// tierOf picks the sources of one tier. ErrNoTorrentSources means none are configured at
// all; a tier with none of its own is empty, not an error (the other tier answers).
func tierOf(s map[string]string, text bool, tier string) ([]torrent.Provider, error) {
	main, extra := sourcesFrom(s, text)
	if len(main)+len(extra) == 0 {
		return nil, ErrNoTorrentSources
	}
	switch tier {
	case TierAll:
		return append(main, extra...), nil
	case TierMain:
		return main, nil
	case TierExtra:
		return extra, nil
	}
	return nil, ErrBadTier
}

func lines(s string) []string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "#") {
			out = append(out, l)
		}
	}
	return out
}

// TorrentSearch is the result of a torrent search. Errors from individual sources are
// reported as warnings so partial results still reach the UI.
type TorrentSearch struct {
	Results  []torrent.Result `json:"results"`
	Warnings []string         `json:"warnings,omitempty"`
}

// SearchTorrents finds torrents for a TMDB movie or episode in one tier of sources (see
// TierMain). kind is "movie" or "tv"; season/episode apply to TV.
func (e *Engine) SearchTorrents(ctx context.Context, kind string, tmdbID int64, season, episode int, tier string) (TorrentSearch, error) {
	if kind != db.KindMovie && kind != db.KindTV {
		return TorrentSearch{}, fmt.Errorf("kind must be %q or %q", db.KindMovie, db.KindTV)
	}
	all, err := e.store.AllSettings(ctx)
	if err != nil {
		return TorrentSearch{}, err
	}
	ps, err := tierOf(all, false, tier)
	if err != nil || len(ps) == 0 {
		return TorrentSearch{Results: []torrent.Result{}}, err
	}
	client, err := e.tmdb(ctx)
	if err != nil {
		return TorrentSearch{}, err
	}
	d, err := client.Details(ctx, kind, tmdbID)
	if err != nil {
		return TorrentSearch{}, err
	}
	imdb, err := client.IMDbID(ctx, kind, tmdbID)
	if err != nil {
		e.log.Warn("imdb id lookup", "kind", kind, "tmdb", tmdbID, "err", err)
	}
	q := torrent.Query{Kind: kind, Title: d.Title, Year: d.Year, IMDbID: imdb, Season: season, Episode: episode}
	return e.runSearch(ctx, ps, q, tier)
}

// SearchTorrentsText searches one tier of sources by free text (concerts, things TMDB lacks).
func (e *Engine) SearchTorrentsText(ctx context.Context, kind, text, tier string) (TorrentSearch, error) {
	all, err := e.store.AllSettings(ctx)
	if err != nil {
		return TorrentSearch{}, err
	}
	ps, err := tierOf(all, true, tier)
	if err != nil || len(ps) == 0 {
		return TorrentSearch{Results: []torrent.Result{}}, err
	}
	if kind == "" {
		kind = db.KindMovie
	}
	q := torrent.Query{Kind: kind, Title: text}
	if tier != TierMain && len(lines(all[KeyStremioAddons])) > 0 {
		q.Candidates = e.textCandidates(ctx, text)
	}
	return e.runSearch(ctx, ps, q, tier)
}

// maxCandidates is how many TMDB matches for typed words are offered to Stremio add-ons.
const maxCandidates = 2

// textCandidates names the titles typed words seem to mean, with their IMDb ids, so Stremio
// add-ons (which look streams up by IMDb id) can answer a typed search. Words with an
// episode marker ("friends s05e08") mean that episode of a show; otherwise the best movie
// matches. Best effort: without a TMDB key or on any error, there are none.
func (e *Engine) textCandidates(ctx context.Context, text string) []torrent.Candidate {
	client, err := e.tmdb(ctx)
	if err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	p := scanner.Parse(text)
	kind := db.KindMovie
	words := text
	if p.IsEpisode() && p.Title != "" {
		kind, words = db.KindTV, p.Title
	}
	found, err := client.Search(ctx, kind, words, 0)
	if err != nil {
		if !errors.Is(err, metadata.ErrNoAPIKey) {
			e.log.Warn("torrent search candidates", "query", text, "err", err)
		}
		return nil
	}
	var out []torrent.Candidate
	for _, r := range found {
		if len(out) == maxCandidates || (kind == db.KindTV && len(out) == 1) {
			break
		}
		imdb, err := client.IMDbID(ctx, kind, r.ID)
		if err != nil || imdb == "" {
			continue
		}
		c := torrent.Candidate{Kind: kind, IMDbID: imdb}
		if kind == db.KindTV {
			c.Season, c.Episode = p.Season, p.Episode
		}
		out = append(out, c)
	}
	return out
}

func (e *Engine) runSearch(ctx context.Context, ps []torrent.Provider, q torrent.Query, tier string) (TorrentSearch, error) {
	start := time.Now()
	res, err := torrent.Search(ctx, ps, q)
	out := TorrentSearch{Results: res}
	if out.Results == nil {
		out.Results = []torrent.Result{}
	}
	tagEpisodes(out.Results)
	if err != nil {
		out.Warnings = append(out.Warnings, strings.Split(err.Error(), "\n")...)
		e.log.Warn("torrent search", "query", q.Title, "imdb", q.IMDbID, "tier", tier, "err", err)
	}
	e.log.Info("torrent search", "query", q.Title, "imdb", q.IMDbID, "tier", tier, "results", len(out.Results), "took", time.Since(start).Round(time.Millisecond).String())
	return out, nil
}

// tagEpisodes reads each result's season and episode from its name ("S01E02"; a season
// pack has a season and no episode), so a show's streams can be listed per episode.
func tagEpisodes(rs []torrent.Result) {
	for i := range rs {
		p := scanner.Parse(rs[i].Title)
		rs[i].Season, rs[i].Episode, rs[i].EpisodeEnd = p.Season, p.Episode, p.EpisodeEnd
		if p.Episode > 0 {
			continue
		}
		if m := reSeasonPack.FindStringSubmatch(rs[i].Title); m != nil {
			rs[i].Season, _ = strconv.Atoi(m[1] + m[2])
		}
	}
}

// reSeasonPack finds a whole season in a name: "Show.S01.1080p", "Show Season 2 Complete".
var reSeasonPack = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])(?:s(\d{1,2})|season[ ._-]?(\d{1,2}))(?:[^a-z0-9]|$)`)

// StartStream starts streaming a magnet link or .torrent file, replacing any current
// stream. fileIndex < 0 picks the largest video. onStats receives JSON-friendly stats
// about once a second until the stream stops. Starting the stream that was just stopped
// picks it up again, with its pieces and peers.
//
// season and episode name the episode wanted from a season pack when fileIndex < 0 (0 = none).
func (e *Engine) StartStream(ctx context.Context, source string, fileIndex, season, episode int, onStats func(torrent.Stats)) (torrent.Stats, error) {
	e.StopStream()
	// A search-page result: its magnet (or .torrent) is on its own page, read now.
	if page, ok := strings.CutPrefix(source, torrent.PagePrefix); ok {
		resolved, err := torrent.ResolvePage(ctx, page, filepath.Join(e.opts.StreamCacheDir, "picked"))
		if err != nil {
			e.log.Warn("stream page", "err", err)
			return torrent.Stats{State: "error", Error: err.Error()}, err
		}
		source = resolved
	}
	if sess := e.unpark(torrent.SourceKey(source), fileIndex, season, episode); sess != nil {
		sess.SetOnStats(onStats)
		if err := e.adopt(ctx, sess); err != nil {
			return torrent.Stats{State: "error", Error: err.Error()}, err
		}
		st := sess.Stats()
		e.log.Info("stream resumed", "file", st.FileName, "downloaded", st.Downloaded, "peers", st.Peers)
		return st, nil
	}
	e.dropParked()
	e.log.Info("stream start", "source", sourceLabel(source), "fileIndex", fileIndex, "season", season, "episode", episode)
	cfg := torrent.Config{CacheRoot: e.opts.StreamCacheDir, Logger: e.log, Season: season, Episode: episode}
	sess, err := torrent.Start(ctx, cfg, source, fileIndex, onStats)
	if err != nil {
		e.log.Error("stream start failed", "err", err)
		return torrent.Stats{State: "error", Error: err.Error()}, err
	}
	if err := e.adopt(ctx, sess); err != nil {
		return torrent.Stats{State: "error", Error: err.Error()}, err
	}
	st := sess.Stats()
	e.log.Info("stream serving", "file", st.FileName, "size", st.Size, "url", st.URL, "peers", st.Peers)
	return st, nil
}

// adopt makes sess the current stream. When the start was cancelled meanwhile (a stop came
// while it was starting, after StopStream found nothing to stop), sess is stopped instead.
// A stream another start made current in the meantime is stopped: one serves at a time.
// The context is checked under streamMu, so a stop either cancels first and is seen here,
// or takes the lock after sess is current and stops it.
func (e *Engine) adopt(ctx context.Context, sess *torrent.Session) error {
	e.streamMu.Lock()
	if err := ctx.Err(); err != nil {
		e.streamMu.Unlock()
		sess.Stop()
		e.log.Info("stream start cancelled")
		return err
	}
	prev := e.stream
	e.stream = sess
	e.streamMu.Unlock()
	if prev != nil {
		prev.Stop()
		e.log.Info("stream replaced by a start that finished later")
	}
	return nil
}

// StreamStats returns the current stream's stats, or State "stopped".
func (e *Engine) StreamStats() torrent.Stats {
	e.streamMu.Lock()
	defer e.streamMu.Unlock()
	if e.stream == nil {
		return torrent.Stats{State: "stopped"}
	}
	return e.stream.Stats()
}

// parkFor is how long a stopped stream is kept. Leaving a stream that stalls and trying it
// again is common on a weak link; starting over would throw away its pieces and its peers
// (small swarms often have a single seeder). The pieces live in the stream cache, on the
// library drive when there is one, and are deleted when this runs out, when another stream
// starts, on Clear stream cache and at the next launch.
const parkFor = 10 * time.Minute

// StopStream stops the current stream. It is kept, still connected, for parkFor in case the
// same torrent is started again; then it stops and its downloaded pieces are deleted.
func (e *Engine) StopStream() {
	e.streamMu.Lock()
	s := e.stream
	e.stream = nil
	e.streamMu.Unlock()
	if s == nil {
		return
	}
	st := s.Stats()
	e.log.Info("stream stopped", "file", st.FileName, "downloaded", st.Downloaded, "peers", st.Peers, "mostPeers", s.Seen(), "elapsed", st.ElapsedSeconds)
	s.SetOnStats(nil)
	e.dropParked()
	e.streamMu.Lock()
	e.parked = s
	e.parkTimer = time.AfterFunc(parkFor, func() {
		e.streamMu.Lock()
		mine := e.parked == s
		if mine {
			e.parked, e.parkTimer = nil, nil
		}
		e.streamMu.Unlock()
		if mine {
			s.Stop()
			e.log.Info("stream released", "file", st.FileName)
		}
	})
	e.streamMu.Unlock()
}

// unpark returns the kept stream when it is the torrent (and file, or pack episode) asked for.
func (e *Engine) unpark(key string, fileIndex, season, episode int) *torrent.Session {
	e.streamMu.Lock()
	defer e.streamMu.Unlock()
	p := e.parked
	if p == nil || key == "" || p.InfoHash() != key {
		return nil
	}
	if fileIndex >= 0 && p.Stats().FileIndex != fileIndex {
		return nil
	}
	if ws, we := p.Want(); fileIndex < 0 && (ws != season || we != episode) {
		return nil
	}
	select {
	case <-p.Done():
		return nil
	default:
	}
	e.parkTimer.Stop()
	e.parked, e.parkTimer = nil, nil
	return p
}

// dropParked stops the kept stream, if any, and deletes its pieces.
func (e *Engine) dropParked() {
	e.streamMu.Lock()
	p := e.parked
	if e.parkTimer != nil {
		e.parkTimer.Stop()
	}
	e.parked, e.parkTimer = nil, nil
	e.streamMu.Unlock()
	if p != nil {
		p.Stop()
	}
}

// ClearStreamCache stops streaming and removes every cached piece.
func (e *Engine) ClearStreamCache() error {
	e.StopStream()
	e.dropParked()
	if err := torrent.SweepCache(e.opts.StreamCacheDir); err != nil {
		return err
	}
	return os.MkdirAll(e.opts.StreamCacheDir, 0o755)
}

// sourceLabel keeps magnet trackers and tokens out of the log.
func sourceLabel(source string) string {
	if i := strings.Index(source, "&"); strings.HasPrefix(source, "magnet:") && i > 0 {
		return source[:i]
	}
	return source
}
