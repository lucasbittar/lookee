package loopback

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"sync/atomic"
	"testing"
)

type nopCloser struct {
	*bytes.Reader
	closed *atomic.Int32
}

func (n nopCloser) Close() error {
	n.closed.Add(1)
	return nil
}

func serveBytes(t *testing.T, name string, data []byte) (*Server, *atomic.Int32, *atomic.Int32) {
	t.Helper()
	var opened, closed atomic.Int32
	s, err := Listen("127.0.0.1:0", name, func(context.Context) (io.ReadSeekCloser, error) {
		opened.Add(1)
		return nopCloser{bytes.NewReader(data), &closed}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s, &opened, &closed
}

func do(t *testing.T, method, url string, header map[string]string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, body
}

// Players seek with Range requests; each request gets its own reader, closed afterwards.
func TestRangesAndReaders(t *testing.T) {
	data := []byte("0123456789abcdefghij")
	s, opened, closed := serveBytes(t, "Sintel.2010.mkv", data)

	resp, body := do(t, http.MethodGet, s.URL(), map[string]string{"Range": "bytes=5-9"})
	if resp.StatusCode != http.StatusPartialContent || string(body) != "56789" {
		t.Fatalf("range: %d %q", resp.StatusCode, body)
	}
	if got := resp.Header.Get("Content-Range"); got != "bytes 5-9/20" {
		t.Errorf("Content-Range = %q", got)
	}
	if got := resp.Header.Get("Content-Type"); got != "video/x-matroska" {
		t.Errorf("Content-Type = %q", got)
	}

	resp, body = do(t, http.MethodGet, s.URL(), nil)
	if resp.StatusCode != http.StatusOK || !bytes.Equal(body, data) {
		t.Fatalf("whole file: %d %q", resp.StatusCode, body)
	}

	resp, body = do(t, http.MethodHead, s.URL(), nil)
	if resp.StatusCode != http.StatusOK || len(body) != 0 || resp.ContentLength != int64(len(data)) {
		t.Fatalf("HEAD: %d, %d bytes, length %d", resp.StatusCode, len(body), resp.ContentLength)
	}

	if opened.Load() != 3 || closed.Load() != 3 {
		t.Errorf("readers opened %d, closed %d; want 3 and 3", opened.Load(), closed.Load())
	}
}

func TestRefusals(t *testing.T) {
	s, _, _ := serveBytes(t, "x.bin", []byte("data"))
	if resp, _ := do(t, http.MethodPost, s.URL(), nil); resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST: %d", resp.StatusCode)
	}
	if resp, _ := do(t, http.MethodGet, s.URL(), nil); resp.Header.Get("Content-Type") == "video/x-matroska" {
		t.Errorf("unknown extension got a video type")
	}

	// A stream that stopped: the opener fails, the player gets 503 rather than a hang.
	failing, err := Listen("127.0.0.1:0", "x.mkv", func(context.Context) (io.ReadSeekCloser, error) {
		return nil, errors.New("stream stopped")
	})
	if err != nil {
		t.Fatal(err)
	}
	defer failing.Close()
	if resp, body := do(t, http.MethodGet, failing.URL(), nil); resp.StatusCode != http.StatusServiceUnavailable || !bytes.Contains(body, []byte("stream stopped")) {
		t.Errorf("failing opener: %d %q", resp.StatusCode, body)
	}
}

// Close is safe twice, and the port stops answering.
func TestClose(t *testing.T) {
	s, _, _ := serveBytes(t, "x.mkv", []byte("data"))
	s.Close()
	s.Close()
	if _, err := http.Get(s.URL()); err == nil {
		t.Fatal("the server still answers after Close")
	}
}
