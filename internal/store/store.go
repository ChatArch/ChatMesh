package store

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/ChatArch/ChatMesh/internal/fsutil"
)

// Bitmap marks finished blocks.
type Bitmap struct {
	mu    sync.Mutex
	n     int
	b     []byte
	count int
	ver   int64
}

// NewBitmap makes an empty bitmap for n blocks.
func NewBitmap(n int) *Bitmap { return &Bitmap{n: n, b: make([]byte, (n+7)/8)} }

// BitmapFrom restores a bitmap; extra bits are ignored.
func BitmapFrom(n int, data []byte) *Bitmap {
	bm := NewBitmap(n)
	for i := 0; i < n; i++ {
		if i/8 < len(data) && data[i/8]&(1<<(i%8)) != 0 {
			bm.b[i/8] |= 1 << (i % 8)
			bm.count++
		}
	}
	return bm
}

// Set marks block i; it reports whether it was new.
func (bm *Bitmap) Set(i int) bool {
	bm.mu.Lock()
	defer bm.mu.Unlock()
	if bm.b[i/8]&(1<<(i%8)) != 0 {
		return false
	}
	bm.b[i/8] |= 1 << (i % 8)
	bm.count++
	bm.ver++
	return true
}

// Clear unmarks block i.
func (bm *Bitmap) Clear(i int) {
	bm.mu.Lock()
	defer bm.mu.Unlock()
	if bm.b[i/8]&(1<<(i%8)) != 0 {
		bm.b[i/8] &^= 1 << (i % 8)
		bm.count--
		bm.ver++
	}
}

// Has reports whether block i is marked.
func (bm *Bitmap) Has(i int) bool {
	bm.mu.Lock()
	defer bm.mu.Unlock()
	return bm.b[i/8]&(1<<(i%8)) != 0
}

// Count is the number of marked blocks.
func (bm *Bitmap) Count() int {
	bm.mu.Lock()
	defer bm.mu.Unlock()
	return bm.count
}

// Bytes copies the raw bits and returns the version they correspond to.
func (bm *Bitmap) Bytes() ([]byte, int64) {
	bm.mu.Lock()
	defer bm.mu.Unlock()
	return append([]byte(nil), bm.b...), bm.ver
}

// HasBit tests bit i of a raw bitmap.
func HasBit(b []byte, i int) bool { return i/8 < len(b) && b[i/8]&(1<<(i%8)) != 0 }

// Holding is a manifest this node can serve blocks of: a published source or
// a (possibly partial) received copy.
type Holding struct {
	ID      string
	M       *Manifest
	Root    string
	Private bool // never announced (send); the receiver also keeps it private

	complete atomic.Bool
	done     *Bitmap // nil when complete
	blocks   []Block
	size     int64
	savedVer int64
}

// Complete reports whether every block is present.
func (h *Holding) Complete() bool { return h.complete.Load() }

// Has reports whether flattened block i is present.
func (h *Holding) Has(i int) bool {
	if h.complete.Load() {
		return true
	}
	return h.done != nil && h.done.Has(i)
}

// Done is the completion bitmap of a partial holding (nil when complete).
func (h *Holding) Done() *Bitmap { return h.done }

// Blocks lists the flattened blocks.
func (h *Holding) Blocks() []Block { return h.blocks }

// Size is the total byte count.
func (h *Holding) Size() int64 { return h.size }

// FilePath is where file fi lives on this machine.
func (h *Holding) FilePath(fi int) string {
	return filepath.Join(h.Root, filepath.FromSlash(h.M.Files[fi].Path))
}

// DoneBytes counts present bytes.
func (h *Holding) DoneBytes() int64 {
	if h.complete.Load() {
		return h.size
	}
	var t int64
	for i, b := range h.blocks {
		if h.done.Has(i) {
			t += b.Len
		}
	}
	return t
}

type holdFile struct {
	Root     string `json:"root"`
	Private  bool   `json:"private,omitempty"`
	Complete bool   `json:"complete"`
}

type partsFile struct {
	Done []byte `json:"done"`
}

type loc struct {
	h *Holding
	i int
}

// Store is the set of holdings of one node.
type Store struct {
	dir, parts string
	mu         sync.RWMutex
	holds      map[string]*Holding
	index      map[string][]loc
}

// Open loads every holding from the manifests directory.
func Open(manifestsDir, partsDir string) (*Store, error) {
	for _, d := range []string{manifestsDir, partsDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
	}
	s := &Store{dir: manifestsDir, parts: partsDir, holds: map[string]*Holding{}, index: map[string][]loc{}}
	ents, err := os.ReadDir(manifestsDir)
	if err != nil {
		return nil, err
	}
	for _, e := range ents {
		name := e.Name()
		if !strings.HasSuffix(name, ".hold.json") {
			continue
		}
		id := strings.TrimSuffix(name, ".hold.json")
		var hf holdFile
		if err := fsutil.ReadJSON(filepath.Join(manifestsDir, name), &hf); err != nil {
			continue
		}
		var m Manifest
		if err := fsutil.ReadJSON(filepath.Join(manifestsDir, id+".json"), &m); err != nil || m.ID() != id {
			continue
		}
		h := newHolding(&m, hf.Root, hf.Private)
		if hf.Complete {
			h.complete.Store(true)
		} else {
			var pf partsFile
			_ = fsutil.ReadJSON(filepath.Join(partsDir, id+".json"), &pf)
			h.done = BitmapFrom(len(h.blocks), pf.Done)
			_, h.savedVer = h.done.Bytes()
		}
		s.insert(h)
	}
	return s, nil
}

func newHolding(m *Manifest, root string, private bool) *Holding {
	return &Holding{ID: m.ID(), M: m, Root: root, Private: private, blocks: m.Blocks(), size: m.Size()}
}

// NewSource makes a complete holding for files already on disk.
func NewSource(m *Manifest, root string, private bool) *Holding {
	h := newHolding(m, root, private)
	h.complete.Store(true)
	return h
}

// NewPartial makes an empty holding for a transfer into root.
func NewPartial(m *Manifest, root string, private bool) *Holding {
	h := newHolding(m, root, private)
	h.done = NewBitmap(len(h.blocks))
	return h
}

func (s *Store) insert(h *Holding) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if old := s.holds[h.ID]; old != nil {
		s.unindexLocked(old)
	}
	s.holds[h.ID] = h
	for i, b := range h.blocks {
		s.index[b.Hash] = append(s.index[b.Hash], loc{h, i})
	}
}

func (s *Store) unindexLocked(h *Holding) {
	for _, b := range h.blocks {
		l := s.index[b.Hash]
		out := l[:0]
		for _, x := range l {
			if x.h != h {
				out = append(out, x)
			}
		}
		if len(out) == 0 {
			delete(s.index, b.Hash)
		} else {
			s.index[b.Hash] = out
		}
	}
}

// Add stores a holding durably and makes its blocks servable.
func (s *Store) Add(h *Holding) error {
	if err := fsutil.WriteJSON(filepath.Join(s.dir, h.ID+".json"), h.M, 0o600); err != nil {
		return err
	}
	if err := s.writeHold(h); err != nil {
		return err
	}
	if h.done != nil {
		if err := s.SaveBitmap(h); err != nil {
			return err
		}
	}
	s.insert(h)
	return nil
}

func (s *Store) writeHold(h *Holding) error {
	return fsutil.WriteJSON(filepath.Join(s.dir, h.ID+".hold.json"), holdFile{Root: h.Root, Private: h.Private, Complete: h.Complete()}, 0o600)
}

// SaveBitmap persists the completion bitmap if it changed.
func (s *Store) SaveBitmap(h *Holding) error {
	if h.done == nil || h.Complete() {
		return nil
	}
	b, ver := h.done.Bytes()
	if ver == h.savedVer && fsutil.Exists(filepath.Join(s.parts, h.ID+".json")) {
		return nil
	}
	if err := fsutil.WriteJSON(filepath.Join(s.parts, h.ID+".json"), partsFile{Done: b}, 0o600); err != nil {
		return err
	}
	h.savedVer = ver
	return nil
}

// MarkComplete records that a partial holding has every block.
func (s *Store) MarkComplete(h *Holding) error {
	h.complete.Store(true)
	if err := s.writeHold(h); err != nil {
		return err
	}
	os.Remove(filepath.Join(s.parts, h.ID+".json"))
	return nil
}

// Get returns a holding by ID.
func (s *Store) Get(id string) *Holding {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.holds[id]
}

// Remove forgets a holding (the files stay).
func (s *Store) Remove(id string) {
	s.mu.Lock()
	h := s.holds[id]
	if h != nil {
		s.unindexLocked(h)
		delete(s.holds, id)
	}
	s.mu.Unlock()
	os.Remove(filepath.Join(s.dir, id+".json"))
	os.Remove(filepath.Join(s.dir, id+".hold.json"))
	os.Remove(filepath.Join(s.parts, id+".json"))
}

// List returns every holding, newest first.
func (s *Store) List() []*Holding {
	s.mu.RLock()
	out := make([]*Holding, 0, len(s.holds))
	for _, h := range s.holds {
		out = append(out, h)
	}
	s.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool { return out[i].M.Created > out[j].M.Created })
	return out
}

// Locate finds a present copy of a block by hash, preferring manifest prefer.
func (s *Store) Locate(hash, prefer string) (path string, off, n int64, ok bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var best *loc
	for k := range s.index[hash] {
		l := &s.index[hash][k]
		if !l.h.Has(l.i) {
			continue
		}
		if best == nil || l.h.ID == prefer {
			best = l
		}
		if l.h.ID == prefer {
			break
		}
	}
	if best == nil {
		return "", 0, 0, false
	}
	b := best.h.blocks[best.i]
	return best.h.FilePath(b.File), b.Off, b.Len, true
}

// ManifestJSON returns the canonical JSON of a manifest.
func ManifestJSON(m *Manifest) []byte {
	b, _ := json.Marshal(m)
	return b
}

// ParseManifest decodes a manifest and checks it against its ID.
func ParseManifest(b []byte, id string) (*Manifest, error) {
	var m Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	if id != "" && m.ID() != id {
		return nil, fmt.Errorf("manifest does not match its ID")
	}
	if err := m.Validate(); err != nil {
		return nil, err
	}
	return &m, nil
}

// Verify re-reads every file of a complete holding and checks each block
// against the manifest (used before handing a held build to upgrade).
func (h *Holding) Verify() error {
	buf := make([]byte, h.M.BlockSize)
	for _, b := range h.blocks {
		f, err := os.Open(h.FilePath(b.File))
		if err != nil {
			return err
		}
		n, err := f.ReadAt(buf[:b.Len], b.Off)
		f.Close()
		if int64(n) != b.Len {
			return fmt.Errorf("%s is shorter than its manifest: %v", h.FilePath(b.File), err)
		}
		if HashBlock(buf[:b.Len]) != b.Hash {
			return fmt.Errorf("%s changed since it was published", h.FilePath(b.File))
		}
	}
	for fi, file := range h.M.Files {
		st, err := os.Stat(h.FilePath(fi))
		if err != nil {
			return err
		}
		if st.Size() != file.Size {
			return fmt.Errorf("%s has another size than its manifest", h.FilePath(fi))
		}
	}
	return nil
}
