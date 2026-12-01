package engine

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"
)

// A stop that lands while a start is finishing cancels the start's context (that is what
// the bridge's StopStream does) after the engine's StopStream found nothing to stop. The
// start must then not leave a stream running that nobody will ever stop.
func TestCancelledStartLeavesNoStream(t *testing.T) {
	if testing.Short() {
		t.Skip("starts torrent clients")
	}
	e := openEngine(t)
	src := makeTorrent(t, "A.2001.mkv")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	// A .torrent has its metadata already, so the start may finish despite the cancel;
	// several tries make sure that path is taken.
	for range 8 {
		st, err := e.StartStream(ctx, src, -1, 0, 0, nil)
		if err == nil {
			t.Fatalf("a cancelled start succeeded: %+v", st)
		}
		if got := e.StreamStats().State; got != "stopped" {
			t.Fatalf("a cancelled start left a current stream (%s)", got)
		}
		e.dropParked()
	}
}

// Two starts at once (a double press): whichever ends up current, the other is stopped
// rather than left serving with nothing holding it.
func TestOverlappingStartsLeaveOneStream(t *testing.T) {
	if testing.Short() {
		t.Skip("starts torrent clients")
	}
	e := openEngine(t)
	srcs := []string{makeTorrent(t, "A.2001.mkv"), makeTorrent(t, "B.2002.mkv")}
	urls := make([]string, len(srcs))
	var wg sync.WaitGroup
	for i, src := range srcs {
		wg.Go(func() {
			st, err := e.StartStream(context.Background(), src, -1, 0, 0, nil)
			if err != nil {
				t.Error(err)
				return
			}
			urls[i] = st.URL
		})
	}
	wg.Wait()
	e.StopStream()
	e.dropParked()

	c := &http.Client{Timeout: 2 * time.Second}
	for _, u := range urls {
		if u == "" {
			continue
		}
		if resp, err := c.Head(u); err == nil {
			resp.Body.Close()
			t.Errorf("a stream is still serving after stop: %s", u)
		}
	}
}
