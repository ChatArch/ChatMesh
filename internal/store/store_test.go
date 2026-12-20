package store

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestBuildAndStore(t *testing.T) {
	dir := t.TempDir()
	top := filepath.Join(dir, "pkg")
	os.MkdirAll(filepath.Join(top, "sub"), 0o755)
	data := make([]byte, 2500)
	for i := range data {
		data[i] = byte(i * 7)
	}
	os.WriteFile(filepath.Join(top, "a.bin"), data, 0o644)
	os.WriteFile(filepath.Join(top, "sub", "empty"), nil, 0o600)
	os.Symlink("a.bin", filepath.Join(top, "link"))

	m, root, skipped, err := Build(context.Background(), top, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if root != dir || skipped != 1 || len(m.Files) != 2 {
		t.Fatalf("root=%s skipped=%d files=%d", root, skipped, len(m.Files))
	}
	if m.Files[0].Path != "pkg/a.bin" || len(m.Files[0].Blocks) != 3 || len(m.Files[1].Blocks) != 0 {
		t.Fatalf("bad files %+v", m.Files)
	}
	if m.Files[0].Blocks[2] != HashBlock(data[2000:]) {
		t.Fatal("last block hash wrong")
	}
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	if m.ID() != m.ID() || len(m.ID()) != 64 {
		t.Fatal("id")
	}
	bad := *m
	bad.Files = append([]File(nil), m.Files...)
	bad.Files[0].Path = "../x"
	if bad.Validate() == nil {
		t.Fatal("accepted ../")
	}

	s, err := Open(filepath.Join(dir, "m"), filepath.Join(dir, "p"))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Add(NewSource(m, root, false)); err != nil {
		t.Fatal(err)
	}
	p, off, n, ok := s.Locate(m.Files[0].Blocks[1], "")
	if !ok || off != 1000 || n != 1000 || p != filepath.Join(top, "a.bin") {
		t.Fatalf("locate %v %d %d %s", ok, off, n, p)
	}
	part := NewPartial(m, filepath.Join(dir, "dst"), true)
	part.Done().Set(1)
	if err := s.Add(part); err == nil {
		// same ID replaces the source holding: reopen and check the bitmap survives
		s2, err := Open(filepath.Join(dir, "m"), filepath.Join(dir, "p"))
		if err != nil {
			t.Fatal(err)
		}
		h := s2.Get(m.ID())
		if h == nil || h.Complete() || !h.Has(1) || h.Has(0) {
			t.Fatal("partial holding not restored")
		}
	} else {
		t.Fatal(err)
	}
}

func TestBitmap(t *testing.T) {
	b := NewBitmap(10)
	if !b.Set(3) || b.Set(3) || b.Count() != 1 {
		t.Fatal("set")
	}
	raw, _ := b.Bytes()
	c := BitmapFrom(10, raw)
	if !c.Has(3) || c.Has(4) || c.Count() != 1 || !HasBit(raw, 3) {
		t.Fatal("restore")
	}
}
