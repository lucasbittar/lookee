package torrent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Stremio queries a Stremio add-on, given its manifest URL ("https://addon.example/…/manifest.json").
//
//   - For a title (Query.IMDbID set), its stream endpoint: …/stream/movie/tt0111161.json or
//     …/stream/series/tt0944947:1:1.json.
//   - For typed words (no IMDbID), two routes: the titles TMDB matched to the words
//     (Query.Candidates), and the add-on's own search catalogs (…/catalog/movie/top/search=words.json),
//     whose matches are then asked for streams. The second finds what TMDB doesn't list.
//
// Results are labelled with the add-on's name from its manifest.
type Stremio struct {
	Label   string
	BaseURL string
}

// Candidate is a title the typed words seem to name, for add-ons that look titles up by IMDb id.
type Candidate struct {
	Kind    string // "movie" or "tv"
	IMDbID  string
	Season  int
	Episode int
}

const (
	maxCatalogs        = 3 // search catalogs asked per add-on
	maxMetasPerCatalog = 3 // matches per catalog asked for streams
	manifestTTL        = time.Hour
	stremioTimeout     = 15 * time.Second // per add-on, per search
)

func (p Stremio) Name() string {
	if p.Label != "" {
		return p.Label
	}
	return "stremio"
}

// base is the add-on's address without "/manifest.json". Install links ("stremio://host/…")
// are the same address over https.
func (p Stremio) base() string {
	u := strings.TrimSpace(p.BaseURL)
	if rest, ok := strings.CutPrefix(u, "stremio://"); ok {
		u = "https://" + rest
	}
	return strings.TrimSuffix(strings.TrimSuffix(u, "/"), "/manifest.json")
}

func (p Stremio) Search(ctx context.Context, q Query) ([]Result, error) {
	// An add-on that's down can take ~25 s to fail (a 504 from its host), and its tier waits
	// for it: the others' answers would sit behind it.
	ctx, cancel := context.WithTimeout(ctx, stremioTimeout)
	defer cancel()
	m, mErr := p.manifest(ctx)
	label := p.Name()
	if m.Name != "" {
		label = m.Name
	}
	if q.IMDbID != "" {
		return p.streams(ctx, stremioType(q.Kind), streamID(q.IMDbID, q.Kind, q.Season, q.Episode), label)
	}
	if strings.TrimSpace(q.Title) == "" {
		return nil, nil
	}

	return p.searchWords(ctx, q, m, mErr, label)
}

// searchWords answers typed words: every lookup in parallel, merged; one failing doesn't
// sink the others.
func (p Stremio) searchWords(ctx context.Context, q Query, m manifest, mErr error, label string) ([]Result, error) {
	type job struct{ typ, id string }
	var jobs []job
	for _, c := range q.Candidates {
		typ := stremioType(c.Kind)
		id := streamID(c.IMDbID, c.Kind, c.Season, c.Episode)
		if mErr != nil || m.servesStream(typ, c.IMDbID) {
			jobs = append(jobs, job{typ, id})
		}
	}
	for _, meta := range p.searchCatalogs(ctx, m, q.Title) {
		if meta.Type != "series" && m.servesStream(meta.Type, meta.ID) { // series need an episode
			jobs = append(jobs, job{meta.Type, meta.ID})
		}
	}
	if len(jobs) == 0 {
		if mErr != nil && len(q.Candidates) == 0 {
			return nil, fmt.Errorf("manifest: %w", mErr)
		}
		return nil, nil
	}
	var (
		mu   sync.Mutex
		wg   sync.WaitGroup
		out  []Result
		errs []error
		seen = map[string]bool{}
	)
	for _, j := range jobs {
		if seen[j.typ+"/"+j.id] {
			continue
		}
		seen[j.typ+"/"+j.id] = true
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := p.streams(ctx, j.typ, j.id, label)
			mu.Lock()
			defer mu.Unlock()
			out = append(out, res...)
			if err != nil {
				errs = append(errs, err)
			}
		}()
	}
	wg.Wait()
	if len(out) == 0 && len(errs) > 0 {
		return nil, errs[0]
	}
	return out, nil
}

// ---- the manifest ----

type manifest struct {
	Name       string            `json:"name"`
	Types      []string          `json:"types"`
	IDPrefixes []string          `json:"idPrefixes"`
	Resources  []json.RawMessage `json:"resources"` // "stream" or {"name":"stream","types":[…],"idPrefixes":[…]}
	Catalogs   []struct {
		Type           string   `json:"type"`
		ID             string   `json:"id"`
		ExtraSupported []string `json:"extraSupported"`
		Extra          []struct {
			Name string `json:"name"`
		} `json:"extra"`
	} `json:"catalogs"`
}

// servesStream reports whether the add-on has streams for this type and id. Without a
// manifest (or without the details) it is assumed to.
func (m manifest) servesStream(typ, id string) bool {
	if len(m.Resources) == 0 {
		return true
	}
	for _, raw := range m.Resources {
		var name string
		if json.Unmarshal(raw, &name) == nil {
			if name == "stream" {
				return matches(m.Types, typ) && hasPrefix(m.IDPrefixes, id)
			}
			continue
		}
		var r struct {
			Name       string   `json:"name"`
			Types      []string `json:"types"`
			IDPrefixes []string `json:"idPrefixes"`
		}
		if json.Unmarshal(raw, &r) != nil || r.Name != "stream" {
			continue
		}
		types, prefixes := r.Types, r.IDPrefixes
		if types == nil {
			types = m.Types
		}
		if prefixes == nil {
			prefixes = m.IDPrefixes
		}
		return matches(types, typ) && hasPrefix(prefixes, id)
	}
	return false
}

func matches(list []string, v string) bool {
	if len(list) == 0 {
		return true
	}
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func hasPrefix(prefixes []string, id string) bool {
	if len(prefixes) == 0 {
		return true
	}
	for _, p := range prefixes {
		if strings.HasPrefix(id, p) {
			return true
		}
	}
	return false
}

var manifests sync.Map // manifest URL → cachedManifest

type cachedManifest struct {
	m  manifest
	at time.Time
}

func (p Stremio) manifest(ctx context.Context) (manifest, error) {
	key := p.base()
	if c, ok := manifests.Load(key); ok && time.Since(c.(cachedManifest).at) < manifestTTL {
		return c.(cachedManifest).m, nil
	}
	body, err := getBody(ctx, key+"/manifest.json")
	if err != nil {
		return manifest{}, err
	}
	var m manifest
	if err := json.Unmarshal(body, &m); err != nil {
		return manifest{}, err
	}
	manifests.Store(key, cachedManifest{m, time.Now()})
	return m, nil
}

// ---- catalogs and streams ----

type meta struct {
	ID   string `json:"id"`
	Type string `json:"type"`
	Name string `json:"name"`
}

// searchCatalogs asks the add-on's search catalogs for the words and returns their top matches.
func (p Stremio) searchCatalogs(ctx context.Context, m manifest, words string) []meta {
	var found []meta
	asked := 0
	for _, c := range m.Catalogs {
		if asked == maxCatalogs {
			break
		}
		searchable := false
		for _, e := range c.Extra {
			searchable = searchable || e.Name == "search"
		}
		for _, e := range c.ExtraSupported {
			searchable = searchable || e == "search"
		}
		if !searchable {
			continue
		}
		asked++
		u := fmt.Sprintf("%s/catalog/%s/%s/search=%s.json", p.base(), url.PathEscape(c.Type), url.PathEscape(c.ID), url.PathEscape(strings.TrimSpace(words)))
		body, err := getBody(ctx, u)
		if err != nil {
			continue
		}
		var resp struct {
			Metas []meta `json:"metas"`
		}
		if json.Unmarshal(body, &resp) != nil {
			continue
		}
		for i, mt := range resp.Metas {
			if i == maxMetasPerCatalog {
				break
			}
			if mt.Type == "" {
				mt.Type = c.Type
			}
			if mt.ID != "" {
				found = append(found, mt)
			}
		}
	}
	return found
}

var (
	reSeeders = regexp.MustCompile(`👤\s*(\d+)`)
	reAddSize = regexp.MustCompile(`💾\s*([^⚙👤\n]+)`)
)

func (p Stremio) streams(ctx context.Context, typ, id, label string) ([]Result, error) {
	body, err := getBody(ctx, fmt.Sprintf("%s/stream/%s/%s.json", p.base(), url.PathEscape(typ), url.PathEscape(id)))
	if err != nil {
		return nil, err
	}
	var resp struct {
		Streams []struct {
			Name          string `json:"name"`
			Title         string `json:"title"`
			Description   string `json:"description"`
			InfoHash      string `json:"infoHash"`
			FileIdx       *int   `json:"fileIdx"`
			BehaviorHints struct {
				Filename string `json:"filename"`
			} `json:"behaviorHints"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, err
	}
	var out []Result
	for _, s := range resp.Streams {
		if s.InfoHash == "" {
			continue // a web or debrid link, not a torrent
		}
		text := s.Title
		if text == "" {
			text = s.Description
		}
		title := strings.TrimSpace(strings.SplitN(text, "\n", 2)[0])
		if title == "" {
			title = s.BehaviorHints.Filename
		}
		r := Result{Provider: label, Title: title, Quality: QualityOf(s.Name + " " + text),
			InfoHash: s.InfoHash, Magnet: MagnetFromHash(s.InfoHash, title), FileIndex: -1}
		if s.FileIdx != nil {
			r.FileIndex = *s.FileIdx
		}
		if m := reSeeders.FindStringSubmatch(text); m != nil {
			r.Seeders, _ = strconv.Atoi(m[1])
		}
		if m := reAddSize.FindStringSubmatch(text); m != nil {
			r.Size = sizeOf(m[1])
		}
		out = append(out, r)
	}
	return out, nil
}

func stremioType(kind string) string {
	if kind == "tv" {
		return "series"
	}
	return "movie"
}

func streamID(imdb, kind string, season, episode int) string {
	if kind == "tv" {
		return fmt.Sprintf("%s:%d:%d", imdb, max(season, 1), max(episode, 1))
	}
	return imdb
}
