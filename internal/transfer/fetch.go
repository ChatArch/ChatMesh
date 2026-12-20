package transfer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ChatArch/ChatMesh/internal/mesh"
	"github.com/ChatArch/ChatMesh/internal/store"
	"github.com/ChatArch/ChatMesh/internal/wire"
)

// FetchStatus is the progress of one transfer into this node.
type FetchStatus struct {
	ID      string           `json:"id"`
	Name    string           `json:"name"`
	Root    string           `json:"root,omitempty"`
	Total   int64            `json:"total"`
	Done    int64            `json:"done"`
	State   string           `json:"state"` // running, done, failed, stopped (or a waiting note)
	Err     string           `json:"error,omitempty"`
	Note    string           `json:"note,omitempty"`
	Rate    float64          `json:"rate"` // bytes/s during this run
	Started time.Time        `json:"started"`
	From    map[string]int64 `json:"from,omitempty"` // payload bytes per source name
	Private bool             `json:"private,omitempty"`
}

// Fetch is one transfer of a manifest into a local holding.
type Fetch struct {
	svc   *Service
	H     *store.Holding
	fixed []string      // fixed sources (send); nil means every reachable member
	stall time.Duration // give up after this long with no holder reachable and no progress

	started   time.Time
	startDone int64
	done      atomic.Int64

	mu       sync.Mutex
	state    string
	err      string
	note     string
	from     map[string]*atomic.Int64
	cancel   context.CancelFunc
	finished chan struct{}
	sch      *scheduler
}

func (f *Fetch) pendingBits() []byte {
	f.mu.Lock()
	sch := f.sch
	f.mu.Unlock()
	if sch == nil {
		return nil
	}
	return sch.inflightBits(len(f.H.Blocks()))
}

func newFetch(s *Service, h *store.Holding, sources []string, stall time.Duration) *Fetch {
	if stall <= 0 {
		stall = s.n.Cfg.Stall()
	}
	f := &Fetch{svc: s, H: h, fixed: sources, stall: stall, started: time.Now(), state: "running",
		from: map[string]*atomic.Int64{}, finished: make(chan struct{})}
	f.done.Store(h.DoneBytes())
	f.startDone = f.done.Load()
	return f
}

// Running reports whether the transfer is still going.
func (f *Fetch) Running() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.state == "running"
}

// Finished is closed when the transfer ends.
func (f *Fetch) Finished() <-chan struct{} { return f.finished }

// Stop cancels the transfer.
func (f *Fetch) Stop() {
	f.mu.Lock()
	c := f.cancel
	f.mu.Unlock()
	if c != nil {
		c()
	}
}

// Status reports progress.
func (f *Fetch) Status() FetchStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	st := FetchStatus{ID: f.H.ID, Name: f.H.M.Name, Root: f.H.Root, Total: f.H.Size(), Done: f.done.Load(),
		State: f.state, Err: f.err, Note: f.note, Started: f.started, Private: f.H.Private, From: map[string]int64{}}
	if el := time.Since(f.started).Seconds(); el > 0 {
		st.Rate = float64(st.Done-f.startDone) / el
	}
	for id, c := range f.from {
		st.From[f.svc.n.Members.Name(id)] = c.Load()
	}
	return st
}

func (f *Fetch) finish(err error) {
	f.mu.Lock()
	switch {
	case err == nil:
		f.state = "done"
		f.done.Store(f.H.Size())
	case errors.Is(err, context.Canceled):
		f.state = "stopped"
	default:
		f.state = "failed"
		f.err = err.Error()
	}
	f.mu.Unlock()
	close(f.finished)
}

func (f *Fetch) setNote(s string) {
	f.mu.Lock()
	f.note = s
	f.mu.Unlock()
}

func (f *Fetch) addFrom(src string, n int) {
	f.mu.Lock()
	c := f.from[src]
	if c == nil {
		c = &atomic.Int64{}
		f.from[src] = c
	}
	f.mu.Unlock()
	c.Add(int64(n))
}

func (f *Fetch) run(ctx context.Context) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	f.mu.Lock()
	f.cancel = cancel
	f.mu.Unlock()
	err := f.transfer(ctx)
	var stalled *stallError
	if err == nil {
		os.Remove(f.svc.jobPath(f.H.ID))
		f.svc.n.Log.Printf("finished %s into %s", f.H.M.Name, f.H.Root)
	} else if errors.As(err, &stalled) {
		os.Remove(f.svc.jobPath(f.H.ID)) // no automatic resume; the blocks stay for the next fetch
		f.svc.n.Log.Printf("transfer of %s gave up: %v", f.H.M.Name, err)
	} else if ctx.Err() == nil {
		f.svc.n.Log.Printf("transfer of %s failed: %v", f.H.M.Name, err)
	}
	f.finish(err)
}

func (f *Fetch) transfer(ctx context.Context) error {
	h := f.H
	if h.Complete() {
		return nil
	}
	blocks := h.Blocks()
	bm := h.Done()
	existed := make([]bool, len(h.M.Files))
	for fi, file := range h.M.Files {
		p := h.FilePath(fi)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		st, err := os.Stat(p)
		if err == nil {
			if !st.Mode().IsRegular() {
				return fmt.Errorf("%s exists and is not a regular file", p)
			}
			existed[fi] = st.Size() > 0
		}
		fh, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			return err
		}
		if err == nil && (st == nil || st.Size() != file.Size) {
			err = fh.Truncate(file.Size)
		}
		fh.Close()
		if err != nil {
			return err
		}
	}
	// Blocks marked done by an earlier run, or present in files that were
	// already there, are checked locally instead of transferred again.
	hadBitmap := bm.Count() > 0
	var cand []int
	for i, b := range blocks {
		if bm.Has(i) || (!hadBitmap && existed[b.File]) {
			cand = append(cand, i)
		}
	}
	if err := f.verifyLocal(ctx, cand); err != nil {
		return err
	}
	f.svc.st.SaveBitmap(h)
	f.done.Store(h.DoneBytes())
	f.mu.Lock()
	f.startDone = f.done.Load()
	f.started = time.Now()
	f.mu.Unlock()

	byHash := map[string]*group{}
	var groups []*group
	for i, b := range blocks {
		if bm.Has(i) {
			continue
		}
		g := byHash[b.Hash]
		if g == nil {
			g = &group{hash: b.Hash, n: b.Len}
			byHash[b.Hash] = g
			groups = append(groups, g)
		}
		g.idxs = append(g.idxs, i)
	}
	if len(groups) > 0 {
		if err := f.pull(ctx, groups); err != nil {
			return err
		}
	}
	if f.svc.n.Cfg.SyncFiles() {
		if err := syncFiles(h); err != nil {
			return err
		}
	}
	for fi, file := range h.M.Files {
		p := h.FilePath(fi)
		if file.Mode != 0 {
			os.Chmod(p, fs.FileMode(file.Mode)&fs.ModePerm)
		}
	}
	if err := f.svc.st.MarkComplete(h); err != nil {
		return err
	}
	f.svc.n.RefreshSelf()
	return nil
}

// syncFiles flushes every file of a holding, and the directories holding
// them, to stable storage, so "done" survives a power cut.
func syncFiles(h *store.Holding) error {
	dirs := map[string]bool{}
	for fi := range h.M.Files {
		p := h.FilePath(fi)
		fh, err := os.OpenFile(p, os.O_RDWR, 0)
		if err != nil {
			return err
		}
		err = fh.Sync()
		fh.Close()
		if err != nil {
			return fmt.Errorf("flushing %s to disk: %v", p, err)
		}
		for d := filepath.Dir(p); len(d) >= len(h.Root); d = filepath.Dir(d) {
			dirs[d] = true
			if d == h.Root || d == filepath.Dir(d) {
				break
			}
		}
	}
	for d := range dirs {
		if dh, err := os.Open(d); err == nil {
			dh.Sync() // not every system can sync a directory; the files are what matters
			dh.Close()
		}
	}
	return nil
}

// stallError ends a fetch that had no reachable holder and no progress for
// the stall timeout.
type stallError struct{ msg string }

func (e *stallError) Error() string { return e.msg }

func workerCount() int {
	n := runtime.NumCPU()
	if n > 8 {
		n = 8
	}
	return n
}

func (f *Fetch) verifyLocal(ctx context.Context, idxs []int) error {
	if len(idxs) == 0 {
		return nil
	}
	h := f.H
	blocks := h.Blocks()
	ch := make(chan int)
	var wg sync.WaitGroup
	for w := 0; w < workerCount(); w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			buf := make([]byte, h.M.BlockSize)
			for i := range ch {
				b := blocks[i]
				ok := false
				if fh, err := os.Open(h.FilePath(b.File)); err == nil {
					n, _ := fh.ReadAt(buf[:b.Len], b.Off)
					fh.Close()
					ok = int64(n) == b.Len && store.HashBlock(buf[:b.Len]) == b.Hash
				}
				if ok {
					h.Done().Set(i)
				} else {
					h.Done().Clear(i)
				}
			}
		}()
	}
	for _, i := range idxs {
		select {
		case ch <- i:
		case <-ctx.Done():
		}
	}
	close(ch)
	wg.Wait()
	return ctx.Err()
}

type blockData struct {
	g   *group
	buf *[]byte
	n   int
	src string
}

var blockBufs sync.Pool

func getBuf(size int64) *[]byte {
	if v := blockBufs.Get(); v != nil {
		bp := v.(*[]byte)
		if int64(cap(*bp)) >= size {
			*bp = (*bp)[:size]
			return bp
		}
	}
	b := make([]byte, size)
	return &b
}

func putBuf(bp *[]byte) { blockBufs.Put(bp) }

// startOffset spreads concurrent receivers over the file: each starts at a
// different region (by its rank among members), so they pull different
// blocks from the origin and swap the rest among themselves.
func (f *Fetch) startOffset(n int) (offset, region int) {
	full := map[string]bool{} // members that already hold the whole manifest are not receivers
	for _, r := range f.svc.n.Records() {
		for _, m := range r.Manifests {
			if m.ID == f.H.ID && m.Complete && r.ID != f.svc.n.ID {
				full[r.ID] = true
			}
		}
	}
	var ms []string
	for _, c := range f.svc.n.Members.List() {
		if !full[c.ID()] {
			ms = append(ms, c.ID())
		}
	}
	region = n / len(ms)
	if region < 1 {
		region = 1
	}
	for i, id := range ms {
		if id == f.svc.n.ID {
			return i * n / len(ms), region
		}
	}
	return 0, region
}

func (f *Fetch) sources() []string {
	if f.fixed != nil {
		return f.fixed
	}
	return f.svc.n.AliveMembers()
}

// pull fetches the given block groups from all sources until every one is done.
func (f *Fetch) pull(ctx context.Context, groups []*group) error {
	h := f.H
	n := f.svc.n
	off, region := f.startOffset(len(groups))
	sch := newScheduler(groups, off, region)
	f.mu.Lock()
	f.sch = sch
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.sch = nil
		f.mu.Unlock()
	}()
	pctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var fatalOnce sync.Once
	var fatal error
	fail := func(err error) { fatalOnce.Do(func() { fatal = err; cancel() }) }

	nver := workerCount()
	results := make(chan *blockData, nver*2)
	var vwg sync.WaitGroup
	for v := 0; v < nver; v++ {
		vwg.Add(1)
		go func() {
			defer vwg.Done()
			f.verifier(sch, results, fail)
		}()
	}
	saverDone := make(chan struct{})
	go func() {
		defer close(saverDone)
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for {
			select {
			case <-pctx.Done():
				return
			case <-t.C:
				if err := f.svc.st.SaveBitmap(h); err != nil {
					n.Log.Printf("saving progress of %s: %v", h.M.Name, err)
				}
			}
		}
	}()

	conns := n.Cfg.ConnsPerSource()
	started := map[string]bool{}
	var wwg sync.WaitGroup
	lastDone, lastMove := f.done.Load(), time.Now()
	var lostSince time.Time
loop:
	for !sch.finished() {
		srcs := f.sources()
		f.refreshHave(pctx, sch, srcs)
		if d := f.done.Load(); d != lastDone {
			lastDone, lastMove = d, time.Now()
		}
		if sch.reachable() {
			lostSince = time.Time{}
			f.setNote("")
		} else {
			if lostSince.IsZero() {
				lostSince = time.Now()
				f.setNote("waiting: no holder reachable")
			}
			since := lostSince
			if lastMove.After(since) {
				since = lastMove
			}
			if time.Since(since) > f.stall {
				left := sch.remaining()
				fail(&stallError{fmt.Sprintf("no holder of %s has been reachable for %s and nothing arrived; %d of %d blocks are kept, fetch again to resume",
					h.M.Name, f.stall.Round(time.Second), len(h.Blocks())-left, len(h.Blocks()))})
				break loop
			}
		}
		for _, s := range srcs {
			if started[s] {
				continue
			}
			started[s] = true
			for k := 0; k < conns; k++ {
				wwg.Add(1)
				go func(s string) {
					defer wwg.Done()
					f.worker(pctx, sch, s, results)
				}(s)
			}
		}
		select {
		case <-pctx.Done():
			break loop
		case <-sch.doneCh:
			break loop
		case <-time.After(500 * time.Millisecond):
		}
	}
	cancel()
	wwg.Wait()
	close(results)
	vwg.Wait()
	<-saverDone
	f.svc.st.SaveBitmap(h)
	if fatal != nil {
		return fatal
	}
	if !sch.finished() {
		if err := ctx.Err(); err != nil {
			return err
		}
		return errors.New("stopped before all blocks arrived")
	}
	return nil
}

func (f *Fetch) refreshHave(ctx context.Context, sch *scheduler, srcs []string) {
	var wg sync.WaitGroup
	sch.keepOnly(srcs)
	for _, s := range srcs {
		wg.Add(1)
		go func(s string) {
			defer wg.Done()
			qctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			var resp haveResp
			err := f.svc.n.Do(qctx, s, func(c *wire.Conn) error { return c.Call("have", idReq{ID: f.H.ID}, &resp) })
			if err != nil || resp.None {
				sch.setHave(s, nil)
				return
			}
			sch.setHave(s, &srcHave{complete: resp.Complete, bits: resp.Bits, pending: resp.Pending})
		}(s)
	}
	wg.Wait()
}

func (f *Fetch) worker(ctx context.Context, sch *scheduler, src string, results chan<- *blockData) {
	fails := 0
	for ctx.Err() == nil {
		g := sch.pick(src)
		if g == nil {
			if !mesh.Sleep(ctx, 100*time.Millisecond) {
				return
			}
			continue
		}
		bp := getBuf(g.n)
		n, err := f.getBlock(ctx, src, g, *bp)
		if err != nil {
			putBuf(bp)
			var re *wire.RemoteError
			if errors.As(err, &re) {
				sch.missing(src, g)
				continue
			}
			sch.release(g)
			if ctx.Err() != nil {
				return
			}
			fails++
			sch.setHave(src, nil) // stop using this source until its next have reply
			back := time.Duration(fails) * 200 * time.Millisecond
			if back > 2*time.Second {
				back = 2 * time.Second
			}
			if !mesh.Sleep(ctx, back) {
				return
			}
			continue
		}
		fails = 0
		select {
		case results <- &blockData{g: g, buf: bp, n: n, src: src}:
		case <-ctx.Done():
			putBuf(bp)
			sch.release(g)
			return
		}
	}
}

func (f *Fetch) getBlock(ctx context.Context, src string, g *group, buf []byte) (int, error) {
	got := 0
	err := f.svc.n.Do(ctx, src, func(c *wire.Conn) error {
		c.SetDeadline(time.Now().Add(60 * time.Second))
		if err := c.SendFlush("get", getReq{H: g.hash, M: f.H.ID}, 0); err != nil {
			return err
		}
		env, err := c.Recv()
		if err != nil {
			return err
		}
		if env.N != g.n {
			return fmt.Errorf("block size mismatch (%d, want %d)", env.N, g.n)
		}
		if _, err := io.ReadFull(c.R, buf[:env.N]); err != nil {
			return err
		}
		got = int(env.N)
		return nil
	})
	if err == nil {
		f.svc.n.AddData(src, int64(got), 0)
		f.addFrom(src, got)
	}
	return got, err
}

func (f *Fetch) verifier(sch *scheduler, results <-chan *blockData, fail func(error)) {
	h := f.H
	blocks := h.Blocks()
	for d := range results {
		data := (*d.buf)[:d.n]
		if store.HashBlock(data) != d.g.hash {
			f.svc.n.Log.Printf("block from %s failed its hash check; asking elsewhere", f.svc.n.Members.Name(d.src))
			putBuf(d.buf)
			sch.missing(d.src, d.g)
			continue
		}
		var werr error
		for _, i := range d.g.idxs {
			b := blocks[i]
			if werr = writeAt(h.FilePath(b.File), b.Off, data); werr != nil {
				break
			}
		}
		putBuf(d.buf)
		if werr != nil {
			sch.release(d.g)
			fail(fmt.Errorf("writing: %v", werr))
			continue
		}
		for _, i := range d.g.idxs {
			h.Done().Set(i)
		}
		f.done.Add(d.g.n * int64(len(d.g.idxs)))
		sch.complete(d.g)
	}
}

func writeAt(p string, off int64, data []byte) error {
	fh, err := os.OpenFile(p, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	if _, err := fh.WriteAt(data, off); err != nil {
		fh.Close()
		return err
	}
	return fh.Close()
}

// ---- scheduler ----

type group struct {
	hash  string
	n     int64
	idxs  []int
	state int8 // 0 needed, 1 in flight, 2 done
}

type srcHave struct {
	complete bool
	bits     []byte
	pending  []byte // blocks that receiver is fetching right now
	missing  map[*group]bool
}

// dupWait is how long a block another receiver is already fetching is left
// to it before this node fetches it too.
const dupWait = 3 * time.Second

type scheduler struct {
	mu     sync.Mutex
	groups []*group
	left   int
	have   map[string]*srcHave
	offset int
	region int
	doneCh chan struct{}
	seen   map[*group]time.Time // first time a block was seen pending elsewhere
}

func newScheduler(groups []*group, offset, region int) *scheduler {
	return &scheduler{groups: groups, left: len(groups), have: map[string]*srcHave{}, offset: offset, region: region,
		doneCh: make(chan struct{}), seen: map[*group]time.Time{}}
}

func (s *scheduler) reachable() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.have) > 0
}

// remaining counts blocks (not groups) still needed.
func (s *scheduler) remaining() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, g := range s.groups {
		if g.state != 2 {
			n += len(g.idxs)
		}
	}
	return n
}

func (s *scheduler) finished() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.left == 0
}

func (s *scheduler) setHave(src string, h *srcHave) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if h == nil {
		delete(s.have, src)
		return
	}
	s.have[src] = h
}

func (s *scheduler) keepOnly(srcs []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	keep := map[string]bool{}
	for _, x := range srcs {
		keep[x] = true
	}
	for x := range s.have {
		if !keep[x] {
			delete(s.have, x)
		}
	}
}

func (s *scheduler) has(h *srcHave, g *group) bool {
	if h == nil || h.missing[g] {
		return false
	}
	if h.complete {
		return true
	}
	for _, i := range g.idxs {
		if store.HasBit(h.bits, i) {
			return true
		}
	}
	return false
}

// pick chooses a needed block that src has. Blocks few sources have come
// first (rarest first). Each receiver works through its own region of the
// file in order, then picks at random among the rarest blocks, so parallel
// receivers seldom ask the origin for the same block.
func (s *scheduler) pick(src string) *group {
	s.mu.Lock()
	defer s.mu.Unlock()
	h := s.have[src]
	if h == nil || s.left == 0 {
		return nil
	}
	n := len(s.groups)
	var cands []*group
	bestA := 1 << 30
	for k := 0; k < n; k++ {
		g := s.groups[(s.offset+k)%n]
		if g.state != 0 || !s.has(h, g) {
			continue
		}
		if s.pendingElsewhere(src, g) {
			t0, ok := s.seen[g]
			if !ok {
				s.seen[g] = time.Now()
				continue
			}
			if time.Since(t0) < dupWait {
				continue
			}
		}
		a := 0
		for _, oh := range s.have {
			if s.has(oh, g) {
				a++
				if a > bestA {
					break
				}
			}
		}
		if a <= 1 && k < s.region && len(cands) == 0 {
			cands = []*group{g} // next block of our own region
			break
		}
		if a < bestA {
			bestA = a
			cands = cands[:0]
		}
		if a == bestA {
			cands = append(cands, g)
		}
	}
	if len(cands) == 0 {
		return nil
	}
	best := cands[rand.Intn(len(cands))]
	best.state = 1
	return best
}

func (s *scheduler) pendingElsewhere(src string, g *group) bool {
	for name, oh := range s.have {
		if name == src || len(oh.pending) == 0 {
			continue
		}
		for _, i := range g.idxs {
			if store.HasBit(oh.pending, i) && !store.HasBit(oh.bits, i) {
				return true
			}
		}
	}
	return false
}

func (s *scheduler) inflightBits(n int) []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	b := make([]byte, (n+7)/8)
	for _, g := range s.groups {
		if g.state == 1 {
			for _, i := range g.idxs {
				b[i/8] |= 1 << (i % 8)
			}
		}
	}
	return b
}

func (s *scheduler) complete(g *group) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if g.state == 2 {
		return
	}
	g.state = 2
	s.left--
	if s.left == 0 {
		close(s.doneCh)
	}
}

func (s *scheduler) release(g *group) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if g.state == 1 {
		g.state = 0
	}
}

func (s *scheduler) missing(src string, g *group) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if h := s.have[src]; h != nil {
		if h.missing == nil {
			h.missing = map[*group]bool{}
		}
		h.missing[g] = true
	}
	if g.state == 1 {
		g.state = 0
	}
}
