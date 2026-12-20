// Package cli is the chatmesh command line: offline commands (init, invite,
// join), the daemon (up), and thin clients of the daemon's control socket.
package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/ChatArch/ChatMesh/internal/job"
	"github.com/ChatArch/ChatMesh/internal/mesh"
	"github.com/ChatArch/ChatMesh/internal/transfer"
)

// Version is set at build time with -ldflags "-X .../internal/cli.Version=...".
var Version = "dev"

const usage = `chatmesh — peer file tool for a few intranet machines

  chatmesh init [--name N] [--listen ADDR] [--advertise A,B] [--no-inbound]
  chatmesh invite [--ttl 1h]
  chatmesh join <invite> [--name N] [--listen ADDR] [--advertise A,B] [--no-inbound]
  chatmesh up [-d]                 run the node (-d: in the background, log to node.log)
  chatmesh down                    stop the node
  chatmesh service install|uninstall|status
                                   start the node at boot (systemd user unit / launch agent)
  chatmesh peers [--json]
  chatmesh send <path> <peer> [--to DIR] [--timeout 10m]
  chatmesh publish <path>
  chatmesh ls [--json]
  chatmesh fetch <name|id> [--to DIR] [--timeout 10m]
  chatmesh download <url> [--to PATH] [--sha256 HEX] [--seg 16MiB] [--conns 4]
  chatmesh status [--json]
  chatmesh web [--listen 127.0.0.1:17950]
                                   read-only status page (also: "web" in config.json)
  chatmesh cancel <id>
  chatmesh revoke <name|id>        (root node only)
  chatmesh upgrade [version] [--restart]
  chatmesh upgrade --from-github [version] [--all-platforms] [--restart]
  chatmesh version

State lives in $CHATMESH_HOME (default ~/.chatmesh).
`

// Main runs the command line and returns the exit code.
func Main(args []string) int {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usage)
		return 2
	}
	p := mesh.Paths{Home: mesh.DefaultHome()}
	cmd, rest := args[0], args[1:]
	cmds := map[string]func(mesh.Paths, []string) error{
		"init": cmdInit, "invite": cmdInvite, "join": cmdJoin, "up": cmdUp, "down": cmdDown,
		"peers": cmdPeers, "send": cmdSend, "publish": cmdPublish, "ls": cmdLs, "fetch": cmdFetch,
		"download": cmdDownload, "status": cmdStatus, "cancel": cmdCancel, "revoke": cmdRevoke,
		"upgrade": cmdUpgrade, "version": cmdVersion, "service": cmdService, "web": cmdWeb,
	}
	if cmd == "help" || cmd == "-h" || cmd == "--help" {
		fmt.Print(usage)
		return 0
	}
	f := cmds[cmd]
	if f == nil {
		fmt.Fprintf(os.Stderr, "chatmesh: unknown command %q\n\n%s", cmd, usage)
		return 2
	}
	if err := f(p, rest); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 2
		}
		fmt.Fprintln(os.Stderr, "chatmesh: "+err.Error())
		return 1
	}
	return 0
}

// parse handles flags placed before, between or after positional arguments.
func parse(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		args = fs.Args()
		if len(args) == 0 {
			return pos, nil
		}
		if args[0] == "--" {
			return append(pos, args[1:]...), nil
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
}

func flags(name string) *flag.FlagSet {
	fs := flag.NewFlagSet("chatmesh "+name, flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	return fs
}

func need(pos []string, n int, what string) error {
	if len(pos) != n {
		return fmt.Errorf("usage: chatmesh %s", what)
	}
	return nil
}

func splitList(s string) []string {
	var out []string
	for _, x := range strings.Split(s, ",") {
		if x = strings.TrimSpace(x); x != "" {
			out = append(out, x)
		}
	}
	return out
}

func defaultName() string {
	h, _ := os.Hostname()
	if i := strings.IndexByte(h, '.'); i > 0 {
		h = h[:i]
	}
	if h == "" {
		h = "node"
	}
	return h
}

func nodeFlags(fs *flag.FlagSet) (name, listen, advertise *string, noInbound *bool) {
	name = fs.String("name", defaultName(), "node name")
	listen = fs.String("listen", "", fmt.Sprintf("listen address (default :%d)", mesh.DefaultPort))
	advertise = fs.String("advertise", "", "addresses others should dial, comma separated (default: all interface addresses)")
	noInbound = fs.Bool("no-inbound", false, "do not listen; only dial out")
	return
}

func cmdInit(p mesh.Paths, args []string) error {
	fs := flags("init")
	name, listen, adv, noIn := nodeFlags(fs)
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if err := need(pos, 0, "init [--name N] [--listen ADDR]"); err != nil {
		return err
	}
	id, err := mesh.Init(p, *name, *listen, splitList(*adv), *noIn)
	if err != nil {
		return err
	}
	fmt.Printf("created a new network; this node is %s (%s), state in %s\n", *name, id, p.Home)
	fmt.Println("next: `chatmesh up -d`, then `chatmesh invite` for each other machine")
	return nil
}

func cmdInvite(p mesh.Paths, args []string) error {
	fs := flags("invite")
	ttl := fs.Duration("ttl", time.Hour, "how long the invite stays valid")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if err := need(pos, 0, "invite [--ttl 1h]"); err != nil {
		return err
	}
	inv, err := mesh.CreateInvite(p, *ttl)
	if err != nil {
		return err
	}
	fmt.Println(inv)
	return nil
}

func cmdJoin(p mesh.Paths, args []string) error {
	fs := flags("join")
	name, listen, adv, noIn := nodeFlags(fs)
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if err := need(pos, 1, "join <invite> [--name N]"); err != nil {
		return err
	}
	issuer, err := mesh.Join(context.Background(), p, pos[0], *name, *listen, splitList(*adv), *noIn, Version)
	if err != nil {
		return err
	}
	fmt.Printf("joined the network through %s as %s; start the node with `chatmesh up -d`\n", issuer, *name)
	return nil
}

func cmdUp(p mesh.Paths, args []string) error {
	fs := flags("up")
	bg := fs.Bool("d", false, "run in the background")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if err := need(pos, 0, "up [-d]"); err != nil {
		return err
	}
	if _, err := mesh.LoadConfig(p); err != nil {
		return err
	}
	if !*bg {
		return runDaemon(p)
	}
	if _, err := call(p, ctlReq{Cmd: "ping"}, nil); err == nil {
		return errors.New("the node is already running")
	}
	if ok, hint := installedServiceFor(p.Home); ok {
		return fmt.Errorf("a service is installed for this node; start it with `%s` (or remove it: chatmesh service uninstall)", hint)
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	logf, err := os.OpenFile(p.Log(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer logf.Close()
	cmd := exec.Command(exe, "up")
	cmd.Env = append(envWithout(serviceEnv), "CHATMESH_HOME="+p.Home)
	cmd.Stdout, cmd.Stderr = logf, logf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	deadline := time.After(15 * time.Second)
	for {
		select {
		case err := <-exited:
			return fmt.Errorf("the node exited at once (%v); last lines of %s:\n%s", err, p.Log(), tail(p.Log(), 5))
		case <-deadline:
			return fmt.Errorf("the node did not come up within 15s; see %s", p.Log())
		case <-time.After(100 * time.Millisecond):
		}
		if _, err := call(p, ctlReq{Cmd: "ping"}, nil); err == nil {
			fmt.Printf("node is up (pid %d); log: %s\n", cmd.Process.Pid, p.Log())
			return nil
		}
	}
}

func tail(file string, n int) string {
	b, err := os.ReadFile(file)
	if err != nil {
		return ""
	}
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

func cmdDown(p mesh.Paths, args []string) error {
	if _, err := call(p, ctlReq{Cmd: "down"}, nil); err != nil {
		return err
	}
	for i := 0; i < 100; i++ {
		if _, err := call(p, ctlReq{Cmd: "ping"}, nil); err != nil {
			fmt.Println("node stopped")
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return errors.New("the node did not stop within 10s")
}

// call sends one control request and returns the result payload.
func call(p mesh.Paths, req ctlReq, onEvent func(ctlEvent)) (json.RawMessage, error) {
	conn, err := net.Dial("unix", p.Socket())
	if err != nil {
		return nil, fmt.Errorf("no node is running for %s; start it with `chatmesh up -d`", p.Home)
	}
	defer conn.Close()
	if err := json.NewEncoder(conn).Encode(&req); err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bufio.NewReader(conn))
	for {
		var ev ctlEvent
		if err := dec.Decode(&ev); err != nil {
			if err == io.EOF {
				return nil, errors.New("the node closed the connection (it may have stopped)")
			}
			return nil, fmt.Errorf("lost the connection to the node: %v", err)
		}
		switch ev.Type {
		case "result":
			return ev.Data, nil
		case "error":
			return nil, errors.New(ev.Text)
		default:
			if onEvent != nil {
				onEvent(ev)
			}
		}
	}
}

func isTTY() bool {
	st, err := os.Stdout.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}

// printer renders log and progress events.
type printer struct {
	tty  bool
	last time.Time
	open bool
}

func (pr *printer) event(ev ctlEvent) {
	switch ev.Type {
	case "log":
		pr.endLine()
		fmt.Println(ev.Text)
	case "progress":
		var p progress
		if json.Unmarshal(ev.Data, &p) != nil {
			return
		}
		pct := 0.0
		if p.Total > 0 {
			pct = 100 * float64(p.Done) / float64(p.Total)
		}
		line := fmt.Sprintf("%s  %s / %s  %5.1f%%  %s/s  %s", p.Name, human(p.Done), human(p.Total), pct, human(int64(p.Rate)), p.State)
		if pr.tty {
			fmt.Printf("\r%-90s", line)
			pr.open = true
		} else if time.Since(pr.last) >= 2*time.Second {
			fmt.Println(line)
			pr.last = time.Now()
		}
	}
}

func (pr *printer) endLine() {
	if pr.open {
		fmt.Println()
		pr.open = false
	}
}

func human(n int64) string {
	if n < 0 {
		return "?"
	}
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

func parseSize(s string) (int64, error) {
	s = strings.TrimSpace(s)
	mult := int64(1)
	low := strings.ToLower(s)
	for _, u := range []struct {
		suf string
		m   int64
	}{{"kib", 1 << 10}, {"mib", 1 << 20}, {"gib", 1 << 30}, {"kb", 1 << 10}, {"mb", 1 << 20}, {"gb", 1 << 30},
		{"k", 1 << 10}, {"m", 1 << 20}, {"g", 1 << 30}, {"b", 1}} {
		if strings.HasSuffix(low, u.suf) {
			mult = u.m
			s = s[:len(s)-len(u.suf)]
			break
		}
	}
	n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("bad size %q (try 16MiB)", s)
	}
	return n * mult, nil
}

func absPath(p string) (string, error) {
	if p == "" {
		return "", nil
	}
	if strings.HasPrefix(p, "~/") {
		h, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		p = filepath.Join(h, p[2:])
	}
	return filepath.Abs(p)
}

func printJSON(raw json.RawMessage) error {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(v, "", "  ")
	fmt.Println(string(b))
	return nil
}

func cmdPeers(p mesh.Paths, args []string) error {
	fs := flags("peers")
	asJSON := fs.Bool("json", false, "print JSON")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	raw, err := call(p, ctlReq{Cmd: "peers"}, nil)
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSON(raw)
	}
	var peers []mesh.PeerInfo
	if err := json.Unmarshal(raw, &peers); err != nil {
		return err
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "NAME\tID\tSTATE\tPATH\tADDRESSES\tLAST SEEN")
	for _, x := range peers {
		seen := "-"
		if x.Self {
			seen = "(this node)"
		} else if !x.LastSeen.IsZero() {
			seen = time.Since(x.LastSeen).Round(time.Second).String() + " ago"
		}
		var as []string
		for _, a := range x.Addrs {
			s := a.Addr
			if a.Speed > 0 {
				s += fmt.Sprintf("(%d)", a.Speed)
			}
			as = append(as, s)
		}
		addrs := strings.Join(as, ",")
		if addrs == "" {
			addrs = "(no inbound)"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", x.Name, x.ID, x.State, x.Path, addrs, seen)
	}
	return w.Flush()
}

func cmdSend(p mesh.Paths, args []string) error {
	fs := flags("send")
	to := fs.String("to", "", "target directory on the peer (default ~/chatmesh-inbox; relative paths are under the peer's home)")
	timeout := fs.Duration("timeout", 0, "receiver gives up after this long with the sender unreachable and no progress (default: its stall_timeout, 10m)")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if err := need(pos, 2, "send <path> <peer> [--to DIR] [--timeout 10m]"); err != nil {
		return err
	}
	src, err := absPath(pos[0])
	if err != nil {
		return err
	}
	start := time.Now()
	pr := &printer{tty: isTTY()}
	raw, err := call(p, ctlReq{Cmd: "send", Path: src, Peer: pos[1], To: *to, Stall: timeout.Milliseconds()}, pr.event)
	pr.endLine()
	if err != nil {
		return err
	}
	var st transfer.FetchStatus
	json.Unmarshal(raw, &st)
	el := time.Since(start)
	fmt.Printf("sent %s (%s) to %s:%s in %s (%s/s)\n", st.Name, human(st.Total), pos[1], st.Root, el.Round(100*time.Millisecond), human(int64(float64(st.Total)/el.Seconds())))
	return nil
}

func cmdPublish(p mesh.Paths, args []string) error {
	fs := flags("publish")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if err := need(pos, 1, "publish <path>"); err != nil {
		return err
	}
	src, err := absPath(pos[0])
	if err != nil {
		return err
	}
	raw, err := call(p, ctlReq{Cmd: "publish", Path: src}, nil)
	if err != nil {
		return err
	}
	var r struct {
		ID      string `json:"id"`
		Name    string `json:"name"`
		Size    int64  `json:"size"`
		Files   int    `json:"files"`
		Skipped int    `json:"skipped"`
	}
	json.Unmarshal(raw, &r)
	fmt.Printf("published %s: %s in %d file(s), id %s\n", r.Name, human(r.Size), r.Files, r.ID)
	if r.Skipped > 0 {
		fmt.Printf("skipped %d symlinks or special files\n", r.Skipped)
	}
	return nil
}

func cmdLs(p mesh.Paths, args []string) error {
	fs := flags("ls")
	asJSON := fs.Bool("json", false, "print JSON")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	raw, err := call(p, ctlReq{Cmd: "ls"}, nil)
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSON(raw)
	}
	var cat []transfer.CatalogEntry
	if err := json.Unmarshal(raw, &cat); err != nil {
		return err
	}
	if len(cat) == 0 {
		fmt.Println("nothing published yet")
		return nil
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "NAME\tSIZE\tFILES\tID\tPUBLISHED\tHOLDERS")
	for _, e := range cat {
		var hs []string
		for _, h := range e.Holders {
			s := h.Name
			if !h.Complete {
				s += "(partial)"
			}
			if !h.Alive {
				s += "(down)"
			}
			hs = append(hs, s)
		}
		fmt.Fprintf(w, "%s\t%s\t%d\t%s\t%s\t%s\n", e.Name, human(e.Size), e.Files, e.ID[:16],
			time.Unix(e.Created, 0).Format("01-02 15:04"), strings.Join(hs, ","))
	}
	return w.Flush()
}

func cmdFetch(p mesh.Paths, args []string) error {
	fs := flags("fetch")
	to := fs.String("to", "", "target directory (default ~/chatmesh-inbox)")
	timeout := fs.Duration("timeout", 0, "give up after this long with no holder reachable and no progress (default: stall_timeout, 10m)")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if err := need(pos, 1, "fetch <name|id> [--to DIR] [--timeout 10m]"); err != nil {
		return err
	}
	dir, err := absPath(*to)
	if err != nil {
		return err
	}
	start := time.Now()
	pr := &printer{tty: isTTY()}
	raw, err := call(p, ctlReq{Cmd: "fetch", Query: pos[0], To: dir, Stall: timeout.Milliseconds()}, pr.event)
	pr.endLine()
	if err != nil {
		return err
	}
	var st transfer.FetchStatus
	json.Unmarshal(raw, &st)
	el := time.Since(start)
	fmt.Printf("fetched %s (%s) into %s in %s\n", st.Name, human(st.Total), st.Root, el.Round(100*time.Millisecond))
	if len(st.From) > 0 {
		var parts []string
		for k, v := range st.From {
			parts = append(parts, fmt.Sprintf("%s %s", k, human(v)))
		}
		fmt.Println("from: " + strings.Join(parts, ", "))
	}
	return nil
}

func cmdDownload(p mesh.Paths, args []string) error {
	fs := flags("download")
	to := fs.String("to", "", "target file or directory (default ~/chatmesh-inbox/<name>)")
	sum := fs.String("sha256", "", "expected SHA-256; the file is deleted if it does not match")
	seg := fs.String("seg", "16MiB", "segment size")
	conns := fs.Int("conns", 4, "parallel connections per helper")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if err := need(pos, 1, "download <url> [--to PATH] [--sha256 HEX] [--seg 16MiB] [--conns 4]"); err != nil {
		return err
	}
	u, err := url.Parse(pos[0])
	if err != nil {
		return fmt.Errorf("bad URL: %v", err)
	}
	base := path.Base(u.Path)
	if base == "/" || base == "." || base == "" {
		base = "download"
	}
	target := *to
	if target == "" {
		h, _ := os.UserHomeDir()
		target = filepath.Join(h, "chatmesh-inbox", base)
	}
	if target, err = absPath(target); err != nil {
		return err
	}
	if st, err := os.Stat(target); err == nil && st.IsDir() {
		target = filepath.Join(target, base)
	}
	segSize, err := parseSize(*seg)
	if err != nil {
		return err
	}
	start := time.Now()
	pr := &printer{tty: isTTY()}
	raw, err := call(p, ctlReq{Cmd: "download", URL: pos[0], Path: target, SHA256: *sum, Seg: segSize, Conns: *conns}, pr.event)
	pr.endLine()
	if err != nil {
		return err
	}
	var st job.Status
	json.Unmarshal(raw, &st)
	el := time.Since(start)
	fmt.Printf("downloaded %s (%s) in %s\nsha256 %s\n", st.Path, human(st.Size), el.Round(100*time.Millisecond), st.Sum)
	var parts []string
	for k, v := range st.ByHelper {
		parts = append(parts, fmt.Sprintf("%s %s", k, human(v)))
	}
	if len(parts) > 0 {
		fmt.Println("helpers: " + strings.Join(parts, ", "))
	}
	if st.Reassigned > 0 {
		fmt.Printf("%d segment(s) were taken over from a helper that dropped out\n", st.Reassigned)
	}
	return nil
}

func cmdStatus(p mesh.Paths, args []string) error {
	fs := flags("status")
	asJSON := fs.Bool("json", false, "print JSON")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	raw, err := call(p, ctlReq{Cmd: "status"}, nil)
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSON(raw)
	}
	var st statusView
	if err := json.Unmarshal(raw, &st); err != nil {
		return err
	}
	fmt.Printf("node %s (%s), version %s, up %s, pid %d\nlisten %s, egress %s, home %s\n", st.Name, st.ID, st.Version, st.Uptime, st.Pid, st.Listen, st.Egress, st.Home)
	if st.Managed != "" {
		fmt.Printf("run by %s (chatmesh service)\n", st.Managed)
	}
	if st.Web != "" {
		fmt.Printf("status page: http://%s/\n", st.Web)
	}
	if len(st.Transfers) > 0 {
		fmt.Println("\ntransfers into this node:")
		w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		for _, t := range st.Transfers {
			fmt.Fprintf(w, "  %s\t%s\t%s / %s\t%s\t%s\n", t.ID[:12], t.Name, human(t.Done), human(t.Total), t.State, t.Root)
		}
		w.Flush()
	}
	if len(st.Downloads) > 0 {
		fmt.Println("\ndownloads owned by this node:")
		w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		for _, d := range st.Downloads {
			fmt.Fprintf(w, "  %s\t%s\t%s / %s\t%s %s\t%s\n", d.ID, d.Path, human(d.Done), human(d.Size), d.State, d.Err, d.URL)
		}
		w.Flush()
	}
	if len(st.Peers) > 0 {
		fmt.Println("\nbytes per peer (wire = all traffic on direct links, data = file payload):")
		w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(w, "  PEER\tWIRE IN\tWIRE OUT\tDATA IN\tDATA OUT")
		for _, x := range st.Peers {
			fmt.Fprintf(w, "  %s\t%s\t%s\t%s\t%s\n", x.Name, human(x.WireRx), human(x.WireTx), human(x.DataRx), human(x.DataTx))
		}
		w.Flush()
	}
	if st.Relay["total"] > 0 || st.Relay["opened"] > 0 {
		fmt.Printf("\nrelay: %d active, %d served, %s forwarded, %d failed; %d relayed links opened by this node\n",
			st.Relay["active"], st.Relay["total"], human(st.Relay["bytes"]), st.Relay["failed"], st.Relay["opened"])
	}
	return nil
}

func cmdCancel(p mesh.Paths, args []string) error {
	pos, err := parse(flags("cancel"), args)
	if err != nil {
		return err
	}
	if err := need(pos, 1, "cancel <id>"); err != nil {
		return err
	}
	if _, err := call(p, ctlReq{Cmd: "cancel", Query: pos[0]}, nil); err != nil {
		return err
	}
	fmt.Println("cancelled")
	return nil
}

func cmdRevoke(p mesh.Paths, args []string) error {
	pos, err := parse(flags("revoke"), args)
	if err != nil {
		return err
	}
	if err := need(pos, 1, "revoke <name|id>"); err != nil {
		return err
	}
	raw, err := call(p, ctlReq{Cmd: "revoke", Query: pos[0]}, nil)
	if err != nil {
		return err
	}
	var name string
	json.Unmarshal(raw, &name)
	fmt.Printf("revoked %s; the revocation spreads with gossip\n", name)
	return nil
}

func cmdVersion(p mesh.Paths, args []string) error {
	fmt.Printf("chatmesh %s (%s, %s/%s)\n", Version, runtime.Version(), runtime.GOOS, runtime.GOARCH)
	return nil
}
