// Package torrent streams a video out of a torrent while it downloads (Popcorn Time style)
// and searches public indexers for torrents.
package torrent

import (
	"context"
	"errors"
	"fmt"
	"github.com/lucasbittar/lookee/core/loopback"
	"io"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	g "github.com/anacrolix/generics"
	atorrent "github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"

	"github.com/lucasbittar/lookee/core/scanner"
)

// Defaults sized for the MIBOX3 (2 GB RAM, ~500 MB free, 32-bit ARM).
const (
	DefaultReadahead   = 25 << 20 // bytes prioritized ahead of the read position
	DefaultMaxConns    = 35       // established peer connections per torrent
	DefaultBufferBytes = 8 << 20  // contiguous bytes at the start needed before "ready"
	sessionDirPrefix   = "stream-"
	metadataTimeout    = 90 * time.Second
	maxRemembered      = 64 // peer addresses kept for redialing
	edgePieces         = 2  // pieces fetched up front at each end of the file (MP4 moov / MKV cues)
)

// redialEvery is how often dropped peers are dialed again (a variable for tests).
var redialEvery = 10 * time.Second

// reportEvery is how often stats are sampled and reported (a variable for tests).
var reportEvery = time.Second

// ErrNoVideo is returned when a torrent contains no playable video file.
var ErrNoVideo = errors.New("torrent has no video file")

// Config tunes the streamer.
type Config struct {
	CacheRoot   string // where per-session piece directories are created
	ListenAddr  string // stream server address; default "127.0.0.1:0"
	Readahead   int64
	MaxConns    int
	BufferBytes int64
	Logger      *slog.Logger // optional; torrent library chatter is discarded otherwise
	// An episode to play from a season pack, when the file isn't picked by index: the file
	// named for it ("S01E02"), else the largest video. 0 = no episode.
	Season, Episode int

	addPeers []string // tests only: peers to connect to directly
}

// Stats is reported to the UI about once a second.
type Stats struct {
	State           string  `json:"state"` // "metadata", "buffering", "ready", "stopped", "error"
	Name            string  `json:"name,omitempty"`
	FileName        string  `json:"fileName,omitempty"`
	Size            int64   `json:"size,omitempty"`
	Downloaded      int64   `json:"downloaded"`
	SpeedBps        int64   `json:"speedBps"`
	Peers           int     `json:"peers"`
	Seeders         int     `json:"seeders"`
	BufferPercent   float64 `json:"bufferPercent"`
	URL             string  `json:"url,omitempty"`
	Error           string  `json:"error,omitempty"`
	CacheDir        string  `json:"-"`
	ElapsedSeconds  int     `json:"elapsedSeconds"`
	FileIndex       int     `json:"fileIndex"`
	VideoFilesCount int     `json:"videoFiles,omitempty"`
}

// Session is one active stream. Stop must be called to free memory and delete the cache.
type Session struct {
	cfg    Config
	dir    string
	client *atorrent.Client
	tor    *atorrent.Torrent
	file   *atorrent.File
	server *loopback.Server
	start  time.Time

	mu         sync.Mutex
	stats      Stats
	onStats    func(Stats)
	lastBytes  int64
	lastTick   time.Time
	maxPeers   int
	remembered map[string]netip.AddrPort // every peer that connected, to dial again after a drop
	lastRedial time.Time
	stopOnce   sync.Once
	done       chan struct{}
}

// Start adds a magnet link (or a path to a .torrent file), waits for its metadata, picks
// a video file (fileIndex < 0 = the largest), and starts serving it. onStats, if not nil,
// is called about once a second until the session stops.
func Start(ctx context.Context, cfg Config, source string, fileIndex int, onStats func(Stats)) (*Session, error) {
	if cfg.CacheRoot == "" {
		return nil, errors.New("streamer: CacheRoot is required")
	}
	cfg = cfg.withDefaults()
	if err := os.MkdirAll(cfg.CacheRoot, 0o755); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(cfg.CacheRoot, sessionDirPrefix)
	if err != nil {
		return nil, err
	}

	s := &Session{cfg: cfg, dir: dir, start: time.Now(), done: make(chan struct{}), onStats: onStats, remembered: map[string]netip.AddrPort{}}
	s.stats = Stats{State: "metadata", CacheDir: dir, FileIndex: -1}
	fail := func(err error) (*Session, error) {
		s.Stop()
		return nil, err
	}

	s.client, err = newClient(cfg, dir)
	if err != nil {
		return fail(fmt.Errorf("start torrent client: %w", err))
	}
	if err := s.addSource(source); err != nil {
		return fail(err)
	}

	go s.reportLoop()

	if err := s.waitForInfo(ctx); err != nil {
		return fail(err)
	}

	if err := s.serve(fileIndex); err != nil {
		return fail(err)
	}

	// A reader at the start pulls the initial buffer even before the player connects.
	go s.prefetchStart()
	return s, nil
}

// addSource adds the magnet link or .torrent file, and the tests' direct peers.
func (s *Session) addSource(source string) error {
	var err error
	if strings.HasPrefix(source, "magnet:") {
		s.tor, err = s.client.AddMagnet(source)
	} else {
		s.tor, err = s.client.AddTorrentFromFile(source)
	}
	if err != nil {
		return fmt.Errorf("add torrent: %w", err)
	}
	for _, addr := range s.cfg.addPeers {
		ap, err := netip.ParseAddrPort(addr)
		if err != nil {
			return err
		}
		s.tor.AddPeers([]atorrent.PeerInfo{{Addr: ap, Trusted: true}})
	}
	return nil
}

// serve picks the file to play (fileIndex < 0 = the largest video), asks for both its ends
// first and starts its loopback server.
func (s *Session) serve(fileIndex int) error {
	f, videos, err := pickFile(s.tor.Files(), fileIndex, s.cfg.Season, s.cfg.Episode)
	if err != nil {
		return err
	}
	// The report loop is already sampling (it started before the metadata wait), and it
	// reads the file under the lock.
	s.mu.Lock()
	s.file, s.stats.VideoFilesCount = f, videos
	s.mu.Unlock()
	// Fetch both ends first: players read the container index (MP4 moov, MKV cues) before
	// they can start, and it is often at the end of the file.
	begin, end := s.file.BeginPieceIndex(), s.file.EndPieceIndex()
	s.tor.DownloadPieces(begin, min(begin+edgePieces, end))
	s.tor.DownloadPieces(max(end-edgePieces, begin), end)

	s.server, err = loopback.Listen(s.cfg.ListenAddr, filepath.Base(s.file.Path()), s.open)
	if err != nil {
		return fmt.Errorf("start stream server: %w", err)
	}

	s.mu.Lock()
	s.stats.State = "buffering"
	s.stats.Name = s.tor.Name()
	s.stats.FileName = filepath.Base(s.file.DisplayPath())
	s.stats.Size = s.file.Length()
	s.stats.URL = s.server.URL()
	s.stats.FileIndex = indexOf(s.tor.Files(), s.file)
	s.mu.Unlock()
	return nil
}

// withDefaults fills in every unset field.
func (cfg Config) withDefaults() Config {
	if cfg.ListenAddr == "" {
		cfg.ListenAddr = "127.0.0.1:0"
	}
	if cfg.Readahead <= 0 {
		cfg.Readahead = DefaultReadahead
	}
	if cfg.MaxConns <= 0 {
		cfg.MaxConns = DefaultMaxConns
	}
	if cfg.BufferBytes <= 0 {
		cfg.BufferBytes = DefaultBufferBytes
	}
	return cfg
}

// newClient makes the torrent client for one session, keeping everything under dir.
func newClient(cfg Config, dir string) (*atorrent.Client, error) {
	tc := atorrent.NewDefaultClientConfig()
	tc.DataDir = dir
	tc.DefaultStorage = storage.NewFileOpts(storage.NewFileClientOpts{
		ClientBaseDir: dir,
		// In-memory completion: no bolt/sqlite files to clean up, nothing persists.
		PieceCompletion: storage.NewMapPieceCompletion(),
		// Never mmap: a 32-bit process cannot map a multi-GB file.
		DisableMmap: true,
		// No ".part" names: the library renames a file between "x.mkv.part" and "x.mkv" as its
		// pieces complete or not, and a piece being hashed during a rename failed its check
		// ("seeking to start of extent: … .part: file already closed"). On the box that left
		// buffers stuck (96% with peers and no download) and pieces downloaded twice. The
		// session directory is deleted at the end anyway, so the names gain nothing.
		UsePartFiles: g.Some(false),
	})
	tc.Seed = false
	tc.ListenPort = 0
	tc.NoDefaultPortForwarding = true // no UPnP changes on the user's router
	tc.EstablishedConnsPerTorrent = cfg.MaxConns
	tc.HalfOpenConnsPerTorrent = cfg.MaxConns / 2
	tc.TotalHalfOpenConns = cfg.MaxConns
	if cfg.Logger != nil {
		tc.Slogger = cfg.Logger
	} else {
		tc.Slogger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return atorrent.NewClient(tc)
}

// waitForInfo waits for the torrent's metadata (instant for a .torrent file), up to
// metadataTimeout. Its error says whether anyone was sharing the torrent at all.
func (s *Session) waitForInfo(ctx context.Context) error {
	mctx, cancel := context.WithTimeout(ctx, metadataTimeout)
	defer cancel()
	select {
	case <-s.tor.GotInfo():
	case <-mctx.Done():
		peers := s.Seen()
		if s.cfg.Logger != nil {
			s.cfg.Logger.Info("stream metadata wait ended", "peers", peers, "waited", time.Since(s.start).Round(time.Second).String(), "cancelled", ctx.Err() != nil)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if peers == 0 {
			return errors.New("nobody is sharing this torrent right now: no peers found")
		}
		return errors.New("no peers sent the torrent metadata in time")
	}
	return nil
}

func (s *Session) open(ctx context.Context) (io.ReadSeekCloser, error) {
	s.mu.Lock()
	f := s.file
	s.mu.Unlock()
	if f == nil {
		return nil, errors.New("stream stopped")
	}
	r := f.NewReader()
	r.SetContext(ctx)
	r.SetReadahead(s.cfg.Readahead)
	return r, nil
}

func (s *Session) prefetchStart() {
	ctx, cancel := context.WithCancel(context.Background())
	go func() { <-s.done; cancel() }()
	// The file is read once, under the lock: Stop clears it, and may already have.
	s.mu.Lock()
	f := s.file
	s.mu.Unlock()
	if f == nil {
		return
	}
	r, err := s.open(ctx)
	if err != nil {
		return
	}
	defer r.Close()
	_, _ = io.CopyN(io.Discard, r, min(s.cfg.BufferBytes, f.Length()))
}

// URL is the loopback address the player should open.
func (s *Session) URL() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stats.URL
}

// Stats returns the latest statistics.
func (s *Session) Stats() Stats {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stats
}

// InfoHash identifies the torrent (lowercase hex).
func (s *Session) InfoHash() string { return s.tor.InfoHash().HexString() }

// Seen is the most peers connected at once so far.
func (s *Session) Seen() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.maxPeers
}

// SetOnStats replaces the stats callback, for a session picked up again by a new start.
func (s *Session) SetOnStats(f func(Stats)) {
	s.mu.Lock()
	s.onStats = f
	s.mu.Unlock()
}

// Done is closed when the session has stopped.
func (s *Session) Done() <-chan struct{} { return s.done }

// Stop closes the server and torrent client and deletes every downloaded piece.
// It is safe to call more than once.
func (s *Session) Stop() {
	s.stopOnce.Do(func() {
		close(s.done)
		if s.server != nil {
			s.server.Close()
		}
		if s.tor != nil {
			s.tor.Drop()
		}
		if s.client != nil {
			s.client.Close()
		}
		s.mu.Lock()
		s.file = nil
		s.stats.State = "stopped"
		s.mu.Unlock()
		_ = os.RemoveAll(s.dir)
	})
}

func (s *Session) reportLoop() {
	tick := time.NewTicker(reportEvery)
	defer tick.Stop()
	for {
		select {
		case <-s.done:
			if f := s.callback(); f != nil {
				f(s.Stats())
			}
			return
		case now := <-tick.C:
			st := s.sample(now)
			s.redial(now)
			if f := s.callback(); f != nil {
				f(st)
			}
		}
	}
}

func (s *Session) callback() func(Stats) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.onStats
}

// redial remembers every connected peer and, every few seconds, dials again the ones that
// dropped. Small swarms often have one seeder, and on a weak WiFi link its connection drops;
// the torrent library forgets a dropped peer until the next tracker announce, minutes later.
func (s *Session) redial(now time.Time) {
	connected := map[string]bool{}
	for _, pc := range s.tor.PeerConns() {
		addr := pc.RemoteAddr.String()
		connected[addr] = true
		if ap, err := netip.ParseAddrPort(addr); err == nil {
			s.mu.Lock()
			if len(s.remembered) < maxRemembered {
				s.remembered[addr] = ap
			}
			s.mu.Unlock()
		}
	}
	s.mu.Lock()
	if now.Sub(s.lastRedial) < redialEvery {
		s.mu.Unlock()
		return
	}
	var again []atorrent.PeerInfo
	for addr, ap := range s.remembered {
		if !connected[addr] {
			again = append(again, atorrent.PeerInfo{Addr: ap, Trusted: true})
		}
	}
	if len(again) > 0 {
		s.lastRedial = now
	}
	s.mu.Unlock()
	if len(again) > 0 {
		s.tor.AddPeers(again)
	}
}

func (s *Session) sample(now time.Time) Stats {
	ts := s.tor.Stats()
	read := ts.BytesReadUsefulData.Int64()

	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.lastTick.IsZero() {
		if dt := now.Sub(s.lastTick).Seconds(); dt > 0 {
			s.stats.SpeedBps = int64(float64(read-s.lastBytes) / dt)
		}
	}
	s.lastBytes, s.lastTick = read, now
	s.stats.Peers = ts.ActivePeers
	s.maxPeers = max(s.maxPeers, ts.ActivePeers)
	s.stats.Seeders = ts.ConnectedSeeders
	s.stats.ElapsedSeconds = int(now.Sub(s.start).Seconds())
	if s.file != nil {
		s.stats.Downloaded = s.file.BytesCompleted()
		s.stats.BufferPercent = s.bufferPercentLocked()
		if s.stats.State == "buffering" && s.stats.BufferPercent >= 100 {
			s.stats.State = "ready"
		}
	}
	return s.stats
}

// bufferPercentLocked is the share of the start buffer and the end pieces that is complete.
func (s *Session) bufferPercentLocked() float64 {
	f := s.file
	begin, end := f.BeginPieceIndex(), f.EndPieceIndex()
	plen := s.tor.Info().PieceLength
	need := map[int]bool{}
	startPieces := int((min(s.cfg.BufferBytes, f.Length())+plen-1)/plen) + 1
	for i := begin; i < min(begin+startPieces, end); i++ {
		need[i] = true
	}
	for i := max(end-edgePieces, begin); i < end; i++ {
		need[i] = true
	}
	if len(need) == 0 {
		return 100
	}
	done := 0
	for i := range need {
		if s.tor.PieceState(i).Complete {
			done++
		}
	}
	return float64(done) * 100 / float64(len(need))
}

// pickFile chooses the requested file, or the largest video file.
func pickFile(files []*atorrent.File, index, season, episode int) (*atorrent.File, int, error) {
	var best, named *atorrent.File
	videos := 0
	for _, f := range files {
		if !scanner.IsVideo(f.Path()) {
			continue
		}
		videos++
		if best == nil || f.Length() > best.Length() {
			best = f
		}
		// The largest file named for the episode: a pack may hold its sample too.
		if episode > 0 && holdsEpisode(f.Path(), season, episode) && (named == nil || f.Length() > named.Length()) {
			named = f
		}
	}
	if index >= 0 {
		if index >= len(files) {
			return nil, videos, fmt.Errorf("file index %d out of range (%d files)", index, len(files))
		}
		return files[index], videos, nil
	}
	if named != nil {
		return named, videos, nil
	}
	if best == nil {
		return nil, 0, ErrNoVideo
	}
	return best, videos, nil
}

// holdsEpisode reports whether a file's name says it is that episode (season 0 = any).
func holdsEpisode(path string, season, episode int) bool {
	p := scanner.Parse(filepath.Base(path))
	if p.Episode == 0 || (season > 0 && p.Season != 0 && p.Season != season) {
		return false
	}
	return episode >= p.Episode && episode <= max(p.Episode, p.EpisodeEnd)
}

// Want is the episode this session was asked to play from a pack (0, 0 = none).
func (s *Session) Want() (season, episode int) { return s.cfg.Season, s.cfg.Episode }

func indexOf(files []*atorrent.File, f *atorrent.File) int {
	for i, x := range files {
		if x == f {
			return i
		}
	}
	return -1
}

// SweepCache deletes session directories left behind by a crash or a killed process.
func SweepCache(cacheRoot string) error {
	entries, err := os.ReadDir(cacheRoot)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), sessionDirPrefix) {
			errs = append(errs, os.RemoveAll(filepath.Join(cacheRoot, e.Name())))
		}
	}
	return errors.Join(errs...)
}

// SourceKey is the info hash a magnet link or .torrent file names (lowercase hex), so a
// stream can be matched to one already running. It is "" when the source can't be read.
func SourceKey(source string) string {
	if strings.HasPrefix(source, "magnet:") {
		m, err := metainfo.ParseMagnetUri(source)
		if err != nil {
			return ""
		}
		return strings.ToLower(m.InfoHash.HexString())
	}
	mi, err := metainfo.LoadFromFile(source)
	if err != nil {
		return ""
	}
	return strings.ToLower(mi.HashInfoBytes().HexString())
}
