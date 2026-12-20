package mesh

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/ChatArch/ChatMesh/internal/fsutil"
	"github.com/ChatArch/ChatMesh/internal/identity"
	"github.com/ChatArch/ChatMesh/internal/wire"
)

// Init creates a new network with this node as its root.
func Init(p Paths, name, listen string, advertise []string, noInbound bool) (string, error) {
	if fsutil.Exists(p.Members()) || fsutil.Exists(p.Key()) {
		return "", fmt.Errorf("%s already holds a node; use another CHATMESH_HOME or remove it first", p.Home)
	}
	if !identity.ValidName(name) {
		return "", fmt.Errorf("the name %q is not allowed (letters, digits, - _ . ; at most 32)", name)
	}
	if err := os.MkdirAll(p.Home, 0o700); err != nil {
		return "", err
	}
	key, err := identity.Generate()
	if err != nil {
		return "", err
	}
	if err := key.Save(p.Key()); err != nil {
		return "", err
	}
	m := NewMembers(p.Members(), key.Pub)
	m.Add([]identity.Cert{identity.Issue(key, key.Pub, name)})
	if err := m.Save(); err != nil {
		return "", err
	}
	cfg := &Config{Name: name, Listen: listen, Advertise: advertise, NoInbound: noInbound}
	if err := cfg.Save(p); err != nil {
		return "", err
	}
	return key.ID(), nil
}

type inviteEntry struct {
	Hash string `json:"hash"`
	Exp  int64  `json:"exp"`
}

func hashSecret(s []byte) string {
	h := sha256.Sum256(s)
	return hex.EncodeToString(h[:])
}

// CreateInvite issues a one-time invite. Only the secret's hash is stored.
func CreateInvite(p Paths, ttl time.Duration) (string, error) {
	cfg, err := LoadConfig(p)
	if err != nil {
		return "", err
	}
	key, err := identity.Load(p.Key())
	if err != nil {
		return "", err
	}
	m, err := LoadMembers(p.Members())
	if err != nil {
		return "", err
	}
	addrs := cfg.AdvertiseAddrs()
	if len(addrs) == 0 {
		return "", errors.New("this node accepts no inbound connections, so nobody can join through it; create the invite on a node that does")
	}
	secret := identity.NewSecret(16)
	exp := time.Now().Add(ttl).Unix()
	var entries []inviteEntry
	_ = fsutil.ReadJSON(p.Invites(), &entries)
	keep := entries[:0]
	now := time.Now().Unix()
	for _, e := range entries {
		if e.Exp >= now {
			keep = append(keep, e)
		}
	}
	keep = append(keep, inviteEntry{Hash: hashSecret(secret), Exp: exp})
	if err := fsutil.WriteJSON(p.Invites(), keep, 0o600); err != nil {
		return "", err
	}
	inv := identity.Invite{Root: m.Root(), Issuer: key.ID(), Addrs: addrs, Secret: secret, Exp: exp}
	return inv.Encode(), nil
}

func (n *Node) useInvite(secret []byte) bool {
	n.inviteMu.Lock()
	defer n.inviteMu.Unlock()
	var entries []inviteEntry
	if err := fsutil.ReadJSON(n.Paths.Invites(), &entries); err != nil {
		return false
	}
	h := hashSecret(secret)
	now := time.Now().Unix()
	found := false
	keep := entries[:0]
	for _, e := range entries {
		if e.Exp < now {
			continue
		}
		if !found && subtle.ConstantTimeCompare([]byte(e.Hash), []byte(h)) == 1 {
			found = true
			continue
		}
		keep = append(keep, e)
	}
	if err := fsutil.WriteJSON(n.Paths.Invites(), keep, 0o600); err != nil {
		n.Log.Printf("writing invites: %v", err)
	}
	return found
}

type joinReq struct {
	Secret []byte `json:"secret"`
	Name   string `json:"name"`
	Addrs  []Addr `json:"addrs,omitempty"`
}

type joinResp struct {
	Cert    identity.Cert         `json:"cert"`
	Chain   []identity.Cert       `json:"chain"`
	Certs   []identity.Cert       `json:"certs"`
	Revoked []identity.Revocation `json:"revoked,omitempty"`
	Records []*SignedRecord       `json:"records,omitempty"`
}

func (n *Node) handleJoin(ctx context.Context, c *wire.Conn, env *wire.Envelope) error {
	if c.Relayed {
		return wire.Errorf("join must be direct")
	}
	var req joinReq
	if err := env.Decode(&req); err != nil {
		return err
	}
	id := c.Peer
	if !identity.ValidName(req.Name) {
		return wire.Errorf("the name %q is not allowed (letters, digits, - _ . ; at most 32)", req.Name)
	}
	if n.Members.NameTaken(req.Name, id) {
		return wire.Errorf("the name %q is already used by another member", req.Name)
	}
	if n.Members.IsRevoked(id) {
		return wire.Errorf("this key was revoked")
	}
	if !n.useInvite(req.Secret) {
		n.Log.Printf("refused join from %s (%s): invite not valid", req.Name, id)
		return wire.Errorf("the invite is not valid here: expired, already used, or issued by another node")
	}
	cert := identity.Issue(n.Key, c.PeerPub, req.Name)
	n.Members.Add([]identity.Cert{cert})
	n.Members.SetAddrs(id, req.Addrs)
	if err := n.Members.Save(); err != nil {
		n.Log.Printf("saving member table: %v", err)
	}
	n.refreshSelf()
	n.Log.Printf("admitted %s (%s)", req.Name, id)
	return c.Send("joined", joinResp{Cert: cert, Chain: n.Members.Chain(n.ID), Certs: n.Members.List(),
		Revoked: n.Members.Revocations(), Records: n.recordList()}, 0)
}

// Join admits this machine to a network using an invite. It needs no daemon.
func Join(ctx context.Context, p Paths, invite, name, listen string, advertise []string, noInbound bool, version string) (string, error) {
	inv, err := identity.DecodeInvite(invite)
	if err != nil {
		return "", err
	}
	if time.Now().Unix() > inv.Exp {
		return "", fmt.Errorf("this invite expired at %s; ask for a new one", time.Unix(inv.Exp, 0).Format(time.DateTime))
	}
	if fsutil.Exists(p.Members()) {
		return "", fmt.Errorf("%s already belongs to a network; use another CHATMESH_HOME or remove it first", p.Home)
	}
	if !identity.ValidName(name) {
		return "", fmt.Errorf("the name %q is not allowed (letters, digits, - _ . ; at most 32)", name)
	}
	if err := os.MkdirAll(p.Home, 0o700); err != nil {
		return "", err
	}
	var key *identity.Key
	if fsutil.Exists(p.Key()) {
		if key, err = identity.Load(p.Key()); err != nil {
			return "", err
		}
	} else {
		if key, err = identity.Generate(); err != nil {
			return "", err
		}
		if err := key.Save(p.Key()); err != nil {
			return "", err
		}
	}
	cert, err := identity.TLSCertificate(key)
	if err != nil {
		return "", err
	}
	dctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	raw, err := dialAny(dctx, inv.Addrs)
	if err != nil {
		return "", fmt.Errorf("cannot reach the inviting node at %v: %v", inv.Addrs, err)
	}
	defer raw.Close()
	raw.SetDeadline(time.Now().Add(15 * time.Second))
	tc := tls.Client(raw, wire.ClientTLS(cert))
	if err := tc.HandshakeContext(dctx); err != nil {
		return "", fmt.Errorf("TLS handshake with the inviting node failed: %v", err)
	}
	pub, err := wire.PeerKey(tc)
	if err != nil {
		return "", err
	}
	if identity.ID(pub) != inv.Issuer {
		return "", errors.New("the node at that address is not the one that issued the invite")
	}
	c := wire.NewConn(tc)
	var hr helloMsg
	if err := c.Call("hello", helloMsg{Proto: Proto, Name: name, Version: version}, &hr); err != nil {
		return "", fmt.Errorf("hello: %v", err)
	}
	if hr.Proto != Proto {
		return "", fmt.Errorf("cannot join through this invite: the inviting %v", protoMismatch(hr.Proto, hr.Version, Proto))
	}
	cfg := &Config{Name: name, Listen: listen, Advertise: advertise, NoInbound: noInbound}
	var resp joinResp
	if err := c.Call("join", joinReq{Secret: inv.Secret, Name: name, Addrs: cfg.AdvertiseRecords()}, &resp); err != nil {
		return "", fmt.Errorf("the inviting node refused: %v", err)
	}
	m := NewMembers(p.Members(), inv.Root)
	for _, r := range resp.Revoked {
		m.Revoke(r)
	}
	m.Add(resp.Chain)
	if len(resp.Chain) == 0 || !bytes.Equal(resp.Chain[0].Pub, pub) || !m.IsMember(inv.Issuer) {
		return "", errors.New("the inviting node could not prove it belongs to the network named in the invite")
	}
	m.Add(resp.Certs)
	m.Add([]identity.Cert{resp.Cert})
	if !m.IsMember(key.ID()) {
		return "", errors.New("the certificate we got back does not verify")
	}
	m.SetAddrs(inv.Issuer, PlainAddrs(inv.Addrs))
	for _, sr := range resp.Records {
		if sr == nil || sr.ID == key.ID() {
			continue
		}
		mc, ok := m.Cert(sr.ID)
		if !ok {
			continue
		}
		if r, _ := openRecord(sr, mc.Pub); r != nil && len(r.Addrs) > 0 {
			m.SetAddrs(r.ID, r.Addrs)
		}
	}
	if err := cfg.Save(p); err != nil {
		return "", err
	}
	if err := m.Save(); err != nil {
		return "", err
	}
	return m.Name(inv.Issuer), nil
}
