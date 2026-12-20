package itest

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// S5: gamma and delta cannot connect to each other; traffic goes through alpha
// or beta, and when the relay in use dies the transfer moves to the other.
func TestS5RelayFailover(t *testing.T) {
	c := cluster(t, 17940, func(name string, cfg map[string]any) {
		if name == "gamma" {
			cfg["rate_limit"] = 8 << 20
		}
	})
	gamma, delta := c[2], c[3]
	const size = 40 << 20
	src := filepath.Join(gamma.home, "user", "weights.bin")
	makeFile(t, src, size, 51)
	inbox := filepath.Join(delta.home, "user", "inbox")
	cli := gamma.bg("send", src, "delta", "--to", inbox)

	var via string
	waitFor(t, 15*time.Second, "transfer running through a relay", func() bool {
		_, k := partsCount(t, delta)
		st := delta.state("gamma")
		if k >= 4 && strings.HasPrefix(st, "relay via ") {
			via = strings.TrimPrefix(st, "relay via ")
			return true
		}
		return false
	})
	relay := byName(c, via)
	if relay == nil || (via != "alpha" && via != "beta") {
		t.Fatalf("unexpected relay %q", via)
	}
	_, before := partsCount(t, delta)
	relay.kill()
	if err := cli.Wait(); err != nil {
		t.Fatalf("send failed after the relay %s died: %v\n%s", via, err, readFile(filepath.Join(gamma.home, "cli.log")))
	}
	if fileSHA(t, src) != fileSHA(t, filepath.Join(inbox, "weights.bin")) {
		t.Fatal("hash differs after relay failover")
	}
	other := "beta"
	if via == "beta" {
		other = "alpha"
	}
	if st := delta.state("gamma"); st != "relay via "+other {
		t.Fatalf("after failover delta sees gamma as %q, want relay via %s", st, other)
	}
	t.Logf("relay %s killed with %d of 40 blocks done; finished through %s", via, before, other)
	if got := delta.status().peer("gamma").DataRx; got < size || got > size+8<<20 {
		t.Fatalf("delta received %d payload bytes for a %d-byte file", got, size)
	}

	// upgrade: delta takes a published build and replaces its own binary file
	// (a private copy here, so the shared test binary stays untouched).
	name := "chatmesh-v9-" + runtime.GOOS + "-" + runtime.GOARCH
	pub := filepath.Join(gamma.home, "user", name)
	makeFile(t, pub, 3<<20, 52)
	gamma.must("publish", pub)
	waitFor(t, 10*time.Second, "delta sees the build", func() bool { return strings.Contains(delta.must("ls"), name) })
	mine := filepath.Join(delta.home, "bin", "chatmesh")
	os.MkdirAll(filepath.Dir(mine), 0o755)
	b, _ := os.ReadFile(bin)
	os.WriteFile(mine, b, 0o755)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, mine, "upgrade", "v9")
	cmd.Env = delta.env()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("upgrade: %v\n%s", err, out)
	}
	got, _ := os.ReadFile(mine)
	want, _ := os.ReadFile(pub)
	if !bytes.Equal(got, want) {
		t.Fatal("upgrade did not replace the binary with the published build")
	}
	if st, _ := os.Stat(mine); st.Mode().Perm()&0o100 == 0 {
		t.Fatal("upgraded binary is not executable")
	}
}
