// Package store holds manifests (file lists with block hashes), the local
// holdings that can serve blocks, and per-transfer completion bitmaps.
package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

// DefaultBlockSize is the block size of new manifests.
const DefaultBlockSize = 4 << 20

// File is one file of a manifest.
type File struct {
	Path   string   `json:"path"` // slash-separated, relative, starts with the manifest's top name
	Size   int64    `json:"size"`
	Mode   uint32   `json:"mode"`
	Blocks []string `json:"blocks"` // hex SHA-256 of each block
}

// Manifest describes a file or directory as fixed-size blocks.
type Manifest struct {
	Name      string `json:"name"`
	Created   int64  `json:"created"`
	BlockSize int64  `json:"block_size"`
	Files     []File `json:"files"`
}

// Block locates one block of a manifest in flattened order.
type Block struct {
	File int
	Off  int64
	Len  int64
	Hash string
}

// ID is the SHA-256 of the manifest's canonical JSON.
func (m *Manifest) ID() string {
	b, _ := json.Marshal(m)
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// Size is the total byte count.
func (m *Manifest) Size() int64 {
	var t int64
	for _, f := range m.Files {
		t += f.Size
	}
	return t
}

// Blocks lists every block in file order.
func (m *Manifest) Blocks() []Block {
	var out []Block
	for fi, f := range m.Files {
		for bi, h := range f.Blocks {
			off := int64(bi) * m.BlockSize
			n := m.BlockSize
			if off+n > f.Size {
				n = f.Size - off
			}
			out = append(out, Block{File: fi, Off: off, Len: n, Hash: h})
		}
	}
	return out
}

// Validate checks a manifest received from another node, including that no
// path can escape the target directory.
func (m *Manifest) Validate() error {
	if m.BlockSize <= 0 || m.BlockSize > 64<<20 {
		return errors.New("manifest has a bad block size")
	}
	if m.Name == "" || len(m.Files) == 0 {
		return errors.New("manifest is empty")
	}
	seen := map[string]bool{}
	for _, f := range m.Files {
		if f.Path == "" || strings.HasPrefix(f.Path, "/") || strings.Contains(f.Path, "\\") ||
			path.Clean(f.Path) != f.Path || f.Path == ".." || strings.HasPrefix(f.Path, "../") {
			return fmt.Errorf("manifest has an unsafe path %q", f.Path)
		}
		if seen[f.Path] {
			return fmt.Errorf("manifest lists %q twice", f.Path)
		}
		seen[f.Path] = true
		want := (f.Size + m.BlockSize - 1) / m.BlockSize
		if f.Size < 0 || int64(len(f.Blocks)) != want {
			return fmt.Errorf("manifest entry %q has a wrong block count", f.Path)
		}
		for _, h := range f.Blocks {
			if len(h) != 64 {
				return fmt.Errorf("manifest entry %q has a bad hash", f.Path)
			}
		}
	}
	return nil
}

// Build hashes a file or directory into a manifest, in parallel over all
// blocks. It returns the manifest and the root directory that file paths are
// relative to. Symlinks and special files are skipped and counted.
func Build(ctx context.Context, p string, blockSize int64) (*Manifest, string, int, error) {
	if blockSize <= 0 {
		blockSize = DefaultBlockSize
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return nil, "", 0, err
	}
	st, err := os.Stat(abs)
	if err != nil {
		return nil, "", 0, err
	}
	root := filepath.Dir(abs)
	top := filepath.Base(abs)
	m := &Manifest{Name: top, Created: time.Now().Unix(), BlockSize: blockSize}
	skipped := 0
	add := func(full string, info fs.FileInfo) {
		rel, _ := filepath.Rel(root, full)
		n := (info.Size() + blockSize - 1) / blockSize
		m.Files = append(m.Files, File{Path: filepath.ToSlash(rel), Size: info.Size(), Mode: uint32(info.Mode().Perm()), Blocks: make([]string, n)})
	}
	if st.Mode().IsRegular() {
		add(abs, st)
	} else if st.IsDir() {
		err = filepath.WalkDir(abs, func(full string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				return nil
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() {
				skipped++
				return nil
			}
			add(full, info)
			return nil
		})
		if err != nil {
			return nil, "", 0, err
		}
	} else {
		return nil, "", 0, fmt.Errorf("%s is not a regular file or directory", p)
	}
	if len(m.Files) == 0 {
		return nil, "", 0, fmt.Errorf("%s contains no regular files", p)
	}
	sort.Slice(m.Files, func(i, j int) bool { return m.Files[i].Path < m.Files[j].Path })
	if err := hashAll(ctx, m, root); err != nil {
		return nil, "", 0, err
	}
	return m, root, skipped, nil
}

func hashAll(ctx context.Context, m *Manifest, root string) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	tasks := make(chan Block)
	var wg sync.WaitGroup
	var once sync.Once
	var firstErr error
	fail := func(err error) { once.Do(func() { firstErr = err; cancel() }) }
	workers := runtime.NumCPU()
	if workers > 16 {
		workers = 16
	}
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			buf := make([]byte, m.BlockSize)
			for b := range tasks {
				f := &m.Files[b.File]
				h, err := hashRange(filepath.Join(root, filepath.FromSlash(f.Path)), b.Off, buf[:b.Len])
				if err != nil {
					fail(err)
					continue
				}
				f.Blocks[b.Off/m.BlockSize] = h
			}
		}()
	}
	for fi, f := range m.Files {
		for bi := range f.Blocks {
			off := int64(bi) * m.BlockSize
			n := m.BlockSize
			if off+n > f.Size {
				n = f.Size - off
			}
			select {
			case tasks <- Block{File: fi, Off: off, Len: n}:
			case <-ctx.Done():
			}
		}
	}
	close(tasks)
	wg.Wait()
	if firstErr != nil {
		return firstErr
	}
	return ctx.Err()
}

func hashRange(p string, off int64, buf []byte) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	if _, err := f.ReadAt(buf, off); err != nil && !(err == io.EOF && len(buf) == 0) {
		if err == io.EOF {
			return "", fmt.Errorf("%s changed while it was being read", p)
		}
		return "", err
	}
	s := sha256.Sum256(buf)
	return hex.EncodeToString(s[:]), nil
}

// HashBlock is the hash used for blocks.
func HashBlock(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}
