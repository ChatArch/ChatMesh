package mesh

import (
	"bytes"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/ChatArch/ChatMesh/internal/fsutil"
	"github.com/ChatArch/ChatMesh/internal/identity"
)

// Members is the verified member table: certificates that chain to the root,
// root-signed revocations and the last known addresses of each member.
type Members struct {
	mu      sync.Mutex
	path    string
	root    []byte
	certs   map[string]identity.Cert // verified, by node ID
	all     map[string]identity.Cert // every valid-signature cert seen (to rebuild after revocation)
	revoked map[string]identity.Revocation
	addrs   map[string][]Addr
}

type membersFile struct {
	Root    []byte                `json:"root"`
	Certs   []identity.Cert       `json:"certs"`
	Revoked []identity.Revocation `json:"revoked,omitempty"`
	Addrs   map[string][]Addr     `json:"addrs,omitempty"` // 0.1.0 wrote plain strings; Addr reads both
}

// NewMembers makes an empty table for the network rooted at root.
func NewMembers(path string, root []byte) *Members {
	return &Members{path: path, root: root, certs: map[string]identity.Cert{}, all: map[string]identity.Cert{},
		revoked: map[string]identity.Revocation{}, addrs: map[string][]Addr{}}
}

// LoadMembers reads members.json.
func LoadMembers(path string) (*Members, error) {
	var f membersFile
	if err := fsutil.ReadJSON(path, &f); err != nil {
		return nil, fmt.Errorf("reading member table: %v", err)
	}
	m := NewMembers(path, f.Root)
	for _, r := range f.Revoked {
		if r.Check(f.Root) {
			m.revoked[identity.ID(r.Pub)] = r
		}
	}
	m.Add(f.Certs)
	for id, a := range f.Addrs {
		m.addrs[id] = a
	}
	return m, nil
}

// Save writes members.json.
func (m *Members) Save() error {
	m.mu.Lock()
	f := membersFile{Root: m.root, Addrs: map[string][]Addr{}}
	for _, c := range m.certs {
		f.Certs = append(f.Certs, c)
	}
	for _, r := range m.revoked {
		f.Revoked = append(f.Revoked, r)
	}
	for id, a := range m.addrs {
		f.Addrs[id] = a
	}
	m.mu.Unlock()
	slices.SortFunc(f.Certs, func(a, b identity.Cert) int { return strings.Compare(a.Name, b.Name) })
	return fsutil.WriteJSON(m.path, &f, 0o600)
}

// Root is the network's root public key.
func (m *Members) Root() []byte { return m.root }

// Add verifies certificates against the chain to the root and keeps the
// valid ones. Certificates may arrive in any order. It returns how many were new.
func (m *Members) Add(certs []identity.Cert) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, c := range certs {
		if c.CheckSig() {
			if _, ok := m.all[c.ID()]; !ok {
				m.all[c.ID()] = c
			}
		}
	}
	before := len(m.certs)
	m.rebuildLocked()
	return len(m.certs) - before
}

// rebuildLocked recomputes the verified set from every cert seen, so that
// revoking a member also removes everyone whose chain runs through it.
func (m *Members) rebuildLocked() {
	verified := map[string]identity.Cert{}
	for progress := true; progress; {
		progress = false
		for id, c := range m.all {
			if _, done := verified[id]; done {
				continue
			}
			if _, bad := m.revoked[id]; bad {
				continue
			}
			ok := false
			if bytes.Equal(c.Issuer, m.root) && bytes.Equal(c.Pub, m.root) {
				ok = true
			} else if _, ok2 := verified[identity.ID(c.Issuer)]; ok2 {
				ok = true
			}
			if ok {
				verified[id] = c
				progress = true
			}
		}
	}
	m.certs = verified
}

// Revoke applies a root-signed revocation. Returns true if it was new.
func (m *Members) Revoke(r identity.Revocation) bool {
	if !r.Check(m.root) {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	id := identity.ID(r.Pub)
	if _, ok := m.revoked[id]; ok {
		return false
	}
	m.revoked[id] = r
	m.rebuildLocked()
	return true
}

// IsMember reports whether id has a valid, unrevoked chain to the root.
func (m *Members) IsMember(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.certs[id]
	return ok
}

// IsRevoked reports whether id was revoked.
func (m *Members) IsRevoked(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.revoked[id]
	return ok
}

// Cert returns the verified certificate of id.
func (m *Members) Cert(id string) (identity.Cert, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.certs[id]
	return c, ok
}

// Name returns a member's name, or the ID when unknown.
func (m *Members) Name(id string) string {
	if c, ok := m.Cert(id); ok {
		return c.Name
	}
	return id
}

// Chain returns id's certificate followed by its issuers up to the root.
func (m *Members) Chain(id string) []identity.Cert {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []identity.Cert
	seen := map[string]bool{}
	for !seen[id] {
		seen[id] = true
		c, ok := m.certs[id]
		if !ok {
			break
		}
		out = append(out, c)
		if bytes.Equal(c.Pub, m.root) {
			break
		}
		id = identity.ID(c.Issuer)
	}
	return out
}

// List returns all members sorted by name.
func (m *Members) List() []identity.Cert {
	m.mu.Lock()
	out := make([]identity.Cert, 0, len(m.certs))
	for _, c := range m.certs {
		out = append(out, c)
	}
	m.mu.Unlock()
	slices.SortFunc(out, func(a, b identity.Cert) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// Revocations lists all revocations.
func (m *Members) Revocations() []identity.Revocation {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]identity.Revocation, 0, len(m.revoked))
	for _, r := range m.revoked {
		out = append(out, r)
	}
	return out
}

// SetAddrs records a member's addresses. Returns true if they changed.
func (m *Members) SetAddrs(id string, addrs []Addr) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if slices.Equal(m.addrs[id], addrs) {
		return false
	}
	m.addrs[id] = append([]Addr(nil), addrs...)
	return true
}

// Addrs returns a member's known addresses.
func (m *Members) Addrs(id string) []Addr {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]Addr(nil), m.addrs[id]...)
}

// RevokedMember is a revoked node as far as its certificate is known.
type RevokedMember struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	At   int64  `json:"at"`
}

// RevokedList lists revoked members, with names when their certificate was seen.
func (m *Members) RevokedList() []RevokedMember {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []RevokedMember
	for id, r := range m.revoked {
		rm := RevokedMember{ID: id, Name: id, At: r.At}
		if c, ok := m.all[id]; ok {
			rm.Name = c.Name
		}
		out = append(out, rm)
	}
	slices.SortFunc(out, func(a, b RevokedMember) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// NameTaken reports whether another member already uses name.
func (m *Members) NameTaken(name, exceptID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, c := range m.certs {
		if c.Name == name && id != exceptID {
			return true
		}
	}
	return false
}

// Resolve turns a name, ID or unique ID prefix into a member ID.
func (m *Members) Resolve(s string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.certs[s]; ok {
		return s, nil
	}
	var hits []string
	for id, c := range m.certs {
		if c.Name == s {
			return id, nil
		}
		if len(s) >= 4 && strings.HasPrefix(id, s) {
			hits = append(hits, id)
		}
	}
	if len(hits) == 1 {
		return hits[0], nil
	}
	if len(hits) > 1 {
		return "", fmt.Errorf("%q matches several members; use more of the ID", s)
	}
	return "", fmt.Errorf("no member called %q (see `chatmesh peers`)", s)
}
