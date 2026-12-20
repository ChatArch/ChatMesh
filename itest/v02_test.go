package itest

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ChatArch/ChatMesh/internal/mesh"
	"github.com/ChatArch/ChatMesh/internal/web"
)

// tcpProxy forwards from a listen address to a target; Close drops the
// listener and every forwarded connection (a link going away).
type tcpProxy struct {
	ln     net.Listener
	target string
	mu     sync.Mutex
	conns  map[net.Conn]bool
}

func startProxy(t *testing.T, listen, target string) *tcpProxy {
	t.Helper()
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		t.Fatalf("proxy on %s: %v", listen, err)
	}
	p := &tcpProxy{ln: ln, target: target, conns: map[net.Conn]bool{}}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go p.serve(c)
		}
	}()
	t.Cleanup(p.Close)
	return p
}

func (p *tcpProxy) serve(c net.Conn) {
	u, err := net.Dial("tcp", p.target)
	if err != nil {
		c.Close()
		return
	}
	p.mu.Lock()
	p.conns[c], p.conns[u] = true, true
	p.mu.Unlock()
	go func() { io.Copy(u, c); u.Close(); c.Close() }()
	io.Copy(c, u)
	c.Close()
	u.Close()
}

func (p *tcpProxy) Close() {
	p.ln.Close()
	p.mu.Lock()
	for c := range p.conns {
		c.Close()
	}
	p.conns = map[net.Conn]bool{}
	p.mu.Unlock()
}

func (n *node) peer(of string) mesh.PeerInfo {
	for _, p := range n.peers() {
		if p.Name == of {
			return p
		}
	}
	return mesh.PeerInfo{}
}

// A: beta is reachable on two networks: 127.0.0.1 (faked 1000 Mb/s) and,
// through a forwarder, 127.1.0.1 (faked 10000 Mb/s). alpha must pick the
// fast one, fall back when it goes away, and return when it is back.
func TestPathSelection(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("needs 127.1.0.1 on the loopback interface (Linux)")
	}
	t.Setenv(mesh.TestSpeedEnv, "127.0.0.0/8=1000,127.1.0.0/16=10000")
	const base = 17960
	fast := fmt.Sprintf("127.1.0.1:%d", base+5)
	betaAddr := fmt.Sprintf("127.0.0.1:%d", base+1)
	px := startProxy(t, fast, betaAddr)
	c := cluster(t, base, func(name string, cfg map[string]any) {
		switch name {
		case "beta":
			cfg["advertise"] = []string{betaAddr, fast}
		case "alpha":
			cfg["path_retry_ms"] = 1000
		}
	})
	alpha, beta := c[0], c[1]
	waitFor(t, 15*time.Second, "alpha uses the 10000 Mb/s path to beta", func() bool {
		p := alpha.peer("beta")
		return p.PathAddr == "127.1.0.1" && p.PathSpeed == 10000
	})
	p := alpha.peer("beta")
	if !strings.HasPrefix(p.Path, "direct 127.1.0.1 (10000 Mb/s)") {
		t.Fatalf("path column: %q", p.Path)
	}
	if out := alpha.must("peers"); !strings.Contains(out, "direct 127.1.0.1 (10000 Mb/s)") {
		t.Fatalf("peers table:\n%s", out)
	}
	// beta's advertised addresses carry the networks and speeds
	var speeds []int
	for _, a := range p.Addrs {
		speeds = append(speeds, a.Speed)
	}
	if len(p.Addrs) != 2 || speeds[0]+speeds[1] != 11000 {
		t.Fatalf("beta's address records: %+v", p.Addrs)
	}

	px.Close()
	waitFor(t, 10*time.Second, "alpha falls back to 127.0.0.1", func() bool {
		p := alpha.peer("beta")
		return p.PathAddr == "127.0.0.1" && p.PathSpeed == 1000 && strings.HasPrefix(p.State, "direct")
	})
	src := filepath.Join(alpha.home, "user", "after-fallback.bin")
	makeFile(t, src, 3<<20, 61)
	dst := filepath.Join(beta.home, "user", "in")
	alpha.must("send", src, "beta", "--to", dst)
	if fileSHA(t, src) != fileSHA(t, filepath.Join(dst, "after-fallback.bin")) {
		t.Fatal("send after the fallback: hash differs")
	}

	startProxy(t, fast, betaAddr)
	waitFor(t, 15*time.Second, "alpha moves back to the fast path", func() bool {
		return alpha.peer("beta").PathAddr == "127.1.0.1"
	})
}

// B5: a node killed with SIGKILL is marked down by the others within 10 s at
// the default gossip interval (5 s).
func TestFastDown(t *testing.T) {
	c := cluster(t, 17970, func(name string, cfg map[string]any) { delete(cfg, "gossip_ms") })
	alpha, beta, gamma, delta := c[0], c[1], c[2], c[3]
	for _, victim := range []*node{beta, gamma} { // beta accepts connections, gamma only dials out
		others := []*node{}
		for _, n := range []*node{alpha, beta, gamma, delta} {
			if n != victim && n.cmd != nil {
				others = append(others, n)
			}
		}
		victim.kill()
		start := time.Now()
		waitFor(t, 10*time.Second, victim.name+" marked down everywhere", func() bool {
			for _, o := range others {
				if o.state(victim.name) != "down" {
					return false
				}
			}
			return true
		})
		t.Logf("%s (killed -9) marked down by all others after %s", victim.name, time.Since(start).Round(100*time.Millisecond))
	}
}

// B6: a fetch with no reachable holder and no progress gives up after
// --timeout, keeps its blocks, and a later fetch resumes from them.
func TestStallTimeout(t *testing.T) {
	c := cluster(t, 17980, func(name string, cfg map[string]any) {
		if name == "alpha" {
			cfg["rate_limit"] = 4 << 20
		}
	})
	alpha, delta := c[0], c[3]
	const n = 24
	src := filepath.Join(alpha.home, "user", "stall.bin")
	makeFile(t, src, n<<20, 71)
	alpha.must("publish", src)
	waitFor(t, 10*time.Second, "delta sees stall.bin", func() bool { return strings.Contains(delta.must("ls"), "stall.bin") })
	dst := filepath.Join(delta.home, "user", "got")
	cli := delta.bg("fetch", "stall.bin", "--to", dst, "--timeout", "3s")
	waitFor(t, 20*time.Second, "delta has some blocks", func() bool {
		_, k := partsCount(t, delta)
		return k >= 3
	})
	alpha.kill()
	killed := time.Now()
	errc := make(chan error, 1)
	go func() { errc <- cli.Wait() }()
	select {
	case err := <-errc:
		if err == nil {
			t.Fatal("fetch succeeded although the only holder was killed")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("fetch did not give up")
	}
	el := time.Since(killed)
	out := readFile(filepath.Join(delta.home, "cli.log"))
	if !strings.Contains(out, "no holder of stall.bin has been reachable for 3s") || !strings.Contains(out, "fetch again to resume") {
		t.Fatalf("unclear stall error:\n%s", out)
	}
	_, kept := partsCount(t, delta)
	if kept <= 0 || kept >= n {
		t.Fatalf("after giving up the bitmap has %d of %d blocks", kept, n)
	}
	if jobs, _ := filepath.Glob(filepath.Join(delta.home, "jobs", "fetch-*")); len(jobs) != 0 {
		t.Fatalf("a given-up fetch would resume on restart: %v", jobs)
	}
	t.Logf("fetch gave up %s after the holder died, keeping %d of %d blocks", el.Round(100*time.Millisecond), kept, n)

	alpha.start()
	waitFor(t, 15*time.Second, "alpha back", func() bool { return allUp(c) })
	before := delta.status().peer("alpha").DataRx
	delta.must("fetch", "stall.bin", "--to", dst)
	if fileSHA(t, src) != fileSHA(t, filepath.Join(dst, "stall.bin")) {
		t.Fatal("resumed fetch: hash differs")
	}
	if got, want := delta.status().peer("alpha").DataRx-before, int64(n-kept)<<20; got != want {
		t.Fatalf("resumed fetch moved %d bytes, want only the %d missing blocks (%d bytes)", got, n-kept, want)
	}
}

// C: the status page of alpha shows all four members and the connection
// matrix built from every node's signed record.
func TestStatusPage(t *testing.T) {
	webAddr := "127.0.0.1:17995"
	c := cluster(t, 17990, func(name string, cfg map[string]any) {
		if name == "alpha" {
			cfg["web"] = webAddr
		}
	})
	beta := c[1]
	getStatus := func(addr string) web.Status {
		t.Helper()
		resp, err := http.Get("http://" + addr + "/api/status")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var st web.Status
		if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
			t.Fatal(err)
		}
		return st
	}
	cell := func(st web.Status, from, to string) web.Cell {
		ids := map[string]string{}
		for _, n := range st.Matrix.Nodes {
			ids[n.Name] = n.ID
		}
		for _, r := range st.Matrix.Rows {
			if r.Name != from {
				continue
			}
			for _, c := range r.Cells {
				if c.Peer == ids[to] {
					return c
				}
			}
		}
		return web.Cell{Kind: "missing"}
	}
	var st web.Status
	waitFor(t, 15*time.Second, "a complete matrix", func() bool {
		st = getStatus(webAddr)
		if len(st.Matrix.Rows) != 4 || st.Network.Online != 4 {
			return false
		}
		for _, a := range names {
			for _, b := range names {
				k := cell(st, a, b).Kind
				switch {
				case a == b && k != "self":
					return false
				case (a == "gamma" && b == "delta") || (a == "delta" && b == "gamma"):
					if k != "relay" {
						return false
					}
				case a != b && k != "direct":
					return false
				}
			}
		}
		return true
	})
	if st.Network.Members != 4 || st.Network.Root != "alpha" || st.Network.Self != "alpha" || len(st.Members) != 4 {
		t.Fatalf("overview: %+v", st.Network)
	}
	if v := cell(st, "gamma", "delta").Via; v != "alpha" && v != "beta" {
		t.Fatalf("gamma->delta relay via %q", v)
	}
	if c := cell(st, "alpha", "beta"); c.Addr != "127.0.0.1" {
		t.Fatalf("alpha->beta cell: %+v", c)
	}
	for _, r := range st.Matrix.Rows {
		if r.Stale || r.AgeS < 0 {
			t.Fatalf("row %s: stale=%v age=%v", r.Name, r.Stale, r.AgeS)
		}
	}
	resp, err := http.Get("http://" + webAddr + "/")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /: %v %v", err, resp)
	}
	resp.Body.Close()
	resp, err = http.Post("http://"+webAddr+"/api/status", "application/json", strings.NewReader("{}"))
	if err != nil || resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST accepted: %v %v", err, resp)
	}
	resp.Body.Close()

	// `chatmesh web` serves the same page from a separate process
	beta.bg("web", "--listen", "127.0.0.1:17996")
	waitFor(t, 10*time.Second, "chatmesh web answers", func() bool {
		resp, err := http.Get("http://127.0.0.1:17996/healthz")
		if err != nil {
			return false
		}
		resp.Body.Close()
		return resp.StatusCode == 200
	})
	if st := getStatus("127.0.0.1:17996"); st.Network.Self != "beta" || len(st.Matrix.Rows) != 4 {
		t.Fatalf("chatmesh web: %+v", st.Network)
	}
}

func privateBinary(t *testing.T, n *node) string {
	t.Helper()
	mine := filepath.Join(n.home, "bin", "chatmesh")
	os.MkdirAll(filepath.Dir(mine), 0o755)
	b, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mine, b, 0o755); err != nil {
		t.Fatal(err)
	}
	return mine
}

func runBin(t *testing.T, n *node, exe string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command(exe, args...)
	cmd.Env = n.env()
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func sha(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// B1, B2, D4: upgrades choose by semantic version, the publisher upgrades
// from its own copy, --restart restarts the node, and --from-github pulls a
// release through a download job from a release directory (release_url).
func TestUpgrade(t *testing.T) {
	plat := runtime.GOOS + "-" + runtime.GOARCH
	relDir := t.TempDir()
	srv := httptest.NewServer(http.FileServer(http.Dir(relDir)))
	defer srv.Close()
	c := cluster(t, 18000, func(name string, cfg map[string]any) {
		if name == "alpha" {
			cfg["egress"] = "direct"
			cfg["release_url"] = srv.URL
		}
	})
	alpha, beta, gamma, delta := c[0], c[1], c[2], c[3]

	// two builds published; v9.1.0 first, so "newest published" would pick v9.0.0
	for _, v := range []string{"v9.1.0", "v9.0.0"} {
		p := filepath.Join(gamma.home, "user", "chatmesh-"+v+"-"+plat)
		makeFile(t, p, 2<<20, int64(len(v)))
		gamma.must("publish", p)
		time.Sleep(1100 * time.Millisecond) // distinct creation seconds
	}
	waitFor(t, 10*time.Second, "delta sees both builds", func() bool {
		out := delta.must("ls")
		return strings.Contains(out, "chatmesh-v9.0.0-"+plat) && strings.Contains(out, "chatmesh-v9.1.0-"+plat)
	})
	mine := privateBinary(t, delta)
	if out, err := runBin(t, delta, mine, "upgrade"); err != nil || !strings.Contains(out, "chatmesh-v9.1.0-"+plat) {
		t.Fatalf("upgrade without a version: %v\n%s", err, out)
	}
	got, _ := os.ReadFile(mine)
	want, _ := os.ReadFile(filepath.Join(gamma.home, "user", "chatmesh-v9.1.0-"+plat))
	if sha(got) != sha(want) {
		t.Fatal("upgrade did not pick the highest version")
	}

	// B1: the publisher itself upgrades from the copy it holds
	gmine := privateBinary(t, gamma)
	out, err := runBin(t, gamma, gmine, "upgrade", "v9.0.0")
	if err != nil || !strings.Contains(out, "already holds") {
		t.Fatalf("publisher upgrade: %v\n%s", err, out)
	}
	got, _ = os.ReadFile(gmine)
	want, _ = os.ReadFile(filepath.Join(gamma.home, "user", "chatmesh-v9.0.0-"+plat))
	if sha(got) != sha(want) {
		t.Fatal("publisher upgrade did not install its own copy")
	}

	// B2: --restart with a working build (the test binary published as v9.2.0)
	real := filepath.Join(beta.home, "user", "chatmesh-v9.2.0-"+plat)
	b, _ := os.ReadFile(bin)
	os.WriteFile(real, b, 0o755)
	beta.must("publish", real)
	waitFor(t, 10*time.Second, "delta sees v9.2.0", func() bool { return strings.Contains(delta.must("ls"), "chatmesh-v9.2.0") })
	mine = privateBinary(t, delta) // the v9.1.0 blob above cannot run
	var before struct {
		Pid int `json:"pid"`
	}
	json.Unmarshal([]byte(delta.must("status", "--json")), &before)
	t.Cleanup(func() { delta.run("down") }) // the restarted node is not a child of the test
	out, err = runBin(t, delta, mine, "upgrade", "--restart")
	if err != nil || !strings.Contains(out, "runs chatmesh") {
		t.Fatalf("upgrade --restart: %v\n%s", err, out)
	}
	select {
	case <-delta.done:
		delta.cmd = nil
	case <-time.After(10 * time.Second):
		t.Fatal("the old delta process is still running")
	}
	var after struct {
		Pid int `json:"pid"`
	}
	json.Unmarshal([]byte(delta.must("status", "--json")), &after)
	if after.Pid == 0 || after.Pid == before.Pid {
		t.Fatalf("pid %d -> %d", before.Pid, after.Pid)
	}
	got, _ = os.ReadFile(mine)
	if sha(got) != sha(b) {
		t.Fatal("--restart did not install v9.2.0")
	}
	waitFor(t, 15*time.Second, "restarted delta is back in the network", func() bool {
		return alpha.state("delta") != "down" && beta.state("delta") != "down"
	})

	// D4: --from-github (here a release directory) with all platforms
	var sums strings.Builder
	for i, pl := range []string{"linux-amd64", "linux-arm64", "darwin-amd64", "darwin-arm64"} {
		name := "chatmesh-v9.3.0-" + pl
		data := make([]byte, 1<<20+i)
		for k := range data {
			data[k] = byte(k*7 + i)
		}
		os.WriteFile(filepath.Join(relDir, name), data, 0o644)
		fmt.Fprintf(&sums, "%s  %s\n", sha(data), name)
	}
	os.WriteFile(filepath.Join(relDir, "SHA256SUMS"), []byte(sums.String()), 0o644)
	amine := privateBinary(t, alpha)
	out, err = runBin(t, alpha, amine, "upgrade", "--from-github", "--all-platforms")
	if err != nil {
		t.Fatalf("upgrade --from-github: %v\n%s", err, out)
	}
	got, _ = os.ReadFile(amine)
	want, _ = os.ReadFile(filepath.Join(relDir, "chatmesh-v9.3.0-"+plat))
	if sha(got) != sha(want) {
		t.Fatalf("--from-github did not install the release build:\n%s", out)
	}
	waitFor(t, 10*time.Second, "beta sees all four v9.3.0 builds", func() bool {
		ls := beta.must("ls")
		for _, pl := range []string{"linux-amd64", "linux-arm64", "darwin-amd64", "darwin-arm64"} {
			if !strings.Contains(ls, "chatmesh-v9.3.0-"+pl) {
				return false
			}
		}
		return true
	})
}

// D3: install.sh installs from a plain HTTP directory (CHATMESH_BASE_URL),
// checks SHA256SUMS and refuses a mismatch.
func TestInstallScript(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	osName := runtime.GOOS
	arch := runtime.GOARCH
	dir := t.TempDir()
	b, _ := os.ReadFile(bin)
	name := "chatmesh-v0.2.0-" + osName + "-" + arch
	os.WriteFile(filepath.Join(dir, name), b, 0o644)
	os.WriteFile(filepath.Join(dir, "SHA256SUMS"), []byte(sha(b)+"  "+name+"\n"), 0o644)
	srv := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer srv.Close()
	script, _ := filepath.Abs(filepath.Join("..", "install.sh"))
	run := func(binDir string, extra ...string) (string, error) {
		cmd := exec.Command("sh", script)
		cmd.Env = append(os.Environ(), "CHATMESH_BASE_URL="+srv.URL, "CHATMESH_BIN_DIR="+binDir)
		cmd.Env = append(cmd.Env, extra...)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	binDir := filepath.Join(t.TempDir(), "bin")
	out, err := run(binDir)
	if err != nil {
		t.Fatalf("install.sh: %v\n%s", err, out)
	}
	got, err := os.ReadFile(filepath.Join(binDir, "chatmesh"))
	if err != nil || sha(got) != sha(b) {
		t.Fatalf("installed binary differs: %v\n%s", err, out)
	}
	if st, _ := os.Stat(filepath.Join(binDir, "chatmesh")); st.Mode().Perm()&0o111 == 0 {
		t.Fatal("not executable")
	}
	if !strings.Contains(out, "chatmesh ") || !strings.Contains(out, "PATH") {
		t.Fatalf("no version or PATH hint:\n%s", out)
	}
	// a damaged download is refused and nothing is installed
	os.WriteFile(filepath.Join(dir, "SHA256SUMS"), []byte(strings.Repeat("0", 64)+"  "+name+"\n"), 0o644)
	bad := filepath.Join(t.TempDir(), "bin")
	if out, err := run(bad, "CHATMESH_VERSION=v0.2.0"); err == nil || !strings.Contains(strings.ToLower(out), "checksum") {
		t.Fatalf("checksum mismatch accepted: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(bad, "chatmesh")); err == nil {
		t.Fatal("a binary was installed despite the mismatch")
	}
	if left, _ := filepath.Glob(filepath.Join(bad, "*")); len(left) != 0 {
		t.Fatalf("leftovers: %v", left)
	}
}
