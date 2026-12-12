package oget

import (
	"context"
	"encoding/binary"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestParseResolveSpec(t *testing.T) {
	key, ips, err := ParseResolveSpec("Example.COM:443:1.1.1.1,1.0.0.1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if key != "example.com:443" {
		t.Fatalf("expected key example.com:443, got %q", key)
	}
	if len(ips) != 2 || ips[0] != "1.1.1.1" || ips[1] != "1.0.0.1" {
		t.Fatalf("unexpected ips: %v", ips)
	}

	key, ips, err = ParseResolveSpec("cdn.example.com:2001:db8::1")
	if err != nil {
		t.Fatalf("unexpected error for IPv6: %v", err)
	}
	if key != "cdn.example.com" || len(ips) != 1 || ips[0] != "2001:db8::1" {
		t.Fatalf("unexpected IPv6 parse: key=%q ips=%v", key, ips)
	}

	if _, _, err := ParseResolveSpec("bad-spec"); err == nil {
		t.Fatalf("expected error for invalid spec")
	}
}

func TestResolveAndBestIPDownload(t *testing.T) {
	t.Setenv("HTTP_PROXY", "")
	t.Setenv("http_proxy", "")
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("https_proxy", "")
	payload := []byte("oget-cli-best-ip-ok")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "19")
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse server url: %v", err)
	}
	_, port, err := net.SplitHostPort(u.Host)
	if err != nil {
		t.Fatalf("split host port: %v", err)
	}

	// Pick an unused local port/unreachable IP candidate alongside 127.0.0.1.
	cfg := DefaultConfig()
	cfg.OutputDir = t.TempDir()
	cfg.BestIP = true
	cfg.Resolve = map[string][]string{
		"custom-cli.invalid:" + port: {"192.0.2.1", "127.0.0.1"},
	}

	targetURL := "http://custom-cli.invalid:" + port + "/file.bin"
	prober := &HttpProber{Config: cfg}
	meta, err := prober.Probe(context.Background(), targetURL)
	if err != nil {
		t.Fatalf("probe failed: %v", err)
	}

	fetcher := NewHttpFetcher(cfg)
	outPath := filepath.Join(cfg.OutputDir, "file.bin")
	f, err := os.Create(outPath)
	if err != nil {
		t.Fatalf("create output: %v", err)
	}
	defer f.Close()
	if err := fetcher.Fetch(context.Background(), &ChunkTask{
		FileID:         outPath,
		ChunkID:        0,
		Offset:         0,
		Length:         meta.Size,
		URL:            targetURL,
		StorageHandler: &FileStorageHandler{File: f},
		FetcherHandler: fetcher,
	}); err != nil {
		t.Fatalf("fetch failed: %v", err)
	}

	got, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("read output: %v", err)
	}
	if string(got) != string(payload) {
		t.Fatalf("expected %q, got %q", payload, got)
	}
}

func TestCustomDNSOverHTTP(t *testing.T) {
	t.Setenv("HTTP_PROXY", "")
	t.Setenv("http_proxy", "")
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("https_proxy", "")
	payload := []byte("oget-custom-dns-ok")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "18")
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse url: %v", err)
	}
	_, httpPort, _ := net.SplitHostPort(u.Host)

	// Start minimal mock UDP DNS server returning 127.0.0.1 for A queries.
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen udp: %v", err)
	}
	defer pc.Close()

	go func() {
		buf := make([]byte, 512)
		for {
			n, addr, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			if n < 12 {
				continue
			}
			qEnd := 12
			for qEnd < n && buf[qEnd] != 0 {
				qEnd += int(buf[qEnd]) + 1
			}
			if qEnd+5 > n {
				continue
			}
			qType := binary.BigEndian.Uint16(buf[qEnd+1 : qEnd+3])
			resp := make([]byte, 0, qEnd+5+16)
			resp = append(resp, buf[:qEnd+5]...)
			resp[2] = 0x81
			resp[3] = 0x80
			binary.BigEndian.PutUint16(resp[6:8], 0)
			binary.BigEndian.PutUint16(resp[8:10], 0)
			binary.BigEndian.PutUint16(resp[10:12], 0)
			if qType == 1 { // A record
				binary.BigEndian.PutUint16(resp[6:8], 1)
				resp = append(resp,
					0xc0, 0x0c,
					0x00, 0x01,
					0x00, 0x01,
					0x00, 0x00, 0x00, 0x3c,
					0x00, 0x04,
					127, 0, 0, 1,
				)
			}
			_, _ = pc.WriteTo(resp, addr)
		}
	}()

	cfg := DefaultConfig()
	cfg.OutputDir = t.TempDir()
	cfg.DNS = pc.LocalAddr().String()
	cfg.Timeout = 5

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	targetURL := "http://dns-cli.invalid:" + httpPort + "/ok.bin"
	prober := &HttpProber{Config: cfg}
	meta, err := prober.Probe(ctx, targetURL)
	if err != nil {
		t.Fatalf("probe with custom DNS failed: %v", err)
	}
	fetcher := NewHttpFetcher(cfg)
	outPath := filepath.Join(cfg.OutputDir, "ok.bin")
	f, err := os.Create(outPath)
	if err != nil {
		t.Fatalf("create output: %v", err)
	}
	defer f.Close()
	if err := fetcher.Fetch(ctx, &ChunkTask{
		FileID:         outPath,
		ChunkID:        0,
		Offset:         0,
		Length:         meta.Size,
		URL:            targetURL,
		StorageHandler: &FileStorageHandler{File: f},
		FetcherHandler: fetcher,
	}); err != nil {
		t.Fatalf("fetch with custom DNS failed: %v", err)
	}
	got, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("read output: %v", err)
	}
	if string(got) != string(payload) {
		t.Fatalf("expected %q, got %q", payload, got)
	}
}
