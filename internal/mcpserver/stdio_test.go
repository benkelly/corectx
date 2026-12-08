package mcpserver

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// stdioServer runs ServeStdio on pipes and returns the client ends and the result channel.
func stdioServer(t *testing.T, srv *mcp.Server) (toServer io.WriteCloser, fromServer io.ReadCloser, done chan error) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	done = make(chan error, 1)
	go func() {
		err := ServeStdio(t.Context(), srv, inR, outW)
		// Unblock the client if the server stops early.
		inR.Close()
		outW.Close()
		done <- err
	}()
	return inW, outR, done
}

func TestStdioListCrashes(t *testing.T) {
	root := t.TempDir()
	writeCrash(t, root, "1796653023-10255", "demo", uafCrash("apply_fill"))
	in, out, _ := stdioServer(t, New(dirStore(root), t.TempDir()))
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, &mcp.IOTransport{Reader: out, Writer: in}, nil)
	if err != nil {
		t.Fatalf("connect over stdio: %v", err)
	}
	defer cs.Close()
	got, isErr := call(t, cs, "list_crashes", nil)
	if isErr || !strings.Contains(got, "1796653023-10255") {
		t.Errorf("list_crashes over stdio: error=%t\n%s", isErr, got)
	}
}

func TestStdioStopsOnEOF(t *testing.T) {
	in, _, done := stdioServer(t, New(dirStore(t.TempDir()), t.TempDir()))
	in.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("ServeStdio after EOF: %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ServeStdio did not stop after stdin closed")
	}
}

func TestServerVersion(t *testing.T) {
	old := Version
	Version = "9.9.9-test"
	t.Cleanup(func() { Version = old })
	st, ct := mcp.NewInMemoryTransports()
	if _, err := New(dirStore(t.TempDir()), t.TempDir()).Connect(t.Context(), st, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(t.Context(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	if got := cs.InitializeResult().ServerInfo.Version; got != "9.9.9-test" {
		t.Errorf("server version %q, want %q", got, "9.9.9-test")
	}
}
