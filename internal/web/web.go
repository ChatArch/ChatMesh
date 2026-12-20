// Package web serves the read-only status page: one embedded HTML file that
// polls /api/status. There is no write endpoint of any kind.
package web

import (
	"context"
	_ "embed"
	"net"
	"net/http"
	"time"

	"github.com/ChatArch/ChatMesh/internal/job"
	"github.com/ChatArch/ChatMesh/internal/mesh"
	"github.com/ChatArch/ChatMesh/internal/transfer"
)

//go:embed index.html
var indexHTML []byte

// Status is the JSON document behind the page.
type Status struct {
	Generated time.Time               `json:"generated"`
	Network   Network                 `json:"network"`
	Members   []Member                `json:"members"`
	Matrix    Matrix                  `json:"matrix"`
	Transfers []transfer.FetchStatus  `json:"transfers"`
	Downloads []job.Status            `json:"downloads"`
	Announced []Announced             `json:"announced"`
	Catalog   []transfer.CatalogEntry `json:"catalog"`
}

// Network is the overview line.
type Network struct {
	Members int    `json:"members"`
	Online  int    `json:"online"` // including this node
	Revoked int    `json:"revoked"`
	Root    string `json:"root"`
	Self    string `json:"self"`
	SelfID  string `json:"self_id"`
	Version string `json:"version"`
	Uptime  string `json:"uptime"`
	Egress  string `json:"egress"`
}

// Member is one row of the member table.
type Member struct {
	ID        string      `json:"id"`
	Name      string      `json:"name"`
	State     string      `json:"state"` // self, up, down, revoked
	Version   string      `json:"version,omitempty"`
	Addrs     []mesh.Addr `json:"addrs,omitempty"`
	NoInbound bool        `json:"no_inbound,omitempty"`
	Egress    bool        `json:"egress,omitempty"`
	LastHeard *time.Time  `json:"last_heard,omitempty"`
	Path      string      `json:"path,omitempty"` // this node's path to it
}

// Matrix holds every node's view of its paths to every other node.
type Matrix struct {
	Nodes []Node `json:"nodes"`
	Rows  []Row  `json:"rows"`
}

// Node is one matrix column.
type Node struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Row is one observer's view, taken from its signed record.
type Row struct {
	Observer string  `json:"observer"`
	Name     string  `json:"name"`
	AgeS     float64 `json:"age_s"` // seconds since its record was received (-1: no record)
	Stale    bool    `json:"stale"`
	Cells    []Cell  `json:"cells"`
}

// Cell is the path from a row's observer to a column's node.
type Cell struct {
	Peer  string  `json:"peer"`
	Kind  string  `json:"kind"` // self, direct, relay, down, unknown
	Addr  string  `json:"addr,omitempty"`
	Speed int     `json:"speed,omitempty"`
	Via   string  `json:"via,omitempty"` // relay name
	RTTms float64 `json:"rtt_ms,omitempty"`
}

// Announced is a task some node announces in its record.
type Announced struct {
	Node  string  `json:"node"`
	Kind  string  `json:"kind"` // download, fetch
	ID    string  `json:"id"`
	Name  string  `json:"name"`
	Done  int64   `json:"done,omitempty"`
	Total int64   `json:"total,omitempty"`
	Rate  float64 `json:"rate,omitempty"`
}

// Handler serves the page; status returns the JSON of a Status.
func Handler(status func() ([]byte, error)) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(indexHTML)
	})
	mux.HandleFunc("/api/status", func(w http.ResponseWriter, r *http.Request) {
		b, err := status()
		if err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.Write(b)
	})
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.Write([]byte("ok\n"))
	})
	return readOnly(mux)
}

// readOnly allows GET and HEAD only and sets conservative headers.
func readOnly(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "read-only", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; connect-src 'self'; img-src data:")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Frame-Options", "DENY")
		h.ServeHTTP(w, r)
	})
}

// Loopback reports whether addr (host:port) binds only to a loopback address.
func Loopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Serve runs the page on addr until ctx ends. logf receives the warning for
// non-loopback addresses and serving errors.
func Serve(ctx context.Context, addr string, status func() ([]byte, error), logf func(string, ...any)) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	if !Loopback(addr) {
		logf("warning: the status page listens on %s, not only on loopback; it shows internal addresses and has no login, so put it behind a reverse proxy with authentication", addr)
	}
	srv := &http.Server{Handler: Handler(status), ReadHeaderTimeout: 10 * time.Second}
	stop := context.AfterFunc(ctx, func() {
		sctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		srv.Shutdown(sctx)
	})
	defer stop()
	err = srv.Serve(ln)
	if err == http.ErrServerClosed {
		return nil
	}
	return err
}
