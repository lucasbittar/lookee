package torrent

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Query describes what to look for. IMDbID ("tt0111161") is required by EZTV and
// Stremio add-ons; Title is used by text-search indexers.
type Query struct {
	Kind    string // "movie" or "tv"
	Title   string
	Year    int
	IMDbID  string
	Season  int
	Episode int
	// Candidates are titles typed words seem to name, for sources that look titles up by
	// IMDb id (Stremio add-ons). Only set for typed searches.
	Candidates []Candidate
}

// Result is one torrent found by a provider.
type Result struct {
	Provider  string `json:"provider"`
	Title     string `json:"title"`
	Quality   string `json:"quality"` // "2160p", "1080p", "720p", "480p" or ""
	Size      int64  `json:"size,omitempty"`
	Seeders   int    `json:"seeders"`
	Peers     int    `json:"peers"`
	InfoHash  string `json:"infoHash"`
	Magnet    string `json:"magnet"`
	FileIndex int    `json:"fileIndex"` // -1 = let the streamer pick the largest video
	// Read from the name: an episode's numbers, or a season pack's season alone (0 = unknown).
	Season     int `json:"season,omitempty"`
	Episode    int `json:"episode,omitempty"`
	EpisodeEnd int `json:"episodeEnd,omitempty"` // the last of a range ("S01E01-E03")
}

// Provider searches one indexer.
type Provider interface {
	Name() string
	Search(ctx context.Context, q Query) ([]Result, error)
}

// DefaultTrackers are added to magnets built from a bare info hash.
var DefaultTrackers = []string{
	"udp://tracker.opentrackr.org:1337/announce",
	"udp://open.demonii.com:1337/announce",
	"udp://open.stealth.si:80/announce",
	"udp://exodus.desync.com:6969/announce",
	"udp://tracker.torrent.eu.org:451/announce",
}

// MagnetFromHash builds a magnet link with the default trackers.
func MagnetFromHash(hash, name string) string {
	v := url.Values{}
	v.Set("xt", "urn:btih:"+strings.ToLower(hash))
	if name != "" {
		v.Set("dn", name)
	}
	for _, tr := range DefaultTrackers {
		v.Add("tr", tr)
	}
	return "magnet:?" + v.Encode()
}

var (
	reQuality  = regexp.MustCompile(`(?i)\b(2160p|4k|uhd|1080p|720p|480p)\b`)
	reInfoHash = regexp.MustCompile(`(?i)urn:btih:([a-f0-9]{40}|[a-z2-7]{32})`)
)

// QualityOf extracts a normalized resolution label from a release name.
func QualityOf(s string) string {
	m := reQuality.FindString(s)
	switch strings.ToLower(m) {
	case "4k", "uhd", "2160p":
		return "2160p"
	case "":
		return ""
	}
	return strings.ToLower(m)
}

func qualityRank(q string) int {
	switch q {
	case "1080p":
		return 4 // preferred on a 1080p TV box: best balance of quality and bandwidth
	case "2160p":
		return 3
	case "720p":
		return 2
	case "480p":
		return 1
	}
	return 0
}

// Search queries all providers in parallel, merges results by info hash, and sorts them
// by seeders (then quality). Provider failures are returned alongside partial results.
func Search(ctx context.Context, providers []Provider, q Query) ([]Result, error) {
	type out struct {
		res []Result
		err error
	}
	outs := make([]out, len(providers))
	var wg sync.WaitGroup
	for i, p := range providers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := p.Search(ctx, q)
			if err != nil {
				err = fmt.Errorf("%s: %w", p.Name(), err)
			}
			outs[i] = out{r, err}
		}()
	}
	wg.Wait()

	byHash := map[string]Result{}
	var errs []error
	for _, o := range outs {
		if o.err != nil {
			errs = append(errs, o.err)
		}
		for _, r := range o.res {
			r.InfoHash = strings.ToLower(r.InfoHash)
			if r.InfoHash == "" {
				continue
			}
			if r.Quality == "" {
				r.Quality = QualityOf(r.Title)
			}
			if prev, ok := byHash[r.InfoHash]; !ok || r.Seeders > prev.Seeders {
				byHash[r.InfoHash] = r
			}
		}
	}
	results := make([]Result, 0, len(byHash))
	for _, r := range byHash {
		results = append(results, r)
	}
	sort.Slice(results, func(i, j int) bool {
		if results[i].Seeders != results[j].Seeders {
			return results[i].Seeders > results[j].Seeders
		}
		return qualityRank(results[i].Quality) > qualityRank(results[j].Quality)
	})
	return results, errors.Join(errs...)
}

// ---- HTTP helper ----

var httpClient = &http.Client{Timeout: 20 * time.Second}

// slowClient is for EZTV's show lookups: its API takes about 20 s to answer one, on every
// mirror (measured 2026-12-01), so the usual limit cut each answer off just as it came.
var slowClient = &http.Client{Timeout: 45 * time.Second}

func getBody(ctx context.Context, u string) ([]byte, error) { return getBodyAs(ctx, u, "lookee/0.1") }

// StatusError is a response other than 200 OK.
type StatusError struct{ Code int }

func (e StatusError) Error() string { return fmt.Sprintf("HTTP %d", e.Code) }

// getBodyAs fetches u. A request that fails on the network (not with an HTTP status) is
// tried once more after a moment: on the Mi Box's WiFi, single requests drop.
func getBodyAs(ctx context.Context, u, agent string) ([]byte, error) {
	return getWith(ctx, httpClient, u, agent)
}

func getWith(ctx context.Context, client *http.Client, u, agent string) ([]byte, error) {
	body, err := getOnce(ctx, client, u, agent)
	var status StatusError
	if err == nil || errors.As(err, &status) || ctx.Err() != nil {
		return body, err
	}
	select {
	case <-ctx.Done():
		return nil, err
	case <-time.After(retryPause):
	}
	return getOnce(ctx, client, u, agent)
}

var retryPause = time.Second

func getOnce(ctx context.Context, client *http.Client, u, agent string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", agent)
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, StatusError{resp.StatusCode}
	}
	return io.ReadAll(io.LimitReader(resp.Body, 8<<20))
}

func join(base, path string) string { return strings.TrimRight(base, "/") + path }

// ---- YTS (movies) ----

// YTS queries a YTS-compatible API (…/api/v2/list_movies.json).
type YTS struct{ BaseURL string }

func (YTS) Name() string { return "yts" }

func (p YTS) Search(ctx context.Context, q Query) ([]Result, error) {
	if q.Kind != "movie" {
		return nil, nil
	}
	term := q.IMDbID
	if term == "" {
		term = q.Title
	}
	body, err := getBody(ctx, join(p.BaseURL, "/api/v2/list_movies.json?"+url.Values{"query_term": {term}, "limit": {"20"}}.Encode()))
	if err != nil {
		return nil, err
	}
	var resp struct {
		Data struct {
			Movies []struct {
				Title    string `json:"title_long"`
				Year     int    `json:"year"`
				IMDb     string `json:"imdb_code"`
				Torrents []struct {
					Hash    string `json:"hash"`
					Quality string `json:"quality"`
					Type    string `json:"type"`
					Codec   string `json:"video_codec"`
					Seeds   int    `json:"seeds"`
					Peers   int    `json:"peers"`
					Size    int64  `json:"size_bytes"`
				} `json:"torrents"`
			} `json:"movies"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, err
	}
	var out []Result
	for _, m := range resp.Data.Movies {
		if q.IMDbID != "" && !strings.EqualFold(m.IMDb, q.IMDbID) {
			continue
		}
		if q.IMDbID == "" && q.Year > 0 && m.Year > 0 && abs(m.Year-q.Year) > 1 {
			continue
		}
		for _, t := range m.Torrents {
			name := strings.TrimSpace(fmt.Sprintf("%s %s %s %s", m.Title, t.Quality, t.Type, t.Codec))
			out = append(out, Result{Provider: "yts", Title: name, Quality: QualityOf(t.Quality), Size: t.Size,
				Seeders: t.Seeds, Peers: t.Peers, InfoHash: t.Hash, Magnet: MagnetFromHash(t.Hash, m.Title), FileIndex: -1})
		}
	}
	return out, nil
}

// ---- EZTV (TV episodes) ----

// EZTV queries an EZTV-compatible API (…/api/get-torrents?imdb_id=).
type EZTV struct{ BaseURL string }

func (EZTV) Name() string { return "eztv" }

func (p EZTV) Search(ctx context.Context, q Query) ([]Result, error) {
	if q.Kind != "tv" || q.IMDbID == "" {
		return nil, nil
	}
	all, err := p.show(ctx, strings.TrimPrefix(strings.ToLower(q.IMDbID), "tt"))
	var out []Result
	for _, t := range all {
		// The asked season's packs (episode 0) come along with its episode: they hold it too.
		if (q.Season > 0 && t.season != q.Season) || (q.Episode > 0 && t.episode != q.Episode && t.episode != 0) {
			continue
		}
		out = append(out, t.Result)
	}
	return out, err
}

// eztvTorrent is a show's torrent with EZTV's own season and episode numbers.
type eztvTorrent struct {
	Result
	season, episode int
}

// eztvPages bounds a show's list: 5 pages of 100, newest first.
const eztvPages = 5

// eztvTTL keeps a show's list while its episodes are browsed: each episode would otherwise
// fetch every page again.
const eztvTTL = 30 * time.Minute

var eztvShows sync.Map // base URL + " " + IMDb number → cachedShow

type cachedShow struct {
	torrents []eztvTorrent
	at       time.Time
}

// show is every torrent EZTV has for a show. When a later page fails, the pages already read
// are returned with the error (and not cached), so a slow link still shows something.
func (p EZTV) show(ctx context.Context, id string) ([]eztvTorrent, error) {
	key := p.BaseURL + " " + id
	if c, ok := eztvShows.Load(key); ok && time.Since(c.(cachedShow).at) < eztvTTL {
		return c.(cachedShow).torrents, nil
	}
	var out []eztvTorrent
	for page := 1; page <= eztvPages; page++ {
		got, count, err := p.page(ctx, id, page)
		if err != nil {
			if len(out) > 0 && ctx.Err() == nil {
				return out, nil // partial, uncached: better than nothing
			}
			return out, err
		}
		out = append(out, got...)
		if len(got) < 100 || page*100 >= count {
			break
		}
	}
	eztvShows.Store(key, cachedShow{out, time.Now()})
	return out, nil
}

func (p EZTV) page(ctx context.Context, id string, page int) ([]eztvTorrent, int, error) {
	body, err := getWith(ctx, slowClient, join(p.BaseURL, "/api/get-torrents?"+url.Values{"imdb_id": {id}, "limit": {"100"}, "page": {strconv.Itoa(page)}}.Encode()), "lookee/0.1")
	if err != nil {
		return nil, 0, err
	}
	var resp struct {
		Count    int `json:"torrents_count"`
		Torrents []struct {
			Title   string `json:"title"`
			Hash    string `json:"hash"`
			Magnet  string `json:"magnet_url"`
			Seeds   int    `json:"seeds"`
			Peers   int    `json:"peers"`
			Size    string `json:"size_bytes"`
			Season  string `json:"season"`
			Episode string `json:"episode"`
		} `json:"torrents"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, 0, err
	}
	out := make([]eztvTorrent, 0, len(resp.Torrents))
	for _, t := range resp.Torrents {
		s, _ := strconv.Atoi(t.Season)
		e, _ := strconv.Atoi(t.Episode)
		size, _ := strconv.ParseInt(t.Size, 10, 64)
		magnet := t.Magnet
		if magnet == "" {
			magnet = MagnetFromHash(t.Hash, t.Title)
		}
		out = append(out, eztvTorrent{Result{Provider: "eztv", Title: t.Title, Size: size, Seeders: t.Seeds, Peers: t.Peers,
			InfoHash: t.Hash, Magnet: magnet, FileIndex: -1}, s, e})
	}
	return out, resp.Count, nil
}

// ---- Torznab (Jackett, Prowlarr, …) ----

// Torznab queries a Torznab endpoint. URL is the API URL including its apikey,
// e.g. "http://192.168.1.10:9117/api/v2.0/indexers/all/results/torznab/api?apikey=…".
type Torznab struct {
	Label string
	URL   string
}

func (p Torznab) Name() string {
	if p.Label != "" {
		return p.Label
	}
	return "torznab"
}

func (p Torznab) Search(ctx context.Context, q Query) ([]Result, error) {
	u, err := url.Parse(p.URL)
	if err != nil {
		return nil, err
	}
	v := u.Query()
	torznabParams(v, q)
	u.RawQuery = v.Encode()
	body, err := getBody(ctx, u.String())
	if err != nil {
		return nil, err
	}
	var feed struct {
		Items []torznabItem `xml:"channel>item"`
	}
	if err := xml.Unmarshal(body, &feed); err != nil {
		return nil, err
	}
	var out []Result
	for _, it := range feed.Items {
		if r := it.result(p.Name()); r.Magnet != "" {
			out = append(out, r)
		}
	}
	return out, nil
}

// torznabParams sets the search type and terms: a TV search, an IMDb lookup, or words.
func torznabParams(v url.Values, q Query) {
	switch {
	case q.Kind == "tv":
		v.Set("t", "tvsearch")
		v.Set("q", q.Title)
		if q.Season > 0 {
			v.Set("season", strconv.Itoa(q.Season))
		}
		if q.Episode > 0 {
			v.Set("ep", strconv.Itoa(q.Episode))
		}
	case q.IMDbID != "":
		v.Set("t", "movie")
		v.Set("imdbid", q.IMDbID)
	default:
		v.Set("t", "search")
		term := q.Title
		if q.Year > 0 {
			term += " " + strconv.Itoa(q.Year)
		}
		v.Set("q", term)
	}
}

type torznabItem struct {
	Title     string `xml:"title"`
	Link      string `xml:"link"`
	Size      int64  `xml:"size"`
	Enclosure struct {
		URL string `xml:"url,attr"`
	} `xml:"enclosure"`
	Attrs []struct {
		Name  string `xml:"name,attr"`
		Value string `xml:"value,attr"`
	} `xml:"attr"`
}

// result reads one feed item. Its Magnet is empty when the item has neither a magnet nor an
// info hash to make one from.
func (it torznabItem) result(provider string) Result {
	r := Result{Provider: provider, Title: it.Title, Size: it.Size, FileIndex: -1}
	for _, a := range it.Attrs {
		switch a.Name {
		case "seeders":
			r.Seeders, _ = strconv.Atoi(a.Value)
		case "peers":
			r.Peers, _ = strconv.Atoi(a.Value)
		case "infohash":
			r.InfoHash = a.Value
		case "magneturl":
			r.Magnet = a.Value
		case "size":
			if r.Size == 0 {
				r.Size, _ = strconv.ParseInt(a.Value, 10, 64)
			}
		}
	}
	for _, l := range []string{r.Magnet, it.Link, it.Enclosure.URL} {
		if r.Magnet == "" && strings.HasPrefix(l, "magnet:") {
			r.Magnet = l
		}
	}
	if r.InfoHash == "" {
		if m := reInfoHash.FindStringSubmatch(r.Magnet); m != nil {
			r.InfoHash = m[1]
		}
	}
	if r.Magnet == "" && r.InfoHash != "" {
		r.Magnet = MagnetFromHash(r.InfoHash, r.Title)
	}
	return r
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

// Mirrors tries the same indexer at several addresses, in order, and returns the first
// answer that isn't an error. Sites like EZTV move domains often, so users can list a few.
type Mirrors []Provider

func (m Mirrors) Name() string {
	if len(m) == 0 {
		return "mirrors"
	}
	return m[0].Name()
}

func (m Mirrors) Search(ctx context.Context, q Query) ([]Result, error) {
	var errs []error
	for _, p := range m {
		res, err := p.Search(ctx, q)
		if err == nil {
			return res, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		errs = append(errs, err)
	}
	if len(errs) == 0 {
		return nil, nil
	}
	return nil, fmt.Errorf("all %d mirrors failed, last: %w", len(errs), errs[len(errs)-1])
}
