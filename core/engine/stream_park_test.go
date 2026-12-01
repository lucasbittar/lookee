package engine

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"

	"github.com/lucasbittar/lookee/core/torrent"
)

// makeTorrent writes a .torrent for one small video file (nobody seeds it: the metadata is
// in the file, so a stream starts without peers).
func makeTorrent(t *testing.T, name string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, name), make([]byte, 600<<10), 0o644); err != nil {
		t.Fatal(err)
	}
	info := metainfo.Info{PieceLength: 256 << 10}
	if err := info.BuildFromFilePath(filepath.Join(dir, name)); err != nil {
		t.Fatal(err)
	}
	var mi metainfo.MetaInfo
	var err error
	if mi.InfoBytes, err = bencode.Marshal(info); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), name+".torrent")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := mi.Write(f); err != nil {
		t.Fatal(err)
	}
	return path
}

// Stopping a stream keeps it for a while: starting the same torrent again picks it up with
// its pieces; another torrent, or Clear stream cache, deletes it.
func TestStoppedStreamIsPickedUpAgain(t *testing.T) {
	if testing.Short() {
		t.Skip("starts torrent clients")
	}
	ctx := context.Background()
	e := openEngine(t)
	a, b := makeTorrent(t, "A.2001.mkv"), makeTorrent(t, "B.2002.mkv")
	if torrent.SourceKey(a) == "" || torrent.SourceKey(a) == torrent.SourceKey(b) {
		t.Fatalf("keys %q %q", torrent.SourceKey(a), torrent.SourceKey(b))
	}

	first, err := e.StartStream(ctx, a, -1, 0, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	e.StopStream()
	if e.StreamStats().State != "stopped" {
		t.Fatal("a stopped stream still reports as current")
	}
	if _, err := os.Stat(first.CacheDir); err != nil {
		t.Fatalf("kept stream's pieces deleted: %v", err)
	}

	again, err := e.StartStream(ctx, a, -1, 0, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if again.URL != first.URL || again.CacheDir != first.CacheDir {
		t.Fatalf("started over: %s %s, was %s %s", again.URL, again.CacheDir, first.URL, first.CacheDir)
	}

	e.StopStream()
	other, err := e.StartStream(ctx, b, -1, 0, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(first.CacheDir); !os.IsNotExist(err) {
		t.Fatalf("another stream started but the kept one's pieces remain: %v", err)
	}

	e.StopStream()
	if err := e.ClearStreamCache(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(other.CacheDir); !os.IsNotExist(err) {
		t.Fatalf("Clear stream cache left the kept stream: %v", err)
	}
}
