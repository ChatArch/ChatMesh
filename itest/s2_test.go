package itest

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// S2: two-node send — hashes, traffic only between the two, resume.
func TestS2Send(t *testing.T) {
	c := cluster(t, 17910, func(name string, cfg map[string]any) {
		if name == "alpha" {
			cfg["rate_limit"] = 12 << 20 // slow enough to kill mid-transfer
		}
	})
	alpha, beta, gamma, delta := c[0], c[1], c[2], c[3]

	// A: alpha -> gamma (gamma has no inbound; the link is the one gamma opened).
	src := filepath.Join(alpha.home, "user", "model")
	makeFile(t, filepath.Join(src, "a.bin"), 20<<20, 1)
	makeFile(t, filepath.Join(src, "sub", "b.bin"), 7<<20+123457, 2)
	makeFile(t, filepath.Join(src, "small.txt"), 300, 3)
	os.WriteFile(filepath.Join(src, "empty.txt"), nil, 0o644)
	var total int64 = 20<<20 + 7<<20 + 123457 + 300
	beforeH, beforeF := beta.status(), delta.status()
	sendStart := time.Now()
	inbox := filepath.Join(gamma.home, "user", "inbox")
	alpha.must("send", src, "gamma", "--to", inbox)
	sameTree(t, src, filepath.Join(inbox, "model")) // acceptance 1: per-file SHA-256 equal
	if fi, err := os.Stat(filepath.Join(inbox, "model", "empty.txt")); err != nil || fi.Size() != 0 {
		t.Fatal("empty file missing")
	}
	// acceptance 2: payload only between alpha and gamma
	if got := alpha.status().peer("gamma").DataTx; got != total {
		t.Fatalf("alpha sent %d payload bytes to gamma, want %d", got, total)
	}
	if got := gamma.status().peer("alpha").DataRx; got != total {
		t.Fatalf("gamma got %d payload bytes from alpha, want %d", got, total)
	}
	afterH, afterF := beta.status(), delta.status()
	for _, st := range []statusView{afterH, afterF} {
		for _, p := range st.Peers {
			if p.DataRx != 0 || p.DataTx != 0 {
				t.Fatalf("third node moved payload: %+v", p)
			}
		}
	}
	for _, pair := range [][2]statusView{{beforeH, afterH}, {beforeF, afterF}} {
		var d int64
		for _, p := range pair[1].Peers {
			b := pair[0].peer(p.Name)
			d += p.WireRx - b.WireRx + p.WireTx - b.WireTx
		}
		// gossip (signed records every 300 ms here) grows with the elapsed
		// time, which the race detector stretches; payload would be ~total
		limit := int64(2<<20) + int64(time.Since(sendStart).Seconds()*(128<<10))
		if d > limit {
			t.Fatalf("a third node moved %d wire bytes during a %d-byte transfer (limit %d)", d, total, limit)
		}
	}

	// B: gamma -> delta, neither accepts connections: goes through a relay.
	rsrc := filepath.Join(gamma.home, "user", "r.bin")
	makeFile(t, rsrc, 12<<20, 4)
	rin := filepath.Join(delta.home, "user", "inbox")
	gamma.must("send", rsrc, "delta", "--to", rin)
	if fileSHA(t, rsrc) != fileSHA(t, filepath.Join(rin, "r.bin")) {
		t.Fatal("relayed send: hash differs")
	}
	if got := delta.status().peer("gamma").DataRx; got != 12<<20 {
		t.Fatalf("delta payload from gamma %d", got)
	}
	var relayed int64
	for _, r := range []*node{alpha, beta} {
		relayed += r.status().peer("delta").WireTx
	}
	if relayed < 12<<20 {
		t.Fatalf("relays forwarded only %d bytes to delta", relayed)
	}

	// C: kill the receiver mid-transfer; after restart only missing blocks move.
	const n = 40
	big := filepath.Join(alpha.home, "user", "big1.bin")
	makeFile(t, big, n<<20, 5)
	cli := alpha.bg("send", big, "gamma", "--to", inbox)
	var id string
	var k int
	waitFor(t, 20*time.Second, "receiver has some blocks", func() bool {
		id, k = partsCount(t, gamma)
		return k >= 6
	})
	gamma.kill()
	cli.Process.Kill()
	id, k = partsCount(t, gamma)
	if k <= 0 || k >= n {
		t.Fatalf("bitmap after kill has %d of %d blocks", k, n)
	}
	gamma.start()
	waitFor(t, 30*time.Second, "resumed transfer done", func() bool {
		tr := gamma.status().transfer(id)
		return tr != nil && tr.State == "done"
	})
	if fileSHA(t, big) != fileSHA(t, filepath.Join(inbox, "big1.bin")) {
		t.Fatal("resumed file differs")
	}
	if got, want := gamma.status().peer("alpha").DataRx, int64(n-k)<<20; got != want {
		t.Fatalf("after restart gamma fetched %d bytes, want exactly the %d missing blocks (%d bytes)", got, n-k, want)
	}

	// D: kill the sender mid-transfer; when it is back the receiver continues.
	big2 := filepath.Join(alpha.home, "user", "big2.bin")
	makeFile(t, big2, n<<20, 6)
	cli = alpha.bg("send", big2, "gamma", "--to", inbox)
	waitFor(t, 20*time.Second, "receiver has some blocks", func() bool {
		_, k = partsCount(t, gamma)
		return k >= 6
	})
	alpha.kill()
	cli.Process.Kill()
	time.Sleep(2 * time.Second) // the receiver saves its bitmap every second
	id, k = partsCount(t, gamma)
	if k <= 0 || k >= n {
		t.Fatalf("bitmap after sender kill has %d of %d blocks", k, n)
	}
	alpha.start()
	waitFor(t, 30*time.Second, "transfer done after sender restart", func() bool {
		tr := gamma.status().transfer(id)
		return tr != nil && tr.State == "done"
	})
	if fileSHA(t, big2) != fileSHA(t, filepath.Join(inbox, "big2.bin")) {
		t.Fatal("file differs after sender restart")
	}
	if got, want := alpha.status().peer("gamma").DataTx, int64(n-k)<<20; got != want {
		t.Fatalf("restarted sender sent %d bytes, want exactly the %d missing blocks (%d bytes)", got, n-k, want)
	}
}
