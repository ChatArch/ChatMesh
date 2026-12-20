package itest

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ChatArch/ChatMesh/internal/transfer"
)

// S3: publish once, fetch on many nodes; receivers share blocks; the
// publisher may leave once someone has the file.
func TestS3Publish(t *testing.T) {
	const rate = 8 << 20
	c := cluster(t, 17920, func(name string, cfg map[string]any) {
		if name == "alpha" {
			cfg["rate_limit"] = rate
		}
	})
	alpha, beta, gamma, delta := c[0], c[1], c[2], c[3]
	const size = 24 << 20
	src := filepath.Join(alpha.home, "user", "dataset.bin")
	makeFile(t, src, size, 21)
	out := alpha.must("publish", src)
	if !strings.Contains(out, "published dataset.bin") {
		t.Fatal(out)
	}
	want := fileSHA(t, src)

	// Acceptance 1: everybody lists it with name, size and ID.
	var id string
	for _, n := range []*node{beta, gamma, delta} {
		waitFor(t, 10*time.Second, n.name+" sees the manifest", func() bool {
			var cat []transfer.CatalogEntry
			json.Unmarshal([]byte(n.must("ls", "--json")), &cat)
			for _, e := range cat {
				if e.Name == "dataset.bin" && e.Size == size && len(e.ID) == 64 {
					id = e.ID
					return true
				}
			}
			return false
		})
	}

	// Acceptances 2 and 4: three fetch at once; they are faster than three
	// sequential sends from alpha because they also take blocks from each other.
	start := time.Now()
	var cmds = map[string]func() error{}
	for _, n := range []*node{beta, gamma, delta} {
		cmd := n.bg("fetch", "dataset.bin", "--to", filepath.Join(n.home, "user", "got"))
		cmds[n.name] = cmd.Wait
	}
	for name, wait := range cmds {
		if err := wait(); err != nil {
			t.Fatalf("fetch on %s: %v", name, err)
		}
	}
	el := time.Since(start)
	sequential := time.Duration(3 * float64(size) / rate * float64(time.Second))
	t.Logf("three parallel fetches took %s; three sequential sends at alpha's rate would take %s", el, sequential)
	var fromPeers int64
	for _, n := range []*node{beta, gamma, delta} {
		if got := fileSHA(t, filepath.Join(n.home, "user", "got", "dataset.bin")); got != want {
			t.Fatalf("%s: hash differs", n.name)
		}
		st := n.status()
		for _, p := range st.Peers {
			if p.Name != "alpha" {
				fromPeers += p.DataRx
			}
		}
	}
	sentByAlpha := int64(0)
	for _, p := range alpha.status().Peers {
		sentByAlpha += p.DataTx
	}
	t.Logf("alpha uploaded %d bytes (%.2f copies); receivers exchanged %d bytes", sentByAlpha, float64(sentByAlpha)/size, fromPeers)
	if fromPeers == 0 || sentByAlpha >= 2*size {
		t.Fatalf("receivers did not share blocks: alpha sent %d, peers %d", sentByAlpha, fromPeers)
	}
	if el > sequential*6/10 && os.Getenv("CHATMESH_ITEST_RACE") == "" { // race builds are ~10x slower
		t.Fatalf("parallel fetch took %s, not under 60%% of %s", el, sequential)
	}
	_ = id

	// Acceptance 3: gamma gets a second file, alpha leaves, delta still gets it
	// (from gamma, through beta: both gamma and delta only dial out).
	src2 := filepath.Join(alpha.home, "user", "second.bin")
	makeFile(t, src2, 12<<20, 22)
	alpha.must("publish", src2)
	waitFor(t, 10*time.Second, "gamma sees second.bin", func() bool {
		return strings.Contains(gamma.must("ls"), "second.bin")
	})
	gamma.must("fetch", "second.bin", "--to", filepath.Join(gamma.home, "user", "got"))
	alpha.kill()
	waitFor(t, 10*time.Second, "alpha seen down", func() bool { return delta.state("alpha") == "down" })
	before := delta.status().peer("gamma").DataRx
	delta.must("fetch", "second.bin", "--to", filepath.Join(delta.home, "user", "got"))
	if fileSHA(t, src2) != fileSHA(t, filepath.Join(delta.home, "user", "got", "second.bin")) {
		t.Fatal("second.bin differs on delta")
	}
	if got := delta.status().peer("gamma").DataRx - before; got != 12<<20 {
		t.Fatalf("delta got %d bytes of second.bin from gamma, want all of it", got)
	}
}
