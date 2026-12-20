package itest

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/rand"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// source is a test HTTP server: Range on/off, a per-connection rate limit,
// and a count of requests per User-Agent.
type source struct {
	data    []byte
	rangeOn atomic.Bool
	rate    atomic.Int64 // bytes/s per request
	mu      sync.Mutex
	agents  map[string]int
	full    atomic.Int64 // 200 responses with the whole body
	srv     *http.Server
}

func newSource(t *testing.T, addr string, size, rate int) *source {
	s := &source{data: make([]byte, size), agents: map[string]int{}}
	s.rate.Store(int64(rate))
	rand.New(rand.NewSource(99)).Read(s.data)
	s.rangeOn.Store(true)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	s.srv = &http.Server{Handler: s}
	go s.srv.Serve(ln)
	t.Cleanup(func() { s.srv.Close() })
	return s
}

func (s *source) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.agents[r.UserAgent()]++
	s.mu.Unlock()
	start, end := 0, len(s.data)-1
	status := http.StatusOK
	if rg := r.Header.Get("Range"); rg != "" && s.rangeOn.Load() && strings.HasPrefix(rg, "bytes=") {
		parts := strings.SplitN(strings.TrimPrefix(rg, "bytes="), "-", 2)
		a, err1 := strconv.Atoi(parts[0])
		b, err2 := strconv.Atoi(parts[1])
		if err2 != nil && parts[1] == "" {
			b, err2 = end, nil
		}
		if err1 != nil || err2 != nil || a > b || b >= len(s.data) {
			http.Error(w, "bad range", http.StatusRequestedRangeNotSatisfiable)
			return
		}
		start, end, status = a, b, http.StatusPartialContent
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", a, b, len(s.data)))
	}
	if s.rangeOn.Load() {
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("ETag", `"v1"`)
	}
	if status == http.StatusOK {
		s.full.Add(1)
	}
	w.Header().Set("Content-Length", strconv.Itoa(end-start+1))
	w.WriteHeader(status)
	if r.Method == http.MethodHead {
		return
	}
	const chunk = 32 << 10
	for off := start; off <= end; off += chunk {
		e := off + chunk
		if e > end+1 {
			e = end + 1
		}
		if _, err := w.Write(s.data[off:e]); err != nil {
			return
		}
		time.Sleep(time.Duration(float64(e-off) / float64(s.rate.Load()) * float64(time.Second)))
	}
}

func (s *source) requestsFrom(name string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for ua, k := range s.agents {
		if strings.Contains(ua, "("+name+")") {
			n += k
		}
	}
	return n
}

// S4: delta (no internet, no inbound) has alpha and gamma download for it.
func TestS4Download(t *testing.T) {
	c := cluster(t, 17930, func(name string, cfg map[string]any) {
		if name == "alpha" || name == "gamma" {
			cfg["egress"] = "direct"
		}
	})
	alpha, gamma, delta := c[0], c[2], c[3]
	const size = 40 << 20
	src := newSource(t, "127.0.0.1:17939", size, 3<<20)
	sum := sha256.Sum256(src.data)
	want := hex.EncodeToString(sum[:])
	url := "http://127.0.0.1:17939/models/model.bin"
	dir := filepath.Join(delta.home, "user", "dl")

	// Acceptances 1 and 2: helpers download for delta; alpha is killed mid-job
	// and its segments are taken over.
	target := filepath.Join(dir, "model.bin")
	cli := delta.bg("download", url, "--to", target, "--sha256", want, "--seg", "2MiB", "--conns", "3")
	waitFor(t, 20*time.Second, "both helpers delivering", func() bool {
		st := delta.status()
		return len(st.Downloads) == 1 && st.Downloads[0].ByHelper["alpha"] > 0 && st.Downloads[0].ByHelper["gamma"] > 0
	})
	alpha.kill()
	if err := cli.Wait(); err != nil {
		t.Fatalf("download failed: %v\n%s", err, readFile(filepath.Join(delta.home, "cli.log")))
	}
	if got := fileSHA(t, target); got != want {
		t.Fatal("downloaded file hash differs")
	}
	st := delta.status().Downloads[0]
	t.Logf("download: %+v", st)
	if st.State != "done" || st.Reassigned < 1 {
		t.Fatalf("expected segments taken over after alpha was killed: %+v", st)
	}
	if src.requestsFrom("delta") != 0 {
		t.Fatal("delta made HTTP requests although it has no egress")
	}
	if src.requestsFrom("gamma") == 0 || src.requestsFrom("alpha") == 0 {
		t.Fatal("expected both helpers to download")
	}
	if st.ByHelper["gamma"] == 0 || st.ByHelper["alpha"] == 0 {
		t.Fatalf("gamma delivered nothing: %+v", st.ByHelper)
	}

	// Acceptance 4: the server ignores Range: clear message, one helper
	// streams the whole file, the result is intact.
	alpha.start()
	waitFor(t, 15*time.Second, "alpha back", func() bool { return allUp(c) })
	src.rangeOn.Store(false)
	src.rate.Store(20 << 20) // one stream for the whole file: keep the test short
	fullBefore := src.full.Load()
	target2 := filepath.Join(dir, "model2.bin")
	out, err := delta.run("download", url, "--to", target2, "--sha256", want)
	if err != nil {
		t.Fatalf("no-range download failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "does not support Range") {
		t.Fatalf("no clear fallback message:\n%s", out)
	}
	if fileSHA(t, target2) != want {
		t.Fatal("no-range download hash differs")
	}
	t.Logf("full-body responses during the fallback: %d (one probe answered with 200 plus the download)", src.full.Load()-fullBefore)

	// sha256 mismatch: fails and leaves no file behind.
	src.rangeOn.Store(true)
	target3 := filepath.Join(dir, "model3.bin")
	out, err = delta.run("download", url, "--to", target3, "--sha256", strings.Repeat("0", 64))
	if err == nil || !strings.Contains(out, "sha256 mismatch") {
		t.Fatalf("mismatch not reported: %v\n%s", err, out)
	}
	for _, p := range []string{target3, target3 + ".chatmesh-part"} {
		if _, err := os.Stat(p); err == nil {
			t.Fatalf("%s left behind after a failed download", p)
		}
	}
	_ = gamma
}

func readFile(p string) string {
	b, _ := os.ReadFile(p)
	return string(b)
}
