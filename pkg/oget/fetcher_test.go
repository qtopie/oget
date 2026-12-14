package oget

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestHttpFetcher_Fetch(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "Hello World!")
	}))
	defer server.Close()

	fileName := "test_fetch_basic"
	file, _ := os.Create(fileName)
	defer os.Remove(fileName)
	defer file.Close()

	storage := &FileStorageHandler{File: file}
	// Use standard client for basic test to avoid environment interference
	fetcher := &HttpFetcher{Client: &http.Client{}}

	task := &ChunkTask{
		FileID:         fileName,
		ChunkID:        0,
		Offset:         0,
		Length:         12,
		URL:            server.URL,
		StorageHandler: storage,
		FetcherHandler: fetcher,
	}

	err := fetcher.Fetch(context.TODO(), task)
	if err != nil {
		t.Errorf("Fetch failed: %v", err)
	}

	data, _ := os.ReadFile(fileName)
	if string(data) != "Hello World!" {
		t.Errorf("got %q, want %q", string(data), "Hello World!")
	}
}

func TestHttpFetcher_FetchIncomplete(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "20")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "too short") // Only 9 bytes, but promised 20
	}))
	defer server.Close()

	fileName := "test_fetch_incomplete"
	file, _ := os.Create(fileName)
	defer os.Remove(fileName)
	defer file.Close()

	storage := &FileStorageHandler{File: file}
	fetcher := &HttpFetcher{Client: &http.Client{}}

	task := &ChunkTask{
		FileID:         fileName,
		ChunkID:        0,
		Offset:         0,
		Length:         20,
		URL:            server.URL,
		StorageHandler: storage,
		FetcherHandler: fetcher,
	}

	err := fetcher.Fetch(context.TODO(), task)
	if err == nil {
		t.Errorf("Fetch should have failed for incomplete data")
	}
}

func TestHttpFetcher_FetchChecksum(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "Hello World!")
	}))
	defer server.Close()

	// Case 1: Checksum disabled by default
	{
		fileName := "test_fetch_no_checksum"
		file, _ := os.Create(fileName)
		defer os.Remove(fileName)
		defer file.Close()

		storage := &FileStorageHandler{File: file}
		fetcher := &HttpFetcher{
			Client: &http.Client{},
			Config: &Config{Checksum: false},
		}

		var gotHash string
		completed := false
		task := &ChunkTask{
			FileID:         fileName,
			ChunkID:        0,
			Offset:         0,
			Length:         12,
			URL:            server.URL,
			StorageHandler: storage,
			FetcherHandler: fetcher,
			OnChunkComplete: func(chunkID int, hash string) {
				gotHash = hash
				completed = true
			},
		}

		err := fetcher.Fetch(context.TODO(), task)
		if err != nil {
			t.Fatalf("Fetch failed: %v", err)
		}
		if !completed {
			t.Error("OnChunkComplete was not called")
		}
		if gotHash != "" {
			t.Errorf("expected empty hash when checksum is disabled, got %q", gotHash)
		}
	}

	// Case 2: Checksum enabled
	{
		fileName := "test_fetch_with_checksum"
		file, _ := os.Create(fileName)
		defer os.Remove(fileName)
		defer file.Close()

		storage := &FileStorageHandler{File: file}
		fetcher := &HttpFetcher{
			Client: &http.Client{},
			Config: &Config{Checksum: true},
		}

		var gotHash string
		completed := false
		task := &ChunkTask{
			FileID:         fileName,
			ChunkID:        0,
			Offset:         0,
			Length:         12,
			URL:            server.URL,
			StorageHandler: storage,
			FetcherHandler: fetcher,
			OnChunkComplete: func(chunkID int, hash string) {
				gotHash = hash
				completed = true
			},
		}

		err := fetcher.Fetch(context.TODO(), task)
		if err != nil {
			t.Fatalf("Fetch failed: %v", err)
		}
		if !completed {
			t.Error("OnChunkComplete was not called")
		}
		// "Hello World!" SHA-256 is "7f83b1657ff1fc53b92dc18148a1d65dfc2d4b1fa3d677284addd200126d9069"
		expectedHash := "7f83b1657ff1fc53b92dc18148a1d65dfc2d4b1fa3d677284addd200126d9069"
		if gotHash != expectedHash {
			t.Errorf("expected hash %q, got %q", expectedHash, gotHash)
		}
	}
}

func TestHttpFetcher_ProxyRespectsNoProxy(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("noproxy-ok"))
	}))
	defer server.Close()

	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")

	tmpFile := filepath.Join(t.TempDir(), "noproxy.bin")
	file, err := os.Create(tmpFile)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()

	fetcher := NewHttpFetcher(&Config{Timeout: 5})
	task := &ChunkTask{
		FileID:         tmpFile,
		ChunkID:        0,
		Offset:         0,
		Length:         10,
		URL:            server.URL,
		StorageHandler: &FileStorageHandler{File: file},
		FetcherHandler: fetcher,
	}
	if err := fetcher.Fetch(context.Background(), task); err != nil {
		t.Fatalf("expected NO_PROXY to bypass dead HTTP_PROXY, got error: %v", err)
	}
	data, _ := os.ReadFile(tmpFile)
	if string(data) != "noproxy-ok" {
		t.Fatalf("unexpected content: %q", string(data))
	}
}

func TestHttpFetcher_DirectBypassesEnvProxy(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("direct-ok!"))
	}))
	defer server.Close()

	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	t.Setenv("NO_PROXY", "")

	tmpFile := filepath.Join(t.TempDir(), "direct.bin")
	file, err := os.Create(tmpFile)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()

	fetcher := NewHttpFetcher(&Config{ProxyURL: "direct", Timeout: 5})
	task := &ChunkTask{
		FileID:         tmpFile,
		ChunkID:        0,
		Offset:         0,
		Length:         10,
		URL:            server.URL,
		StorageHandler: &FileStorageHandler{File: file},
		FetcherHandler: fetcher,
	}
	if err := fetcher.Fetch(context.Background(), task); err != nil {
		t.Fatalf("expected ProxyURL=direct to bypass HTTP_PROXY, got error: %v", err)
	}
	data, _ := os.ReadFile(tmpFile)
	if string(data) != "direct-ok!" {
		t.Fatalf("unexpected content: %q", string(data))
	}
}

func TestHttpFetcher_Rejects200ForNonZeroOffset(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("full-body-ignoring-range"))
	}))
	defer server.Close()

	tmpFile := filepath.Join(t.TempDir(), "range_ignored.bin")
	file, err := os.Create(tmpFile)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()

	fetcher := NewHttpFetcher(&Config{ProxyURL: "direct", Timeout: 5})
	task := &ChunkTask{
		FileID:         tmpFile,
		ChunkID:        1,
		Offset:         100,
		Length:         10,
		URL:            server.URL,
		StorageHandler: &FileStorageHandler{File: file},
		FetcherHandler: fetcher,
	}
	err = fetcher.Fetch(context.Background(), task)
	if err == nil || !strings.Contains(err.Error(), "ignored Range") {
		t.Fatalf("expected error rejecting 200 OK for non-zero offset, got: %v", err)
	}
}

func TestDownloader_NoAcceptRangesDownloadsLargeFileIntact(t *testing.T) {
	payload := bytes.Repeat([]byte("0123456789ABCDEF"), 80*1024) // ~1.28 MB > RangeSize
	expectedSum := sha256.Sum256(payload)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(payload)))
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = w.Write(payload)
		}
	}))
	defer server.Close()

	outDir := t.TempDir()
	dl := NewDownloader([]string{server.URL + "/large.bin"}, 4)
	dl.Config.OutputDir = outDir
	dl.Config.ManifestPath = outDir
	dl.Config.ProxyURL = "direct"
	dl.Config.AutoTune = false
	dl.Download(context.Background())

	if dl.FailedChunks != 0 || dl.LastError != nil {
		t.Fatalf("download failed: failedChunks=%d lastErr=%v", dl.FailedChunks, dl.LastError)
	}
	gotBytes, err := os.ReadFile(filepath.Join(outDir, "large.bin"))
	if err != nil {
		t.Fatalf("read output failed: %v", err)
	}
	if sha256.Sum256(gotBytes) != expectedSum {
		t.Fatalf("SHA256 mismatch on non-Range large file download (got %d bytes, want %d)", len(gotBytes), len(payload))
	}
}

func TestFileStorageHandler_ReadAtFrom_UnknownLength(t *testing.T) {
	fileName := filepath.Join(t.TempDir(), "unknown_len.bin")
	file, err := os.Create(fileName)
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	defer file.Close()

	storage := &FileStorageHandler{File: file}
	payload := strings.Repeat("cloudflare-chunked-data-", 2000)
	n, err := storage.ReadAtFrom(strings.NewReader(payload), 0, -1)
	if err != nil {
		t.Fatalf("ReadAtFrom(-1) failed: %v", err)
	}
	if n != int64(len(payload)) {
		t.Fatalf("ReadAtFrom(-1) wrote %d bytes, want %d", n, len(payload))
	}
	got, err := os.ReadFile(fileName)
	if err != nil || string(got) != payload {
		t.Fatalf("output mismatch (err=%v len=%d want=%d)", err, len(got), len(payload))
	}
}

func TestDownloader_CloudflareRetryAfterBackoff(t *testing.T) {
	const payload = `{"ok":true,"from":"cloudflare-retry"}`
	var getCount int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(payload)))
			w.WriteHeader(http.StatusOK)
			return
		}
		n := atomic.AddInt32(&getCount, 1)
		if n == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(522) // Cloudflare Origin Connection Timed Out
			return
		}
		if n == 2 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(payload)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(payload))
	}))
	defer server.Close()

	outDir := t.TempDir()
	dl := NewDownloader([]string{server.URL + "/index.json"}, 1)
	dl.Config.OutputDir = outDir
	dl.Config.ManifestPath = outDir
	dl.Config.ProxyURL = "direct"
	dl.Config.AutoTune = false

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	dl.Download(ctx)

	if dl.FailedChunks != 0 || dl.LastError != nil {
		t.Fatalf("expected transient 522/429 retries to succeed, failed=%d err=%v", dl.FailedChunks, dl.LastError)
	}
	if atomic.LoadInt32(&getCount) < 3 {
		t.Fatalf("expected >= 3 GET attempts, got %d", getCount)
	}
	got, err := os.ReadFile(filepath.Join(outDir, "index.json"))
	if err != nil || string(got) != payload {
		t.Fatalf("got %q (err=%v), want %q", string(got), err, payload)
	}
}

func TestDownloader_StalledBodyTriggersResumeRetry(t *testing.T) {
	part1 := "hello-"
	part2 := "world!"
	payload := part1 + part2
	var getCount int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(payload)))
			w.WriteHeader(http.StatusOK)
			return
		}
		attempt := atomic.AddInt32(&getCount, 1)
		if attempt == 1 {
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(payload)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(part1))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			// Stall longer than Config.Timeout (1s) so stallTimeoutReader aborts & triggers resume.
			select {
			case <-r.Context().Done():
			case <-time.After(4 * time.Second):
			}
			return
		}

		// Second attempt should resume from bytes=6-
		wantRange := fmt.Sprintf("bytes=%d-%d", len(part1), len(payload)-1)
		if gotRange := r.Header.Get("Range"); gotRange != wantRange {
			t.Errorf("expected Range %q on retry, got %q", wantRange, gotRange)
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", len(part1), len(payload)-1, len(payload)))
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(part2)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte(part2))
	}))
	defer server.Close()

	outDir := t.TempDir()
	dl := NewDownloader([]string{server.URL + "/stall.bin"}, 1)
	dl.Config.OutputDir = outDir
	dl.Config.ManifestPath = outDir
	dl.Config.ProxyURL = "direct"
	dl.Config.AutoTune = false
	dl.Config.Timeout = 1
	dl.Fetcher = NewHttpFetcher(dl.Config)

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	dl.Download(ctx)

	if dl.FailedChunks != 0 || dl.LastError != nil {
		t.Fatalf("expected stalled body to recover via retry, failed=%d err=%v", dl.FailedChunks, dl.LastError)
	}
	if atomic.LoadInt32(&getCount) < 2 {
		t.Fatalf("expected >= 2 GET attempts, got %d", getCount)
	}
	got, err := os.ReadFile(filepath.Join(outDir, "stall.bin"))
	if err != nil || string(got) != payload {
		t.Fatalf("got %q (err=%v), want %q", string(got), err, payload)
	}
}

