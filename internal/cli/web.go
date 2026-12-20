package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"sort"
	"syscall"
	"time"

	"github.com/ChatArch/ChatMesh/internal/mesh"
	"github.com/ChatArch/ChatMesh/internal/transfer"
	"github.com/ChatArch/ChatMesh/internal/web"
)

const defaultWebAddr = "127.0.0.1:17950"

// cmdWeb serves the read-only status page from this process, reading the
// running node over its control socket.
func cmdWeb(p mesh.Paths, args []string) error {
	fs := flags("web")
	listen := fs.String("listen", "", "address for the page (default: the web setting, else "+defaultWebAddr+")")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if err := need(pos, 0, "web [--listen ADDR]"); err != nil {
		return err
	}
	addr := *listen
	if addr == "" {
		if cfg, err := mesh.LoadConfig(p); err == nil && cfg.Web != "" {
			addr = cfg.Web
		}
	}
	if addr == "" {
		addr = defaultWebAddr
	}
	if _, err := call(p, ctlReq{Cmd: "ping"}, nil); err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	status := func() ([]byte, error) { return call(p, ctlReq{Cmd: "webstatus"}, nil) }
	fmt.Printf("status page on http://%s/ (read-only; Ctrl-C to stop)\n", addr)
	return web.Serve(ctx, addr, status, func(f string, a ...any) { fmt.Fprintf(os.Stderr, f+"\n", a...) })
}

func (d *daemon) webJSON() ([]byte, error) {
	var b bytes.Buffer
	if err := json.NewEncoder(&b).Encode(d.webStatus()); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// webStatus assembles the status page document.
func (d *daemon) webStatus() web.Status {
	n := d.n
	st := web.Status{Generated: time.Now(), Transfers: d.ts.Fetches(), Downloads: d.js.List(), Catalog: d.ts.Catalog()}
	if st.Transfers == nil {
		st.Transfers = []transfer.FetchStatus{}
	}
	peers := n.Peers()
	records := map[string]mesh.Record{}
	for _, r := range n.Records() {
		records[r.ID] = r
	}
	for _, c := range n.Members.List() {
		if bytes.Equal(c.Pub, n.Members.Root()) {
			st.Network.Root = c.Name
		}
	}
	st.Network.Self, st.Network.SelfID, st.Network.Version = n.Name(), n.ID, Version
	st.Network.Uptime = time.Since(d.started).Round(time.Second).String()
	st.Network.Egress = d.js.Egress()
	names := map[string]string{}
	for _, p := range peers {
		names[p.ID] = p.Name
		m := web.Member{ID: p.ID, Name: p.Name, Version: p.Version, Addrs: p.Addrs, NoInbound: p.NoInbound, Egress: p.Egress}
		switch {
		case p.Self:
			m.State = "self"
			m.Egress = d.js.Egress() != "none"
			m.NoInbound = n.Cfg.NoInbound
		case p.State == "down":
			m.State = "down"
		default:
			m.State = "up"
		}
		if !p.Self {
			m.Path = p.Path
			if !p.LastSeen.IsZero() {
				t := p.LastSeen
				m.LastHeard = &t
			}
		}
		if m.State != "down" {
			st.Network.Online++
		}
		st.Members = append(st.Members, m)
		st.Matrix.Nodes = append(st.Matrix.Nodes, web.Node{ID: p.ID, Name: p.Name})
	}
	st.Network.Members = len(peers)
	for _, rv := range n.Members.RevokedList() {
		st.Members = append(st.Members, web.Member{ID: rv.ID, Name: rv.Name, State: "revoked"})
		st.Network.Revoked++
	}

	// matrix: one row per member, from its own signed record
	for _, col := range st.Matrix.Nodes {
		row := web.Row{Observer: col.ID, Name: col.Name, AgeS: -1}
		r, ok := records[col.ID]
		if ok {
			if at, ok2 := n.RecordAge(col.ID); ok2 {
				row.AgeS = time.Since(at).Seconds()
			}
			row.Stale = !r.Fresh
		}
		links := map[string]mesh.LinkRef{}
		for _, l := range r.Links {
			links[l.Peer] = l
		}
		for _, peer := range st.Matrix.Nodes {
			cell := web.Cell{Peer: peer.ID, Kind: "unknown"}
			if peer.ID == col.ID {
				cell.Kind = "self"
			} else if l, ok := links[peer.ID]; ok {
				cell.Kind, cell.Addr, cell.Speed, cell.RTTms = l.Kind, l.Addr, l.Speed, l.RTTms
				if l.Via != "" {
					cell.Via = names[l.Via]
					if cell.Via == "" {
						cell.Via = l.Via
					}
				}
			}
			row.Cells = append(row.Cells, cell)
		}
		st.Matrix.Rows = append(st.Matrix.Rows, row)
	}

	for _, r := range records {
		if !r.Fresh {
			continue
		}
		for _, j := range r.Jobs {
			st.Announced = append(st.Announced, web.Announced{Node: r.Name, Kind: "download", ID: j.ID, Name: j.URL})
		}
		for _, f := range r.Fetches {
			st.Announced = append(st.Announced, web.Announced{Node: r.Name, Kind: "fetch", ID: f.ID, Name: f.Name, Done: f.Done, Total: f.Total, Rate: f.Rate})
		}
	}
	sort.Slice(st.Announced, func(i, j int) bool {
		if st.Announced[i].Node != st.Announced[j].Node {
			return st.Announced[i].Node < st.Announced[j].Node
		}
		return st.Announced[i].ID < st.Announced[j].ID
	})
	if st.Announced == nil {
		st.Announced = []web.Announced{}
	}
	return st
}
