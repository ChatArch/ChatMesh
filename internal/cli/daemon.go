package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/ChatArch/ChatMesh/internal/job"
	"github.com/ChatArch/ChatMesh/internal/mesh"
	"github.com/ChatArch/ChatMesh/internal/relay"
	"github.com/ChatArch/ChatMesh/internal/store"
	"github.com/ChatArch/ChatMesh/internal/transfer"
	"github.com/ChatArch/ChatMesh/internal/web"
)

// ctlReq is one request on the control socket.
type ctlReq struct {
	Cmd    string `json:"cmd"`
	Path   string `json:"path,omitempty"`
	Peer   string `json:"peer,omitempty"`
	Host   string `json:"host,omitempty"`
	To     string `json:"to,omitempty"`
	Query  string `json:"query,omitempty"`
	URL    string `json:"url,omitempty"`
	SHA256 string `json:"sha256,omitempty"`
	Seg    int64  `json:"seg,omitempty"`
	Conns  int    `json:"conns,omitempty"`
	Stall  int64  `json:"stall_ms,omitempty"` // fetch/send: stall timeout override
}

// ctlEvent is one line of the reply stream.
type ctlEvent struct {
	Type string          `json:"type"` // log, progress, result, error
	Text string          `json:"text,omitempty"`
	Data json.RawMessage `json:"data,omitempty"`
}

// progress is the common shape of progress events.
type progress struct {
	Name  string  `json:"name"`
	Done  int64   `json:"done"`
	Total int64   `json:"total"`
	Rate  float64 `json:"rate"`
	State string  `json:"state"`
	Note  string  `json:"note,omitempty"`
}

type daemon struct {
	n       *mesh.Node
	ts      *transfer.Service
	js      *job.Service
	rs      *relay.Stats
	https   *relay.HTTPS
	stop    context.CancelFunc
	started time.Time
}

func runDaemon(p mesh.Paths) error {
	logger := log.New(os.Stderr, "", log.LstdFlags)
	n, err := mesh.New(p, Version, logger)
	if err != nil {
		return err
	}
	st, err := store.Open(p.Manifests(), p.Parts())
	if err != nil {
		return err
	}
	d := &daemon{n: n, started: time.Now()}
	d.rs = relay.Install(n)
	d.ts = transfer.New(n, st)
	d.ts.Install()
	d.js = job.New(n)
	d.js.Install()
	d.https = relay.InstallHTTPS(n, d.js.Egress())

	sock := p.Socket()
	if c, err := net.Dial("unix", sock); err == nil {
		c.Close()
		return fmt.Errorf("a node is already running for %s", p.Home)
	}
	os.Remove(sock)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		return fmt.Errorf("control socket: %v", err)
	}
	os.Chmod(sock, 0o600)
	defer os.Remove(sock)

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	d.stop = cancel
	if err := n.Start(ctx); err != nil {
		ln.Close()
		return err
	}
	d.ts.Resume()
	d.js.Resume()
	n.Go(func(ctx context.Context) { d.serveCtl(ctx, ln) })
	listen := n.Cfg.ListenAddr()
	if n.Cfg.NoInbound {
		listen = "nothing (no_inbound)"
	}
	logger.Printf("chatmesh %s: node %s (%s) is up; listening on %s; egress %s", Version, n.Name(), n.ID, listen, d.js.Egress())
	if addr := n.Cfg.Web; addr != "" {
		n.Go(func(ctx context.Context) {
			logger.Printf("status page on http://%s/", addr)
			if err := web.Serve(ctx, addr, d.webJSON, logger.Printf); err != nil {
				logger.Printf("status page on %s: %v", addr, err)
			}
		})
	}
	n.Wait()
	logger.Printf("node %s stopped", n.Name())
	return nil
}

func (d *daemon) serveCtl(ctx context.Context, ln net.Listener) {
	stop := context.AfterFunc(ctx, func() { ln.Close() })
	defer stop()
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		if !d.n.Go(func(ctx context.Context) { d.handleCtl(ctx, c) }) {
			c.Close()
			return
		}
	}
}

func (d *daemon) handleCtl(ctx context.Context, conn net.Conn) {
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	var req ctlReq
	if err := json.NewDecoder(conn).Decode(&req); err != nil {
		return
	}
	// An upgraded socket must have exactly one reader. In particular, the
	// ordinary disconnect watcher below must not consume a byte of ClientHello.
	if req.Cmd == "https-connect" {
		enc := json.NewEncoder(conn)
		err := d.https.Connect(ctx, req.Peer, req.Host, conn, func() error {
			return enc.Encode(ctlEvent{Type: "connected"})
		})
		if err != nil {
			enc.Encode(ctlEvent{Type: "error", Text: err.Error()})
		}
		return
	}
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() { // the client hanging up cancels waiting (jobs keep running)
		b := make([]byte, 1)
		conn.Read(b)
		cancel()
	}()
	var mu sync.Mutex
	enc := json.NewEncoder(conn)
	emit := func(typ, text string, data any) {
		ev := ctlEvent{Type: typ, Text: text}
		if data != nil {
			ev.Data, _ = json.Marshal(data)
		}
		mu.Lock()
		enc.Encode(&ev)
		mu.Unlock()
	}
	result := func(data any) { emit("result", "", data) }
	fail := func(err error) { emit("error", err.Error(), nil) }

	switch req.Cmd {
	case "ping":
		result("pong")
	case "peers":
		result(d.n.Peers())
	case "status":
		result(d.status())
	case "webstatus":
		result(d.webStatus())
	case "ls":
		result(d.ts.Catalog())
	case "publish":
		h, skipped, err := d.ts.Publish(rctx, req.Path, false)
		if err != nil {
			fail(err)
			return
		}
		result(map[string]any{"id": h.ID, "name": h.M.Name, "size": h.Size(), "files": len(h.M.Files), "skipped": skipped})
	case "send":
		var last transfer.FetchStatus
		err := d.ts.Send(rctx, req.Path, req.Peer, req.To, time.Duration(req.Stall)*time.Millisecond, func(st transfer.FetchStatus) {
			last = st
			if st.Note != "" {
				emit("log", st.Note, nil)
			}
			emit("progress", "", progress{Name: st.Name, Done: st.Done, Total: st.Total, Rate: st.Rate, State: st.State})
		})
		if err != nil {
			fail(err)
			return
		}
		result(last)
	case "fetch":
		f, err := d.ts.FetchByName(rctx, req.Query, req.To, time.Duration(req.Stall)*time.Millisecond)
		if err != nil {
			fail(err)
			return
		}
		d.waitFetch(rctx, f, emit, result, fail)
	case "upgrade-fetch":
		// A build this node already holds (it published it, or fetched it
		// before) is used from disk after checking it against its manifest.
		if h := d.ts.Holding(req.Query); h != nil && h.Complete() && len(h.M.Files) == 1 {
			if err := h.Verify(); err == nil {
				emit("log", "using the copy this node already holds: "+h.FilePath(0), nil)
				result(upgradeFile{Path: h.FilePath(0), Local: true})
				return
			} else {
				emit("log", "the local copy does not match its manifest ("+err.Error()+"); fetching it again", nil)
			}
		}
		f, err := d.ts.FetchByName(rctx, req.Query, filepath.Join(d.n.Paths.Upgrades(), req.Query[:12]), 0)
		if err != nil {
			fail(err)
			return
		}
		d.waitFetch(rctx, f, emit, func(v any) {
			st := v.(transfer.FetchStatus)
			result(upgradeFile{Path: filepath.Join(st.Root, st.Name)})
		}, fail)
	case "download":
		j, err := d.js.Start(job.Request{URL: req.URL, Path: req.Path, SHA256: req.SHA256, SegSize: req.Seg, Conns: req.Conns})
		if err != nil {
			fail(err)
			return
		}
		emit("log", "download job "+j.ID+" started", nil)
		d.waitJob(rctx, j, emit, result, fail)
	case "revoke":
		name, err := d.n.Revoke(req.Query)
		if err != nil {
			fail(err)
			return
		}
		result(name)
	case "cancel":
		if d.ts.Cancel(req.Query) || d.js.Cancel(req.Query) {
			result("cancelled")
		} else {
			fail(fmt.Errorf("no running transfer or download matches %q", req.Query))
		}
	case "down":
		result("stopping")
		d.stop()
	default:
		fail(fmt.Errorf("unknown command %q", req.Cmd))
	}
}

func (d *daemon) waitFetch(ctx context.Context, f *transfer.Fetch, emit func(string, string, any), result func(any), fail func(error)) {
	t := time.NewTicker(500 * time.Millisecond)
	defer t.Stop()
	for {
		st := f.Status()
		select {
		case <-f.Finished():
			st = f.Status()
			if st.State == "done" {
				result(st)
			} else if st.Err != "" {
				fail(errors.New(st.Err))
			} else {
				fail(fmt.Errorf("the transfer %s", st.State))
			}
			return
		case <-ctx.Done():
			return
		case <-t.C:
			state := st.State
			if st.Note != "" {
				state = st.Note
			}
			emit("progress", "", progress{Name: st.Name, Done: st.Done, Total: st.Total, Rate: st.Rate, State: state})
		}
	}
}

func (d *daemon) waitJob(ctx context.Context, j *job.Job, emit func(string, string, any), result func(any), fail func(error)) {
	t := time.NewTicker(500 * time.Millisecond)
	defer t.Stop()
	start := time.Now()
	noted := ""
	for {
		st := j.Status(d.n.Members.Name)
		if st.Note != "" && st.Note != noted {
			noted = st.Note
			emit("log", st.Note, nil)
		}
		select {
		case <-j.Finished():
			st = j.Status(d.n.Members.Name)
			if st.State == "done" {
				result(st)
			} else {
				fail(errors.New(st.Err))
			}
			return
		case <-ctx.Done():
			return
		case <-t.C:
			rate := 0.0
			if el := time.Since(start).Seconds(); el > 0 {
				rate = float64(st.Done) / el
			}
			emit("progress", "", progress{Name: st.ID, Done: st.Done, Total: st.Size, Rate: rate, State: st.State})
		}
	}
}

// upgradeFile is the result of upgrade-fetch: where the build is on disk.
type upgradeFile struct {
	Path  string `json:"path"`
	Local bool   `json:"local,omitempty"` // this node already held it
}

type statusView struct {
	Name      string                 `json:"name"`
	ID        string                 `json:"id"`
	Version   string                 `json:"version"`
	Pid       int                    `json:"pid"`
	Managed   string                 `json:"managed,omitempty"` // systemd or launchd when run by `chatmesh service`
	Web       string                 `json:"web,omitempty"`
	Home      string                 `json:"home"`
	Listen    string                 `json:"listen"`
	Egress    string                 `json:"egress"`
	Uptime    string                 `json:"uptime"`
	Transfers []transfer.FetchStatus `json:"transfers"`
	Downloads []job.Status           `json:"downloads"`
	Peers     []mesh.StatsView       `json:"peers"`
	Relay     map[string]int64       `json:"relay"`
}

func (d *daemon) status() statusView {
	listen := d.n.Cfg.ListenAddr()
	if d.n.Cfg.NoInbound {
		listen = "-"
	}
	return statusView{
		Name: d.n.Name(), ID: d.n.ID, Version: Version, Pid: os.Getpid(), Managed: os.Getenv(serviceEnv), Web: d.n.Cfg.Web,
		Home: d.n.Paths.Home, Listen: listen, Egress: d.js.Egress(),
		Uptime:    time.Since(d.started).Round(time.Second).String(),
		Transfers: d.ts.Fetches(), Downloads: d.js.List(), Peers: d.n.Stats(),
		Relay: map[string]int64{"active": d.rs.Active.Load(), "total": d.rs.Total.Load(), "bytes": d.rs.Bytes.Load(),
			"failed": d.rs.Failed.Load(), "opened": d.rs.Dialed.Load()},
	}
}
