package relay

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/ChatArch/ChatMesh/internal/identity"
	"github.com/ChatArch/ChatMesh/internal/mesh"
	"github.com/ChatArch/ChatMesh/internal/wire"
)

func newExit(t *testing.T, listen string) *mesh.Node {
	t.Helper()
	p := mesh.Paths{Home: t.TempDir()}
	if _, err := mesh.Init(p, "exit", listen, []string{listen}, false); err != nil {
		t.Fatal(err)
	}
	n, err := mesh.New(p, "test", log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestHTTPSPolicy(t *testing.T) {
	n := newExit(t, "127.0.0.1:1")
	t.Setenv("CHATMESH_HTTPS_PEERS", "")
	t.Setenv("CHATMESH_HTTPS_HOSTS", "")
	if h := InstallHTTPS(n, "direct"); len(h.peers) != 0 || h.allows("cdn.example") {
		t.Fatal("open by default")
	}
	t.Setenv("CHATMESH_HTTPS_PEERS", n.ID[:8]+",exit, "+n.ID)
	t.Setenv("CHATMESH_HTTPS_HOSTS", " CDN.Example ,other.example,*.example")
	for _, mode := range []string{"none", "proxy:example", "auto"} {
		if h := InstallHTTPS(n, mode); len(h.peers) != 0 || h.allows("cdn.example") {
			t.Fatal(mode)
		}
	}
	h := InstallHTTPS(n, "direct")
	if len(h.peers) != 1 || !h.peers[n.ID] {
		t.Fatal("must match complete peer ID")
	}
	for _, host := range []string{"cdn.example", "other.example", "A-1.cDn.example", "b.a.cdn.example"} {
		if !h.allows(host) {
			t.Error(host)
		}
	}
	for _, host := range []string{"", "cdn.example.", "cdn.example:443", "https://cdn.example", "1.2.3.4", "::1", "host", "x@cdn.example", "cdn.example/", "cdn.example?a", "notcdn.example", "cdn.example.host", "a..cdn.example", "a_b.cdn.example", "-e.cdn.example", "e-.cdn.example", "foo.example", "a\n.cdn.example", strings.Repeat("x", 64) + ".cdn.example"} {
		if h.allows(host) {
			t.Errorf("allowed %q", host)
		}
	}
	// No denied request should ever reach DNS.
	h.lookup = func(context.Context, string, string) ([]netip.Addr, error) {
		t.Fatal("unexpected lookup")
		return nil, nil
	}
	req := &wire.Envelope{Body: json.RawMessage(`{"host":"cdn.example"}`)}
	forbidden := func(c *wire.Conn) {
		t.Helper()
		var refused *wire.ReplyError
		if !errors.As(h.serve(context.Background(), c, req), &refused) {
			t.Fatal("not denied")
		}
	}
	forbidden(&wire.Conn{Peer: n.ID})
	forbidden(&wire.Conn{Peer: n.ID, Member: true, Relayed: true})
	forbidden(&wire.Conn{Peer: "another", Member: true})
	for len(h.slots) < cap(h.slots) {
		h.slots <- struct{}{}
	}
	forbidden(&wire.Conn{Peer: n.ID, Member: true})
}

func TestHTTPSPublicDestinations(t *testing.T) {
	for _, ip := range []string{"0.1.2.3", "127.0.0.1", "10.1.2.3", "172.17.0.2", "100.100.100.200", "169.254.169.254", "168.63.129.16", "192.0.0.2", "192.0.2.3", "192.168.1.1", "192.88.99.4", "198.18.0.1", "198.51.100.2", "203.0.113.3", "224.0.0.1", "240.1.2.3", "255.255.255.255", "::1", "::ffff:127.0.0.1", "2001:db8::1"} {
		if publicIPv4(netip.MustParseAddr(ip)) {
			t.Error(ip)
		}
	}
	h := &HTTPS{lookup: func(context.Context, string, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("1.1.1.1"), netip.MustParseAddr("::ffff:127.0.0.1")}, nil
	}}
	if _, err := h.dialOrigin(context.Background(), "cdn.example"); err == nil {
		t.Fatal("mixed DNS answers not rejected")
	}
}

// Two real authenticated members, with the exit's DNS and upstream TCP
// replaced by an in-memory origin. Neither member touches the internet.
func TestHTTPSDirectStream(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	exit := newExit(t, addr)
	p := mesh.Paths{Home: t.TempDir()}
	key, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	if err := key.Save(p.Key()); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CHATMESH_HTTPS_PEERS", key.ID())
	t.Setenv("CHATMESH_HTTPS_HOSTS", "cdn.example")
	h := InstallHTTPS(exit, "direct")
	origin, up := net.Pipe()
	defer origin.Close()
	defer up.Close()
	lookups := 0
	h.lookup = func(ctx context.Context, network, host string) ([]netip.Addr, error) {
		lookups++
		if network != "ip4" || host != "media.cdn.example." || lookups != 1 {
			t.Error("invalid DNS request")
		}
		return []netip.Addr{netip.MustParseAddr("1.1.1.1")}, nil
	}
	h.dial = func(ctx context.Context, network, target string) (net.Conn, error) {
		if network != "tcp4" || target != "1.1.1.1:443" {
			t.Errorf("not pinned to a public IPv4: %s %s", network, target)
		}
		return up, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	if err := exit.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); exit.Wait() }()
	invite, err := mesh.CreateInvite(exit.Paths, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = mesh.Join(ctx, p, invite, "source", "", nil, true, "test"); err != nil {
		t.Fatal(err)
	}
	source, err := mesh.New(p, "test", log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	client := InstallHTTPS(source, "none")
	if err := source.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); source.Wait() }()
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	deadline, _ := ctx.Deadline()
	a.SetDeadline(deadline)
	origin.SetDeadline(deadline)
	if err := client.Connect(ctx, "exit", "untrusted.example", b, func() error { t.Fatal("unexpected upgrade"); return nil }); err == nil {
		t.Fatal("untrusted host connected")
	}
	done := make(chan error, 1)
	go func() {
		done <- client.Connect(ctx, exit.ID, "media.cdn.example", b, func() error { _, err := b.Write([]byte("ok")); return err })
	}()
	read := func(c net.Conn, want string) {
		t.Helper()
		buf := make([]byte, len(want))
		if _, err := io.ReadFull(c, buf); err != nil || string(buf) != want {
			t.Fatalf("stream: %q %v", buf, err)
		}
	}
	read(a, "ok")
	if _, err := a.Write([]byte("\x16\x03hello")); err != nil {
		t.Fatal(err)
	}
	read(origin, "\x16\x03hello")
	if _, err := origin.Write([]byte("\x00reply")); err != nil {
		t.Fatal(err)
	}
	read(a, "\x00reply")
	a.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("stream did not shut down")
	}
	if rx, tx := source.StatsFor(exit.ID).DataRx.Load(), source.StatsFor(exit.ID).DataTx.Load(); rx != 6 || tx != 7 {
		t.Fatalf("bytes: rx=%d tx=%d", rx, tx)
	}
	if _, err := origin.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("origin not closed: %v", err)
	}
}
