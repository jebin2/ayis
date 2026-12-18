package vast

import (
	"context"
	"errors"
	"math"
	"net"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jebin2/ayis/internal/local"
)

// ProbeFunc measures round-trip latency in milliseconds to an IP address.
// Returns (ms, true) when reachable, or (0, false) otherwise.
type ProbeFunc func(ctx context.Context, ip string) (int, bool)

// ProbeOffers measures live RTT to the unique public IPs of the top candidate
// offers in parallel, annotates each matching Offer.PingMS, and re-sorts so
// the lowest-latency nearby hosts appear first.
func ProbeOffers(ctx context.Context, offers []Offer, probe ProbeFunc, maxHosts int) {
	if len(offers) == 0 || probe == nil {
		return
	}
	if maxHosts <= 0 {
		maxHosts = 24
	}
	ips := selectProbeIPs(offers, maxHosts)
	results := map[string]int{}
	var mu sync.Mutex
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for _, ip := range ips {
		wg.Add(1)
		go func(addr string) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
			if ms, ok := probe(ctx, addr); ok {
				mu.Lock()
				results[addr] = ms
				mu.Unlock()
			}
		}(ip)
	}
	wg.Wait()
	for i := range offers {
		if ms, ok := results[offers[i].PublicIP]; ok {
			v := ms
			offers[i].PingMS = &v
		}
	}
	SortOffers(offers)
}

// selectProbeIPs picks up to maxHosts unique IPs, preferring one host per
// distinct country/region first so a worldwide search discovers nearby low-ping
// hosts instead of spending every probe on one cheap region.
func selectProbeIPs(offers []Offer, maxHosts int) []string {
	seenIP := map[string]bool{}
	seenLoc := map[string]bool{}
	var first, rest []string
	for _, o := range offers {
		if o.PublicIP == "" || seenIP[o.PublicIP] {
			continue
		}
		seenIP[o.PublicIP] = true
		loc := strings.ToLower(strings.TrimSpace(o.Geolocation))
		if loc != "" && !seenLoc[loc] {
			seenLoc[loc] = true
			first = append(first, o.PublicIP)
		} else {
			rest = append(rest, o.PublicIP)
		}
	}
	first = append(first, rest...)
	if len(first) > maxHosts {
		first = first[:maxHosts]
	}
	return first
}

var pingTimeRe = regexp.MustCompile(`time[=<]([0-9]+(?:\.[0-9]+)?)\s*ms`)

// DefaultProbe measures RTT using ICMP ping when installed, falling back to a
// TCP SYN/RST timing probe (which works even when ICMP is filtered).
func DefaultProbe(r local.Runner) ProbeFunc {
	hasPing := r != nil && r.Has("ping")
	return func(ctx context.Context, ip string) (int, bool) {
		if hasPing {
			pctx, cancel := context.WithTimeout(ctx, 2200*time.Millisecond)
			out, err := r.Run(pctx, local.Cmd{Name: "ping", Args: pingArgs(runtime.GOOS, ip)})
			cancel()
			if err == nil {
				if ms, ok := parsePingMS(string(out)); ok {
					return ms, true
				}
			}
		}
		return tcpProbeMS(ctx, ip)
	}
}

func pingArgs(goos, ip string) []string {
	switch goos {
	case "windows":
		return []string{"-n", "2", "-w", "1000", ip}
	case "darwin":
		return []string{"-c", "2", "-t", "2", ip}
	default:
		return []string{"-c", "2", "-W", "1", ip}
	}
}

func parsePingMS(out string) (int, bool) {
	matches := pingTimeRe.FindAllStringSubmatch(out, -1)
	if len(matches) == 0 {
		return 0, false
	}
	var sum float64
	var n int
	for _, m := range matches {
		if v, err := strconv.ParseFloat(m[1], 64); err == nil && v >= 0 {
			sum += v
			n++
		}
	}
	if n == 0 {
		return 0, false
	}
	return int(math.Round(sum / float64(n))), true
}

// tcpProbeMS measures 1-RTT to ip by connecting to TCP port 22 or 443. Both a
// successful handshake AND an immediate ECONNREFUSED (TCP RST) come straight
// from the remote host and accurately reflect network RTT.
func tcpProbeMS(ctx context.Context, ip string) (int, bool) {
	d := net.Dialer{Timeout: 1200 * time.Millisecond}
	for _, port := range []string{"22", "443"} {
		t0 := time.Now()
		conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(ip, port))
		dt := time.Since(t0)
		if err == nil {
			_ = conn.Close()
			return int(math.Round(float64(dt.Milliseconds()))), true
		}
		if errors.Is(err, syscall.ECONNREFUSED) {
			return int(math.Round(float64(dt.Milliseconds()))), true
		}
	}
	return 0, false
}
