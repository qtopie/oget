package oget

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/qtopie/oget/ogettest"
)

func TestRequester_Probe(t *testing.T) {
	server := ogettest.NewSimpleServer()
	defer server.Close()

	r := NewRequester(server.URL, DefaultConfig())
	meta, err := r.Prober.Probe(context.Background(), r.Resource)
	if err != nil {
		t.Fatalf("probe failed: %v", err)
	}

	if meta.Size != int64(len(ogettest.DefaultWebContent)) {
		t.Errorf("got length %d, want %d", meta.Size, len(ogettest.DefaultWebContent))
	}
	_ = meta.ETag
	_ = meta.LastModified
}

func TestRequester_ProbeTimeout(t *testing.T) {
	// Start a server that sleeps longer than the timeout
	server := ogettest.NewSlowServer(2 * time.Second)
	defer server.Close()

	config := DefaultConfig()
	config.Timeout = 1 // 1 second timeout
	r := NewRequester(server.URL, config)
	
	_, err := r.Prober.Probe(context.Background(), r.Resource)
	if err == nil {
		t.Fatal("expected timeout error, got nil")
	}
}

func TestRequester_ProbeFallbackGet(t *testing.T) {
	// Start a server that returns 405 Method Not Allowed for HEAD
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		// GET works
		w.Header().Set("Content-Length", "12")
		io.WriteString(w, "Hello World!")
	}))
	defer server.Close()

	config := DefaultConfig()
	r := NewRequester(server.URL, config)
	
	meta, err := r.Prober.Probe(context.Background(), r.Resource)
	if err != nil {
		t.Fatalf("expected fallback to GET to succeed, got error: %v", err)
	}
	
	if meta.Size != 12 {
		t.Errorf("got size %d, want 12", meta.Size)
	}
}

func TestRequester_ProbeRedirect(t *testing.T) {
	// Start a server that redirects to another server
	targetServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "12")
		io.WriteString(w, "Hello World!")
	}))
	defer targetServer.Close()

	redirectServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, targetServer.URL, http.StatusFound)
	}))
	defer redirectServer.Close()

	config := DefaultConfig()
	r := NewRequester(redirectServer.URL, config)
	
	meta, err := r.Prober.Probe(context.Background(), r.Resource)
	if err != nil {
		t.Fatalf("expected redirect to be followed, got error: %v", err)
	}
	
	if meta.Size != 12 {
		t.Errorf("got size %d, want 12", meta.Size)
	}
}

func TestRequester_PrepareTasks(t *testing.T) {
	server := ogettest.NewSimpleServer()
	defer server.Close()

	fileName := "test_prepare_tasks"
	file, _ := os.Create(fileName)
	defer os.Remove(fileName)
	defer os.Remove(fileName + ".oget.state.json")
	defer file.Close()

	r := NewRequester(server.URL, DefaultConfig())
	r.Fetcher = &HttpFetcher{Client: &http.Client{}}
	
	var tasks []*ChunkTask
	r.SubmitTask = func(newTasks ...*ChunkTask) {
		tasks = append(tasks, newTasks...)
	}

	err := r.PrepareTasks(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	if len(tasks) == 0 {
		t.Errorf("expected tasks, got 0")
	}
}

func TestHttpProber_CloudflareHeadRangeIdentity(t *testing.T) {
	var seenAcceptEncoding, seenRange string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAcceptEncoding = r.Header.Get("Accept-Encoding")
		seenRange = r.Header.Get("Range")
		if r.Method == http.MethodHead && seenRange == "bytes=0-0" {
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Range", "bytes 0-0/13310")
			w.Header().Set("Content-Length", "1")
			w.Header().Set("ETag", `"dncwocvubr4w-a9q"`)
			w.WriteHeader(http.StatusPartialContent)
			return
		}
		http.Error(w, "unexpected method", http.StatusBadRequest)
	}))
	defer server.Close()

	cfg := DefaultConfig()
	cfg.ProxyURL = "direct"
	prober := NewHttpProber(cfg)
	meta, err := prober.Probe(context.Background(), server.URL+"/index.json")
	if err != nil {
		t.Fatalf("Probe failed: %v", err)
	}
	if !strings.EqualFold(seenAcceptEncoding, "identity") {
		t.Fatalf("expected Accept-Encoding: identity on HEAD+Range probe, got %q", seenAcceptEncoding)
	}
	if meta.Size != 13310 || !meta.AcceptRanges {
		t.Fatalf("unexpected metadata: %+v", meta)
	}
}

func TestHttpProber_CloudflareWeakETagHeadFallback(t *testing.T) {
	t.Run("fallback to GET+Range when HEAD returns 200 weak-ETag without Content-Length", func(t *testing.T) {
		var methods []string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			methods = append(methods, r.Method+":"+r.Header.Get("Range"))
			if r.Method == http.MethodHead {
				w.Header().Set("ETag", `W/"weak-gzip"`)
				w.Header().Set("Vary", "Accept-Encoding")
				w.WriteHeader(http.StatusOK)
				return
			}
			if r.Method == http.MethodGet && r.Header.Get("Range") == "bytes=0-0" {
				w.Header().Set("Accept-Ranges", "bytes")
				w.Header().Set("Content-Range", "bytes 0-0/2048")
				w.Header().Set("Content-Length", "1")
				w.WriteHeader(http.StatusPartialContent)
				_, _ = io.WriteString(w, "{")
				return
			}
			http.Error(w, "unexpected", http.StatusBadRequest)
		}))
		defer server.Close()

		cfg := DefaultConfig()
		cfg.ProxyURL = "direct"
		meta, err := NewHttpProber(cfg).Probe(context.Background(), server.URL+"/index.json")
		if err != nil {
			t.Fatalf("Probe failed: %v", err)
		}
		if meta.Size != 2048 || !meta.AcceptRanges {
			t.Fatalf("unexpected metadata: %+v (methods=%v)", meta, methods)
		}
	})

	t.Run("chunked EOF fallback without Range or Content-Length returns Size=0", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodHead {
				w.Header().Set("ETag", `W/"weak-gzip"`)
				w.WriteHeader(http.StatusOK)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			if fl, ok := w.(http.Flusher); ok {
				_, _ = io.WriteString(w, `{"plugins":[]}`)
				fl.Flush()
			}
		}))
		defer server.Close()

		cfg := DefaultConfig()
		cfg.ProxyURL = "direct"
		meta, err := NewHttpProber(cfg).Probe(context.Background(), server.URL+"/index.json")
		if err != nil {
			t.Fatalf("Probe failed: %v", err)
		}
		if meta.Size != 0 || meta.AcceptRanges {
			t.Fatalf("expected Size=0 AcceptRanges=false, got %+v", meta)
		}
	})
}

type stubProber struct {
	called bool
	meta   *ResourceMetadata
}

func (s *stubProber) Probe(ctx context.Context, resource string) (*ResourceMetadata, error) {
	s.called = true
	return s.meta, nil
}

func TestDownloader_CustomProberOverride(t *testing.T) {
	const body = "custom-prober-payload"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, body)
	}))
	defer server.Close()

	outDir := t.TempDir()
	dl := NewDownloader([]string{server.URL + "/payload.txt"}, 1)
	dl.Config.OutputDir = outDir
	dl.Config.ManifestPath = outDir
	dl.Config.ProxyURL = "direct"
	dl.Config.AutoTune = false
	sp := &stubProber{meta: &ResourceMetadata{Size: 0, AcceptRanges: false}}
	dl.Prober = sp
	dl.Download(context.Background())

	if !sp.called {
		t.Fatal("expected custom Downloader.Prober to be invoked")
	}
	if dl.FailedChunks != 0 || dl.LastError != nil {
		t.Fatalf("unexpected download error: failed=%d err=%v", dl.FailedChunks, dl.LastError)
	}
	got, err := os.ReadFile(filepath.Join(outDir, "payload.txt"))
	if err != nil || string(got) != body {
		t.Fatalf("got %q (err=%v), want %q", string(got), err, body)
	}
}
