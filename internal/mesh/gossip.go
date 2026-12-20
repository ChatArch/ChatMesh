package mesh

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"sort"
	"sync/atomic"
	"time"

	"github.com/ChatArch/ChatMesh/internal/identity"
	"github.com/ChatArch/ChatMesh/internal/wire"
)

type atomicInt = atomic.Int64

// Record is what a node says about itself in gossip. Each node signs its own
// record with its member key; others forward it unchanged and accept it only
// when the signature verifies and its Seq is newer than the one they hold.
type Record struct {
	ID        string        `json:"id"`
	Seq       int64         `json:"seq"`
	Name      string        `json:"name"`
	Addrs     []Addr        `json:"addrs,omitempty"`
	NoInbound bool          `json:"no_inbound,omitempty"`
	Reach     []string      `json:"reach,omitempty"` // members it currently has direct links with
	Egress    bool          `json:"egress,omitempty"`
	Version   string        `json:"version,omitempty"`
	Manifests []ManifestRef `json:"manifests,omitempty"`
	Jobs      []JobRef      `json:"jobs,omitempty"`
	Links     []LinkRef     `json:"links,omitempty"`   // its path to every other member
	Fetches   []FetchRef    `json:"fetches,omitempty"` // transfers into it that are running

	Fresh  bool          `json:"-"` // set on copies returned by Records
	recv   time.Time     // when this node learned this Seq
	signed *SignedRecord // the bytes as signed, forwarded as they are
}

// ManifestRef announces a manifest the node holds (fully or partly).
type ManifestRef struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Size     int64  `json:"size"`
	Files    int    `json:"files"`
	Created  int64  `json:"created"`
	Complete bool   `json:"complete"`
}

// JobRef announces an active download job owned by the node.
type JobRef struct {
	ID  string `json:"id"`
	URL string `json:"url"`
}

// LinkRef is a node's path to one other member, as it sees it.
type LinkRef struct {
	Peer  string  `json:"peer"`
	Kind  string  `json:"kind"` // direct, relay, down
	Addr  string  `json:"addr,omitempty"`
	Speed int     `json:"speed,omitempty"`
	Via   string  `json:"via,omitempty"` // relay node ID
	RTTms float64 `json:"rtt_ms,omitempty"`
}

// FetchRef is a running transfer into the node.
type FetchRef struct {
	ID    string  `json:"id"`
	Name  string  `json:"name"`
	Done  int64   `json:"done"`
	Total int64   `json:"total"`
	Rate  float64 `json:"rate"`
}

// SignedRecord is a Record as JSON bytes plus the owner's ed25519 signature.
type SignedRecord struct {
	ID   string `json:"id"`
	Body []byte `json:"body"`
	Sig  []byte `json:"sig"`
}

const recordDomain = "chatmesh-record-v2\n"

func signRecord(k *identity.Key, r *Record) *SignedRecord {
	body, _ := json.Marshal(r)
	return &SignedRecord{ID: r.ID, Body: body, Sig: ed25519.Sign(k.Priv, append([]byte(recordDomain), body...))}
}

// openRecord checks the signature against the member's certified key and
// decodes the record. pub is the member's public key.
func openRecord(sr *SignedRecord, pub []byte) (*Record, string) {
	if len(sr.Sig) == 0 {
		return nil, "unsigned"
	}
	if len(pub) != ed25519.PublicKeySize || !ed25519.Verify(pub, append([]byte(recordDomain), sr.Body...), sr.Sig) {
		return nil, "bad signature"
	}
	var r Record
	if err := json.Unmarshal(sr.Body, &r); err != nil {
		return nil, "undecodable"
	}
	if r.ID != sr.ID {
		return nil, "signed by another node"
	}
	r.signed = sr
	return &r, ""
}

type gossipMsg struct {
	Certs   []identity.Cert       `json:"certs,omitempty"`
	Revoked []identity.Revocation `json:"revoked,omitempty"`
	Records []*SignedRecord       `json:"records,omitempty"`
}

func (n *Node) gossipLoop(ctx context.Context) {
	t := time.NewTicker(n.Interval())
	defer t.Stop()
	retry := time.NewTicker(n.Cfg.PathRetry())
	defer retry.Stop()
	n.maintainLinks()
	n.gossipRound()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			n.maintainLinks()
			n.gossipRound()
			n.saveIfDirty()
		case <-n.kickCh:
			n.maintainLinks()
		case <-n.gossipKick:
			n.gossipRound()
		case <-retry.C:
			n.retryBetterPaths()
		}
	}
}

func (n *Node) refreshSelf() {
	r := &Record{ID: n.ID, Seq: time.Now().UnixNano(), Name: n.Cfg.Name, Addrs: n.Cfg.AdvertiseRecords(),
		NoInbound: n.Cfg.NoInbound, Version: n.Version}
	n.mu.Lock()
	r.Reach = n.reachLocked()
	n.mu.Unlock()
	r.Links = n.linkRefs()
	for _, f := range n.LocalRecord {
		f(r)
	}
	r.signed = signRecord(n.Key, r)
	r.recv = time.Now()
	n.mu.Lock()
	if old := n.records[n.ID]; old == nil || old.Seq < r.Seq {
		n.records[n.ID] = r
	}
	n.mu.Unlock()
}

// RefreshSelf rebuilds this node's own record now (after publish etc.).
func (n *Node) RefreshSelf() { n.refreshSelf() }

func (n *Node) recordList() []*SignedRecord {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := make([]*SignedRecord, 0, len(n.records))
	for _, r := range n.records {
		if r.signed != nil {
			out = append(out, r.signed)
		}
	}
	return out
}

// Records returns copies of all known records, marking the fresh ones.
func (n *Node) Records() []Record {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := make([]Record, 0, len(n.records))
	for _, r := range n.records {
		cp := *r
		cp.Fresh = r.ID == n.ID || n.fresh(r.recv)
		out = append(out, cp)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// RecordAge is how long ago the record of id was last refreshed (zero if unknown).
func (n *Node) RecordAge(id string) (time.Time, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	r := n.records[id]
	if r == nil {
		return time.Time{}, false
	}
	return r.recv, true
}

func (n *Node) payload() *gossipMsg {
	return &gossipMsg{Certs: n.Members.List(), Revoked: n.Members.Revocations(), Records: n.recordList()}
}

func (n *Node) kickGossip() {
	select {
	case n.gossipKick <- struct{}{}:
	default:
	}
}

func (n *Node) gossipRound() {
	n.refreshSelf()
	msg := n.payload()
	timeout := 3 * n.Interval()
	if timeout < 3*time.Second {
		timeout = 3 * time.Second
	}
	for _, c := range n.Members.List() {
		id := c.ID()
		if id == n.ID {
			continue
		}
		n.mu.Lock()
		st := n.peer(id)
		if st.gossiping || n.closing {
			n.mu.Unlock()
			continue
		}
		st.gossiping = true
		n.mu.Unlock()
		ok := n.Go(func(ctx context.Context) {
			defer func() {
				n.mu.Lock()
				st.gossiping = false
				n.mu.Unlock()
			}()
			ctx2, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			err := n.Do(ctx2, id, func(c *wire.Conn) error {
				t0 := time.Now()
				var resp gossipMsg
				if err := c.Call("gossip", msg, &resp); err != nil {
					return err
				}
				if !c.Relayed {
					n.noteRTT(id, time.Since(t0), false)
				}
				n.merge(&resp)
				return nil
			})
			if err != nil {
				n.mu.Lock()
				st.lastErr = err.Error()
				n.mu.Unlock()
			}
		})
		if !ok {
			n.mu.Lock()
			st.gossiping = false
			n.mu.Unlock()
		}
	}
}

func (n *Node) handleGossip(ctx context.Context, c *wire.Conn, env *wire.Envelope) error {
	var msg gossipMsg
	if err := env.Decode(&msg); err != nil {
		return err
	}
	n.merge(&msg)
	n.noteOK(c)
	return c.Send("gossip", n.payload(), 0)
}

// dropped logs a rejected record at most once a minute per node.
func (n *Node) dropped(id, why string) {
	n.mu.Lock()
	last := n.dropLog[id]
	if time.Since(last) < time.Minute {
		n.mu.Unlock()
		return
	}
	n.dropLog[id] = time.Now()
	n.mu.Unlock()
	n.Log.Printf("dropped a gossip record of %s: %s", n.Members.Name(id), why)
}

func (n *Node) merge(msg *gossipMsg) {
	dirty := n.Members.Add(msg.Certs) > 0
	for _, rv := range msg.Revoked {
		if n.Members.Revoke(rv) {
			dirty = true
			id := identity.ID(rv.Pub)
			n.Log.Printf("member %s was revoked", id)
			n.purgePool(id)
		}
	}
	now := time.Now()
	var updated []*Record
	for _, sr := range msg.Records {
		if sr == nil || sr.ID == n.ID {
			continue
		}
		cert, ok := n.Members.Cert(sr.ID)
		if !ok {
			continue // not (or no longer) a member
		}
		n.mu.Lock()
		old := n.records[sr.ID]
		n.mu.Unlock()
		if old != nil && old.signed != nil && string(old.signed.Sig) == string(sr.Sig) {
			continue // the same record again: skip the signature check
		}
		r, why := openRecord(sr, cert.Pub)
		if r == nil {
			n.dropped(sr.ID, why)
			continue
		}
		r.recv = now
		n.mu.Lock()
		if old := n.records[r.ID]; old != nil && old.Seq >= r.Seq {
			n.mu.Unlock()
			continue
		}
		n.records[r.ID] = r
		n.mu.Unlock()
		updated = append(updated, r)
	}
	for _, r := range updated {
		if n.Members.SetAddrs(r.ID, r.Addrs) {
			dirty = true
		}
	}
	if dirty {
		n.markDirty()
	}
	for _, f := range n.OnGossip {
		f()
	}
}
