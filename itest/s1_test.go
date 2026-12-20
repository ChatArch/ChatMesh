package itest

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ChatArch/ChatMesh/internal/identity"
	"github.com/ChatArch/ChatMesh/internal/mesh"
	"github.com/ChatArch/ChatMesh/internal/wire"
)

// S1: membership, rejection of outsiders, a member going away and coming back.
func TestS1Membership(t *testing.T) {
	c := cluster(t, 17900, nil)
	alpha, beta, gamma, delta := c[0], c[1], c[2], c[3]

	// Acceptance 1: every node lists the other three as reachable, in the
	// expected shape: dialed where possible, inbound link from no_inbound
	// nodes, and a relay between the two no_inbound nodes.
	want := map[[2]string]string{
		{"alpha", "beta"}: "direct (dialed)", {"beta", "alpha"}: "direct (dialed)",
		{"alpha", "gamma"}: "direct (inbound link)", {"gamma", "alpha"}: "direct (dialed)",
		{"beta", "delta"}: "direct (inbound link)", {"delta", "beta"}: "direct (dialed)",
	}
	waitFor(t, 10*time.Second, "expected peer states", func() bool {
		for k, v := range want {
			if byName(c, k[0]).state(k[1]) != v {
				return false
			}
		}
		return strings.HasPrefix(gamma.state("delta"), "relay via ") && strings.HasPrefix(delta.state("gamma"), "relay via ")
	})
	for _, n := range c {
		if got := len(n.peers()); got != 4 {
			t.Fatalf("%s lists %d members, want 4", n.name, got)
		}
	}

	// Acceptance 2a: a used invite cannot be used again.
	inv := strings.TrimSpace(alpha.must("invite"))
	x := &node{t: t, name: "x", home: filepath.Join(t.TempDir(), "x")}
	x.must("join", inv, "--name", "x", "--no-inbound")
	y := &node{t: t, name: "y", home: filepath.Join(t.TempDir(), "y")}
	if out, err := y.run("join", inv, "--name", "y", "--no-inbound"); err == nil || !strings.Contains(out, "not valid") {
		t.Fatalf("reused invite accepted: %v %s", err, out)
	}
	// 2b: an expired invite is refused.
	inv2 := strings.TrimSpace(alpha.must("invite", "--ttl", "1s"))
	time.Sleep(2500 * time.Millisecond) // expiry has one-second granularity
	if out, err := y.run("join", inv2, "--name", "y"); err == nil || !strings.Contains(out, "expired") {
		t.Fatalf("expired invite accepted: %v %s", err, out)
	}
	// 2c: a node of another network (and a bare key) gets a guest hello with
	// nothing in it and every request but join is refused.
	z := &node{t: t, name: "z", home: filepath.Join(t.TempDir(), "z")}
	z.must("init", "--name", "z", "--no-inbound")
	zk, err := identity.Load(filepath.Join(z.home, "key"))
	if err != nil {
		t.Fatal(err)
	}
	zm, err := mesh.LoadMembers(filepath.Join(z.home, "members.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := probeOutsider(fmt.Sprintf("127.0.0.1:%d", alpha.port), zk, zm.Chain(zk.ID())); err != nil {
		t.Fatal("foreign network: ", err)
	}
	bare, _ := identity.Generate()
	if err := probeOutsider(fmt.Sprintf("127.0.0.1:%d", beta.port), bare, nil); err != nil {
		t.Fatal("bare key: ", err)
	}

	// Acceptance 3: gamma goes away; the others keep working; it comes back.
	gamma.kill()
	waitFor(t, 5*time.Second, "gamma seen down", func() bool { // B5: a broken link is checked at once
		return alpha.state("gamma") == "down" && delta.state("gamma") == "down"
	})
	for _, n := range []*node{alpha, beta, delta} {
		for _, o := range []*node{alpha, beta, delta} {
			if n != o && n.state(o.name) == "down" {
				t.Fatalf("%s sees %s down while only gamma is off", n.name, o.name)
			}
		}
	}
	src := filepath.Join(delta.home, "user", "small.bin")
	makeFile(t, src, 3<<20, 11)
	dst := filepath.Join(alpha.home, "user", "in")
	delta.must("send", src, "alpha", "--to", dst)
	if fileSHA(t, src) != fileSHA(t, filepath.Join(dst, "small.bin")) {
		t.Fatal("hash differs after send with gamma down")
	}
	gamma.start()
	waitFor(t, 15*time.Second, "gamma back in everyone's table", func() bool { return allUp(c) })

	// Clean shutdown: `down` returns only after the node has closed every
	// link and every goroutine it started has finished.
	delta.must("down")
	select {
	case <-delta.done:
		delta.cmd = nil
	case <-time.After(5 * time.Second):
		t.Fatal("delta did not exit after `chatmesh down`")
	}
}

type hello struct {
	Proto int             `json:"proto,omitempty"`
	Chain []identity.Cert `json:"chain,omitempty"`
	Name  string          `json:"name,omitempty"`
	Guest bool            `json:"guest,omitempty"`
}

func probeOutsider(addr string, k *identity.Key, chain []identity.Cert) error {
	cert, err := identity.TLSCertificate(k)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	raw, err := (&net.Dialer{}).DialContext(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	defer raw.Close()
	tc := tls.Client(raw, wire.ClientTLS(cert))
	if err := tc.HandshakeContext(ctx); err != nil {
		return err
	}
	c := wire.NewConn(tc)
	var h hello
	if err := c.Call("hello", hello{Proto: mesh.Proto, Chain: chain, Name: "intruder"}, &h); err != nil {
		return fmt.Errorf("hello: %v", err)
	}
	if !h.Guest || len(h.Chain) != 0 || h.Name != "" {
		return fmt.Errorf("outsider got a member hello: %+v", h)
	}
	var resp map[string]any
	err = c.Call("gossip", map[string]any{}, &resp)
	var re *wire.RemoteError
	if !errors.As(err, &re) || !strings.Contains(re.Msg, "not a member") {
		return fmt.Errorf("gossip from outsider: err=%v resp=%v", err, resp)
	}
	if len(resp) != 0 {
		return fmt.Errorf("outsider got data: %v", resp)
	}
	// and the connection is closed afterwards
	c.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := c.Recv(); err == nil {
		return errors.New("connection stayed open")
	}
	return nil
}
