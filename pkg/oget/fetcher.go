package oget

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"fmt"
	"hash"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/quic-go/quic-go/http3"
	"golang.org/x/net/http2"
)

// RangeSize sets the default range size to 1MB
const (
	RangeSize          int64 = 1024 * 1024
	DefaultConcurrency int   = 32
)

// Fetcher is the interface for different download protocols.
type Fetcher interface {
	Fetch(ctx context.Context, task *ChunkTask) error
}

// MultiFetcher attempts multiple fetchers in sequence.
type MultiFetcher struct {
	Fetchers []Fetcher
	logged   sync.Map
}

func (f *MultiFetcher) Fetch(ctx context.Context, task *ChunkTask) error {
	var lastErr error
	for _, fetcher := range f.Fetchers {
		err := fetcher.Fetch(ctx, task)
		if err == nil {
			return nil
		}
		lastErr = err
		typeName := fmt.Sprintf("%T", fetcher)
		if _, loaded := f.logged.LoadOrStore(typeName, true); !loaded {
			log.Printf("Fetcher %s failed: %v, trying next...", typeName, err)
		}
	}
	return lastErr
}

// StorageHandler defines the interface for file operations, allowing for different storage backends.
type StorageHandler interface {
	io.ReaderAt
	io.WriterAt
	io.Seeker
	io.Closer
	// ReadAtFrom reads data from r and writes it to the storage at the given offset.
	ReadAtFrom(r io.Reader, off int64, count int64) (n int64, err error)
	// SpliceFrom splices data from a raw file descriptor (e.g., a socket) directly.
	SpliceFrom(fd uintptr, off int64, count int64) (n int64, err error)
	// Sync ensures all written data is flushed to the underlying storage medium.
	Sync() error
}

var bufPool = sync.Pool{
	New: func() interface{} {
		return make([]byte, 32*1024)
	},
}

// FileStorageHandler wraps *os.File to implement StorageHandler.
type FileStorageHandler struct {
	*os.File
}

// ReadAtFrom implements ReadAtFrom by reading into a pooled buffer and calling WriteAt.
// When count < 0 (unknown/chunked response size), it reads until io.EOF.
func (f *FileStorageHandler) ReadAtFrom(r io.Reader, off int64, count int64) (int64, error) {
	buf := bufPool.Get().([]byte)
	defer bufPool.Put(buf)

	var total int64
	for count < 0 || total < count {
		toRead := int64(len(buf))
		if count >= 0 && count-total < toRead {
			toRead = count - total
		}
		nr, er := r.Read(buf[:toRead])
		if nr > 0 {
			nw, ew := f.WriteAt(buf[:nr], off+total)
			if nw > 0 {
				total += int64(nw)
			}
			if ew != nil {
				return total, ew
			}
		}
		if er != nil {
			if er == io.EOF {
				return total, nil
			}
			return total, er
		}
	}
	return total, nil
}

// SpliceFrom implements true zero-copy using Linux splice system call.
func (f *FileStorageHandler) SpliceFrom(fd uintptr, off int64, count int64) (int64, error) {
	p1, p2, err := os.Pipe()
	if err != nil {
		return 0, err
	}
	defer p1.Close()
	defer p2.Close()

	var total int64
	for total < count {
		n1, err := splice(int(fd), nil, int(p2.Fd()), nil, int(count-total), spliceFMove|spliceFMore)
		if err != nil {
			return total, err
		}
		if n1 == 0 {
			break
		}

		n2, err := splice(int(p1.Fd()), nil, int(f.Fd()), &off, int(n1), spliceFMove)
		if err != nil {
			return total, err
		}
		total += int64(n2)
	}
	return total, nil
}

var chunkTaskPool = sync.Pool{
	New: func() interface{} {
		return &ChunkTask{}
	},
}

// NewChunkTask creates a new ChunkTask from the pool.
func NewChunkTask() *ChunkTask {
	return chunkTaskPool.Get().(*ChunkTask)
}

// ReleaseChunkTask returns a ChunkTask to the pool.
func ReleaseChunkTask(t *ChunkTask) {
	*t = ChunkTask{} // Reset the struct
	chunkTaskPool.Put(t)
}

// ChunkTask represents a small piece of a file to be downloaded.
type ChunkTask struct {
	FileID          string
	ChunkID         int
	Offset          int64
	Length          int64
	URL             string
	StorageHandler  StorageHandler
	FetcherHandler  Fetcher
	OnProgress      func(bytesRead int)
	OnChunkComplete func(chunkID int, hash string)
	Retries         int   // Number of times this chunk has been retried
	Written         int64 // Bytes already written to storage (used for resume on retry)
}

// MaxFetchRetries is the maximum number of times a chunk fetch will be retried on failure.
const MaxFetchRetries = 3

// HttpFetcher implements Fetcher for HTTP protocol.
type HttpFetcher struct {
	Client *http.Client
	Config *Config
}

func hasEnvProxyConfigured() bool {
	for _, key := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"} {
		if strings.TrimSpace(os.Getenv(key)) != "" {
			return true
		}
	}
	return false
}

// resolveProxyFunc returns an http.Transport.Proxy function that preserves
// per-request NO_PROXY evaluation when falling back to environment variables,
// and supports explicit "direct"/"none" proxy bypass.
func resolveProxyFunc(proxyURL string) (func(*http.Request) (*url.URL, error), bool) {
	trimmed := strings.TrimSpace(proxyURL)
	if strings.EqualFold(trimmed, "direct") || strings.EqualFold(trimmed, "none") {
		return nil, false
	}
	if trimmed != "" {
		if pURL, err := url.Parse(trimmed); err == nil {
			return http.ProxyURL(pURL), true
		}
	}
	return http.ProxyFromEnvironment, hasEnvProxyConfigured()
}

type retryableHTTPError struct {
	StatusCode int
	RetryAfter time.Duration
	Err        error
}

func (e *retryableHTTPError) Error() string {
	return fmt.Sprintf("unexpected status code: %d", e.StatusCode)
}

func (e *retryableHTTPError) Unwrap() error {
	return e.Err
}

func isRetryableHTTPStatus(code int) bool {
	switch code {
	case http.StatusTooManyRequests,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout,
		520, 521, 522, 523, 524: // Cloudflare origin/edge transient errors
		return true
	default:
		return false
	}
}

func parseRetryAfter(val string) time.Duration {
	const maxRetryAfter = 10 * time.Second
	val = strings.TrimSpace(val)
	if val == "" {
		return 0
	}
	var d time.Duration
	if secs, err := strconv.Atoi(val); err == nil {
		d = time.Duration(secs) * time.Second
	} else if t, err := http.ParseTime(val); err == nil {
		d = time.Until(t)
	}
	if d <= 0 {
		return 0
	}
	if d > maxRetryAfter {
		return maxRetryAfter
	}
	return d
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func httpTimeoutsFromConfig(cfg *Config) (totalTimeout, dialTimeout, headerTimeout time.Duration) {
	if cfg == nil || cfg.Timeout <= 0 {
		return 30 * time.Second, 15 * time.Second, 15 * time.Second
	}
	totalTimeout = time.Duration(cfg.Timeout) * time.Second
	dialTimeout = totalTimeout
	if dialTimeout > 15*time.Second {
		dialTimeout = 15 * time.Second
	}
	if dialTimeout < time.Second {
		dialTimeout = time.Second
	}
	headerTimeout = totalTimeout
	if headerTimeout > 30*time.Second {
		headerTimeout = 30 * time.Second
	}
	if headerTimeout < time.Second {
		headerTimeout = time.Second
	}
	return totalTimeout, dialTimeout, headerTimeout
}

func applyDefaultHTTPHeaders(h http.Header, custom map[string]string, forceIdentity bool) {
	hasAE := false
	for k, v := range custom {
		h.Set(k, v)
		if strings.EqualFold(k, "Accept-Encoding") {
			hasAE = true
		}
	}
	if h.Get("User-Agent") == "" {
		h.Set("User-Agent", "oget/"+Version)
	}
	if h.Get("Accept") == "" {
		h.Set("Accept", "*/*")
	}
	if forceIdentity && !hasAE {
		// Prevent CDN on-the-fly gzip from breaking byte-range/length contracts.
		h.Set("Accept-Encoding", "identity")
	}
}

// NewHttpFetcher creates a new HttpFetcher with BBR, Keepalive, H2, H3 and Proxy support.
func NewHttpFetcher(config *Config) *HttpFetcher {
	if config == nil {
		config = DefaultConfig()
	}

	// Suppress QUIC receive buffer warning unless verbose is enabled.
	if !config.Verbose {
		os.Setenv("QUIC_GO_DISABLE_RECEIVE_BUFFER_WARNING", "true")
	}

	proxyFunc, hasProxy := resolveProxyFunc(config.ProxyURL)
	if config.Verbose && strings.TrimSpace(config.ProxyURL) != "" {
		log.Printf("Using proxy setting: %s", config.ProxyURL)
	}

	_, dialTimeout, headerTimeout := httpTimeoutsFromConfig(config)

	dialer := &net.Dialer{
		// Removed bbr setting directly, now using setBBR(fd) in Control
		Timeout:       dialTimeout,
		KeepAlive:     30 * time.Second,
		FallbackDelay: 300 * time.Millisecond, // Happy Eyeballs fast IPv6->IPv4 fallback for CDNs
		Control: func(network, address string, c syscall.RawConn) error {
			return c.Control(func(fd uintptr) {
				setBBR(fd)
			})
		},
	}

	dialCtx := resolveDialContext(config, dialer)

	t1 := &http.Transport{
		Proxy:                 proxyFunc,
		DialContext:           dialCtx,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   dialTimeout,
		ResponseHeaderTimeout: headerTimeout,
		ExpectContinueTimeout: 1 * time.Second,
		TLSClientConfig: &tls.Config{
			NextProtos: []string{"h2", "http/1.1"},
		},
	}
	_ = http2.ConfigureTransport(t1)

	// In latest quic-go/http3, RoundTripper is replaced by Transport or similar structures.
	// We'll use http3.Transport and get its RoundTripper.
	var h3Transport http.RoundTripper
	if !hasProxy {
		// Only enable HTTP/3 if NO proxy is used, because most proxies don't support UDP.
		h3Transport = &http3.Transport{
			TLSClientConfig: &tls.Config{
				NextProtos: []string{"h3"},
			},
		}
	}

	client := &http.Client{
		Transport: &hybridRoundTripper{
			h12: t1,
			h3:  h3Transport,
		},
	}

	return &HttpFetcher{
		Client: client,
		Config: config,
	}
}

type hybridRoundTripper struct {
	h12 http.RoundTripper
	h3  http.RoundTripper
}

func (h *hybridRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	// Prioritize reliable HTTP/2 and HTTP/1.1 over TCP with BBR.
	// HTTP/3 (QUIC/UDP) is frequently blackholed or throttled by intermediate firewalls.
	return h.h12.RoundTrip(req)
}

func httpStallTimeout(cfg *Config) time.Duration {
	const defaultStall = 20 * time.Second
	if cfg == nil || cfg.Timeout <= 0 {
		return defaultStall
	}
	d := time.Duration(cfg.Timeout) * time.Second
	if d < time.Second {
		return time.Second
	}
	if d < defaultStall {
		return d
	}
	return defaultStall
}

type stallTimeoutReader struct {
	r       io.Reader
	timeout time.Duration
	onStall func()
	stalled atomic.Bool
}

func (s *stallTimeoutReader) Read(p []byte) (int, error) {
	timer := time.AfterFunc(s.timeout, func() {
		s.stalled.Store(true)
		if s.onStall != nil {
			s.onStall()
		}
	})
	n, err := s.r.Read(p)
	timer.Stop()
	if s.stalled.Load() && err != nil {
		return n, fmt.Errorf("stream stalled (no data for %s): %w", s.timeout, err)
	}
	return n, err
}

// Fetch executes a single ChunkTask with context support.
// On partial success (error with written > 0), task.Written is updated so the
// caller can retry with Range starting from task.Offset+task.Written, skipping
// bytes already written to storage.
func (f *HttpFetcher) Fetch(ctx context.Context, task *ChunkTask) error {
	reqCtx, reqCancel := context.WithCancel(ctx)
	defer reqCancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, task.URL, nil)
	if err != nil {
		return err
	}

	var customHeaders map[string]string
	if f.Config != nil {
		customHeaders = f.Config.Headers
	}
	forceIdentity := task.Length != -1 || task.Written > 0
	applyDefaultHTTPHeaders(req.Header, customHeaders, forceIdentity)

	// Resume from task.Written if this is a retry — the first `Written` bytes
	// were already written to storage by a previous attempt and need not be re-downloaded.
	sentRangeStart := int64(0)
	if task.Length != -1 {
		rangeStart := task.Offset + task.Written
		rangeEnd := task.Offset + task.Length - 1
		rangeHeader := fmt.Sprintf("bytes=%d-%d", rangeStart, rangeEnd)
		req.Header.Set("Range", rangeHeader)
		sentRangeStart = rangeStart
	} else if task.Written > 0 {
		rangeStart := task.Offset + task.Written
		rangeHeader := fmt.Sprintf("bytes=%d-", rangeStart)
		req.Header.Set("Range", rangeHeader)
		sentRangeStart = rangeStart
	}

	resp, err := f.Client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if sentRangeStart > 0 && resp.StatusCode == http.StatusOK {
		return fmt.Errorf("server ignored Range header for offset %d (got 200 OK)", sentRangeStart)
	}
	if resp.StatusCode != http.StatusPartialContent && resp.StatusCode != http.StatusOK {
		if isRetryableHTTPStatus(resp.StatusCode) {
			return &retryableHTTPError{
				StatusCode: resp.StatusCode,
				RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After")),
			}
		}
		return fmt.Errorf("unexpected status code: %d", resp.StatusCode)
	}

	var h hash.Hash
	var body io.Reader = resp.Body
	// Only compute SHA-256 when downloading the full chunk from scratch.
	// When resuming (task.Written > 0), the data stream only covers the
	// remaining bytes, so a partial hash would be meaningless.
	if f.Config != nil && f.Config.Checksum && task.Written == 0 {
		h = sha256.New()
		body = io.TeeReader(resp.Body, h)
	}
	body = &stallTimeoutReader{
		r:       body,
		timeout: httpStallTimeout(f.Config),
		onStall: func() {
			reqCancel()
			_ = resp.Body.Close()
		},
	}

	written := task.Written
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		remaining := task.Length - written
		if task.Length == -1 {
			remaining = 32 * 1024
		}
		if remaining <= 0 && task.Length != -1 {
			break
		}

		n, err := task.StorageHandler.ReadAtFrom(body, task.Offset+written, remaining)
		if n > 0 {
			written += n
			if task.OnProgress != nil {
				task.OnProgress(int(n))
			}
		}

		if err != nil {
			if err != io.EOF && err != io.ErrUnexpectedEOF {
				task.Written = written // save progress for resume
				return err
			}
			break
		}
		if task.Length == -1 && n < remaining {
			// ReadAtFrom swallows io.EOF and returns (total < count, nil).
			break
		}
	}

	if task.Length != -1 && written < task.Length {
		task.Written = written // save progress for resume
		return fmt.Errorf("download incomplete: got %d bytes, want %d", written, task.Length)
	}

	if task.OnChunkComplete != nil {
		var hashStr string
		if h != nil {
			hashStr = hex.EncodeToString(h.Sum(nil))
		}
		task.OnChunkComplete(task.ChunkID, hashStr)
	}

	return nil
}
