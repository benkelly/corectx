package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/benkelly/corectx/internal/live"
	"github.com/benkelly/corectx/internal/mcpserver"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

var (
	buildOnce sync.Once
	binPath   string
	buildErr  error
)

// corectxBinary builds the command once for the tests that run it as a process.
func corectxBinary(t *testing.T) string {
	buildOnce.Do(func() {
		dir, err := os.MkdirTemp("", "corectx-test")
		if err != nil {
			buildErr = err
			return
		}
		binPath = filepath.Join(dir, "corectx")
		out, err := exec.Command("go", "build", "-o", binPath, ".").CombinedOutput()
		if err != nil {
			buildErr = errors.New(string(out))
		}
	})
	if buildErr != nil {
		t.Fatalf("build: %v", buildErr)
	}
	return binPath
}

// TestServeHTTPStops: cancel ends the HTTP server. ListenAndServe does not watch a
// context, so a signal context alone leaves the process running.
func TestServeHTTPStops(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	errc := make(chan error, 1)
	go func() { errc <- serveHTTP(ctx, ln, http.NewServeMux()) }()
	deadline := time.Now().Add(2 * time.Second)
	for {
		c, err := net.Dial("tcp", ln.Addr().String())
		if err == nil {
			c.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the server did not listen")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-errc:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the server did not stop")
	}
}

func TestMCPUsage(t *testing.T) {
	var stderr bytes.Buffer
	cmd := exec.Command(corectxBinary(t), "mcp", "--bogus")
	cmd.Stderr = &stderr
	err := cmd.Run()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 2 || !strings.Contains(stderr.String(), "usage") {
		t.Errorf("corectx mcp --bogus: %v, stderr %q; want exit code 2 and the usage", err, stderr.String())
	}
}

// TestStdioStdoutIsOnlyJSON runs the real process with JSON logs and a store that fails,
// and checks that every line on stdout is a JSON-RPC message.
func TestStdioStdoutIsOnlyJSON(t *testing.T) {
	s3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code><Message>denied</Message></Error>`)
	}))
	defer s3.Close()

	cmd := exec.Command(corectxBinary(t), "mcp", "--stdio")
	cmd.Env = append(os.Environ(), "S3_ENDPOINT="+strings.TrimPrefix(s3.URL, "http://"),
		"S3_ACCESS_KEY=k", "S3_SECRET_KEY=s", "CORECTX_LOG_FORMAT=json", "CORECTX_CACHE="+t.TempDir())
	stdin, _ := cmd.StdinPipe()
	stdout, _ := cmd.StdoutPipe()
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()

	for _, m := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list_crashes","arguments":{}}}`,
	} {
		io.WriteString(stdin, m+"\n")
	}

	lines := make(chan string)
	go func() {
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()
	gotReply := false
	timeout := time.After(15 * time.Second)
	for !gotReply {
		select {
		case l, ok := <-lines:
			if !ok {
				t.Fatalf("stdout closed before the reply to list_crashes. stderr:\n%s", stderr.String())
			}
			var msg struct {
				JSONRPC string          `json:"jsonrpc"`
				ID      json.RawMessage `json:"id"`
			}
			if err := json.Unmarshal([]byte(l), &msg); err != nil || msg.JSONRPC != "2.0" {
				t.Fatalf("stdout line is not JSON-RPC: %q", l)
			}
			gotReply = string(msg.ID) == "2"
		case <-timeout:
			t.Fatalf("no reply to list_crashes in 15 s. stderr:\n%s", stderr.String())
		}
	}
	stdin.Close()
	cmd.Wait()

	// The start line must reach stderr as JSON. If the logs go to stdout, the loop above
	// fails on it, because it has no jsonrpc field.
	found := false
	for _, l := range strings.Split(stderr.String(), "\n") {
		var rec struct {
			Msg string `json:"msg"`
		}
		if json.Unmarshal([]byte(l), &rec) == nil && strings.Contains(rec.Msg, "MCP server on stdio") {
			found = true
		}
	}
	if !found {
		t.Errorf("stderr has no JSON start line. stderr:\n%s", stderr.String())
	}
}

// TestEmptyTokenStops runs the HTTP server with CORECTX_MCP_TOKEN set but empty, as from
// a Secret with an empty token key. The server must not start without a check.
func TestEmptyTokenStops(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, corectxBinary(t), "mcp")
	cmd.Env = append(os.Environ(), "CORECTX_MCP_TOKEN=", "CORECTX_MCP_ADDR=127.0.0.1:0",
		"S3_ENDPOINT=127.0.0.1:1", "S3_ACCESS_KEY=k", "S3_SECRET_KEY=s")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	var exit *exec.ExitError
	if ctx.Err() != nil || !errors.As(err, &exit) || !strings.Contains(stderr.String(), "empty") {
		t.Errorf("CORECTX_MCP_TOKEN set but empty: %v, stderr %q; want an exit with an error that names the empty token", err, stderr.String())
	}
}

// TestControllerBadAutoApprove: a wrong kind in CORECTX_LIVE_AUTO_APPROVE stops the
// controller at start, before it needs a cluster.
func TestControllerBadAutoApprove(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, corectxBinary(t), "controller")
	cmd.Env = append(os.Environ(), "CORECTX_LIVE_AUTO_APPROVE=pings", "POD_NAMESPACE=corectx", "CORECTX_LIVE_IMAGE=corectx:test")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	var exit *exec.ExitError
	if ctx.Err() != nil || !errors.As(err, &exit) || !strings.Contains(stderr.String(), "pings") {
		t.Errorf("CORECTX_LIVE_AUTO_APPROVE=pings: %v, stderr %q; want an exit with an error that names pings", err, stderr.String())
	}
}

func TestLiveToolsNeedToken(t *testing.T) {
	for _, tt := range []struct {
		enabled, token string
		stdio, want    bool
	}{
		{"", "", true, false},
		{"", "0123456789abcdef0123456789abcdef", false, false},
		{"true", "", true, true},
		{"true", "", false, false}, // HTTP with no token
		{"true", "0123456789abcdef0123456789abcdef", false, true},
		{"false", "0123456789abcdef0123456789abcdef", false, false},
	} {
		t.Setenv("CORECTX_LIVE_ENABLED", tt.enabled)
		t.Setenv("CORECTX_MCP_TOKEN", tt.token)
		if got := liveEnabled(tt.stdio); got != tt.want {
			t.Errorf("CORECTX_LIVE_ENABLED=%q, token %t, stdio %t: %t, want %t", tt.enabled, tt.token != "", tt.stdio, got, tt.want)
		}
	}
}

// TestStdioLiveWithoutCluster: with CORECTX_KUBE_CONTEXT, stdio mode uses that context and
// names it. If the cluster does not answer, the crash tools still work, with a warning.
func TestStdioLiveWithoutCluster(t *testing.T) {
	dir := t.TempDir()
	kubeconfig := filepath.Join(dir, "config")
	os.WriteFile(kubeconfig, []byte(`apiVersion: v1
kind: Config
current-context: a
clusters:
- {name: a, cluster: {server: "https://127.0.0.1:9"}}
- {name: b, cluster: {server: "https://127.0.0.1:7"}}
contexts:
- {name: a, context: {cluster: a, user: u}}
- {name: b, context: {cluster: b, user: u}}
users:
- {name: u, user: {token: x}}
`), 0o600)
	cmd := exec.Command(corectxBinary(t), "mcp", "--stdio")
	cmd.Env = append(os.Environ(), "KUBECONFIG="+kubeconfig, "CORECTX_KUBE_CONTEXT=b", "CORECTX_LIVE_ENABLED=true",
		"S3_ENDPOINT=127.0.0.1:1", "S3_ACCESS_KEY=k", "S3_SECRET_KEY=s", "CORECTX_CACHE="+t.TempDir())
	stdin, _ := cmd.StdinPipe()
	stdout, _ := cmd.StdoutPipe()
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()
	for _, m := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
	} {
		io.WriteString(stdin, m+"\n")
	}
	// Keep stdin open until the answer, so that the server does not stop first.
	answer := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(stdout)
		sc.Buffer(nil, 1<<20)
		for sc.Scan() {
			if strings.Contains(sc.Text(), `"id":2`) {
				answer <- sc.Text()
				return
			}
		}
		answer <- ""
	}()
	tools := ""
	select {
	case tools = <-answer:
	case <-time.After(60 * time.Second):
	}
	stdin.Close()
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	select {
	case <-exited: // stderr is complete only after the exit
	case <-time.After(30 * time.Second):
		t.Fatal("no exit 30 s after stdin closed")
	}
	if tools == "" || !strings.Contains(tools, "list_crashes") || strings.Contains(tools, "ping_pod") {
		t.Errorf("tools/list: want the crash tools and no live tools:\n%s\nstderr:\n%s", tools, stderr.String())
	}
	for _, want := range []string{"warning", "context b", "https://127.0.0.1:7"} {
		if !strings.Contains(stderr.String(), want) {
			t.Errorf("stderr does not contain %q:\n%s", want, stderr.String())
		}
	}
}

// TestRedactStrictValue: a wrong value of CORECTX_REDACT_STRICT stops the server, so a
// typo never turns strict mode off by surprise.
func TestRedactStrictValue(t *testing.T) {
	for _, v := range []string{"yes", "TRUE", "1"} {
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		cmd := exec.CommandContext(ctx, corectxBinary(t), "mcp", "--stdio")
		cmd.Env = append(os.Environ(), "CORECTX_REDACT_STRICT="+v, "S3_ENDPOINT=127.0.0.1:1", "S3_ACCESS_KEY=k", "S3_SECRET_KEY=s",
			"CORECTX_CACHE="+t.TempDir())
		cmd.Stdin = strings.NewReader("")
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		err := cmd.Run()
		cancel()
		var exit *exec.ExitError
		if !errors.As(err, &exit) || !strings.Contains(stderr.String(), "CORECTX_REDACT_STRICT") {
			t.Errorf("CORECTX_REDACT_STRICT=%s: %v, stderr %q; want an exit with an error that names the variable", v, err, stderr.String())
		}
	}
}

func TestMaxResultValue(t *testing.T) {
	for _, tc := range []struct {
		v  string
		ok bool
	}{{"abc", false}, {"0", false}, {"999", false}, {"1000", true}, {"", true}} {
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		cmd := exec.CommandContext(ctx, corectxBinary(t), "mcp", "--stdio")
		cmd.Env = append(os.Environ(), "CORECTX_MCP_MAX_RESULT="+tc.v, "S3_ENDPOINT=127.0.0.1:1", "S3_ACCESS_KEY=k", "S3_SECRET_KEY=s",
			"CORECTX_CACHE="+t.TempDir())
		cmd.Stdin = strings.NewReader("")
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		err := cmd.Run()
		cancel()
		if named := strings.Contains(stderr.String(), "CORECTX_MCP_MAX_RESULT"); (err == nil) != tc.ok || named == tc.ok {
			t.Errorf("CORECTX_MCP_MAX_RESULT=%q: %v, stderr %q; want ok %t", tc.v, err, stderr.String(), tc.ok)
		}
	}
}

// TestLiveS3Config: with CORECTX_LIVE_BUCKET, the Jobs write to that bucket with the write
// keys of CORECTX_LIVE_S3_SECRET. Without it, they write to S3_BUCKET as before.
func TestLiveS3Config(t *testing.T) {
	t.Setenv("S3_ENDPOINT", "s3.example:9000")
	t.Setenv("S3_BUCKET", "crashes")
	t.Setenv("CORECTX_LIVE_S3_SECRET", "corectx-s3")
	if c := liveS3Config(); c.Bucket != "crashes" || c.Secret != "corectx-s3" || c.KeyPrefix != "" {
		t.Errorf("without a live bucket: %+v", c)
	}
	t.Setenv("CORECTX_LIVE_BUCKET", "corectx-live")
	t.Setenv("CORECTX_LIVE_S3_SECRET", "corectx-live-keys")
	if c := liveS3Config(); c.Bucket != "corectx-live" || c.Secret != "corectx-live-keys" || c.KeyPrefix != "write-" {
		t.Errorf("with a live bucket: %+v", c)
	}
}

// TestLiveBucketNeedsKeys: the MCP server reads the live bucket with its own read key, so
// a live bucket with no key stops the server.
func TestLiveBucketNeedsKeys(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, corectxBinary(t), "mcp", "--stdio")
	cmd.Env = append(os.Environ(), "CORECTX_LIVE_BUCKET=corectx-live", "S3_ENDPOINT=127.0.0.1:1", "S3_ACCESS_KEY=k",
		"S3_SECRET_KEY=s", "CORECTX_CACHE="+t.TempDir())
	cmd.Stdin = strings.NewReader("")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || !strings.Contains(stderr.String(), "CORECTX_LIVE_S3_ACCESS_KEY") {
		t.Errorf("a live bucket with no read key: %v, stderr %q; want an exit that names CORECTX_LIVE_S3_ACCESS_KEY", err, stderr.String())
	}
}

// TestLivePruner: with a live bucket, the controller deletes old results with the delete
// key, and needs it. Without a live bucket, it deletes nothing.
func TestLivePruner(t *testing.T) {
	t.Setenv("S3_ENDPOINT", "s3.example:9000")
	if p, err := livePruner(); p != nil || err != nil {
		t.Errorf("without a live bucket: %v, %v; want nothing", p, err)
	}
	t.Setenv("CORECTX_LIVE_BUCKET", "corectx-live")
	if _, err := livePruner(); err == nil || !strings.Contains(err.Error(), "CORECTX_LIVE_S3_DELETE_ACCESS_KEY") {
		t.Errorf("a live bucket with no delete key: %v; want an error that names CORECTX_LIVE_S3_DELETE_ACCESS_KEY", err)
	}
	t.Setenv("CORECTX_LIVE_S3_DELETE_ACCESS_KEY", "corectx-controller")
	t.Setenv("CORECTX_LIVE_S3_DELETE_SECRET_KEY", "s")
	p, err := livePruner()
	if s, ok := p.(live.S3Live); err != nil || !ok || s.Bucket != "corectx-live" {
		t.Errorf("a live bucket with a delete key: %#v, %v; want an S3Live on corectx-live", p, err)
	}
}

// TestSnapshotCoreNeedsLiveBucket: the MCP server lists snapshot_core only with
// CORECTX_LIVE_ALLOW_CORE and CORECTX_LIVE_BUCKET (L3 criterion 21). The stdio case: a
// developer with CORECTX_LIVE_ALLOW_CORE and no live bucket gets no snapshot_core.
func TestSnapshotCoreNeedsLiveBucket(t *testing.T) {
	for _, tc := range []struct {
		allow, bucket string
		want          bool
	}{
		{"true", "", false},
		{"", "corectx-live", false},
		{"true", "corectx-live", true},
	} {
		t.Setenv("CORECTX_LIVE_ALLOW_CORE", tc.allow)
		t.Setenv("CORECTX_LIVE_BUCKET", tc.bucket)
		srv := mcpserver.NewServer(nil, t.TempDir(), mcpserver.Options{Live: &mcpserver.Live{Requester: "dev", AllowCore: liveAllowCore()}})
		st, ct := mcp.NewInMemoryTransports()
		if _, err := srv.Connect(t.Context(), st, nil); err != nil {
			t.Fatal(err)
		}
		cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(t.Context(), ct, nil)
		if err != nil {
			t.Fatal(err)
		}
		res, err := cs.ListTools(t.Context(), nil)
		cs.Close()
		if err != nil {
			t.Fatal(err)
		}
		got := false
		for _, tool := range res.Tools {
			got = got || tool.Name == "snapshot_core"
		}
		if got != tc.want {
			t.Errorf("CORECTX_LIVE_ALLOW_CORE=%q CORECTX_LIVE_BUCKET=%q: snapshot_core listed %t, want %t", tc.allow, tc.bucket, got, tc.want)
		}
	}
}

// TestBaselineRecordChecksFlagsFirst: a bad flag of baseline record gives the flag error,
// also with no S3 and no kubeconfig.
func TestBaselineRecordChecksFlagsFirst(t *testing.T) {
	for _, k := range []string{"S3_ENDPOINT", "S3_BUCKET", "S3_ACCESS_KEY", "S3_SECRET_KEY", "S3_SECURE", "CORECTX_KUBE_CONTEXT"} {
		t.Setenv(k, "")
	}
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "missing"))
	const crash = "1796653000-100-node-a"
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--namespace", "shop", "--name", "web_v1", "--from", crash}, `corectx: --name "web_v1"`},
		{[]string{"--namespace", "shop", "--name", "web-v1", "--from", "1796731140-0C09F38D-C8B7-4181-A171-D6C586E4BAE8"}, "bad crash ID or live ID"},
		{[]string{"--namespace", "shop", "--name", "web-v1", "--from", "../../etc"}, `corectx: --from "../../etc": bad crash ID`},
	} {
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		cmd := exec.CommandContext(ctx, corectxBinary(t), append([]string{"baseline", "record"}, tc.args...)...)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		err := cmd.Run()
		cancel()
		var exit *exec.ExitError
		if !errors.As(err, &exit) || !strings.Contains(stderr.String(), tc.want) || strings.Contains(stderr.String(), "S3_ENDPOINT") || strings.Contains(stderr.String(), "configuration") {
			t.Errorf("%v: %v, stderr %q; want the flag error %q and no configuration error", tc.args, err, stderr.String(), tc.want)
		}
	}
}

// TestRecordContext: the approval hint names a --context only when the record used a
// kubeconfig context. In a cluster it names none (issue 140).
func TestRecordContext(t *testing.T) {
	for where, want := range map[string]string{
		"context kind-corectx": "kind-corectx",
		"in-cluster":           "",
		"context ":             "",
	} {
		if got := recordContext(where); got != want {
			t.Errorf("recordContext(%q) = %q, want %q", where, got, want)
		}
	}
}
