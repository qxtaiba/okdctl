package proxmox

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/qxtaiba/okdctl/internal/executor"
)

// Probe answers the host-side preflight questions: whether an address is
// taken, what a resolver returns for a name and how far a time source's
// clock runs ahead of the local one. An error means the probe was
// inconclusive (no binary, no route), not a negative answer.
type Probe interface {
	Alive(ctx context.Context, addr netip.Addr) (Liveness, error)
	Resolve(ctx context.Context, resolver netip.Addr, name string) ([]netip.Addr, error)
	NTPOffset(ctx context.Context, server string) (time.Duration, error)
}

// Liveness is Alive's verdict: NeighbourOnly is a neighbour-table entry of
// unknown age on a host that did not answer ping.
type Liveness int

// NoReply, Answered and NeighbourOnly are the Liveness values.
const (
	NoReply Liveness = iota
	Answered
	NeighbourOnly
)

const (
	probeTimeout   = 3 * time.Second
	resolverPort   = "53"
	ntpPort        = "123"
	ntpPacketLen   = 48
	ntpEpochOffset = 2208988800 // seconds from 1900-01-01 to the Unix epoch
	dnsHeaderLen   = 12
	dnsMaxReply    = 512
	dnsMaxLabel    = 63
)

var (
	errNoReply      = errors.New("no reply within " + probeTimeout.String())
	errNoSuchHost   = errors.New("no such host")
	errMalformedDNS = errors.New("malformed dns reply")
)

type netProbe struct {
	ex      *executor.Executor
	goos    string
	dnsPort string
}

// NetProbe returns the Probe backed by the host's ping and neighbour-table
// commands, one A query to each resolver and one SNTP exchange per source.
func NetProbe(ex *executor.Executor) Probe {
	return netProbe{ex: ex, goos: runtime.GOOS, dnsPort: resolverPort}
}

// Alive runs `ping -c 1 -W <wait> <addr>`; only the platform's no-reply exit
// reads as unanswered, and then the neighbour table has the last word.
func (p netProbe) Alive(ctx context.Context, addr netip.Addr) (Liveness, error) {
	wait, noReply := pingFlavour(p.goos)
	res, err := p.ex.Run(ctx, "ping", "-c", "1", "-W", wait, addr.String())
	stderr := strings.TrimSpace(res.Stderr)
	switch {
	case err != nil:
		return NoReply, fmt.Errorf("ping: %w", err)
	case res.ExitCode == 0:
		return Answered, nil
	case res.ExitCode == noReply && !routeError(stderr):
		return p.neighbourEntry(ctx, addr)
	}
	return NoReply, fmt.Errorf("ping exit %d: %s", res.ExitCode, stderr)
}

// neighbourEntry catches a host that drops ICMP but answered the ping's
// own ARP request.
func (p netProbe) neighbourEntry(ctx context.Context, addr netip.Addr) (Liveness, error) {
	args := neighbourArgs(p.goos, addr)
	res, err := p.ex.Run(ctx, args[0], args[1:]...)
	if err != nil {
		return NoReply, fmt.Errorf("%s: %w", args[0], err)
	}
	return neighbourLiveness(res.Stdout), nil
}

func neighbourArgs(goos string, addr netip.Addr) []string {
	if goos == "darwin" {
		return []string{"arp", "-n", addr.String()}
	}
	return []string{"ip", "neigh", "show", addr.String()}
}

// neighbourLiveness trusts only a REACHABLE ip-neigh entry ("lladdr xx:xx
// REACHABLE"): the ping just exchanged ARP with a live host, while a dead
// one lingers as STALE, DELAY or FAILED. arp ("at xx:xx", or "at
// (incomplete)" when unanswered) shows no state, so its entry is NeighbourOnly.
func neighbourLiveness(out string) Liveness {
	fields := strings.Fields(out)
	for i := 0; i+1 < len(fields); i++ {
		switch fields[i] {
		case "lladdr":
			if slices.Contains(fields[i+1:], "REACHABLE") {
				return Answered
			}
			return NoReply
		case "at":
			if fields[i+1] != "(incomplete)" {
				return NeighbourOnly
			}
			return NoReply
		}
	}
	return NoReply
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

// Resolve sends one A query for exactly name to resolver and parses the
// reply itself: the stdlib resolver would consult /etc/hosts first and
// append the host's search list, hiding the very records the check is for.
func (p netProbe) Resolve(ctx context.Context, resolver netip.Addr, name string) ([]netip.Addr, error) {
	query, id, err := encodeAQuery(name)
	if err != nil {
		return nil, err
	}
	reply, err := exchange(ctx, net.JoinHostPort(resolver.String(), p.dnsPort), query, dnsMaxReply)
	if err != nil {
		return nil, err
	}
	return parseAReply(reply, id)
}

// encodeAQuery returns the wire query (random ID, RD set, one IN A question)
// and its ID.
func encodeAQuery(name string) (query []byte, id uint16, err error) {
	var idBytes [2]byte
	rand.Read(idBytes[:])
	id = binary.BigEndian.Uint16(idBytes[:])
	query = make([]byte, dnsHeaderLen, dnsHeaderLen+len(name)+6)
	binary.BigEndian.PutUint16(query[0:2], id)
	binary.BigEndian.PutUint16(query[2:4], 0x0100)
	binary.BigEndian.PutUint16(query[4:6], 1)
	for label := range strings.SplitSeq(strings.TrimSuffix(name, "."), ".") {
		if label == "" || len(label) > dnsMaxLabel {
			return nil, 0, fmt.Errorf("encode dns name %q: bad label %q", name, label)
		}
		query = append(query, byte(len(label))) //nolint:gosec // G115: bounded by dnsMaxLabel above
		query = append(query, label...)
	}
	query = append(query, 0, 0, 1, 0, 1)
	return query, id, nil
}

// parseAReply checks the header against id and returns the A records of the
// answer section; every index is bounded so a short reply cannot panic.
func parseAReply(reply []byte, id uint16) ([]netip.Addr, error) {
	if len(reply) < dnsHeaderLen {
		return nil, errMalformedDNS
	}
	flags := binary.BigEndian.Uint16(reply[2:4])
	switch {
	case binary.BigEndian.Uint16(reply[0:2]) != id:
		return nil, errors.New("dns reply id mismatch")
	case flags&0x8000 == 0:
		return nil, errors.New("dns reply is a query")
	}
	if err := rcodeError(flags & 0xF); err != nil {
		return nil, err
	}
	off := dnsHeaderLen
	for range binary.BigEndian.Uint16(reply[4:6]) {
		var err error
		if off, err = skipName(reply, off); err != nil {
			return nil, err
		}
		if off += 4; off > len(reply) {
			return nil, errMalformedDNS
		}
	}
	var addrs []netip.Addr
	for range binary.BigEndian.Uint16(reply[6:8]) {
		var err error
		if off, err = skipName(reply, off); err != nil {
			return nil, err
		}
		if off+10 > len(reply) {
			return nil, errMalformedDNS
		}
		typ, class := binary.BigEndian.Uint16(reply[off:off+2]), binary.BigEndian.Uint16(reply[off+2:off+4])
		rdlen := int(binary.BigEndian.Uint16(reply[off+8 : off+10]))
		off += 10
		if off+rdlen > len(reply) {
			return nil, errMalformedDNS
		}
		if typ == 1 && class == 1 && rdlen == 4 {
			addrs = append(addrs, netip.AddrFrom4([4]byte(reply[off:off+4])))
		}
		off += rdlen
	}
	return addrs, nil
}

// skipName returns the offset past a wire name; a compression pointer ends it.
func skipName(b []byte, off int) (int, error) {
	for off < len(b) {
		l := int(b[off])
		switch {
		case l == 0:
			return off + 1, nil
		case l&0xC0 == 0xC0:
			if off+1 >= len(b) {
				return 0, errMalformedDNS
			}
			return off + 2, nil
		case l&0xC0 != 0:
			return 0, errMalformedDNS
		}
		off += 1 + l
	}
	return 0, errMalformedDNS
}

func rcodeError(rcode uint16) error {
	switch rcode {
	case 0:
		return nil
	case 2:
		return errors.New("server failure")
	case 3:
		return errNoSuchHost
	case 5:
		return errors.New("query refused")
	}
	return fmt.Errorf("dns rcode %d", rcode)
}

// NTPOffset returns server's clock minus the local one from a single SNTP
// exchange, read off the reply's transmit timestamp.
func (netProbe) NTPOffset(ctx context.Context, server string) (time.Duration, error) {
	req := make([]byte, ntpPacketLen)
	req[0] = 0x1B // LI 0, version 3, mode 3 (client)
	resp, err := exchange(ctx, ntpHostPort(server), req, ntpPacketLen)
	received := time.Now()
	if err != nil {
		return 0, err
	}
	if err := checkNTPReply(resp); err != nil {
		return 0, err
	}
	secs := int64(binary.BigEndian.Uint32(resp[40:44])) - ntpEpochOffset
	frac := int64(binary.BigEndian.Uint32(resp[44:48])) * int64(time.Second) >> 32
	return time.Unix(secs, frac).Sub(received), nil
}

// checkNTPReply rejects what is not a server answer with a clock behind it,
// a Kiss-o'-Death (stratum 0) above all, so it reads as unreachable rather
// than as a clock set in 1900.
func checkNTPReply(resp []byte) error {
	switch {
	case len(resp) < ntpPacketLen:
		return fmt.Errorf("short ntp reply: %d bytes", len(resp))
	case resp[0]&7 != 4:
		return fmt.Errorf("invalid ntp reply: mode %d", resp[0]&7)
	case resp[1] == 0 || resp[1] > 15:
		return fmt.Errorf("invalid ntp reply: stratum %d", resp[1])
	case binary.BigEndian.Uint64(resp[40:48]) == 0:
		return errors.New("invalid ntp reply: zero transmit timestamp")
	}
	return nil
}

func ntpHostPort(server string) string {
	if _, _, err := net.SplitHostPort(server); err == nil {
		return server
	}
	return net.JoinHostPort(server, ntpPort)
}

// exchange sends one UDP datagram and returns the first reply within the
// probe budget; a parent cancel surfaces as the ctx error, the budget as
// errNoReply.
func exchange(ctx context.Context, addr string, req []byte, maxReply int) ([]byte, error) {
	probeCtx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(probeCtx, "udp", addr)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()
	stop := context.AfterFunc(probeCtx, func() { _ = conn.Close() })
	defer stop()
	if _, err := conn.Write(req); err != nil {
		return nil, err
	}
	reply := make([]byte, maxReply)
	n, err := conn.Read(reply)
	switch {
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case probeCtx.Err() != nil:
		return nil, errNoReply
	case err != nil:
		return nil, err
	}
	return reply[:n], nil
}
