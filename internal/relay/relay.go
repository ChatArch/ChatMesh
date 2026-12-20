// Package relay forwards links between members that cannot connect to each
// other. The relay splices two authenticated links and copies raw bytes; the
// two ends run their own TLS session inside, so the relay only sees
// ciphertext and nothing touches its disk.
package relay

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"

	"github.com/ChatArch/ChatMesh/internal/mesh"
	"github.com/ChatArch/ChatMesh/internal/wire"
)

type relayReq struct {
	To string `json:"to"`
}

type relayedReq struct {
	From string `json:"from"`
}

// Stats counts relay activity on this node.
type Stats struct {
	Active atomic.Int64
	Total  atomic.Int64
	Bytes  atomic.Int64
	Failed atomic.Int64
	Dialed atomic.Int64 // relayed links this node opened as an end point
}

// Install registers the relay handlers and the relay dialer on n.
func Install(n *mesh.Node) *Stats {
	st := &Stats{}
	n.Handle("relay", func(ctx context.Context, c *wire.Conn, env *wire.Envelope) error {
		return serveRelay(ctx, n, st, c, env)
	})
	n.Handle("relayed", func(ctx context.Context, c *wire.Conn, env *wire.Envelope) error {
		var req relayedReq
		if err := env.Decode(&req); err != nil {
			return err
		}
		if c.Relayed {
			return wire.Errorf("nested relays are not supported")
		}
		if !n.Members.IsMember(req.From) {
			return wire.Errorf("relayed peer is not a member")
		}
		if err := c.SendFlush("ok", nil, 0); err != nil {
			return err
		}
		if err := n.ServeInner(ctx, c.Stream(), req.From, c.Peer); err != nil && ctx.Err() == nil {
			n.Log.Printf("relayed link from %s via %s: %v", n.Members.Name(req.From), c.PeerName, err)
		}
		return mesh.ErrClose
	})
	n.RelayDial = func(ctx context.Context, target string) (*wire.Conn, error) {
		return dial(ctx, n, st, target)
	}
	return st
}

// serveRelay runs on the relay: it takes a link to the target (direct or one
// the target parked here), tells the target who is coming, and splices.
func serveRelay(ctx context.Context, n *mesh.Node, st *Stats, c *wire.Conn, env *wire.Envelope) error {
	var req relayReq
	if err := env.Decode(&req); err != nil {
		return err
	}
	if c.Relayed {
		return wire.Errorf("nested relays are not supported")
	}
	if req.To == n.ID || req.To == c.Peer || !n.Members.IsMember(req.To) {
		return wire.Errorf("bad relay target")
	}
	t, err := takeDirect(ctx, n, req.To)
	if err != nil {
		st.Failed.Add(1)
		return wire.Errorf("relay %s cannot reach %s: %v", n.Name(), n.Members.Name(req.To), err)
	}
	if err := t.Call("relayed", relayedReq{From: c.Peer}, nil); err != nil {
		t.Close()
		st.Failed.Add(1)
		return wire.Errorf("relay %s: %s refused the relayed link: %v", n.Name(), n.Members.Name(req.To), err)
	}
	if err := c.SendFlush("ok", nil, 0); err != nil {
		t.Close()
		return err
	}
	st.Active.Add(1)
	st.Total.Add(1)
	nb := splice(c.Stream(), t.Stream())
	st.Bytes.Add(nb)
	st.Active.Add(-1)
	return mesh.ErrClose
}

// takeDirect gets a direct client link to id for exclusive use (never relayed).
func takeDirect(ctx context.Context, n *mesh.Node, id string) (*wire.Conn, error) {
	for i := 0; i < 3; i++ {
		c, reused, err := n.GetDirect(ctx, id)
		if err != nil {
			return nil, err
		}
		if !reused {
			return c, nil
		}
		// a pooled link may be stale; check it before handing it over
		if err := c.Call("ping", nil, nil); err == nil {
			return c, nil
		}
		c.Close()
	}
	return n.DialDirect(ctx, id)
}

const spliceBuf = 1 << 20

var bufPool = sync.Pool{New: func() any { b := make([]byte, spliceBuf); return &b }}

// splice copies both ways until either side ends, then closes both.
func splice(a, b net.Conn) int64 {
	var total atomic.Int64
	var wg sync.WaitGroup
	cp := func(dst, src net.Conn) {
		defer wg.Done()
		bp := bufPool.Get().(*[]byte)
		k, _ := io.CopyBuffer(dst, src, *bp)
		bufPool.Put(bp)
		total.Add(k)
		dst.Close()
		src.Close()
	}
	wg.Add(2)
	go cp(a, b)
	go cp(b, a)
	wg.Wait()
	return total.Load()
}

// dial opens an end-to-end link to target through a member that reaches it,
// trying the preferred relay first and failing over to the others.
func dial(ctx context.Context, n *mesh.Node, st *Stats, target string) (*wire.Conn, error) {
	cands := n.RelayCandidates(target)
	if len(cands) == 0 {
		return nil, errors.New("no member reports a link to it")
	}
	var errs []error
	for _, r := range cands {
		c, err := takeDirect(ctx, n, r)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if err := c.Call("relay", relayReq{To: target}, nil); err != nil {
			c.Close()
			errs = append(errs, fmt.Errorf("via %s: %v", n.Members.Name(r), err))
			continue
		}
		inner, err := n.Handshake(ctx, c.Stream(), target, r)
		if err != nil {
			c.Close()
			errs = append(errs, fmt.Errorf("via %s: %v", n.Members.Name(r), err))
			continue
		}
		n.SetRelayPref(target, r)
		st.Dialed.Add(1)
		return inner, nil
	}
	return nil, fmt.Errorf("relay failed: %v", errors.Join(errs...))
}
