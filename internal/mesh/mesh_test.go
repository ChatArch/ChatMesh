package mesh

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ChatArch/ChatMesh/internal/identity"
	"github.com/ChatArch/ChatMesh/internal/store"
	"github.com/ChatArch/ChatMesh/internal/wire"
)

func cidr(t *testing.T, s string) *net.IPNet {
	t.Helper()
	_, n, err := net.ParseCIDR(s)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestAddrJSONReadsOldStrings(t *testing.T) {
	var as []Addr
	in := `["198.51.100.5:17946", {"addr":"10.0.0.2:17946","cidr":"10.0.0.0/24","speed":1000}]`
	if err := json.Unmarshal([]byte(in), &as); err != nil {
		t.Fatal(err)
	}
	want := []Addr{{Addr: "198.51.100.5:17946"}, {Addr: "10.0.0.2:17946", CIDR: "10.0.0.0/24", Speed: 1000}}
	if len(as) != 2 || as[0] != want[0] || as[1] != want[1] {
		t.Fatalf("got %+v", as)
	}
	b, _ := json.Marshal(as[0])
	if string(b) != `{"addr":"198.51.100.5:17946"}` {
		t.Fatalf("encoded %s", b)
	}
}

func order(r []rankedAddr) string {
	var s []string
	for _, x := range r {
		s = append(s, x.Host())
	}
	return strings.Join(s, " ")
}

func TestRankAddrs(t *testing.T) {
	local := []LocalNet{
		{Net: cidr(t, "192.0.2.0/24"), Speed: 10000},
		{Net: cidr(t, "10.0.0.0/24"), Speed: 1000},
		{Net: cidr(t, "10.0.1.0/24"), Speed: 0}, // speed unknown here
	}
	addrs := []Addr{
		{Addr: "172.16.0.5:1"},                                    // routed
		{Addr: "10.0.0.7:1", CIDR: "10.0.0.0/24", Speed: 1000},    // 1000
		{Addr: "192.0.2.24:1", CIDR: "192.0.2.0/24", Speed: 1000}, // min(10000, 1000) = 1000
		{Addr: "192.0.2.25:1"},                                    // old format: our 10000
		{Addr: "10.0.1.9:1", CIDR: "10.0.1.0/24", Speed: 2500},    // we do not know ours: theirs
	}
	got := order(rankAddrs(addrs, local, nil, nil, nil))
	if want := "192.0.2.25 10.0.1.9 10.0.0.7 192.0.2.24 172.16.0.5"; got != want {
		t.Fatalf("order %q, want %q", got, want)
	}
	// equal classes: measured connect time decides
	rtt := map[string]time.Duration{"192.0.2.24:1": time.Millisecond, "10.0.0.7:1": 3 * time.Millisecond}
	got = order(rankAddrs(addrs, local, nil, rtt, nil))
	if want := "192.0.2.25 10.0.1.9 192.0.2.24 10.0.0.7 172.16.0.5"; got != want {
		t.Fatalf("with rtt %q, want %q", got, want)
	}
	// prefer wins over speed, in list order; even a routed address
	prefer := []*net.IPNet{cidr(t, "172.16.0.0/12"), cidr(t, "10.0.0.0/24")}
	got = order(rankAddrs(addrs, local, prefer, nil, nil))
	if want := "172.16.0.5 10.0.0.7 192.0.2.25 10.0.1.9 192.0.2.24"; got != want {
		t.Fatalf("with prefer %q, want %q", got, want)
	}
	// a recently failed address goes last
	got = order(rankAddrs(addrs, local, nil, nil, map[string]bool{"192.0.2.25:1": true}))
	if want := "10.0.1.9 10.0.0.7 192.0.2.24 172.16.0.5 192.0.2.25"; got != want {
		t.Fatalf("with a failure %q, want %q", got, want)
	}
	// only old-format addresses and no speeds anywhere: same network before routed, stable otherwise
	old := PlainAddrs([]string{"8.8.8.8:1", "10.0.1.3:1", "10.0.1.2:1"})
	if got, want := order(rankAddrs(old, local, nil, nil, nil)), "10.0.1.3 10.0.1.2 8.8.8.8"; got != want {
		t.Fatalf("old format %q, want %q", got, want)
	}
}

func TestSpeedOverride(t *testing.T) {
	nets := applySpeedOverrides([]LocalNet{{Net: cidr(t, "127.0.0.0/8"), Iface: "lo"}}, "127.0.0.0/8=1000, 127.1.0.0/16=10000,junk")
	if ln := lookupNet(nets, net.ParseIP("127.1.0.1")); ln == nil || ln.Speed != 10000 {
		t.Fatalf("127.1.0.1: %+v", ln)
	}
	if ln := lookupNet(nets, net.ParseIP("127.0.0.1")); ln == nil || ln.Speed != 1000 {
		t.Fatalf("127.0.0.1: %+v", ln)
	}
	a := describe(nets, "127.1.0.1:17946")
	if a.CIDR != "127.1.0.0/16" || a.Speed != 10000 {
		t.Fatalf("describe: %+v", a)
	}
}

func TestSignedRecords(t *testing.T) {
	k, _ := identity.Generate()
	other, _ := identity.Generate()
	r := &Record{ID: k.ID(), Seq: 7, Name: "alpha", Addrs: []Addr{{Addr: "10.0.0.1:1", Speed: 1000}},
		Manifests: []ManifestRef{{ID: "m1", Name: "file", Size: 3, Complete: true}}}
	sr := signRecord(k, r)
	got, why := openRecord(sr, k.Pub)
	if got == nil || got.Name != "alpha" || got.Manifests[0].ID != "m1" {
		t.Fatalf("valid record refused: %s", why)
	}
	// the record travels as JSON and must still verify
	b, _ := json.Marshal(sr)
	var back SignedRecord
	json.Unmarshal(b, &back)
	if got, why := openRecord(&back, k.Pub); got == nil {
		t.Fatalf("after a JSON round trip: %s", why)
	}
	tampered := *sr
	tampered.Body = bytes.Replace(sr.Body, []byte(`"m1"`), []byte(`"m2"`), 1)
	if got, why := openRecord(&tampered, k.Pub); got != nil || why != "bad signature" {
		t.Fatalf("tampered record: %v %s", got, why)
	}
	if got, why := openRecord(sr, other.Pub); got != nil || why != "bad signature" {
		t.Fatalf("wrong key: %v %s", got, why)
	}
	unsigned := *sr
	unsigned.Sig = nil
	if got, why := openRecord(&unsigned, k.Pub); got != nil || why != "unsigned" {
		t.Fatalf("unsigned: %v %s", got, why)
	}
	// a member re-signing someone else's record under that ID
	forged := signRecord(other, &Record{ID: k.ID(), Seq: 8, Name: "alpha"})
	if got, _ := openRecord(forged, k.Pub); got != nil {
		t.Fatal("record signed by another key accepted")
	}
	impostor := signRecord(other, &Record{ID: k.ID(), Seq: 9})
	impostor.ID = other.ID()
	if got, why := openRecord(impostor, other.Pub); got != nil || why != "signed by another node" {
		t.Fatalf("ID mismatch: %v %s", got, why)
	}
}

func copyTree(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.Walk(src, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		out := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(out, 0o700)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(out, b, 0o600)
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestLoadState010 loads state directories written by chatmesh 0.1.0 (made
// with the 0.1.0 binary; see testdata/state-0.1.0).
func TestLoadState010(t *testing.T) {
	dir := t.TempDir()
	copyTree(t, filepath.Join("..", "..", "testdata", "state-0.1.0"), dir)
	logger := log.New(io.Discard, "", 0)
	alpha, err := New(Paths{Home: filepath.Join(dir, "alpha")}, "test", logger)
	if err != nil {
		t.Fatal(err)
	}
	beta, err := New(Paths{Home: filepath.Join(dir, "beta")}, "test", logger)
	if err != nil {
		t.Fatal(err)
	}
	if alpha.Name() != "alpha" || beta.Name() != "beta" || !beta.Cfg.NoInbound || alpha.Cfg.RateLimit != 1<<20 {
		t.Fatalf("configs: %+v / %+v", alpha.Cfg, beta.Cfg)
	}
	if len(beta.Members.List()) != 2 || !beta.Members.IsMember(alpha.ID) {
		t.Fatal("member table of beta incomplete")
	}
	got := beta.Members.Addrs(alpha.ID)
	if len(got) != 1 || got[0].Addr != "127.0.0.1:27946" || got[0].Speed != 0 {
		t.Fatalf("0.1.0 address of alpha read as %+v", got)
	}
	// saving writes the new format, which reads back the same
	if err := beta.Members.Save(); err != nil {
		t.Fatal(err)
	}
	m, err := LoadMembers(filepath.Join(dir, "beta", "members.json"))
	if err != nil || len(m.Addrs(alpha.ID)) != 1 || m.Addrs(alpha.ID)[0].Addr != "127.0.0.1:27946" {
		t.Fatalf("reloaded: %v %+v", err, m)
	}
	for _, name := range []string{"alpha", "beta"} {
		p := Paths{Home: filepath.Join(dir, name)}
		st, err := store.Open(p.Manifests(), p.Parts())
		if err != nil {
			t.Fatal(err)
		}
		hs := st.List()
		if len(hs) != 2 {
			t.Fatalf("%s: %d holdings, want 2", name, len(hs))
		}
		complete := 0
		for _, h := range hs {
			if h.Complete() {
				complete++
			}
		}
		want := 2
		if name == "beta" {
			want = 1 // big.bin was mid-transfer
		}
		if complete != want {
			t.Fatalf("%s: %d complete holdings, want %d", name, complete, want)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "beta", "jobs")); err != nil {
		t.Fatal(err)
	}
}

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func freePort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

// oldHello is what a 0.1.0 node sends: no protocol number.
type oldHello struct {
	Chain   []identity.Cert `json:"chain,omitempty"`
	Name    string          `json:"name,omitempty"`
	Addrs   []string        `json:"addrs,omitempty"`
	Version string          `json:"version,omitempty"`
}

// TestProtocolMismatch checks both directions against a peer that speaks
// the 0.1.0 HELLO: each side gets a clear error instead of silence.
func TestProtocolMismatch(t *testing.T) {
	home := filepath.Join(t.TempDir(), "a")
	addr := freePort(t)
	if _, err := Init(Paths{Home: home}, "alpha", addr, nil, false); err != nil {
		t.Fatal(err)
	}
	var logs syncBuf
	n, err := New(Paths{Home: home}, "0.2.0-test", log.New(&logs, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	if err := n.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); n.Wait() }()

	// an old member key, certified by the root
	ok, _ := identity.Generate()
	cert := identity.Issue(n.Key, ok.Pub, "old")
	chain := []identity.Cert{cert, n.Members.Chain(n.ID)[0]}
	tc, err := identity.TLSCertificate(ok)
	if err != nil {
		t.Fatal(err)
	}

	// 1. the old node dials the new one
	raw, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	c := wire.NewConn(tls.Client(raw, wire.ClientTLS(tc)))
	err = c.Call("hello", oldHello{Chain: chain, Name: "old", Version: "0.1.0"}, nil)
	raw.Close()
	var re *wire.RemoteError
	if !errors.As(err, &re) || !strings.Contains(re.Msg, "peer runs a newer protocol") || !strings.Contains(re.Msg, "upgrade this node") {
		t.Fatalf("old node got %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for !strings.Contains(logs.String(), "peer runs an older protocol (chatmesh 0.1.0") && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if !strings.Contains(logs.String(), "upgrade it") {
		t.Fatalf("new node did not log the old peer:\n%s", logs.String())
	}

	// 2. the new node dials the old one
	ln, err := tls.Listen("tcp", "127.0.0.1:0", wire.ServerTLS(tc))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				w := wire.NewConn(conn)
				if _, err := w.Recv(); err != nil {
					return
				}
				w.SendFlush("hello", oldHello{Chain: chain, Name: "old", Version: "0.1.0"}, 0)
				w.Recv()
			}()
		}
	}()
	n.Members.Add(chain)
	n.Members.SetAddrs(ok.ID(), []Addr{{Addr: ln.Addr().String()}})
	_, err = n.DialDirect(ctx, ok.ID())
	if err == nil || !strings.Contains(err.Error(), "peer runs an older protocol (chatmesh 0.1.0") {
		t.Fatalf("dialing the old node: %v", err)
	}
	for _, p := range n.Peers() {
		if p.Name == "old" && !strings.Contains(p.Path, "older protocol") {
			t.Fatalf("peers shows %+v", p)
		}
	}
}
