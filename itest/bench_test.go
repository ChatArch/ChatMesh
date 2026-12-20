package itest

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestBenchSend measures send throughput on loopback (direct and relayed).
// Opt-in: CHATMESH_BENCH=1 go test ./itest -run Bench -v
// CHATMESH_BENCH_FSYNC=0 turns off the final fsync of received files, to
// see what it costs (it is on by default).
func TestBenchSend(t *testing.T) {
	if os.Getenv("CHATMESH_BENCH") == "" {
		t.Skip("set CHATMESH_BENCH=1 to run")
	}
	c := cluster(t, 17950, func(name string, cfg map[string]any) {
		delete(cfg, "block_size")
		if os.Getenv("CHATMESH_BENCH_FSYNC") == "0" {
			cfg["fsync"] = false
		}
	})
	alpha, beta, gamma, delta := c[0], c[1], c[2], c[3]
	for _, tc := range []struct {
		from, to *node
		size     int64
	}{{alpha, beta, 2 << 30}, {gamma, delta, 1 << 30}} {
		src := filepath.Join(tc.from.home, "user", "bench.bin")
		makeFile(t, src, tc.size, 7)
		start := time.Now()
		tc.from.must("publish", src)
		t.Logf("hashing %d MiB (publish): %s", tc.size>>20, time.Since(start).Round(time.Millisecond))
		start = time.Now()
		tc.from.must("send", src, tc.to.name, "--to", filepath.Join(tc.to.home, "user", "in"))
		el := time.Since(start)
		t.Logf("%s -> %s (%s): %d MiB in %s = %.0f MiB/s", tc.from.name, tc.to.name, tc.to.state(tc.from.name),
			tc.size>>20, el.Round(time.Millisecond), float64(tc.size>>20)/el.Seconds())
		os.Remove(src)
		os.RemoveAll(filepath.Join(tc.to.home, "user", "in"))
	}
}
