package oget

import (
	"context"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"
)

const (
	bestIPCacheTTL     = 30 * time.Second
	bestIPProbeTimeout = 1500 * time.Millisecond
)

type ipCacheEntry struct {
	ip        string
	expiresAt time.Time
}

// ParseResolveSpec parses a "--resolve" entry of the form "host:port:ip[,ip2]" or "host:ip[,ip2]".
func ParseResolveSpec(spec string) (key string, ips []string, err error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return "", nil, fmt.Errorf("empty resolve spec")
	}
	parts := strings.Split(spec, ":")
	var rawIPs string
	switch len(parts) {
	case 2:
		host := strings.ToLower(strings.TrimSpace(parts[0]))
		if host == "" {
			return "", nil, fmt.Errorf("missing host in resolve spec %q", spec)
		}
		key = host
		rawIPs = parts[1]
	case 3:
		host := strings.ToLower(strings.TrimSpace(parts[0]))
		port := strings.TrimSpace(parts[1])
		if host == "" || port == "" {
			return "", nil, fmt.Errorf("invalid host:port in resolve spec %q", spec)
		}
		key = host + ":" + port
		rawIPs = parts[2]
	default:
		// Handle IPv6 addresses like host:2001:db8::1 or host:port:2001:db8::1
		if len(parts) > 3 {
			host := strings.ToLower(strings.TrimSpace(parts[0]))
			if host == "" {
				return "", nil, fmt.Errorf("missing host in resolve spec %q", spec)
			}
			tail1 := strings.Join(parts[1:], ":")
			tail2 := strings.Join(parts[2:], ":")
			if net.ParseIP(strings.Trim(tail1, "[]")) != nil {
				key = host
				rawIPs = tail1
			} else if isDigits(parts[1]) && net.ParseIP(strings.Trim(tail2, "[]")) != nil {
				key = host + ":" + parts[1]
				rawIPs = tail2
			} else {
				return "", nil, fmt.Errorf("invalid resolve spec %q (expected host[:port]:ip)", spec)
			}
		} else {
			return "", nil, fmt.Errorf("invalid resolve spec %q (expected host[:port]:ip)", spec)
		}
	}

	for _, item := range strings.Split(rawIPs, ",") {
		ipStr := strings.Trim(strings.TrimSpace(item), "[]")
		if parsed := net.ParseIP(ipStr); parsed != nil {
			ips = append(ips, parsed.String())
		} else if ipStr != "" {
			return "", nil, fmt.Errorf("invalid IP %q in resolve spec %q", ipStr, spec)
		}
	}
	if len(ips) == 0 {
		return "", nil, fmt.Errorf("no valid IPs in resolve spec %q", spec)
	}
	return key, ips, nil
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// resolveDialContext returns the DialContext function to use for HTTP transports.
// Precedence: explicit Config.DialContext > Config.Resolve / Config.DNS / Config.BestIP > fallbackDialer.
func resolveDialContext(cfg *Config, fallbackDialer *net.Dialer) func(ctx context.Context, network, addr string) (net.Conn, error) {
	if cfg != nil && cfg.DialContext != nil {
		return cfg.DialContext
	}
	if cfg == nil || (strings.TrimSpace(cfg.DNS) == "" && len(cfg.Resolve) == 0 && !cfg.BestIP) {
		return fallbackDialer.DialContext
	}

	var customResolver *net.Resolver
	if dnsAddr := strings.TrimSpace(cfg.DNS); dnsAddr != "" {
		if !strings.Contains(dnsAddr, ":") {
			dnsAddr += ":53"
		}
		customResolver = &net.Resolver{
			PreferGo: true,
			Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
				d := net.Dialer{Timeout: 5 * time.Second}
				return d.DialContext(ctx, "udp", dnsAddr)
			},
		}
	}

	// Normalize static resolve map keys to lowercase.
	staticMap := make(map[string][]string, len(cfg.Resolve))
	for k, v := range cfg.Resolve {
		normKey := strings.ToLower(strings.TrimSpace(k))
		if normKey != "" && len(v) > 0 {
			staticMap[normKey] = append([]string(nil), v...)
		}
	}

	var mu sync.RWMutex
	cache := make(map[string]ipCacheEntry)

	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return fallbackDialer.DialContext(ctx, network, addr)
		}

		// Already an IP literal.
		if net.ParseIP(host) != nil {
			return fallbackDialer.DialContext(ctx, network, addr)
		}

		lowerHost := strings.ToLower(host)
		candidates := staticMap[lowerHost+":"+port]
		if len(candidates) == 0 {
			candidates = staticMap[lowerHost]
		}

		if len(candidates) == 0 {
			if customResolver != nil {
				if ips, rErr := customResolver.LookupHost(ctx, host); rErr == nil && len(ips) > 0 {
					candidates = ips
				}
			}
			if len(candidates) == 0 && cfg.BestIP {
				if ips, rErr := net.DefaultResolver.LookupHost(ctx, host); rErr == nil && len(ips) > 0 {
					candidates = ips
				}
			}
		}

		if len(candidates) == 0 {
			return fallbackDialer.DialContext(ctx, network, addr)
		}

		targetIP := candidates[0]
		if cfg.BestIP && len(candidates) > 1 {
			cacheKey := lowerHost + ":" + port
			mu.RLock()
			entry, ok := cache[cacheKey]
			mu.RUnlock()
			if ok && time.Now().Before(entry.expiresAt) {
				targetIP = entry.ip
			} else {
				if best := probeBestCandidateIP(ctx, candidates, port, bestIPProbeTimeout); best != "" {
					targetIP = best
					mu.Lock()
					cache[cacheKey] = ipCacheEntry{
						ip:        best,
						expiresAt: time.Now().Add(bestIPCacheTTL),
					}
					mu.Unlock()
				}
			}
		}

		return fallbackDialer.DialContext(ctx, network, net.JoinHostPort(targetIP, port))
	}
}

func probeBestCandidateIP(ctx context.Context, candidates []string, port string, timeout time.Duration) string {
	type probeResult struct {
		ip  string
		rtt time.Duration
	}

	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	ch := make(chan probeResult, len(candidates))
	var wg sync.WaitGroup
	for _, candidate := range candidates {
		wg.Add(1)
		go func(ip string) {
			defer wg.Done()
			start := time.Now()
			d := net.Dialer{Timeout: timeout}
			conn, err := d.DialContext(probeCtx, "tcp", net.JoinHostPort(ip, port))
			if err != nil {
				return
			}
			_ = conn.Close()
			ch <- probeResult{ip: ip, rtt: time.Since(start)}
		}(candidate)
	}

	go func() {
		wg.Wait()
		close(ch)
	}()

	var best string
	var bestRTT time.Duration
	for res := range ch {
		if best == "" || res.rtt < bestRTT {
			best = res.ip
			bestRTT = res.rtt
		}
	}
	return best
}
