// Package transfer moves manifests between nodes: it serves blocks by hash,
// publishes and sends manifests, and runs fetch jobs that pull blocks from
// several holders over several connections each.
package transfer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ChatArch/ChatMesh/internal/fsutil"
	"github.com/ChatArch/ChatMesh/internal/mesh"
	"github.com/ChatArch/ChatMesh/internal/store"
	"github.com/ChatArch/ChatMesh/internal/wire"
)

// Service is the transfer side of a node.
type Service struct {
	n       *mesh.Node
	st      *store.Store
	lim     *Limiter
	jobsDir string

	mu      sync.Mutex
	fetches map[string]*Fetch
}

// New creates the service.
func New(n *mesh.Node, st *store.Store) *Service {
	os.MkdirAll(n.Paths.Jobs(), 0o700)
	return &Service{n: n, st: st, lim: NewLimiter(n.Cfg.RateLimit), jobsDir: n.Paths.Jobs(), fetches: map[string]*Fetch{}}
}

type idReq struct {
	ID string `json:"id"`
}

type getReq struct {
	H string `json:"h"`
	M string `json:"m,omitempty"`
}

type haveResp struct {
	None     bool   `json:"none,omitempty"`
	Complete bool   `json:"complete,omitempty"`
	Bits     []byte `json:"bits,omitempty"`
	Pending  []byte `json:"pending,omitempty"` // blocks being fetched right now
}

type manifestResp struct {
	Manifest json.RawMessage `json:"manifest"`
}

type offerReq struct {
	Manifest json.RawMessage `json:"manifest"`
	To       string          `json:"to,omitempty"`
	StallMS  int64           `json:"stall_ms,omitempty"` // receiver's stall timeout (0: its own default)
}

// Install registers handlers and the manifest index of the gossip record.
func (s *Service) Install() {
	s.n.Handle("get", s.handleGet)
	s.n.Handle("have", s.handleHave)
	s.n.Handle("manifest", s.handleManifest)
	s.n.Handle("offer", s.handleOffer)
	s.n.Handle("fstatus", s.handleStatus)
	s.n.LocalRecord = append(s.n.LocalRecord, func(r *mesh.Record) {
		for _, h := range s.st.List() {
			if h.Private {
				continue
			}
			r.Manifests = append(r.Manifests, mesh.ManifestRef{ID: h.ID, Name: h.M.Name, Size: h.Size(),
				Files: len(h.M.Files), Created: h.M.Created, Complete: h.Complete()})
		}
		for _, st := range s.Fetches() {
			if st.State == "running" {
				r.Fetches = append(r.Fetches, mesh.FetchRef{ID: st.ID, Name: st.Name, Done: st.Done, Total: st.Total, Rate: st.Rate})
			}
		}
	})
}

var copyBufs = sync.Pool{New: func() any { b := make([]byte, 256<<10); return &b }}

func (s *Service) handleGet(ctx context.Context, c *wire.Conn, env *wire.Envelope) error {
	var req getReq
	if err := env.Decode(&req); err != nil {
		return err
	}
	p, off, n, ok := s.st.Locate(req.H, req.M)
	if !ok {
		return wire.Errorf("block not available here")
	}
	f, err := os.Open(p)
	if err != nil {
		return wire.Errorf("cannot read the block: %v", err)
	}
	defer f.Close()
	if err := c.Send("block", nil, n); err != nil {
		return err
	}
	bp := copyBufs.Get().(*[]byte)
	defer copyBufs.Put(bp)
	buf := *bp
	for done := int64(0); done < n; {
		k := int64(len(buf))
		if n-done < k {
			k = n - done
		}
		if err := s.lim.Wait(ctx, int(k)); err != nil {
			return err
		}
		m, err := f.ReadAt(buf[:k], off+done)
		if int64(m) != k {
			if err == nil {
				err = io.ErrUnexpectedEOF
			}
			return fmt.Errorf("source file changed: %v", err)
		}
		if _, err := c.W.Write(buf[:k]); err != nil {
			return err
		}
		done += k
	}
	s.n.AddData(c.Peer, 0, n)
	return nil
}

func (s *Service) handleHave(ctx context.Context, c *wire.Conn, env *wire.Envelope) error {
	var req idReq
	if err := env.Decode(&req); err != nil {
		return err
	}
	h := s.st.Get(req.ID)
	var resp haveResp
	switch {
	case h == nil:
		resp.None = true
	case h.Complete():
		resp.Complete = true
	default:
		resp.Bits, _ = h.Done().Bytes()
		s.mu.Lock()
		f := s.fetches[req.ID]
		s.mu.Unlock()
		if f != nil {
			resp.Pending = f.pendingBits()
		}
	}
	return c.Send("have", resp, 0)
}

func (s *Service) handleManifest(ctx context.Context, c *wire.Conn, env *wire.Envelope) error {
	var req idReq
	if err := env.Decode(&req); err != nil {
		return err
	}
	h := s.st.Get(req.ID)
	if h == nil {
		return wire.Errorf("manifest not held here")
	}
	return c.Send("manifest", manifestResp{Manifest: store.ManifestJSON(h.M)}, 0)
}

func (s *Service) handleOffer(ctx context.Context, c *wire.Conn, env *wire.Envelope) error {
	var req offerReq
	if err := env.Decode(&req); err != nil {
		return err
	}
	m, err := store.ParseManifest(req.Manifest, "")
	if err != nil {
		return wire.Errorf("bad manifest: %v", err)
	}
	root, err := s.targetDir(req.To)
	if err != nil {
		return wire.Errorf("%v", err)
	}
	f, err := s.startFetch(m, root, true, []string{c.Peer}, time.Duration(req.StallMS)*time.Millisecond)
	if err != nil {
		return wire.Errorf("%v", err)
	}
	s.n.Log.Printf("receiving %s (%s) from %s into %s", m.Name, f.H.ID[:12], c.PeerName, root)
	return c.Send("ok", idReq{ID: f.H.ID}, 0)
}

func (s *Service) handleStatus(ctx context.Context, c *wire.Conn, env *wire.Envelope) error {
	var req idReq
	if err := env.Decode(&req); err != nil {
		return err
	}
	st, ok := s.Status(req.ID)
	if !ok {
		return wire.Errorf("no such transfer here")
	}
	return c.Send("fstatus", st, 0)
}

// targetDir resolves a destination; relative paths are under the user's home.
func (s *Service) targetDir(to string) (string, error) {
	if to == "" {
		to = s.n.Cfg.InboxDir()
	}
	if !filepath.IsAbs(to) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		to = filepath.Join(home, to)
	}
	if err := os.MkdirAll(to, 0o755); err != nil {
		return "", fmt.Errorf("cannot create %s: %v", to, err)
	}
	return to, nil
}

// Publish hashes a path and stores it as a holding. private manifests are
// not announced.
func (s *Service) Publish(ctx context.Context, path string, private bool) (*store.Holding, int, error) {
	m, root, skipped, err := store.Build(ctx, path, s.n.Cfg.Block())
	if err != nil {
		return nil, 0, err
	}
	h := store.NewSource(m, root, private)
	if err := s.st.Add(h); err != nil {
		return nil, 0, err
	}
	if !private {
		s.n.RefreshSelf()
	}
	return h, skipped, nil
}

// Send offers a path to one peer and reports the peer's progress until done.
// stall is the receiver's stall timeout (0: the receiver's configured default).
func (s *Service) Send(ctx context.Context, path, peer, to string, stall time.Duration, progress func(FetchStatus)) error {
	id, err := s.n.Members.Resolve(peer)
	if err != nil {
		return err
	}
	if id == s.n.ID {
		return errors.New("that is this node; nothing to send")
	}
	name := s.n.Members.Name(id)
	h, skipped, err := s.Publish(ctx, path, true)
	if err != nil {
		return err
	}
	progress(FetchStatus{ID: h.ID, Name: h.M.Name, Total: h.Size(), State: "offering", Note: skippedNote(skipped)})
	var resp idReq
	err = s.n.Do(ctx, id, func(c *wire.Conn) error {
		return c.Call("offer", offerReq{Manifest: store.ManifestJSON(h.M), To: to, StallMS: stall.Milliseconds()}, &resp)
	})
	if err != nil {
		return fmt.Errorf("%s did not take the transfer: %v", name, err)
	}
	var lost time.Time
	for {
		if !mesh.Sleep(ctx, 500*time.Millisecond) {
			return ctx.Err()
		}
		var st FetchStatus
		qctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := s.n.Do(qctx, id, func(c *wire.Conn) error { return c.Call("fstatus", idReq{ID: h.ID}, &st) })
		cancel()
		if err != nil {
			if lost.IsZero() {
				lost = time.Now()
			}
			if time.Since(lost) > 2*time.Minute {
				return fmt.Errorf("lost contact with %s: %v (the transfer continues when both nodes are up; run send again to watch it)", name, err)
			}
			progress(FetchStatus{ID: h.ID, Name: h.M.Name, Total: h.Size(), State: "waiting for " + name})
			continue
		}
		lost = time.Time{}
		progress(st)
		switch st.State {
		case "done":
			return nil
		case "failed":
			return fmt.Errorf("%s: %s", name, st.Err)
		}
	}
}

func skippedNote(n int) string {
	if n == 0 {
		return ""
	}
	return fmt.Sprintf("skipped %d symlinks or special files", n)
}

type jobFile struct {
	ID      string   `json:"id"`
	Root    string   `json:"root"`
	Private bool     `json:"private,omitempty"`
	Sources []string `json:"sources,omitempty"`
	StallMS int64    `json:"stall_ms,omitempty"`
}

func (s *Service) jobPath(id string) string { return filepath.Join(s.jobsDir, "fetch-"+id+".json") }

// startFetch begins (or returns the running) transfer of m into root.
func (s *Service) startFetch(m *store.Manifest, root string, private bool, sources []string, stall time.Duration) (*Fetch, error) {
	id := m.ID()
	refresh := false
	defer func() { // after the unlock below: the record hook reads s.fetches
		if refresh {
			s.n.RefreshSelf()
		}
	}()
	s.mu.Lock()
	defer s.mu.Unlock()
	if f := s.fetches[id]; f != nil && f.Running() {
		if f.H.Root != root {
			return nil, fmt.Errorf("already receiving this into %s", f.H.Root)
		}
		return f, nil
	}
	h := s.st.Get(id)
	if h != nil && h.Complete() {
		if h.Root != root && !fsutil.Exists(h.FilePath(0)) {
			h = nil // stale holding whose files are gone
		} else if h.Root != root {
			return nil, fmt.Errorf("this node already holds %s at %s", m.Name, h.Root)
		} else {
			f := newFetch(s, h, sources, stall)
			f.finish(nil)
			s.fetches[id] = f
			return f, nil
		}
	}
	if h == nil || h.Root != root {
		h = store.NewPartial(m, root, private)
		if err := s.st.Add(h); err != nil {
			return nil, err
		}
		refresh = true
	}
	if err := fsutil.WriteJSON(s.jobPath(id), jobFile{ID: id, Root: root, Private: private, Sources: sources, StallMS: stall.Milliseconds()}, 0o600); err != nil {
		return nil, err
	}
	f := newFetch(s, h, sources, stall)
	s.fetches[id] = f
	if !s.n.Go(f.run) {
		return nil, errors.New("the node is shutting down")
	}
	return f, nil
}

// Resume restarts transfers that were running when the node stopped.
func (s *Service) Resume() {
	ents, _ := os.ReadDir(s.jobsDir)
	for _, e := range ents {
		if !strings.HasPrefix(e.Name(), "fetch-") {
			continue
		}
		var jf jobFile
		if err := fsutil.ReadJSON(filepath.Join(s.jobsDir, e.Name()), &jf); err != nil {
			continue
		}
		h := s.st.Get(jf.ID)
		if h == nil || h.Complete() {
			os.Remove(filepath.Join(s.jobsDir, e.Name()))
			continue
		}
		if _, err := s.startFetch(h.M, jf.Root, jf.Private, jf.Sources, time.Duration(jf.StallMS)*time.Millisecond); err != nil {
			s.n.Log.Printf("cannot resume %s: %v", h.M.Name, err)
		} else {
			s.n.Log.Printf("resuming %s into %s (%d of %d blocks already here)", h.M.Name, jf.Root, h.Done().Count(), len(h.Blocks()))
		}
	}
}

// Cancel stops a running transfer; finished blocks stay for a later fetch.
func (s *Service) Cancel(id string) bool {
	s.mu.Lock()
	var hit *Fetch
	for fid, f := range s.fetches {
		if (fid == id || (len(id) >= 6 && strings.HasPrefix(fid, id))) && f.Running() {
			hit = f
		}
	}
	s.mu.Unlock()
	if hit == nil {
		return false
	}
	hit.Stop()
	os.Remove(s.jobPath(hit.H.ID))
	return true
}

// Status returns the state of a transfer into this node.
func (s *Service) Status(id string) (FetchStatus, bool) {
	s.mu.Lock()
	f := s.fetches[id]
	s.mu.Unlock()
	if f != nil {
		return f.Status(), true
	}
	if h := s.st.Get(id); h != nil && h.Complete() {
		return FetchStatus{ID: id, Name: h.M.Name, Root: h.Root, Total: h.Size(), Done: h.Size(), State: "done"}, true
	}
	return FetchStatus{}, false
}

// Fetches lists transfers started since the node came up.
func (s *Service) Fetches() []FetchStatus {
	s.mu.Lock()
	var out []FetchStatus
	for _, f := range s.fetches {
		out = append(out, f.Status())
	}
	s.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Started.After(out[j].Started) })
	return out
}

// HolderView is one holder of a catalog entry.
type HolderView struct {
	Name     string `json:"name"`
	Complete bool   `json:"complete"`
	Alive    bool   `json:"alive"`
}

// CatalogEntry is one published manifest known in the network.
type CatalogEntry struct {
	ID      string       `json:"id"`
	Name    string       `json:"name"`
	Size    int64        `json:"size"`
	Files   int          `json:"files"`
	Created int64        `json:"created"`
	Holders []HolderView `json:"holders"`
	holders []string
}

// Catalog lists published manifests from all gossip records.
func (s *Service) Catalog() []CatalogEntry {
	byID := map[string]*CatalogEntry{}
	for _, r := range s.n.Records() {
		alive := r.Fresh && (r.ID == s.n.ID || s.n.Alive(r.ID))
		for _, m := range r.Manifests {
			e := byID[m.ID]
			if e == nil {
				e = &CatalogEntry{ID: m.ID, Name: m.Name, Size: m.Size, Files: m.Files, Created: m.Created}
				byID[m.ID] = e
			}
			e.Holders = append(e.Holders, HolderView{Name: r.Name, Complete: m.Complete, Alive: alive})
			e.holders = append(e.holders, r.ID)
		}
	}
	out := make([]CatalogEntry, 0, len(byID))
	for _, e := range byID {
		out = append(out, *e)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Created != out[j].Created {
			return out[i].Created > out[j].Created
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func (s *Service) resolve(q string) (*CatalogEntry, error) {
	cat := s.Catalog()
	for i := range cat {
		if cat[i].ID == q {
			return &cat[i], nil
		}
	}
	var hits []*CatalogEntry
	for i := range cat {
		if len(q) >= 6 && strings.HasPrefix(cat[i].ID, q) {
			hits = append(hits, &cat[i])
		}
	}
	if len(hits) == 1 {
		return hits[0], nil
	}
	if len(hits) > 1 {
		return nil, fmt.Errorf("%q matches several manifests; give more of the ID", q)
	}
	for i := range cat { // newest first
		if cat[i].Name == q {
			return &cat[i], nil
		}
	}
	return nil, fmt.Errorf("no published manifest called %q (see `chatmesh ls`)", q)
}

// FetchByName starts fetching a published manifest by name or ID. stall
// overrides the configured stall timeout when > 0.
func (s *Service) FetchByName(ctx context.Context, q, to string, stall time.Duration) (*Fetch, error) {
	e, err := s.resolve(q)
	if err != nil {
		return nil, err
	}
	var m *store.Manifest
	if h := s.st.Get(e.ID); h != nil {
		m = h.M
	} else {
		var errs []error
		for _, holder := range e.holders {
			if holder == s.n.ID {
				continue
			}
			var resp manifestResp
			qctx, cancel := context.WithTimeout(ctx, 15*time.Second)
			err := s.n.Do(qctx, holder, func(c *wire.Conn) error { return c.Call("manifest", idReq{ID: e.ID}, &resp) })
			cancel()
			if err != nil {
				errs = append(errs, err)
				continue
			}
			if m, err = store.ParseManifest(resp.Manifest, e.ID); err == nil {
				break
			}
			errs = append(errs, err)
		}
		if m == nil {
			return nil, fmt.Errorf("could not get the manifest of %s from any holder: %v", e.Name, errors.Join(errs...))
		}
	}
	root, err := s.targetDir(to)
	if err != nil {
		return nil, err
	}
	return s.startFetch(m, root, false, nil, stall)
}

// Holding exposes a local holding (used by upgrade).
func (s *Service) Holding(id string) *store.Holding { return s.st.Get(id) }
