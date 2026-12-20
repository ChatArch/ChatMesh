// Package job runs cooperative HTTP downloads (S4). The node that starts a
// download owns the job: it hands out segments with leases and writes what
// helpers stream to it. Members with internet access (egress) see the job in
// gossip, claim segments, download them with HTTP Range requests and stream
// the bytes to the owner as they arrive. Nobody else coordinates.
package job

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ChatArch/ChatMesh/internal/fsutil"
	"github.com/ChatArch/ChatMesh/internal/identity"
	"github.com/ChatArch/ChatMesh/internal/mesh"
	"github.com/ChatArch/ChatMesh/internal/wire"
)

// Service is the download side of a node: owner of its own jobs and helper
// for other members' jobs.
type Service struct {
	n      *mesh.Node
	dir    string
	egress string // direct, none, proxy:<url>
	client *http.Client

	mu      sync.Mutex
	owned   map[string]*Job
	helping map[string]bool
}

// New creates the service and resolves egress (probing once when "auto").
func New(n *mesh.Node) *Service {
	s := &Service{n: n, dir: n.Paths.Jobs(), owned: map[string]*Job{}, helping: map[string]bool{}}
	os.MkdirAll(s.dir, 0o700)
	s.egress, s.client = resolveEgress(n.Cfg.Egress, n.Cfg.EgressProbe, n.Log)
	return s
}

// Egress reports how this node reaches the internet.
func (s *Service) Egress() string { return s.egress }

func newClient(proxy *url.URL) *http.Client {
	tr := &http.Transport{
		Proxy:               nil,
		DisableCompression:  true, // byte ranges must be raw bytes
		MaxIdleConnsPerHost: 64,
		IdleConnTimeout:     90 * time.Second,
		// HTTP/2 would multiplex parallel Range requests over one TCP
		// connection; per-connection rate limits make that slower, so use HTTP/1.1.
		TLSNextProto: map[string]func(string, *tls.Conn) http.RoundTripper{},
		// Classical key exchange only: Go's default post-quantum key share makes
		// the ClientHello span two packets, and some middleboxes on the path to
		// a server drop such connections (the request then fails with EOF).
		TLSClientConfig:       &tls.Config{CurvePreferences: []tls.CurveID{tls.X25519, tls.CurveP256}},
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
	}
	if proxy != nil {
		tr.Proxy = http.ProxyURL(proxy)
	}
	return &http.Client{Transport: tr}
}

func resolveEgress(mode, probe string, logf interface{ Printf(string, ...any) }) (string, *http.Client) {
	switch {
	case mode == "none":
		return "none", nil
	case mode == "direct":
		return "direct", newClient(nil)
	case strings.HasPrefix(mode, "proxy:"):
		u, err := url.Parse(strings.TrimPrefix(mode, "proxy:"))
		if err != nil {
			logf.Printf("bad egress proxy %q: %v; egress disabled", mode, err)
			return "none", nil
		}
		return mode, newClient(u)
	}
	if probe == "" {
		probe = "https://www.baidu.com/"
	}
	c := newClient(nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodHead, probe, nil)
	resp, err := c.Do(req)
	if err != nil {
		logf.Printf("egress probe to %s failed (%v); this node will not download for others", probe, err)
		return "none", nil
	}
	resp.Body.Close()
	return "direct", c
}

// Job is a download owned by this node.
type Job struct {
	ID      string `json:"id"`
	URL     string `json:"url"`
	Path    string `json:"path"`
	SHA256  string `json:"sha256,omitempty"`
	SegSize int64  `json:"seg_size"`
	Conns   int    `json:"conns"`
	Created int64  `json:"created"`

	State  string `json:"state"` // probing, running, verifying, done, failed
	Err    string `json:"error,omitempty"`
	Note   string `json:"note,omitempty"`
	Size   int64  `json:"size"`
	Range  bool   `json:"range"`
	Probed bool   `json:"probed"`
	ETag   string `json:"etag,omitempty"`
	Sum    string `json:"sum,omitempty"`
	Segs   []*Seg `json:"segs,omitempty"`

	Reassigned int              `json:"reassigned"`
	ByHelper   map[string]int64 `json:"by_helper,omitempty"`

	mu          sync.Mutex
	probeHolder string
	probeUntil  time.Time
	probeFails  int
	inflight    map[int]int64 // bytes written so far per segment stream
	finished    chan struct{}
}

// Seg is one byte range of the file.
type Seg struct {
	Off  int64 `json:"off"`
	Len  int64 `json:"len"` // -1: unknown (whole-file fallback without Content-Length)
	Done bool  `json:"done"`

	holder   string
	until    time.Time
	lastLost string // helper whose lease expired or stream broke
}

// Status is a snapshot for the CLI.
type Status struct {
	ID         string           `json:"id"`
	URL        string           `json:"url"`
	Path       string           `json:"path"`
	State      string           `json:"state"`
	Err        string           `json:"error,omitempty"`
	Note       string           `json:"note,omitempty"`
	Size       int64            `json:"size"`
	Done       int64            `json:"done"`
	Segs       int              `json:"segs"`
	SegsDone   int              `json:"segs_done"`
	Range      bool             `json:"range"`
	Reassigned int              `json:"reassigned"`
	ByHelper   map[string]int64 `json:"by_helper,omitempty"`
	Sum        string           `json:"sum,omitempty"`
	Created    int64            `json:"created"`
}

func (j *Job) partPath() string { return j.Path + ".chatmesh-part" }

func (j *Job) terminal() bool { return j.State == "done" || j.State == "failed" }

func (s *Service) jobPath(id string) string { return filepath.Join(s.dir, "dl-"+id+".json") }

func (s *Service) save(j *Job) {
	j.mu.Lock()
	x := jobSnapshot(j)
	segs := make([]*Seg, len(j.Segs))
	for i, sg := range j.Segs {
		c := *sg
		segs[i] = &c
	}
	x.Segs = segs
	by := map[string]int64{}
	for k, v := range j.ByHelper {
		by[k] = v
	}
	x.ByHelper = by
	j.mu.Unlock()
	if err := fsutil.WriteJSON(s.jobPath(j.ID), x, 0o600); err != nil {
		s.n.Log.Printf("saving job %s: %v", j.ID, err)
	}
}

// jobSnapshot strips the runtime fields (and the mutex) for JSON.
type jobJSON struct {
	ID, URL, Path, SHA256 string
	SegSize               int64
	Conns                 int
	Created               int64
	State, Err, Note      string
	Size                  int64
	Range, Probed         bool
	ETag, Sum             string
	Segs                  []*Seg
	Reassigned            int
	ByHelper              map[string]int64
}

func jobSnapshot(j *Job) *jobJSON {
	return &jobJSON{j.ID, j.URL, j.Path, j.SHA256, j.SegSize, j.Conns, j.Created, j.State, j.Err, j.Note,
		j.Size, j.Range, j.Probed, j.ETag, j.Sum, j.Segs, j.Reassigned, j.ByHelper}
}

func fromSnapshot(x *jobJSON) *Job {
	return &Job{ID: x.ID, URL: x.URL, Path: x.Path, SHA256: x.SHA256, SegSize: x.SegSize, Conns: x.Conns,
		Created: x.Created, State: x.State, Err: x.Err, Note: x.Note, Size: x.Size, Range: x.Range, Probed: x.Probed,
		ETag: x.ETag, Sum: x.Sum, Segs: x.Segs, Reassigned: x.Reassigned, ByHelper: x.ByHelper,
		inflight: map[int]int64{}, finished: make(chan struct{})}
}

// Status snapshots a job.
func (j *Job) Status(names func(string) string) Status {
	j.mu.Lock()
	defer j.mu.Unlock()
	st := Status{ID: j.ID, URL: j.URL, Path: j.Path, State: j.State, Err: j.Err, Note: j.Note, Size: j.Size,
		Segs: len(j.Segs), Range: j.Range, Reassigned: j.Reassigned, Sum: j.Sum, Created: j.Created, ByHelper: map[string]int64{}}
	for i, sg := range j.Segs {
		if sg.Done {
			st.SegsDone++
			if sg.Len > 0 {
				st.Done += sg.Len
			}
		} else {
			st.Done += j.inflight[i]
		}
	}
	if j.State == "done" {
		st.Done = j.Size
	}
	for k, v := range j.ByHelper {
		st.ByHelper[names(k)] = v
	}
	return st
}

// Finished is closed when the job ends.
func (j *Job) Finished() <-chan struct{} { return j.finished }

// Install registers handlers and gossip contributions.
func (s *Service) Install() {
	s.n.Handle("dl.claim", s.handleClaim)
	s.n.Handle("dl.probe", s.handleProbe)
	s.n.Handle("dl.fail", s.handleFail)
	s.n.Handle("dl.seg", s.handleSeg)
	s.n.LocalRecord = append(s.n.LocalRecord, func(r *mesh.Record) {
		r.Egress = s.egress != "none"
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, j := range s.owned {
			j.mu.Lock()
			if !j.terminal() {
				r.Jobs = append(r.Jobs, mesh.JobRef{ID: j.ID, URL: j.URL})
			}
			j.mu.Unlock()
		}
	})
	s.n.OnGossip = append(s.n.OnGossip, s.scan)
}

// Resume reloads unfinished jobs owned by this node.
func (s *Service) Resume() {
	ents, _ := os.ReadDir(s.dir)
	for _, e := range ents {
		if !strings.HasPrefix(e.Name(), "dl-") {
			continue
		}
		var x jobJSON
		if err := fsutil.ReadJSON(filepath.Join(s.dir, e.Name()), &x); err != nil {
			continue
		}
		j := fromSnapshot(&x)
		if j.terminal() {
			close(j.finished)
		} else if j.Probed && !fsutil.Exists(j.partPath()) {
			// the partial file is gone: start the segments over
			for _, sg := range j.Segs {
				sg.Done = false
			}
		}
		s.mu.Lock()
		s.owned[j.ID] = j
		s.mu.Unlock()
		if !j.terminal() {
			s.n.Log.Printf("resuming download %s", j.URL)
			s.startLocalHelper(j)
		}
	}
}

// Request describes a new download.
type Request struct {
	URL     string
	Path    string
	SHA256  string
	SegSize int64
	Conns   int
}

// Start creates a job owned by this node.
func (s *Service) Start(req Request) (*Job, error) {
	u, err := url.Parse(req.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("%q is not an http(s) URL", req.URL)
	}
	if !filepath.IsAbs(req.Path) {
		return nil, errors.New("target path must be absolute")
	}
	if fsutil.Exists(req.Path) {
		return nil, fmt.Errorf("%s already exists; remove it or pick another --to", req.Path)
	}
	if err := os.MkdirAll(filepath.Dir(req.Path), 0o755); err != nil {
		return nil, err
	}
	if req.SHA256 != "" {
		req.SHA256 = strings.ToLower(req.SHA256)
		if b, err := hex.DecodeString(req.SHA256); err != nil || len(b) != 32 {
			return nil, errors.New("--sha256 must be 64 hex characters")
		}
	}
	if s.egress == "none" && len(s.helpers()) == 0 {
		return nil, errors.New("no member has internet access (egress) right now, so nobody can download this")
	}
	if req.SegSize <= 0 {
		req.SegSize = 16 << 20
	}
	if req.Conns <= 0 {
		req.Conns = 4
	}
	j := &Job{ID: hex.EncodeToString(identity.NewSecret(6)), URL: req.URL, Path: req.Path, SHA256: req.SHA256,
		SegSize: req.SegSize, Conns: req.Conns, Created: time.Now().Unix(), State: "probing", Size: -1,
		ByHelper: map[string]int64{}, inflight: map[int]int64{}, finished: make(chan struct{})}
	os.Remove(j.partPath())
	s.save(j)
	s.mu.Lock()
	s.owned[j.ID] = j
	s.mu.Unlock()
	s.n.RefreshSelf()
	s.startLocalHelper(j)
	s.n.Log.Printf("download %s started: %s -> %s", j.ID, j.URL, j.Path)
	return j, nil
}

func (s *Service) helpers() []string {
	var out []string
	for _, r := range s.n.Records() {
		if r.Fresh && r.Egress && r.ID != s.n.ID && s.n.Alive(r.ID) {
			out = append(out, r.ID)
		}
	}
	return out
}

// Get returns an owned job by ID or unique prefix.
func (s *Service) Get(id string) *Job {
	s.mu.Lock()
	defer s.mu.Unlock()
	if j := s.owned[id]; j != nil {
		return j
	}
	var hit *Job
	for k, j := range s.owned {
		if len(id) >= 4 && strings.HasPrefix(k, id) {
			if hit != nil {
				return nil
			}
			hit = j
		}
	}
	return hit
}

// List returns the status of all owned jobs.
func (s *Service) List() []Status {
	s.mu.Lock()
	jobs := make([]*Job, 0, len(s.owned))
	for _, j := range s.owned {
		jobs = append(jobs, j)
	}
	s.mu.Unlock()
	out := make([]Status, 0, len(jobs))
	for _, j := range jobs {
		out = append(out, j.Status(s.n.Members.Name))
	}
	sort.Slice(out, func(i, k int) bool { return out[i].Created > out[k].Created })
	return out
}

// Cancel fails a job and removes its partial file.
func (s *Service) Cancel(id string) bool {
	j := s.Get(id)
	if j == nil {
		return false
	}
	s.fail(j, "cancelled")
	return true
}

func (s *Service) fail(j *Job, msg string) {
	j.mu.Lock()
	if j.terminal() {
		j.mu.Unlock()
		return
	}
	j.State, j.Err = "failed", msg
	j.mu.Unlock()
	os.Remove(j.partPath())
	s.save(j)
	close(j.finished)
	s.n.RefreshSelf()
	s.n.Log.Printf("download %s failed: %s", j.ID, msg)
}

// ---- owner side ----

type claimResp struct {
	Kind  string `json:"kind"` // probe, seg, wait, done
	URL   string `json:"url,omitempty"`
	Seg   int    `json:"seg"`
	Off   int64  `json:"off"`
	Len   int64  `json:"len"`
	Range bool   `json:"range"`
	ETag  string `json:"etag,omitempty"`
	Conns int    `json:"conns"`
}

type probeResult struct {
	Size  int64  `json:"size"`
	Range bool   `json:"range"`
	ETag  string `json:"etag,omitempty"`
	Why   string `json:"why,omitempty"` // why Range is not usable
	Err   string `json:"error,omitempty"`
}

func (s *Service) claim(j *Job, helper string) claimResp {
	lease := s.n.Cfg.Lease()
	j.mu.Lock()
	defer j.mu.Unlock()
	now := time.Now()
	r := claimResp{URL: j.URL, Conns: j.Conns, Range: j.Range, ETag: j.ETag}
	if j.terminal() || j.State == "verifying" {
		r.Kind = "done"
		return r
	}
	if !j.Probed {
		if j.probeHolder == "" || now.After(j.probeUntil) {
			j.probeHolder, j.probeUntil = helper, now.Add(lease)
			r.Kind = "probe"
			return r
		}
		r.Kind = "wait"
		return r
	}
	for i, sg := range j.Segs {
		if sg.Done {
			continue
		}
		if sg.holder != "" && now.Before(sg.until) {
			continue
		}
		if sg.holder != "" { // lease ran out
			sg.lastLost = sg.holder
		}
		if sg.lastLost != "" && sg.lastLost != helper {
			j.Reassigned++
			sg.lastLost = ""
		}
		sg.holder, sg.until = helper, now.Add(lease)
		r.Kind, r.Seg, r.Off, r.Len = "seg", i, sg.Off, sg.Len
		return r
	}
	r.Kind = "wait"
	return r
}

func (s *Service) probed(j *Job, helper string, p probeResult) {
	j.mu.Lock()
	if j.Probed || j.terminal() {
		j.mu.Unlock()
		return
	}
	if p.Err != "" {
		j.probeHolder = ""
		j.probeFails++
		fails := j.probeFails
		j.mu.Unlock()
		if fails >= 3 {
			s.fail(j, "the source cannot be read: "+p.Err)
		}
		return
	}
	j.Probed, j.Size, j.Range, j.ETag = true, p.Size, p.Range && p.Size > 0, p.ETag
	if j.Range {
		for off := int64(0); off < p.Size; off += j.SegSize {
			n := j.SegSize
			if off+n > p.Size {
				n = p.Size - off
			}
			j.Segs = append(j.Segs, &Seg{Off: off, Len: n})
		}
	} else {
		why := p.Why
		if why == "" {
			why = "unknown size"
		}
		j.Note = "the server does not support Range requests (" + why + "); falling back to one helper downloading the whole file"
		j.Segs = []*Seg{{Off: 0, Len: p.Size}}
	}
	j.State = "running"
	size := j.Size
	empty := size == 0
	j.mu.Unlock()
	if f, err := os.OpenFile(j.partPath(), os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
		if size > 0 {
			f.Truncate(size)
		}
		f.Close()
	}
	if j.Note != "" {
		s.n.Log.Printf("download %s: %s", j.ID, j.Note)
	}
	s.save(j)
	if empty {
		j.mu.Lock()
		j.Segs = nil
		j.mu.Unlock()
		s.n.Go(func(ctx context.Context) { s.finish(j) })
	}
}

func (s *Service) released(j *Job, seg int, helper string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if seg < 0 || seg >= len(j.Segs) {
		return
	}
	sg := j.Segs[seg]
	if !sg.Done && sg.holder == helper {
		sg.holder = ""
		sg.lastLost = helper
	}
	delete(j.inflight, seg)
}

// receive writes one streamed segment. chunks yields data until io.EOF.
func (s *Service) receive(j *Job, seg int, helper string, next func() ([]byte, error)) error {
	lease := s.n.Cfg.Lease()
	j.mu.Lock()
	if seg < 0 || seg >= len(j.Segs) || j.terminal() {
		j.mu.Unlock()
		return errors.New("no such segment")
	}
	sg := j.Segs[seg]
	single := !j.Range
	if !sg.Done {
		sg.holder, sg.until = helper, time.Now().Add(lease)
	}
	j.inflight[seg] = 0
	j.mu.Unlock()

	f, err := os.OpenFile(j.partPath(), os.O_WRONLY, 0)
	if err != nil {
		s.released(j, seg, helper)
		return err
	}
	defer f.Close()
	var got int64
	for {
		b, err := next()
		if err == io.EOF {
			break
		}
		if err != nil {
			s.released(j, seg, helper)
			return err
		}
		if sg.Len >= 0 && got+int64(len(b)) > sg.Len {
			s.released(j, seg, helper)
			return errors.New("segment longer than expected")
		}
		if _, err := f.WriteAt(b, sg.Off+got); err != nil {
			s.released(j, seg, helper)
			return err
		}
		got += int64(len(b))
		j.mu.Lock()
		if sg.holder == helper {
			sg.until = time.Now().Add(lease)
		}
		j.inflight[seg] = got
		j.mu.Unlock()
	}
	if sg.Len >= 0 && got != sg.Len {
		s.released(j, seg, helper)
		return fmt.Errorf("segment ended early (%d of %d bytes)", got, sg.Len)
	}
	j.mu.Lock()
	delete(j.inflight, seg)
	already := sg.Done
	sg.Done, sg.holder = true, ""
	if !already {
		j.ByHelper[helper] += got
	}
	if single && j.Size < 0 {
		j.Size = got
		sg.Len = got
	}
	all := true
	for _, x := range j.Segs {
		all = all && x.Done
	}
	if all && !j.terminal() && j.State != "verifying" {
		j.State = "verifying"
	} else {
		all = false
	}
	size := j.Size
	j.mu.Unlock()
	if single {
		f.Truncate(size)
	}
	s.save(j)
	if all {
		s.n.Go(func(ctx context.Context) { s.finish(j) })
	}
	return nil
}

func (s *Service) finish(j *Job) {
	f, err := os.Open(j.partPath())
	if err != nil {
		s.fail(j, "partial file missing: "+err.Error())
		return
	}
	h := sha256.New()
	_, err = io.CopyBuffer(h, f, make([]byte, 1<<20))
	f.Close()
	if err != nil {
		s.fail(j, "reading the finished file: "+err.Error())
		return
	}
	sum := hex.EncodeToString(h.Sum(nil))
	if j.SHA256 != "" && sum != j.SHA256 {
		s.fail(j, fmt.Sprintf("sha256 mismatch: expected %s, got %s; the file was deleted", j.SHA256, sum))
		return
	}
	if s.n.Cfg.SyncFiles() {
		if f, err := os.OpenFile(j.partPath(), os.O_RDWR, 0); err == nil {
			err = f.Sync()
			f.Close()
			if err != nil {
				s.fail(j, "flushing the file to disk: "+err.Error())
				return
			}
		}
	}
	if err := os.Rename(j.partPath(), j.Path); err != nil {
		s.fail(j, "moving the file into place: "+err.Error())
		return
	}
	j.mu.Lock()
	j.State, j.Sum = "done", sum
	j.mu.Unlock()
	s.save(j)
	close(j.finished)
	s.n.RefreshSelf()
	s.n.Log.Printf("download %s done: %s sha256 %s", j.ID, j.Path, sum)
}

type jobReq struct {
	Job   string      `json:"job"`
	Seg   int         `json:"seg"`
	Probe probeResult `json:"probe"`
	Err   string      `json:"error,omitempty"`
}

func (s *Service) ownedJob(id string) (*Job, error) {
	s.mu.Lock()
	j := s.owned[id]
	s.mu.Unlock()
	if j == nil {
		return nil, wire.Errorf("no such job")
	}
	return j, nil
}

func (s *Service) handleClaim(ctx context.Context, c *wire.Conn, env *wire.Envelope) error {
	var req jobReq
	if err := env.Decode(&req); err != nil {
		return err
	}
	j, err := s.ownedJob(req.Job)
	if err != nil {
		return c.Send("claim", claimResp{Kind: "done"}, 0)
	}
	return c.Send("claim", s.claim(j, c.Peer), 0)
}

func (s *Service) handleProbe(ctx context.Context, c *wire.Conn, env *wire.Envelope) error {
	var req jobReq
	if err := env.Decode(&req); err != nil {
		return err
	}
	j, err := s.ownedJob(req.Job)
	if err != nil {
		return err
	}
	s.probed(j, c.Peer, req.Probe)
	return c.Send("ok", nil, 0)
}

func (s *Service) handleFail(ctx context.Context, c *wire.Conn, env *wire.Envelope) error {
	var req jobReq
	if err := env.Decode(&req); err != nil {
		return err
	}
	j, err := s.ownedJob(req.Job)
	if err != nil {
		return err
	}
	s.n.Log.Printf("download %s: %s could not fetch segment %d: %s", j.ID, c.PeerName, req.Seg, req.Err)
	s.released(j, req.Seg, c.Peer)
	return c.Send("ok", nil, 0)
}

const chunkMax = 1 << 20

func (s *Service) handleSeg(ctx context.Context, c *wire.Conn, env *wire.Envelope) error {
	var req jobReq
	if err := env.Decode(&req); err != nil {
		return err
	}
	j, err := s.ownedJob(req.Job)
	if err != nil {
		return mesh.ErrClose // cannot drain an unknown stream safely
	}
	buf := make([]byte, chunkMax)
	peer := c.Peer
	next := func() ([]byte, error) {
		c.SetReadDeadline(time.Now().Add(2 * time.Minute))
		e, err := c.Recv()
		if err != nil {
			return nil, err
		}
		switch e.T {
		case "end":
			return nil, io.EOF
		case "chunk":
			if e.N <= 0 || e.N > chunkMax {
				return nil, errors.New("bad chunk")
			}
			if _, err := io.ReadFull(c.R, buf[:e.N]); err != nil {
				return nil, err
			}
			s.n.AddData(peer, e.N, 0)
			return buf[:e.N], nil
		case "abort":
			return nil, errors.New("helper aborted: " + e.Err)
		}
		return nil, errors.New("unexpected frame " + e.T)
	}
	if err := s.receive(j, req.Seg, peer, next); err != nil {
		var re *wire.RemoteError
		if errors.As(err, &re) {
			return wire.Errorf("%v", err)
		}
		return fmt.Errorf("segment %d: %v", req.Seg, err)
	}
	c.SetReadDeadline(time.Time{})
	return c.Send("ok", nil, 0)
}

// ---- helper side ----

// owner is how a helper talks to a job's owner: locally or over the mesh.
type owner interface {
	claim(ctx context.Context) (claimResp, error)
	probe(ctx context.Context, p probeResult) error
	fail(ctx context.Context, seg int, msg string)
	upload(ctx context.Context, seg int, body io.Reader) error
}

type localOwner struct {
	s *Service
	j *Job
}

func (o *localOwner) claim(ctx context.Context) (claimResp, error) {
	return o.s.claim(o.j, o.s.n.ID), nil
}
func (o *localOwner) probe(ctx context.Context, p probeResult) error {
	o.s.probed(o.j, o.s.n.ID, p)
	return nil
}
func (o *localOwner) fail(ctx context.Context, seg int, msg string) {
	o.s.released(o.j, seg, o.s.n.ID)
}
func (o *localOwner) upload(ctx context.Context, seg int, body io.Reader) error {
	buf := make([]byte, chunkMax)
	return o.s.receive(o.j, seg, o.s.n.ID, func() ([]byte, error) {
		n, err := io.ReadFull(body, buf)
		if n > 0 {
			return buf[:n], nil
		}
		if err == io.ErrUnexpectedEOF {
			err = io.EOF
		}
		return nil, err
	})
}

type remoteOwner struct {
	s     *Service
	id    string // owner node ID
	jobID string
}

func (o *remoteOwner) claim(ctx context.Context) (claimResp, error) {
	var r claimResp
	err := o.s.n.Do(ctx, o.id, func(c *wire.Conn) error { return c.Call("dl.claim", jobReq{Job: o.jobID}, &r) })
	return r, err
}

func (o *remoteOwner) probe(ctx context.Context, p probeResult) error {
	return o.s.n.Do(ctx, o.id, func(c *wire.Conn) error { return c.Call("dl.probe", jobReq{Job: o.jobID, Probe: p}, nil) })
}

func (o *remoteOwner) fail(ctx context.Context, seg int, msg string) {
	o.s.n.Do(ctx, o.id, func(c *wire.Conn) error {
		return c.Call("dl.fail", jobReq{Job: o.jobID, Seg: seg, Err: msg}, nil)
	})
}

// upload streams body to the owner in chunk frames. It is not retried: a
// broken stream releases the segment on the owner side.
func (o *remoteOwner) upload(ctx context.Context, seg int, body io.Reader) error {
	c, _, err := o.s.n.Get(ctx, o.id)
	if err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	err = func() error {
		if err := c.Send("dl.seg", jobReq{Job: o.jobID, Seg: seg}, 0); err != nil {
			return err
		}
		buf := make([]byte, chunkMax)
		for {
			n, rerr := io.ReadAtLeast(body, buf, 64<<10)
			if rerr == io.ErrUnexpectedEOF {
				rerr = io.EOF
			}
			if n > 0 {
				if err := c.Send("chunk", nil, int64(n)); err != nil {
					return err
				}
				if _, err := c.W.Write(buf[:n]); err != nil {
					return err
				}
				if err := c.Flush(); err != nil {
					return err
				}
				o.s.n.AddData(o.id, 0, int64(n))
			}
			if rerr == io.EOF {
				break
			}
			if rerr != nil {
				c.SendFlush("abort", nil, 0)
				return fmt.Errorf("reading from the source: %v", rerr)
			}
		}
		if err := c.SendFlush("end", nil, 0); err != nil {
			return err
		}
		c.SetReadDeadline(time.Now().Add(2 * time.Minute))
		_, err := c.Recv()
		return err
	}()
	if err != nil {
		c.Close()
		return err
	}
	o.s.n.Put(c)
	return nil
}

// scan starts helpers for active jobs seen in gossip.
func (s *Service) scan() {
	if s.egress == "none" {
		return
	}
	for _, r := range s.n.Records() {
		if !r.Fresh || r.ID == s.n.ID {
			continue
		}
		for _, jr := range r.Jobs {
			key := r.ID + "/" + jr.ID
			s.mu.Lock()
			if s.helping[key] {
				s.mu.Unlock()
				continue
			}
			s.helping[key] = true
			s.mu.Unlock()
			o := &remoteOwner{s: s, id: r.ID, jobID: jr.ID}
			name := r.Name
			ok := s.n.Go(func(ctx context.Context) {
				s.n.Log.Printf("helping %s download %s", name, jr.URL)
				s.help(ctx, o, nil)
				s.mu.Lock()
				delete(s.helping, key)
				s.mu.Unlock()
			})
			if !ok {
				s.mu.Lock()
				delete(s.helping, key)
				s.mu.Unlock()
			}
		}
	}
}

func (s *Service) startLocalHelper(j *Job) {
	if s.egress == "none" {
		return
	}
	s.n.Go(func(ctx context.Context) { s.help(ctx, &localOwner{s: s, j: j}, j.finished) })
}

// help runs worker loops for one job until the owner says it is done.
func (s *Service) help(ctx context.Context, o owner, finished <-chan struct{}) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if finished != nil {
		go func() {
			select {
			case <-finished:
				cancel()
			case <-ctx.Done():
			}
		}()
	}
	first, err := o.claim(ctx)
	conns := 4
	if err == nil && first.Conns > 0 {
		conns = first.Conns
	}
	var wg sync.WaitGroup
	for w := 0; w < conns; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			var pending *claimResp
			if w == 0 && err == nil {
				pending = &first
			}
			s.helperLoop(ctx, o, pending)
		}(w)
	}
	wg.Wait()
}

func (s *Service) helperLoop(ctx context.Context, o owner, pending *claimResp) {
	fails := 0
	for ctx.Err() == nil {
		var r claimResp
		if pending != nil {
			r, pending = *pending, nil
		} else {
			var err error
			r, err = o.claim(ctx)
			if err != nil {
				fails++
				if fails > 30 {
					return // owner gone for good
				}
				mesh.Sleep(ctx, time.Second)
				continue
			}
		}
		fails = 0
		switch r.Kind {
		case "done":
			return
		case "wait":
			mesh.Sleep(ctx, 300*time.Millisecond)
		case "probe":
			p := s.probe(ctx, r.URL)
			if err := o.probe(ctx, p); err != nil {
				mesh.Sleep(ctx, time.Second)
			}
		case "seg":
			if err := s.fetchSeg(ctx, o, r); err != nil && ctx.Err() == nil {
				s.n.Log.Printf("download helper: segment %d failed: %v", r.Seg, err)
				o.fail(ctx, r.Seg, err.Error())
				mesh.Sleep(ctx, 500*time.Millisecond)
			}
		default:
			mesh.Sleep(ctx, time.Second)
		}
	}
}

func (s *Service) request(ctx context.Context, u string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "chatmesh/"+s.n.Version+" ("+s.n.Name()+")")
	return req, nil
}

func (s *Service) probe(ctx context.Context, u string) probeResult {
	req, err := s.request(ctx, u)
	if err != nil {
		return probeResult{Err: err.Error()}
	}
	req.Header.Set("Range", "bytes=0-0")
	resp, err := s.client.Do(req)
	if err != nil {
		return probeResult{Err: err.Error()}
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusPartialContent:
		total := parseTotal(resp.Header.Get("Content-Range"))
		if total < 0 {
			return probeResult{Size: -1, Why: "no total size in Content-Range"}
		}
		etag := resp.Header.Get("ETag")
		if strings.HasPrefix(etag, "W/") {
			etag = ""
		}
		if etag == "" {
			etag = resp.Header.Get("Last-Modified")
		}
		return probeResult{Size: total, Range: true, ETag: etag}
	case http.StatusOK:
		return probeResult{Size: resp.ContentLength, Why: "it answered a range request with the whole file (HTTP 200)"}
	default:
		return probeResult{Err: "HTTP " + resp.Status}
	}
}

func parseTotal(cr string) int64 {
	i := strings.LastIndexByte(cr, '/')
	if i < 0 {
		return -1
	}
	n, err := strconv.ParseInt(strings.TrimSpace(cr[i+1:]), 10, 64)
	if err != nil {
		return -1
	}
	return n
}

func (s *Service) fetchSeg(ctx context.Context, o owner, r claimResp) error {
	req, err := s.request(ctx, r.URL)
	if err != nil {
		return err
	}
	if r.Range {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", r.Off, r.Off+r.Len-1))
		if r.ETag != "" {
			req.Header.Set("If-Range", r.ETag)
		}
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var body io.Reader = resp.Body
	if r.Range {
		if resp.StatusCode != http.StatusPartialContent {
			return fmt.Errorf("the server answered %s to a range request (file changed?)", resp.Status)
		}
		if !strings.HasPrefix(resp.Header.Get("Content-Range"), fmt.Sprintf("bytes %d-", r.Off)) {
			return errors.New("the server returned a different range")
		}
		body = io.LimitReader(resp.Body, r.Len)
	} else if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %s", resp.Status)
	}
	return o.upload(ctx, r.Seg, body)
}
