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

func TestNetProbe_Alive(t *testing.T) {
	_, noReply := pingFlavour(runtime.GOOS)
	exitNoReply := fmt.Sprintf("exit %d\n", noReply)
	neigh := neighbourArgs(runtime.GOOS, netip.MustParseAddr("10.0.0.5"))[0]
	cases := []struct {
		name    string
		scripts map[string]string
		alive   bool
		wantErr string
	}{
		{name: "ping answered", scripts: map[string]string{"ping": "exit 0\n"}, alive: true},
		{name: "no reply and no neighbour entry", scripts: map[string]string{"ping": exitNoReply, neigh: "echo '10.0.0.5 (10.0.0.5) -- no entry'\nexit 1\n"}},
		{name: "no reply but a neighbour entry", scripts: map[string]string{"ping": exitNoReply, neigh: "echo '? (10.0.0.5) at a4:83:e7:0a:0b:0c on en0 ifscope [ethernet]'\n"}, alive: true},
		{name: "ping missing", scripts: map[string]string{neigh: "exit 0\n"}, wantErr: "ping"},
		{name: "ping other exit", scripts: map[string]string{"ping": "echo usage >&2\nexit 64\n"}, wantErr: "ping exit 64: usage"},
		{name: "ping unreachable", scripts: map[string]string{"ping": "echo 'ping: sendto: No route to host' >&2\n" + exitNoReply}, wantErr: "No route to host"},
		{name: "neighbour tool missing", scripts: map[string]string{"ping": exitNoReply}, wantErr: neigh},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			shimPath(t, tc.scripts)
			alive, err := NetProbe(executor.New()).Alive(context.Background(), netip.MustParseAddr("10.0.0.5"))
			if alive != tc.alive || (err != nil) != (tc.wantErr != "") || (err != nil && !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("Alive = %v, %v; want %v, error containing %q", alive, err, tc.alive, tc.wantErr)
			}
		})
	}
}

func TestNetProbe_NeighbourEntry(t *testing.T) {
	addr := netip.MustParseAddr("10.0.0.5")
	cases := []struct {
		name, output string
		want         bool
	}{
		{name: "darwin resolved", output: "? (10.0.0.5) at a4:83:e7:0a:0b:0c on en0 ifscope [ethernet]\n", want: true},
		{name: "darwin incomplete", output: "? (10.0.0.5) at (incomplete) on en0 ifscope [ethernet]\n"},
		{name: "darwin no entry", output: "10.0.0.5 (10.0.0.5) -- no entry\n"},
		{name: "linux reachable", output: "10.0.0.5 dev eth0 lladdr aa:bb:cc:dd:ee:ff REACHABLE\n", want: true},
		{name: "linux stale", output: "10.0.0.5 dev eth0 lladdr aa:bb:cc:dd:ee:ff STALE\n", want: true},
		{name: "linux failed", output: "10.0.0.5 dev eth0  FAILED\n"},
		{name: "linux empty", output: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			args := neighbourArgs(runtime.GOOS, addr)
			shimPath(t, map[string]string{args[0]: fmt.Sprintf("test \"$*\" = %q || exit 99\nprintf %%s %q\n", strings.Join(args[1:], " "), tc.output)})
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

func dnsServer(t *testing.T, answer netip.Addr, rcode byte) *dnsFake {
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
			resp := make([]byte, 0, end+16)
			resp = append(resp, q[0], q[1], 0x81, 0x80|rcode, 0, 1, 0, 0, 0, 0, 0, 0)
			resp = append(resp, q[12:end]...)
			if rcode == 0 {
				resp[7] = 1
				resp = append(resp, 0xC0, 0x0C, 0, 1, 0, 1, 0, 0, 0, 60, 0, 4)
				resp = append(resp, answer.AsSlice()...)
			}
			_, _ = conn.WriteTo(resp, from)
		}
	}()
	return f
}

func TestNetProbe_Resolve(t *testing.T) {
	vip := netip.MustParseAddr("192.168.1.158")
	const name = "api.lab.k8s.local"
	rooted := []string{name + "."}
	t.Run("one a record", func(t *testing.T) {
		srv := dnsServer(t, vip, 0)
		p := netProbe{dnsPort: fmt.Sprint(srv.addr.Port())}
		got, err := p.Resolve(context.Background(), srv.addr.Addr(), name)
		if err != nil || len(got) != 1 || got[0] != vip {
			t.Fatalf("Resolve = %v, %v; want [%s]", got, err, vip)
		}
		if asked := srv.questions(); !slices.Equal(asked, rooted) {
			t.Fatalf("resolver was asked %q, want exactly %q", asked, rooted)
		}
	})
	t.Run("nxdomain is not retried through the search list", func(t *testing.T) {
		srv := dnsServer(t, vip, 3)
		p := netProbe{dnsPort: fmt.Sprint(srv.addr.Port())}
		if got, err := p.Resolve(context.Background(), srv.addr.Addr(), name); err == nil {
			t.Fatalf("Resolve = %v, want an error", got)
		}
		if asked := srv.questions(); !slices.Equal(asked, rooted) {
			t.Fatalf("resolver was asked %q, want exactly %q", asked, rooted)
		}
	})
	t.Run("silent resolver", func(t *testing.T) {
		ap := udpListener(t).LocalAddr().(*net.UDPAddr).AddrPort()
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		p := netProbe{dnsPort: fmt.Sprint(ap.Port())}
		if got, err := p.Resolve(ctx, ap.Addr(), "api.lab.k8s.local"); err == nil {
			t.Fatalf("Resolve = %v, want a timeout", got)
		}
	})
}

func TestNetProbe_NTPOffset(t *testing.T) {
	t.Run("transmit timestamp minus local time", func(t *testing.T) {
		conn := udpListener(t)
		const ahead = 30 * time.Second
		go func() {
			buf := make([]byte, 64)
			n, from, err := conn.ReadFrom(buf)
			if err != nil || n != 48 || buf[0] != 0x1B {
				return
			}
			resp := make([]byte, 48)
			resp[0] = 0x1C
			binary.BigEndian.PutUint64(resp[40:], ntpTimestamp(time.Now().Add(ahead)))
			_, _ = conn.WriteTo(resp, from)
		}()
		off, err := NetProbe(executor.New()).NTPOffset(context.Background(), conn.LocalAddr().String())
		if err != nil || (off-ahead).Abs() > time.Second {
			t.Fatalf("NTPOffset = %v, %v; want about %v", off, err, ahead)
		}
	})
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
