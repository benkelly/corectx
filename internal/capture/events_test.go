package capture

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/benkelly/corectx/internal/analyse"
)

func TestCrashEventJSON(t *testing.T) {
	dir := t.TempDir()
	c := analyse.Crash{Runtime: "c", Process: "uaf", Signal: "SIGSEGV", Threads: []analyse.Thread{
		{ID: "1", Crashing: true, Frames: []analyse.Frame{{Func: "apply_fill", File: "/src/uaf.c", Line: 34}}},
	}}
	b, _ := json.Marshal(c)
	os.WriteFile(filepath.Join(dir, "crash.json"), b, 0o600)
	m := &Meta{ID: "1-2-node-a", Time: time.Date(2026, 12, 7, 14, 0, 0, 0, time.UTC), Node: "node-a",
		Namespace: "shop", Pod: "web-1", Container: "app", Image: "app:1", ImageID: "app@sha256:ab12"}

	var buf bytes.Buffer
	slog.New(slog.NewJSONHandler(&buf, nil)).Warn("crash uploaded", crashAttrs("corectx", dir, m, "CARD")...)
	var got map[string]any
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]string{
		"level":                 "WARN",
		"msg":                   "crash uploaded",
		"corectx.crash.id":      "1-2-node-a",
		"corectx.crash.s3":      "s3://corectx/1-2-node-a/",
		"k8s.namespace.name":    "shop",
		"k8s.pod.name":          "web-1",
		"k8s.node.name":         "node-a",
		"container.image.id":    "app@sha256:ab12",
		"corectx.crash.signal":  "SIGSEGV",
		"corectx.crash.where":   "uaf.c:34 apply_fill()",
		"corectx.crash.card":    "CARD",
		"corectx.crash.runtime": "c",
	} {
		if got[k] != want {
			t.Errorf("%s = %v, want %q", k, got[k], want)
		}
	}
}

func TestLoggingSendsOTLP(t *testing.T) {
	var mu sync.Mutex
	var paths []string
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		paths, body = append(paths, r.Method+" "+r.URL.Path), append(body, b...)
		mu.Unlock()
	}))
	defer srv.Close()
	t.Setenv("CORECTX_LOG_FORMAT", "")
	t.Setenv("OTEL_SERVICE_NAME", "")
	t.Setenv("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", srv.URL+"/v1/logs")

	events, jsonLogs, shutdown, err := Logging(context.Background(), "corectx-agent", io.Discard)
	if err != nil || events == nil || jsonLogs {
		t.Fatalf("Logging: events=%v json=%t err=%v", events, jsonLogs, err)
	}
	events.Warn("crash uploaded", "corectx.crash.id", "1-2-node-a")
	if err := shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(paths) == 0 || paths[0] != "POST /v1/logs" {
		t.Fatalf("requests = %v", paths)
	}
	for _, want := range []string{"crash uploaded", "1-2-node-a", "corectx-agent"} {
		if !bytes.Contains(body, []byte(want)) {
			t.Errorf("OTLP body does not contain %q", want)
		}
	}
}

func TestLoggingOff(t *testing.T) {
	t.Setenv("CORECTX_LOG_FORMAT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", "")
	if events, _, _, err := Logging(context.Background(), "x", io.Discard); events != nil || err != nil {
		t.Errorf("events = %v, err = %v; want nil, nil", events, err)
	}
}
