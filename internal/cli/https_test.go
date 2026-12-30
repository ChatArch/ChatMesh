package cli

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/ChatArch/ChatMesh/internal/relay"
)

func TestHTTPSControlRejectsURLs(t *testing.T) {
	d := &daemon{https: &relay.HTTPS{}}
	client, server := net.Pipe()
	defer client.Close()
	client.SetDeadline(time.Now().Add(3 * time.Second))
	go d.handleCtl(context.Background(), server)
	const request = `{"cmd":"https-connect","peer":"exit","host":"cdn.example/file?secret"}`
	if _, err := io.WriteString(client, request+"\n"); err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(client)
	if err != nil {
		t.Fatal(err)
	}
	var event ctlEvent
	if err := json.Unmarshal(raw, &event); err != nil || event.Type != "error" || strings.Contains(event.Text, "secret") || !strings.HasSuffix(string(raw), "\n") {
		t.Fatalf("unexpected control event: %q (%v)", raw, err)
	}
}
