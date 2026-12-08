package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/benkelly/corectx/internal/analyse"
	"github.com/benkelly/corectx/internal/capture"
	"github.com/benkelly/corectx/internal/live"
	"github.com/benkelly/corectx/internal/mcpserver"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

const usage = `usage:
  corectx analyse <core> <binary> [sysroot] print the crash card
  corectx collect <pid> <signal> <time>    kernel core_pattern helper (core on stdin)
  corectx agent                            node agent (configuration from environment)
  corectx mcp                              MCP server over HTTP at $CORECTX_MCP_ADDR/mcp
  corectx mcp --stdio                      MCP server on stdin and stdout, for an agent that starts it
  corectx controller                       live inspection controller (configuration from environment)
  corectx inspect ping                     inspection Job: print the node name and the process count`

func main() {
	if len(os.Args) < 2 {
		fail(usage)
	}
	switch cmd, args := os.Args[1], os.Args[2:]; {
	case cmd == "analyse" && (len(args) == 2 || len(args) == 3):
		sysroot := ""
		if len(args) == 3 {
			sysroot = args[2]
		}
		c, err := analyse.Run(args[0], args[1], sysroot)
		if err != nil {
			fmt.Fprintln(os.Stderr, "corectx:", err)
			os.Exit(1)
		}
		fmt.Print(c.Card())
	case cmd == "collect" && len(args) == 3:
		collect(args)
	case cmd == "agent" && len(args) == 0:
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
		defer stop()
		events, jsonLogs, shutdown := logging(ctx, "corectx-agent", os.Stdout)
		defer shutdown(context.Background())
		a, err := capture.AgentFromEnv()
		if err != nil {
			log.Fatal(err)
		}
		a.Events, a.JSONLogs = events, jsonLogs
		if err := a.Install(); err != nil {
			log.Fatal(err)
		}
		if err := a.Run(ctx); err != nil {
			log.Print(err)
			shutdown(context.Background()) // flush OTLP before the exit
			os.Exit(1)
		}
	case cmd == "mcp" && len(args) == 0:
		_, _, shutdown := logging(context.Background(), "corectx-mcp", os.Stdout)
		defer shutdown(context.Background())
		serveMCP()
	case cmd == "mcp" && len(args) == 1 && args[0] == "--stdio":
		// stdout carries only MCP messages, so every log goes to stderr.
		_, _, shutdown := logging(context.Background(), "corectx-mcp", os.Stderr)
		defer shutdown(context.Background())
		cache, err := os.UserCacheDir()
		if err != nil {
			cache = os.TempDir()
		}
		srv := newMCPServer(filepath.Join(cache, "corectx"))
		log.Printf("MCP server on stdio, version %s", mcpserver.Version)
		if err := mcpserver.ServeStdio(context.Background(), srv, os.Stdin, os.Stdout); err != nil {
			log.Fatal(err)
		}
	case cmd == "controller" && len(args) == 0:
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
		defer stop()
		events, _, shutdown := logging(ctx, "corectx-controller", os.Stdout)
		defer shutdown(context.Background())
		runController(ctx, events)
	case cmd == "inspect" && len(args) == 1 && args[0] == "ping":
		msg, err := live.Ping(os.Getenv("NODE_NAME"), "/proc")
		if err != nil {
			log.Fatal(err)
		}
		fmt.Println(msg)
		os.WriteFile("/dev/termination-log", []byte(msg), 0o644)
	default:
		fail(usage)
	}
}

// liveEnabled is true if the MCP server lists the live tools: with CORECTX_LIVE_ENABLED,
// and over HTTP only with a token.
func liveEnabled(stdio bool) bool {
	return false
}

// runController reads the configuration from CORECTX_LIVE_* and runs the controller.
func runController(ctx context.Context, events *slog.Logger) {
	autoApprove, err := live.ParseAutoApprove(os.LookupEnv("CORECTX_LIVE_AUTO_APPROVE"))
	if err != nil {
		log.Fatal(err)
	}
	namespace, image := os.Getenv("POD_NAMESPACE"), os.Getenv("CORECTX_LIVE_IMAGE")
	if namespace == "" || image == "" {
		log.Fatal("POD_NAMESPACE and CORECTX_LIVE_IMAGE must be set")
	}
	cfg, err := rest.InClusterConfig()
	if err != nil {
		log.Fatal(err)
	}
	kube, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		log.Fatal(err)
	}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		log.Fatal(err)
	}
	c := &live.Controller{Kube: kube, Dyn: dyn, Events: events, Now: time.Now,
		Namespace:         namespace,
		Image:             image,
		AutoApprove:       autoApprove,
		RequestTTL:        envDuration("CORECTX_LIVE_REQUEST_TTL", 15*time.Minute),
		KeepRequests:      envDuration("CORECTX_LIVE_KEEP_REQUESTS", 24*time.Hour),
		MaxJobsPerNode:    envInt("CORECTX_LIVE_MAX_JOBS_PER_NODE", 2),
		MaxJobsPerCluster: envInt("CORECTX_LIVE_MAX_JOBS_PER_CLUSTER", 10),
	}
	log.Printf("live controller: Jobs in namespace %s with image %s", c.Namespace, c.Image)
	if err := c.Run(ctx); err != nil && ctx.Err() == nil {
		log.Fatal(err)
	}
}

func envOr(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

func envDuration(name string, def time.Duration) time.Duration {
	d, err := time.ParseDuration(envOr(name, def.String()))
	if err != nil || d <= 0 {
		log.Fatalf("%s: want a positive duration such as 15m", name)
	}
	return d
}

func envInt(name string, def int) int {
	n, err := strconv.Atoi(envOr(name, strconv.Itoa(def)))
	if err != nil || n < 1 {
		log.Fatalf("%s: want a positive number", name)
	}
	return n
}

func logging(ctx context.Context, service string, out io.Writer) (*slog.Logger, bool, func(context.Context) error) {
	events, jsonLogs, shutdown, err := capture.Logging(ctx, service, out)
	if err != nil {
		log.Fatal(err)
	}
	return events, jsonLogs, shutdown
}

// newMCPServer builds the MCP server from the S3_* variables. CORECTX_CACHE overrides
// the cache folder.
func newMCPServer(defaultCache string) *mcp.Server {
	client, bucket, err := capture.S3FromEnv()
	if err != nil {
		log.Fatal(err)
	}
	cache := os.Getenv("CORECTX_CACHE")
	if cache == "" {
		cache = defaultCache
	}
	if err := os.MkdirAll(cache, 0o700); err != nil {
		log.Fatal(err)
	}
	return mcpserver.New(mcpserver.S3Store{Client: client, Bucket: bucket}, cache)
}

func serveMCP() {
	addr := os.Getenv("CORECTX_MCP_ADDR")
	if addr == "" {
		addr = ":8080"
	}
	srv := newMCPServer(filepath.Join(os.TempDir(), "corectx-cache"))
	token, set := os.LookupEnv("CORECTX_MCP_TOKEN")
	if set && token == "" {
		log.Fatal("CORECTX_MCP_TOKEN is set but empty; set a token, or unset the variable to run without one")
	}
	h, err := mcpserver.HTTPHandler(srv, token, log.Default())
	if err != nil {
		log.Fatal(err)
	}
	http.Handle("/mcp", h)
	log.Printf("MCP server on %s/mcp", addr)
	log.Fatal(http.ListenAndServe(addr, nil))
}

// collect has no terminal, so it writes errors to collect.log next to the spool.
func collect(args []string) {
	exe, err := os.Executable()
	if err != nil {
		os.Exit(1)
	}
	base := filepath.Dir(filepath.Dir(exe))
	pid, err1 := strconv.Atoi(args[0])
	sig, err2 := strconv.Atoi(args[1])
	unix, err3 := strconv.ParseInt(args[2], 10, 64)
	err = fmt.Errorf("bad arguments %q", args)
	if err1 == nil && err2 == nil && err3 == nil {
		err = capture.Collect(base, "/proc", pid, sig, unix, os.Stdin)
	}
	if err != nil {
		if f, ferr := os.OpenFile(filepath.Join(base, "collect.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); ferr == nil {
			fmt.Fprintf(f, "%s pid %s: %v\n", time.Now().UTC().Format(time.RFC3339), args[0], err)
			f.Close()
		}
		os.Exit(1)
	}
}

func fail(a ...any) {
	fmt.Fprintln(os.Stderr, a...)
	os.Exit(2)
}
