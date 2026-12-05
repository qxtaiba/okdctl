package proxmox

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"runtime"
	"strings"
	"time"

	"github.com/qxtaiba/okdctl/internal/executor"
)

// Probe answers the host-side preflight questions: whether an address is
// taken, what a resolver returns for a name and how far a time source's
// clock runs ahead of the local one. An error means the probe was
// inconclusive (no binary, no route), not a negative answer.
type Probe interface {
	Alive(ctx context.Context, addr netip.Addr) (bool, error)
	Resolve(ctx context.Context, resolver netip.Addr, name string) ([]netip.Addr, error)
	NTPOffset(ctx context.Context, server string) (time.Duration, error)
}

const (
	probeTimeout   = 3 * time.Second
	resolverPort   = "53"
	ntpPort        = "123"
	ntpPacketLen   = 48
	ntpEpochOffset = 2208988800 // seconds from 1900-01-01 to the Unix epoch
)

var errNoReply = errors.New("no reply within " + probeTimeout.String())

type netProbe struct {
	ex      *executor.Executor
	goos    string
	dnsPort string
}

// NetProbe returns the Probe backed by the host's ping and neighbour-table
// commands, a UDP query to each resolver and one SNTP exchange per source.
func NetProbe(ex *executor.Executor) Probe {
	return netProbe{ex: ex, goos: runtime.GOOS, dnsPort: resolverPort}
}

// Alive runs `ping -c 1 -W <wait> <addr>`; only the platform's no-reply exit
// reads as unanswered, and then the neighbour table has the last word.
func (p netProbe) Alive(ctx context.Context, addr netip.Addr) (bool, error) {
	wait, noReply := pingFlavour(p.goos)
	res, err := p.ex.Run(ctx, "ping", "-c", "1", "-W", wait, addr.String())
	stderr := strings.TrimSpace(res.Stderr)
	switch {
	case err != nil:
		return false, fmt.Errorf("ping: %w", err)
	case res.ExitCode == 0:
		return true, nil
	case res.ExitCode == noReply && !routeError(stderr):
		return p.neighbourEntry(ctx, addr)
	}
	return false, fmt.Errorf("ping exit %d: %s", res.ExitCode, stderr)
}

// neighbourEntry catches a host that drops ICMP but answered the ping's
// own ARP request.
func (p netProbe) neighbourEntry(ctx context.Context, addr netip.Addr) (bool, error) {
	args := neighbourArgs(p.goos, addr)
	res, err := p.ex.Run(ctx, args[0], args[1:]...)
	if err != nil {
		return false, fmt.Errorf("%s: %w", args[0], err)
	}
	return hasLinkAddress(res.Stdout), nil
}

func neighbourArgs(goos string, addr netip.Addr) []string {
	if goos == "darwin" {
		return []string{"arp", "-n", addr.String()}
	}
	return []string{"ip", "neigh", "show", addr.String()}
}

// hasLinkAddress reads both arp ("at xx:xx", or "at (incomplete)" when
// unanswered) and ip neigh ("lladdr xx:xx") output.
func hasLinkAddress(out string) bool {
	fields := strings.Fields(out)
	for i := 0; i+1 < len(fields); i++ {
		if (fields[i] == "at" || fields[i] == "lladdr") && fields[i+1] != "(incomplete)" {
			return true
		}
	}
	return false
}

// routeError spots the sendto failures ping reports under the no-reply exit.
func routeError(stderr string) bool {
	return strings.Contains(stderr, "No route to host") || strings.Contains(stderr, "unreachable")
}

// pingFlavour returns the -W value and the no-reply exit code: macOS ping
// takes milliseconds and exits 2, iputils takes seconds and exits 1.
func pingFlavour(goos string) (wait string, noReply int) {
	if goos == "darwin" {
		return "1000", 2
	}
	return "1", 1
}

// Resolve asks resolver alone for the A records of exactly name, bypassing
// the host's own resolver configuration.
func (p netProbe) Resolve(ctx context.Context, resolver netip.Addr, name string) ([]netip.Addr, error) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	// Only a rooted name escapes the host's search list, which the Go
	// resolver appends to a miss whatever its ndots.
	name = strings.TrimSuffix(name, ".") + "."
	target := net.JoinHostPort(resolver.String(), p.dnsPort)
	r := net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{Timeout: probeTimeout}).DialContext(ctx, network, target)
	}}
	addrs, err := r.LookupNetIP(ctx, "ip4", name)
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return nil, errors.New(dnsErr.Err) // the finding already names the resolver and the name
	}
	if err != nil {
		return nil, err
	}
	for i := range addrs {
		addrs[i] = addrs[i].Unmap()
	}
	return addrs, nil
}

// NTPOffset returns server's clock minus the local one from a single SNTP
// exchange, read off the reply's transmit timestamp.
func (netProbe) NTPOffset(ctx context.Context, server string) (time.Duration, error) {
	probeCtx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(probeCtx, "udp", ntpHostPort(server))
	if err != nil {
		return 0, err
	}
	defer func() { _ = conn.Close() }()
	stop := context.AfterFunc(probeCtx, func() { _ = conn.Close() })
	defer stop()
	req := make([]byte, ntpPacketLen)
	req[0] = 0x1B // LI 0, version 3, mode 3 (client)
	if _, err := conn.Write(req); err != nil {
		return 0, err
	}
	resp := make([]byte, ntpPacketLen)
	n, err := conn.Read(resp)
	received := time.Now()
	switch {
	case ctx.Err() != nil:
		return 0, ctx.Err()
	case probeCtx.Err() != nil:
		return 0, errNoReply
	case err != nil:
		return 0, err
	case n < ntpPacketLen:
		return 0, fmt.Errorf("short ntp reply: %d bytes", n)
	}
	secs := int64(binary.BigEndian.Uint32(resp[40:44])) - ntpEpochOffset
	frac := int64(binary.BigEndian.Uint32(resp[44:48])) * int64(time.Second) >> 32
	return time.Unix(secs, frac).Sub(received), nil
}

func ntpHostPort(server string) string {
	if _, _, err := net.SplitHostPort(server); err == nil {
		return server
	}
	return net.JoinHostPort(server, ntpPort)
}
