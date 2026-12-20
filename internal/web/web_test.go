package web

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestHandler(t *testing.T) {
	st := Status{Generated: time.Now(), Network: Network{Members: 2, Online: 1, Root: "alpha", Self: "alpha", Version: "v0.2.0"},
		Members: []Member{{ID: "a", Name: "alpha", State: "self"}, {ID: "b", Name: "beta", State: "down"}},
		Matrix: Matrix{Nodes: []Node{{ID: "a", Name: "alpha"}, {ID: "b", Name: "beta"}},
			Rows: []Row{{Observer: "a", Name: "alpha", Cells: []Cell{{Peer: "a", Kind: "self"}, {Peer: "b", Kind: "down"}}}}}}
	srv := httptest.NewServer(Handler(func() ([]byte, error) { return json.Marshal(st) }))
	defer srv.Close()

	get := func(path string) (*http.Response, string) {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp, string(b)
	}
	resp, body := get("/")
	if resp.StatusCode != 200 || !strings.Contains(body, "<title>ChatMesh</title>") || !strings.Contains(resp.Header.Get("Content-Type"), "text/html") {
		t.Fatalf("GET /: %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	for _, bad := range []string{"http://", "https://", "<link", "src=\""} {
		if strings.Contains(body, bad) {
			t.Fatalf("page references an external resource (%q)", bad)
		}
	}
	resp, body = get("/api/status")
	if resp.StatusCode != 200 {
		t.Fatalf("status: %d", resp.StatusCode)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"generated", "network", "members", "matrix", "transfers", "downloads", "announced", "catalog"} {
		if _, ok := m[k]; !ok {
			t.Fatalf("/api/status lacks %q: %s", k, body)
		}
	}
	nw := m["network"].(map[string]any)
	for _, k := range []string{"members", "online", "root", "self", "version"} {
		if _, ok := nw[k]; !ok {
			t.Fatalf("network lacks %q", k)
		}
	}
	if resp, _ := get("/healthz"); resp.StatusCode != 200 {
		t.Fatal("healthz")
	}
	if resp, _ := get("/nothing"); resp.StatusCode != 404 {
		t.Fatal("unknown path not 404")
	}
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		req, _ := http.NewRequest(method, srv.URL+"/api/status", strings.NewReader("{}"))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("%s answered %d", method, resp.StatusCode)
		}
	}
}

func TestLoopback(t *testing.T) {
	for addr, want := range map[string]bool{"127.0.0.1:17950": true, "localhost:1": true, "[::1]:1": true,
		":17950": false, "0.0.0.0:1": false, "198.51.100.2:1": false} {
		if Loopback(addr) != want {
			t.Errorf("Loopback(%q) != %v", addr, want)
		}
	}
}
