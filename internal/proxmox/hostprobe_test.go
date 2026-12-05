package proxmox

import (
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/qxtaiba/okdctl/internal/executor"
)

func shimPath(t *testing.T, scripts map[string]string) {
	t.Helper()
	dir := t.TempDir()
	for name, body := range scripts {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
}

func udpListener(t *testing.T) net.PacketConn {
	t.Helper()
	conn, err := (&net.ListenConfig{}).ListenPacket(t.Context(), "udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func ntpTimestamp(at time.Time) uint64 {
	ns := uint64(at.UnixNano())
	return (ns/1e9+ntpEpochOffset)<<32 | (ns%1e9)<<32/1e9
}

const (
	arpEntry       = "? (10.0.0.5) at a4:83:e7:0a:0b:0c on en0 ifscope [ethernet]"
	neighReachable = "10.0.0.5 dev eth0 lladdr aa:bb:cc:dd:ee:ff REACHABLE"
)

// printLine is a shim body printing out with a newline; the %q quoting is
// sh-compatible for these plain ASCII lines.
func printLine(out string) string {
	return fmt.Sprintf("printf '%%s\\n' %q\n", out)
}

func TestNetProbe_Alive(t *testing.T) {
	_, noReply := pingFlavour(runtime.GOOS)
	exitNoReply := fmt.Sprintf("exit %d\n", noReply)
	neigh := neighbourArgs(runtime.GOOS, netip.MustParseAddr("10.0.0.5"))[0]
	cases := []struct {
		name    string
		scripts map[string]string
		want    Liveness
		wantErr string
	}{
		{name: "ping answered", scripts: map[string]string{"ping": "exit 0\n"}, want: Answered},
		{name: "no reply and no neighbour entry", scripts: map[string]string{"ping": exitNoReply, neigh: "echo '10.0.0.5 (10.0.0.5) -- no entry'\nexit 1\n"}},
		{name: "no reply but a reachable neighbour", scripts: map[string]string{"ping": exitNoReply, neigh: printLine(neighReachable)}, want: Answered},
		{name: "no reply but a stateless arp entry", scripts: map[string]string{"ping": exitNoReply, neigh: printLine(arpEntry)}, want: NeighbourOnly},
		{name: "ping missing", scripts: map[string]string{neigh: "exit 0\n"}, wantErr: "ping"},
		{name: "ping other exit", scripts: map[string]string{"ping": "echo usage >&2\nexit 64\n"}, wantErr: "ping exit 64: usage"},
		{name: "ping unreachable", scripts: map[string]string{"ping": "echo 'ping: sendto: No route to host' >&2\n" + exitNoReply}, wantErr: "No route to host"},
		{name: "neighbour tool missing", scripts: map[string]string{"ping": exitNoReply}, wantErr: neigh},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			shimPath(t, tc.scripts)
			got, err := NetProbe(executor.New()).Alive(context.Background(), netip.MustParseAddr("10.0.0.5"))
			if got != tc.want || (err != nil) != (tc.wantErr != "") || (err != nil && !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("Alive = %v, %v; want %v, error containing %q", got, err, tc.want, tc.wantErr)
			}
		})
	}
}

func TestNetProbe_NeighbourEntry(t *testing.T) {
	addr := netip.MustParseAddr("10.0.0.5")
	cases := []struct {
		name, output string
		want         Liveness
	}{
		{name: "darwin resolved", output: arpEntry, want: NeighbourOnly},
		{name: "darwin incomplete", output: "? (10.0.0.5) at (incomplete) on en0 ifscope [ethernet]"},
		{name: "darwin no entry", output: "10.0.0.5 (10.0.0.5) -- no entry"},
		{name: "linux reachable", output: neighReachable, want: Answered},
		{name: "linux stale", output: "10.0.0.5 dev eth0 lladdr aa:bb:cc:dd:ee:ff STALE"},
		{name: "linux delay", output: "10.0.0.5 dev eth0 lladdr aa:bb:cc:dd:ee:ff DELAY"},
		{name: "linux failed", output: "10.0.0.5 dev eth0  FAILED"},
		{name: "linux empty", output: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			args := neighbourArgs(runtime.GOOS, addr)
			shimPath(t, map[string]string{args[0]: fmt.Sprintf("test \"$*\" = %q || exit 99\n", strings.Join(args[1:], " ")) + printLine(tc.output)})
			got, err := netProbe{ex: executor.New(), goos: runtime.GOOS}.neighbourEntry(context.Background(), addr)
			if err != nil || got != tc.want {
				t.Fatalf("neighbourEntry = %v, %v; want %v", got, err, tc.want)
			}
		})
	}
}

type dnsFake struct {
	addr  netip.AddrPort
	mu    sync.Mutex
	asked []string
}

func (f *dnsFake) questions() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.asked)
}

// dnsReply answers every question with rcode and, on success, one A record.
func dnsReply(answer netip.Addr, rcode byte) func(q []byte, qend int) []byte {
	return func(q []byte, qend int) []byte {
		resp := make([]byte, 0, qend+16)
		resp = append(resp, q[0], q[1], 0x81, 0x80|rcode, 0, 1, 0, 0, 0, 0, 0, 0)
		resp = append(resp, q[12:qend]...)
		if rcode == 0 {
			resp[7] = 1
			resp = append(resp, 0xC0, 0x0C, 0, 1, 0, 1, 0, 0, 0, 60, 0, 4)
			resp = append(resp, answer.AsSlice()...)
		}
		return resp
	}
}

func dnsServer(t *testing.T, reply func(q []byte, qend int) []byte) *dnsFake {
	t.Helper()
	conn := udpListener(t)
	f := &dnsFake{addr: conn.LocalAddr().(*net.UDPAddr).AddrPort()}
	go func() {
		buf := make([]byte, 512)
		for {
			n, from, err := conn.ReadFrom(buf)
			if err != nil {
				return
			}
			q := buf[:n]
			var qname strings.Builder
			end := 12
			for end < len(q) && q[end] != 0 {
				qname.Write(q[end+1 : end+1+int(q[end])])
				qname.WriteByte('.')
				end += int(q[end]) + 1
			}
			end += 5 // the root label plus QTYPE and QCLASS
			f.mu.Lock()
			f.asked = append(f.asked, qname.String())
			f.mu.Unlock()
			_, _ = conn.WriteTo(reply(q, end), from)
		}
	}()
	return f
}

func (f *dnsFake) probe() netProbe {
	return netProbe{dnsPort: fmt.Sprint(f.addr.Port())}
}

func TestNetProbe_Resolve(t *testing.T) {
	vip := netip.MustParseAddr("192.168.1.158")
	const name = "api.lab.k8s.local"
	rooted := []string{name + "."}
	t.Run("one a record", func(t *testing.T) {
		srv := dnsServer(t, dnsReply(vip, 0))
		got, err := srv.probe().Resolve(context.Background(), srv.addr.Addr(), name)
		if err != nil || len(got) != 1 || got[0] != vip {
			t.Fatalf("Resolve = %v, %v; want [%s]", got, err, vip)
		}
		if asked := srv.questions(); !slices.Equal(asked, rooted) {
			t.Fatalf("resolver was asked %q, want exactly %q", asked, rooted)
		}
	})
	t.Run("nxdomain is not retried through the search list", func(t *testing.T) {
		srv := dnsServer(t, dnsReply(vip, 3))
		if got, err := srv.probe().Resolve(context.Background(), srv.addr.Addr(), name); err == nil || err.Error() != "no such host" {
			t.Fatalf("Resolve = %v, %v; want no such host", got, err)
		}
		if asked := srv.questions(); !slices.Equal(asked, rooted) {
			t.Fatalf("resolver was asked %q, want exactly %q", asked, rooted)
		}
	})
	t.Run("etc hosts is bypassed", func(t *testing.T) {
		srv := dnsServer(t, dnsReply(vip, 3))
		if got, err := srv.probe().Resolve(context.Background(), srv.addr.Addr(), "localhost"); err == nil || err.Error() != "no such host" {
			t.Fatalf("Resolve(localhost) = %v, %v; want the resolver's no such host, not /etc/hosts", got, err)
		}
		if asked := srv.questions(); !slices.Equal(asked, []string{"localhost."}) {
			t.Fatalf("resolver was asked %q, want exactly [localhost.]", asked)
		}
	})
	t.Run("server failure names the rcode", func(t *testing.T) {
		srv := dnsServer(t, dnsReply(vip, 2))
		if _, err := srv.probe().Resolve(context.Background(), srv.addr.Addr(), name); err == nil || err.Error() != "server failure" {
			t.Fatalf("Resolve = %v, want server failure", err)
		}
	})
	t.Run("short reply is malformed, not a panic", func(t *testing.T) {
		srv := dnsServer(t, func(q []byte, _ int) []byte { return []byte{q[0], q[1], 0x81} })
		if _, err := srv.probe().Resolve(context.Background(), srv.addr.Addr(), name); err == nil || !strings.Contains(err.Error(), "malformed") {
			t.Fatalf("Resolve = %v, want malformed", err)
		}
	})
	t.Run("truncated answer record is malformed", func(t *testing.T) {
		srv := dnsServer(t, func(q []byte, qend int) []byte { return dnsReply(vip, 0)(q, qend)[:qend+8] })
		if _, err := srv.probe().Resolve(context.Background(), srv.addr.Addr(), name); err == nil || !strings.Contains(err.Error(), "malformed") {
			t.Fatalf("Resolve = %v, want malformed", err)
		}
	})
	t.Run("silent resolver", func(t *testing.T) {
		ap := udpListener(t).LocalAddr().(*net.UDPAddr).AddrPort()
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		p := netProbe{dnsPort: fmt.Sprint(ap.Port())}
		if got, err := p.Resolve(ctx, ap.Addr(), name); err == nil {
			t.Fatalf("Resolve = %v, want a timeout", got)
		}
	})
	t.Run("bad label is refused before any query", func(t *testing.T) {
		if _, err := (netProbe{}).Resolve(context.Background(), vip, "api..lab"); err == nil {
			t.Fatal("Resolve accepted an empty label")
		}
	})
}

func TestParseAReply_IDMismatch(t *testing.T) {
	q, id, err := encodeAQuery("api.lab.k8s.local")
	if err != nil {
		t.Fatal(err)
	}
	reply := dnsReply(netip.MustParseAddr("192.168.1.158"), 0)(q, len(q))
	if _, err := parseAReply(reply, id+1); err == nil || !strings.Contains(err.Error(), "id mismatch") {
		t.Fatalf("parseAReply = %v, want id mismatch", err)
	}
}

func ntpServer(t *testing.T, build func(resp []byte)) string {
	t.Helper()
	conn := udpListener(t)
	go func() {
		buf := make([]byte, 64)
		n, from, err := conn.ReadFrom(buf)
		if err != nil || n != 48 || buf[0] != 0x1B {
			return
		}
		resp := make([]byte, 48)
		build(resp)
		_, _ = conn.WriteTo(resp, from)
	}()
	return conn.LocalAddr().String()
}

func TestNetProbe_NTPOffset(t *testing.T) {
	const ahead = 30 * time.Second
	good := func(resp []byte) {
		resp[0], resp[1] = 0x1C, 2
		binary.BigEndian.PutUint64(resp[40:], ntpTimestamp(time.Now().Add(ahead)))
	}
	t.Run("transmit timestamp minus local time", func(t *testing.T) {
		off, err := NetProbe(executor.New()).NTPOffset(context.Background(), ntpServer(t, good))
		if err != nil || (off-ahead).Abs() > time.Second {
			t.Fatalf("NTPOffset = %v, %v; want about %v", off, err, ahead)
		}
	})
	invalid := []struct {
		name string
		mut  func(resp []byte)
		want string
	}{
		{name: "kiss-o-death", mut: func(resp []byte) { good(resp); resp[1] = 0 }, want: "invalid ntp reply: stratum 0"},
		{name: "client mode", mut: func(resp []byte) { good(resp); resp[0] = 0x1B }, want: "invalid ntp reply: mode 3"},
		{name: "unsynchronised stratum", mut: func(resp []byte) { good(resp); resp[1] = 16 }, want: "invalid ntp reply: stratum 16"},
		{name: "zero transmit timestamp", mut: func(resp []byte) { resp[0], resp[1] = 0x1C, 2 }, want: "invalid ntp reply: zero transmit timestamp"},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			off, err := NetProbe(executor.New()).NTPOffset(context.Background(), ntpServer(t, tc.mut))
			if err == nil || err.Error() != tc.want {
				t.Fatalf("NTPOffset = %v, %v; want %q", off, err, tc.want)
			}
		})
	}
	t.Run("silent source", func(t *testing.T) {
		conn := udpListener(t)
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		if off, err := NetProbe(executor.New()).NTPOffset(ctx, conn.LocalAddr().String()); err == nil {
			t.Fatalf("NTPOffset = %v, want an error", off)
		}
	})
	t.Run("bare host gets port 123", func(t *testing.T) {
		if got := ntpHostPort("pool.ntp.org"); got != "pool.ntp.org:123" {
			t.Fatalf("ntpHostPort = %q", got)
		}
		if got := ntpHostPort("10.0.0.1:1123"); got != "10.0.0.1:1123" {
			t.Fatalf("ntpHostPort = %q", got)
		}
	})
}
