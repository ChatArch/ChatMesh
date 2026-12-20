// Package itest runs real chatmesh processes on localhost: four nodes in a
// typical shape — alpha and beta accept connections, gamma and delta have
// no_inbound (they only dial out), so gamma<->delta must go through a relay.
package itest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ChatArch/ChatMesh/internal/job"
	"github.com/ChatArch/ChatMesh/internal/mesh"
	"github.com/ChatArch/ChatMesh/internal/transfer"
)

var bin string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "chatmesh-itest-bin-")
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	bin = filepath.Join(dir, "chatmesh")
	gobin := filepath.Join(runtime.GOROOT(), "bin", "go")
	args := []string{"build", "-o", bin}
	if os.Getenv("CHATMESH_ITEST_RACE") != "" { // build the nodes with the race detector
		args = append(args, "-race")
	}
	out, err := exec.Command(gobin, append(args, "github.com/ChatArch/ChatMesh/cmd/chatmesh")...).CombinedOutput()
	if err != nil {
		fmt.Printf("building chatmesh: %v\n%s", err, out)
		os.Exit(1)
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

type node struct {
	t    *testing.T
	name string
	home string
	port int // 0: no_inbound
	cmd  *exec.Cmd
	done chan struct{}
}

func (n *node) env() []string {
	return append(os.Environ(), "CHATMESH_HOME="+n.home, "HOME="+filepath.Join(n.home, "user"))
}

// run executes a CLI command against this node.
func (n *node) run(args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = n.env()
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (n *node) must(args ...string) string {
	n.t.Helper()
	out, err := n.run(args...)
	if err != nil {
		n.t.Fatalf("%s: chatmesh %s: %v\n%s", n.name, strings.Join(args, " "), err, out)
	}
	return out
}

// bg starts a CLI command in the background.
func (n *node) bg(args ...string) *exec.Cmd {
	cmd := exec.Command(bin, args...)
	cmd.Env = n.env()
	f, _ := os.OpenFile(filepath.Join(n.home, "cli.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	cmd.Stdout, cmd.Stderr = f, f
	if err := cmd.Start(); err != nil {
		n.t.Fatal(err)
	}
	n.t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait(); f.Close() })
	return cmd
}

func (n *node) start() {
	n.t.Helper()
	f, err := os.OpenFile(filepath.Join(n.home, "node.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		n.t.Fatal(err)
	}
	cmd := exec.Command(bin, "up")
	cmd.Env = n.env()
	cmd.Stdout, cmd.Stderr = f, f
	if err := cmd.Start(); err != nil {
		n.t.Fatal(err)
	}
	n.cmd = cmd
	n.done = make(chan struct{})
	go func() { cmd.Wait(); f.Close(); close(n.done) }()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := n.run("status"); err == nil {
			return
		}
		select {
		case <-n.done:
			n.t.Fatalf("%s exited at start:\n%s", n.name, n.log())
		case <-time.After(50 * time.Millisecond):
		}
	}
	n.t.Fatalf("%s did not come up:\n%s", n.name, n.log())
}

func (n *node) kill() {
	if n.cmd == nil {
		return
	}
	n.cmd.Process.Kill()
	<-n.done
	n.cmd = nil
}

func (n *node) log() string {
	b, _ := os.ReadFile(filepath.Join(n.home, "node.log"))
	if len(b) > 6000 {
		b = b[len(b)-6000:]
	}
	return string(b)
}

func (n *node) editConfig(f func(map[string]any)) {
	n.t.Helper()
	p := filepath.Join(n.home, "config.json")
	b, err := os.ReadFile(p)
	if err != nil {
		n.t.Fatal(err)
	}
	var m map[string]any
	json.Unmarshal(b, &m)
	f(m)
	b, _ = json.MarshalIndent(m, "", "  ")
	if err := os.WriteFile(p, b, 0o600); err != nil {
		n.t.Fatal(err)
	}
}

func (n *node) peers() []mesh.PeerInfo {
	n.t.Helper()
	var out []mesh.PeerInfo
	if err := json.Unmarshal([]byte(n.must("peers", "--json")), &out); err != nil {
		n.t.Fatal(err)
	}
	return out
}

func (n *node) state(of string) string {
	for _, p := range n.peers() {
		if p.Name == of {
			return p.State
		}
	}
	return "unknown"
}

type statusView struct {
	Transfers []transfer.FetchStatus `json:"transfers"`
	Downloads []job.Status           `json:"downloads"`
	Peers     []mesh.StatsView       `json:"peers"`
	Relay     map[string]int64       `json:"relay"`
}

func (n *node) status() statusView {
	n.t.Helper()
	var st statusView
	if err := json.Unmarshal([]byte(n.must("status", "--json")), &st); err != nil {
		n.t.Fatal(err)
	}
	return st
}

func (st statusView) peer(name string) mesh.StatsView {
	for _, p := range st.Peers {
		if p.Name == name {
			return p
		}
	}
	return mesh.StatsView{Name: name}
}

func (st statusView) transfer(id string) *transfer.FetchStatus {
	for i := range st.Transfers {
		if st.Transfers[i].ID == id {
			return &st.Transfers[i]
		}
	}
	return nil
}

var names = []string{"alpha", "beta", "gamma", "delta"}

// cluster builds the 4-node network. tweak may edit each node's config.
func cluster(t *testing.T, basePort int, tweak func(name string, cfg map[string]any)) []*node {
	t.Helper()
	base := t.TempDir()
	nodes := make([]*node, 4)
	for i, nm := range names {
		n := &node{t: t, name: nm, home: filepath.Join(base, nm)}
		if i < 2 {
			n.port = basePort + i
		}
		os.MkdirAll(filepath.Join(n.home, "user"), 0o755)
		nodes[i] = n
	}
	t.Cleanup(func() {
		for _, n := range nodes {
			n.kill()
		}
		for _, n := range nodes {
			if b, _ := os.ReadFile(filepath.Join(n.home, "node.log")); strings.Contains(string(b), "DATA RACE") {
				t.Errorf("data race in %s:\n%s", n.name, b)
			}
		}
		if t.Failed() {
			for _, n := range nodes {
				t.Logf("---- %s node.log ----\n%s", n.name, n.log())
			}
		}
	})
	configure := func(n *node) {
		n.editConfig(func(c map[string]any) {
			c["gossip_ms"] = 300
			c["lease_ms"] = 1500
			c["block_size"] = 1 << 20
			c["egress"] = "none"
			if tweak != nil {
				tweak(n.name, c)
			}
		})
	}
	joinArgs := func(n *node) []string {
		if n.port == 0 {
			return []string{"--name", n.name, "--no-inbound"}
		}
		return []string{"--name", n.name, "--listen", fmt.Sprintf("127.0.0.1:%d", n.port)}
	}
	nodes[0].must(append([]string{"init"}, joinArgs(nodes[0])...)...)
	configure(nodes[0])
	nodes[0].start()
	issuer := []int{0, 0, 1, 0} // gamma is invited by beta: any member can invite
	for i := 1; i < 4; i++ {
		inv := strings.TrimSpace(nodes[issuer[i]].must("invite"))
		nodes[i].must(append([]string{"join", inv}, joinArgs(nodes[i])...)...)
		configure(nodes[i])
		nodes[i].start()
	}
	waitFor(t, 40*time.Second, "all members see each other", func() bool { return allUp(nodes) })
	return nodes
}

func allUp(nodes []*node) bool {
	for _, n := range nodes {
		if n.cmd == nil {
			continue
		}
		ps := n.peers()
		seen := 0
		for _, p := range ps {
			if p.Self {
				continue
			}
			for _, o := range nodes {
				if o.name == p.Name && o.cmd != nil {
					if p.State == "down" {
						return false
					}
					seen++
				}
			}
		}
		want := 0
		for _, o := range nodes {
			if o.cmd != nil && o != n {
				want++
			}
		}
		if seen != want {
			return false
		}
	}
	return true
}

func waitFor(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", what)
}

func makeFile(t *testing.T, p string, size int64, seed int64) {
	t.Helper()
	os.MkdirAll(filepath.Dir(p), 0o755)
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := io.CopyN(f, rand.New(rand.NewSource(seed)), size); err != nil {
		t.Fatal(err)
	}
}

func fileSHA(t *testing.T, p string) string {
	t.Helper()
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	h := sha256.New()
	io.Copy(h, f)
	return hex.EncodeToString(h.Sum(nil))
}

// treeSHA hashes every regular file under dir, keyed by relative path.
func treeSHA(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err == nil && info.Mode().IsRegular() {
			rel, _ := filepath.Rel(dir, p)
			out[rel] = fileSHA(t, p)
		}
		return nil
	})
	return out
}

func sameTree(t *testing.T, a, b string) {
	t.Helper()
	ha, hb := treeSHA(t, a), treeSHA(t, b)
	if len(ha) == 0 || len(ha) != len(hb) {
		t.Fatalf("file count differs: %d vs %d", len(ha), len(hb))
	}
	for k, v := range ha {
		if hb[k] != v {
			t.Fatalf("%s differs between %s and %s", k, a, b)
		}
	}
}

// partsCount reads the single in-progress bitmap of a node.
func partsCount(t *testing.T, n *node) (id string, count int) {
	t.Helper()
	files, _ := filepath.Glob(filepath.Join(n.home, "parts", "*.json"))
	if len(files) != 1 {
		return "", -1
	}
	var pf struct {
		Done []byte `json:"done"`
	}
	b, err := os.ReadFile(files[0])
	if err != nil || json.Unmarshal(b, &pf) != nil {
		return "", -1
	}
	for _, x := range pf.Done {
		for ; x != 0; x &= x - 1 {
			count++
		}
	}
	return strings.TrimSuffix(filepath.Base(files[0]), ".json"), count
}

func byName(nodes []*node, name string) *node {
	for _, n := range nodes {
		if n.name == name {
			return n
		}
	}
	return nil
}
