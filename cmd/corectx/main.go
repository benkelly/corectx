package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/benkelly/corectx/internal/analyse"
	"github.com/benkelly/corectx/internal/baseline"
	"github.com/benkelly/corectx/internal/capture"
	"github.com/benkelly/corectx/internal/live"
	"github.com/benkelly/corectx/internal/mcpserver"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

const usage = `usage:
  corectx analyse <core> <binary> [sysroot] print the crash card
  corectx collect <pid> <signal> <time>    kernel core_pattern helper (core on stdin)
  corectx agent                            node agent (configuration from environment)
  corectx mcp                              MCP server over HTTP at $CORECTX_MCP_ADDR/mcp
  corectx mcp --stdio                      MCP server on stdin and stdout, for an agent that starts it
  corectx controller                       live inspection controller (configuration from environment)
  corectx inspect ping                     inspection Job: print the node name and the process count
  corectx inspect stats                    inspection Job: sample one process of a container
  corectx inspect copy <pid> <dir>         copy the files that a process maps, for a debugger
  corectx inspect stacks                   inspection Job: the stacks of one process of a container
  corectx inspect core                     inspection Job: a core of one process of a container, to S3
  corectx inspect profile                  inspection Job: a CPU profile of one process of a container
  corectx baseline record --namespace NS --name NAME --from ID [--from ID ...] [--replaces NAME] [--dry-run]
                                           propose a baseline from crashes and stats, stacks, and core results, with your S3 keys and kubeconfig`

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
		b := analyse.ReadBuild(context.Background(), args[1], analyse.DefaultHashLimits)
		c.Build = &b
		fmt.Print(c.Card())
	case cmd == "collect" && (len(args) == 3 || len(args) == 4 && args[3] == "1"):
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
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
		defer stop()
		srv := newMCPServer(filepath.Join(cache, "corectx"), true, ctx)
		log.Printf("MCP server on stdio, version %s", mcpserver.Version)
		if err := mcpserver.ServeStdio(ctx, srv, os.Stdin, os.Stdout); err != nil {
			log.Fatal(err)
		}
	case cmd == "controller" && len(args) == 0:
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
		defer stop()
		events, _, shutdown := logging(ctx, "corectx-controller", os.Stdout)
		defer shutdown(context.Background())
		runController(ctx, events)
	case cmd == "inspect" && len(args) == 1 && args[0] == "ping":
		inspect(func(m live.ResultMeta) (map[string][]byte, error) {
			n, err := live.CountProcesses("/proc")
			return live.PingResult(m, n), err
		})
	case cmd == "inspect" && len(args) == 3 && args[0] == "copy":
		pid, err := strconv.Atoi(args[1])
		if err != nil || pid < 1 {
			fail(usage)
		}
		maps, err := os.ReadFile(fmt.Sprintf("/proc/%d/maps", pid))
		if err != nil {
			log.Fatal(err)
		}
		copied, skipped, err := live.CopyMapped(fmt.Sprintf("/proc/%d/root", pid), live.ParseMaps(maps), args[2], live.DefaultLimits)
		if err != nil {
			log.Fatal(err)
		}
		// Paths and reasons hold text from the target.
		for _, p := range copied {
			fmt.Println("copied", live.CleanName(p))
		}
		for _, s := range skipped {
			fmt.Printf("skipped %s: %s\n", live.CleanName(s.Path), live.CleanName(s.Reason))
		}
	case cmd == "inspect" && len(args) == 1 && args[0] == "stacks":
		// Kubernetes sends SIGTERM before SIGKILL. The Job then stops the debugger, and
		// resumes a target that it left stopped.
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
		defer stop()
		inspect(func(m live.ResultMeta) (map[string][]byte, error) {
			maxPause := envDuration("CORECTX_LIVE_MAX_PAUSE", 5*time.Second)
			files, _, err := live.Snapshot(ctx, os.DirFS("/proc"), os.Getenv("CORECTX_LIVE_CONTAINER_ID"), os.Getenv("CORECTX_LIVE_PROCESS"),
				live.SnapshotOptions{MaxPause: maxPause, Run: live.RunDebugger(maxPause), Copy: live.CopyFiles, Dir: "/tmp/sysroot", Deadline: jobDeadline(),
					Names: os.Getenv("CORECTX_BASELINES_NAMES") == "true"}, m)
			return files, err
		})
	case cmd == "inspect" && len(args) == 1 && args[0] == "core":
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
		defer stop()
		inspect(func(m live.ResultMeta) (map[string][]byte, error) {
			// 0 means a container with no liveness probe. Anything that is not a duration refuses.
			budget, err := time.ParseDuration(os.Getenv("CORECTX_LIVE_LIVENESS_BUDGET"))
			if err != nil || budget < 0 {
				return nil, fmt.Errorf("CORECTX_LIVE_LIVENESS_BUDGET %q is not a liveness budget", os.Getenv("CORECTX_LIVE_LIVENESS_BUDGET"))
			}
			o := live.SnapshotOptions{Copy: live.CopyFiles, Dir: "/tmp/core", Budget: budget, Deadline: jobDeadline(),
				MaxCore: envQuantity("CORECTX_LIVE_MAX_CORE_SIZE", "2Gi"), DumpRate: envQuantity("CORECTX_LIVE_DUMP_RATE", "128Mi"),
				Names: os.Getenv("CORECTX_BASELINES_NAMES") == "true"}
			if err := os.MkdirAll(o.Dir, 0o700); err != nil {
				return nil, err
			}
			upload := func(string) error { return nil } // with no S3, the files are only deleted
			if os.Getenv("S3_ENDPOINT") != "" {
				client, bucket, err := capture.S3FromEnv()
				if err != nil {
					return nil, err
				}
				upload = func(dir string) error {
					return live.UploadCoreDir(ctx, client, bucket, os.Getenv("CORECTX_LIVE_ID"), dir)
				}
			}
			// The core, binary, and root/ go up first, so a result with meta.json is whole.
			return live.CoreResult(ctx, os.DirFS("/proc"), os.Getenv("CORECTX_LIVE_CONTAINER_ID"), os.Getenv("CORECTX_LIVE_PROCESS"), o, m, upload)
		})
	case cmd == "inspect" && len(args) == 1 && args[0] == "profile":
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
		defer stop()
		inspect(func(m live.ResultMeta) (map[string][]byte, error) {
			seconds, _ := strconv.Atoi(os.Getenv("CORECTX_LIVE_SECONDS"))
			files, _, err := live.Profile(ctx, os.DirFS("/proc"), os.Getenv("CORECTX_LIVE_CONTAINER_ID"), os.Getenv("CORECTX_LIVE_PROCESS"),
				live.ProfileOptions{Seconds: seconds, Run: live.RunDebugger(time.Duration(seconds+30) * time.Second), Copy: live.CopyFiles, Dir: "/tmp/profile", Deadline: jobDeadline()}, m)
			return files, err
		})
	case cmd == "inspect" && len(args) == 1 && args[0] == "stats":
		inspect(func(m live.ResultMeta) (map[string][]byte, error) {
			seconds, _ := strconv.Atoi(os.Getenv("CORECTX_LIVE_SECONDS"))
			files, _, err := live.Stats(os.DirFS("/proc"), os.Getenv("CORECTX_LIVE_CONTAINER_ID"), os.Getenv("CORECTX_LIVE_PROCESS"),
				live.StatsOptions{Seconds: seconds, Full: os.Getenv("CORECTX_LIVE_FULL") == "true", Sleep: time.Sleep,
					Copy: live.CopyExe, Dir: "/tmp/stats", Deadline: jobDeadline()}, m)
			return files, err
		})
	case cmd == "baseline" && len(args) > 0 && args[0] == "record":
		recordBaseline(args[1:])
	default:
		fail(usage)
	}
}

// sourcesFlag collects each --from.
type sourcesFlag []string

func (s *sourcesFlag) String() string     { return strings.Join(*s, ",") }
func (s *sourcesFlag) Set(v string) error { *s = append(*s, v); return nil }

// recordBaseline runs corectx baseline record. It reads S3 as stdio mode does, and
// creates the baseline with the kubeconfig of the user, never in-cluster.
func recordBaseline(args []string) {
	var o baseline.RecordOptions
	fs := flag.NewFlagSet("corectx baseline record", flag.ContinueOnError)
	fs.StringVar(&o.Namespace, "namespace", "", "namespace of the crashes and of the baseline")
	fs.StringVar(&o.Name, "name", "", "name of the new baseline")
	fs.Var((*sourcesFlag)(&o.From), "from", "crash ID, or live ID of a stats, stacks, or core result, of a source; repeat it for each source, at most 20")
	fs.StringVar(&o.Replaces, "replaces", "", "name of the baseline of the old version")
	fs.BoolVar(&o.DryRun, "dry-run", false, "print the proposal, and create nothing")
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 {
		fail(usage)
	}
	if err := o.Check(); err != nil {
		fmt.Fprintln(os.Stderr, "corectx:", err)
		os.Exit(1)
	}
	client, bucket, err := capture.S3FromEnv()
	if err != nil {
		log.Fatal(err)
	}
	store := mcpserver.S3Store{Client: client, Bucket: bucket}
	withLiveBucket(&store)
	cfg, where, err := kubeConfig(true)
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
	log.Printf("baseline record: %s, API server %s", where, cfg.Host)
	o.Context = recordContext(where)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := baseline.Record(ctx, o, store, kube, dyn, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "corectx:", err)
		cancel()
		os.Exit(1)
	}
}

// recordContext returns the kubeconfig context for the approval hint, from where kubeConfig
// says the configuration comes.
func recordContext(where string) string {
	if c, ok := strings.CutPrefix(where, "context "); ok {
		return c
	}
	return "" // in-cluster: no context
}

// jobDeadline is the end of the Job from the controller. A missing or bad value is zero:
// no deadline.
func jobDeadline() time.Time {
	t, _ := time.Parse(time.RFC3339, os.Getenv("CORECTX_LIVE_DEADLINE"))
	return t
}

// inspect runs one inspection Job: it builds the result, writes it to live/<id>/ in S3 if
// S3_ENDPOINT is set, and writes the summary to the termination message of the Job.
func inspect(run func(live.ResultMeta) (map[string][]byte, error)) {
	fail := func(err error) {
		os.WriteFile("/dev/termination-log", []byte(err.Error()), 0o644)
		log.Fatal(err)
	}
	meta := live.ResultMeta{Time: time.Now().UTC().Format(time.RFC3339), Kind: os.Args[2],
		Namespace: os.Getenv("CORECTX_LIVE_NAMESPACE"), Pod: os.Getenv("CORECTX_LIVE_POD"),
		Request: os.Getenv("CORECTX_LIVE_REQUEST"), Node: os.Getenv("NODE_NAME"),
		Container: os.Getenv("CORECTX_LIVE_CONTAINER"), ImageID: analyse.Clip(os.Getenv("CORECTX_LIVE_IMAGE_ID"))}
	if kind := os.Getenv("CORECTX_LIVE_OWNER_KIND"); kind != "" {
		meta.Owner = &analyse.Owner{Kind: analyse.Clip(kind), Name: analyse.Clip(os.Getenv("CORECTX_LIVE_OWNER_NAME"))}
	}
	files, err := run(meta)
	if err != nil {
		fail(err)
	}
	var m live.ResultMeta
	json.Unmarshal(files["meta.json"], &m)
	if os.Getenv("S3_ENDPOINT") != "" {
		client, bucket, err := capture.S3FromEnv()
		if err != nil {
			fail(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := live.Upload(ctx, client, bucket, os.Getenv("CORECTX_LIVE_ID"), files); err != nil {
			fail(fmt.Errorf("upload: %w", err))
		}
	}
	fmt.Println(m.Summary)
	os.WriteFile("/dev/termination-log", []byte(m.Summary), 0o644)
}

// liveEnabled is true if the MCP server lists the live tools: with CORECTX_LIVE_ENABLED,
// and over HTTP only with a token.
func liveEnabled(stdio bool) bool {
	return os.Getenv("CORECTX_LIVE_ENABLED") == "true" && (stdio || os.Getenv("CORECTX_MCP_TOKEN") != "")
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
		MaxPause:          envDuration("CORECTX_LIVE_MAX_PAUSE", 5*time.Second),
		MaxCoreSize:       envQuantity("CORECTX_LIVE_MAX_CORE_SIZE", "2Gi"),
		DumpRate:          envQuantity("CORECTX_LIVE_DUMP_RATE", "128Mi"),
		S3:                liveS3Config(),
		KeepCores:         liveKeepCores(),
		AllowCore:         os.Getenv("CORECTX_LIVE_ALLOW_CORE") == "true",
		Names:             os.Getenv("CORECTX_BASELINES_NAMES") == "true",
	}
	pruner, err := livePruner()
	if err != nil {
		log.Fatal(err)
	}
	c.Live = pruner
	log.Printf("live controller: Jobs in namespace %s with image %s", c.Namespace, c.Image)
	if err := c.Run(ctx); err != nil && ctx.Err() == nil {
		log.Fatal(err)
	}
}

// liveAllowCore is true if the MCP server lists snapshot_core: CORECTX_LIVE_ALLOW_CORE, and
// a live bucket, where the controller deletes a core after live.keepCores (L3 criterion 21).
func liveAllowCore() bool {
	allow := os.Getenv("CORECTX_LIVE_ALLOW_CORE") == "true"
	if allow && os.Getenv("CORECTX_LIVE_BUCKET") == "" {
		log.Print("warning: CORECTX_LIVE_ALLOW_CORE needs CORECTX_LIVE_BUCKET, so the MCP server lists no snapshot_core")
	}
	return allow && os.Getenv("CORECTX_LIVE_BUCKET") != ""
}

// liveS3Config is where the Jobs write their results. With CORECTX_LIVE_BUCKET, they write
// to that bucket with the write keys of CORECTX_LIVE_S3_SECRET (L3 decision 1).
func liveS3Config() live.S3Config {
	c := live.S3Config{Endpoint: os.Getenv("S3_ENDPOINT"), Bucket: envOr("S3_BUCKET", "corectx"),
		Secure: envOr("S3_SECURE", "false"), Secret: os.Getenv("CORECTX_LIVE_S3_SECRET")}
	if b := os.Getenv("CORECTX_LIVE_BUCKET"); b != "" {
		c.Bucket, c.KeyPrefix = b, "write-"
	}
	return c
}

// livePruner is the live bucket with the delete key of the controller, or nil with no
// live bucket.
func livePruner() (live.LiveStore, error) {
	b := os.Getenv("CORECTX_LIVE_BUCKET")
	if b == "" {
		return nil, nil
	}
	key, secret := os.Getenv("CORECTX_LIVE_S3_DELETE_ACCESS_KEY"), os.Getenv("CORECTX_LIVE_S3_DELETE_SECRET_KEY")
	if key == "" || secret == "" {
		return nil, errors.New("CORECTX_LIVE_BUCKET is set, so CORECTX_LIVE_S3_DELETE_ACCESS_KEY and CORECTX_LIVE_S3_DELETE_SECRET_KEY must be set: the delete key of the live bucket")
	}
	c, err := minio.New(os.Getenv("S3_ENDPOINT"), &minio.Options{
		Creds: credentials.NewStaticV4(key, secret, ""), Secure: os.Getenv("S3_SECURE") == "true"})
	if err != nil {
		return nil, err
	}
	return live.S3Live{Client: c, Bucket: b}, nil
}

func envOr(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

func liveKeepCores() time.Duration {
	d := envDuration("CORECTX_LIVE_KEEP_CORES", 24*time.Hour)
	if err := live.CheckKeepCores(d); err != nil {
		log.Fatal(err)
	}
	return d
}

func envDuration(name string, def time.Duration) time.Duration {
	d, err := time.ParseDuration(envOr(name, def.String()))
	if err != nil || d <= 0 {
		log.Fatalf("%s: want a positive duration such as 15m", name)
	}
	return d
}

func envQuantity(name, def string) int64 {
	q, err := resource.ParseQuantity(envOr(name, def))
	if err != nil || q.Value() <= 0 {
		log.Fatalf("%s: want a size such as 2Gi", name)
	}
	return q.Value()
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

// withLiveBucket reads live/ from CORECTX_LIVE_BUCKET with the read key of the live
// bucket, if the variable is set. The MCP server and the recorder use it.
func withLiveBucket(store *mcpserver.S3Store) {
	b := os.Getenv("CORECTX_LIVE_BUCKET")
	if b == "" {
		return
	}
	key, secret := os.Getenv("CORECTX_LIVE_S3_ACCESS_KEY"), os.Getenv("CORECTX_LIVE_S3_SECRET_KEY")
	if key == "" || secret == "" {
		log.Fatal("CORECTX_LIVE_BUCKET is set, so CORECTX_LIVE_S3_ACCESS_KEY and CORECTX_LIVE_S3_SECRET_KEY must be set: the read key of the live bucket")
	}
	var err error
	store.LiveBucket = b
	if store.Live, err = minio.New(os.Getenv("S3_ENDPOINT"), &minio.Options{
		Creds: credentials.NewStaticV4(key, secret, ""), Secure: os.Getenv("S3_SECURE") == "true"}); err != nil {
		log.Fatal(err)
	}
}

// newMCPServer builds the MCP server from the S3_* variables. CORECTX_CACHE overrides
// the cache folder.
func newMCPServer(defaultCache string, stdio bool, pruneCtx context.Context) *mcp.Server {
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
	store := mcpserver.S3Store{Client: client, Bucket: bucket, MaxCoreData: envQuantity("CORECTX_LIVE_MAX_CORE_SIZE", "2Gi")}
	withLiveBucket(&store)
	red, err := mcpserver.NewRedactor(os.Getenv("CORECTX_REDACT_NAMES"), os.Getenv("CORECTX_REDACT_PATTERNS"))
	if err != nil {
		log.Fatal(err)
	}
	strict, set := os.LookupEnv("CORECTX_REDACT_STRICT")
	if set && strict != "" && strict != "true" && strict != "false" {
		log.Fatalf("CORECTX_REDACT_STRICT is %q; it must be true, false, or empty", strict)
	}
	maxResult := envInt("CORECTX_MCP_MAX_RESULT", mcpserver.DefaultMaxResult)
	if maxResult < 1000 {
		log.Fatalf("CORECTX_MCP_MAX_RESULT is %d; it must be at least 1000", maxResult)
	}
	o := mcpserver.Options{Redact: red, Strict: strict == "true", MaxResult: maxResult,
		KeepCores: liveKeepCores(), PruneCtx: pruneCtx}
	if os.Getenv("CORECTX_BASELINES_ENABLED") == "true" {
		if o.Baselines, err = newBaselines(stdio); err != nil {
			log.Printf("warning: the comparison with baselines is off: %v", err)
			o.Baselines = nil
		}
	}
	if !liveEnabled(stdio) {
		if os.Getenv("CORECTX_LIVE_ENABLED") == "true" {
			log.Print("warning: the live tools need CORECTX_MCP_TOKEN over HTTP, so the MCP server lists none")
		}
		return mcpserver.NewServer(store, cache, o)
	}
	if o.Live, err = newLive(stdio); err != nil {
		log.Printf("warning: the live tools are off: %v", err)
		o.Live = nil
	}
	return mcpserver.NewServer(store, cache, o)
}

// newLive connects to the Kubernetes API: in stdio mode with the kubeconfig of the user, in
// the context CORECTX_KUBE_CONTEXT or the current one, and in the cluster with the service
// account. It logs the context and the API server, so that a user sees which cluster.
func newLive(stdio bool) (*mcpserver.Live, error) {
	cfg, where, err := kubeConfig(stdio)
	if err != nil {
		return nil, err
	}
	log.Printf("live tools: %s, API server %s", where, cfg.Host)
	kube, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	user, err := live.WhoAmI(ctx, kube)
	if err != nil {
		return nil, err
	}
	log.Printf("live tools: requests come from %s", user)
	return &mcpserver.Live{Dyn: dyn, Requester: user, AllowCore: liveAllowCore(), MaxOpen: envInt("CORECTX_LIVE_MAX_OPEN_REQUESTS", 20),
		Wait: envDuration("CORECTX_LIVE_WAIT", 30*time.Second), Poll: time.Second}, nil
}

// newBaselines reads the CORECTX_BASELINES_* variables, which the chart sets from
// baselines.*, and connects to the Kubernetes API as newLive does.
func newBaselines(stdio bool) (*baseline.Baselines, error) {
	var compare, show []string
	if err := json.Unmarshal([]byte(envOr("CORECTX_BASELINES_COMPARE", `["build","mapped","threads","rss","files","hotFunctions","threadRoles"]`)), &compare); err != nil {
		return nil, fmt.Errorf("CORECTX_BASELINES_COMPARE: %w", err)
	}
	if err := json.Unmarshal([]byte(envOr("CORECTX_BASELINES_SHOW", `["config","version","unknown"]`)), &show); err != nil {
		return nil, fmt.Errorf("CORECTX_BASELINES_SHOW: %w", err)
	}
	tolerance, err := baseline.ParseTolerance(envOr("CORECTX_BASELINES_TOLERANCE", "{}"))
	if err != nil {
		return nil, fmt.Errorf("CORECTX_BASELINES_TOLERANCE: %w", err)
	}
	cfg, where, err := kubeConfig(stdio)
	if err != nil {
		return nil, err
	}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	log.Printf("baselines: %s, API server %s", where, cfg.Host)
	return &baseline.Baselines{Dyn: dyn, Compare: compare, Show: show, Names: os.Getenv("CORECTX_BASELINES_NAMES") == "true",
		KeepReplaced: envDuration("CORECTX_BASELINES_KEEP_REPLACED", 168*time.Hour), Tolerance: tolerance}, nil
}

// kubeConfig returns the configuration of the Kubernetes API, and where it comes from.
func kubeConfig(stdio bool) (*rest.Config, string, error) {
	where := "in-cluster"
	cfg, err := rest.InClusterConfig()
	if stdio {
		cc := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(clientcmd.NewDefaultClientConfigLoadingRules(),
			&clientcmd.ConfigOverrides{CurrentContext: os.Getenv("CORECTX_KUBE_CONTEXT")})
		raw, rawErr := cc.RawConfig()
		if rawErr != nil {
			return nil, "", rawErr
		}
		where = "context " + raw.CurrentContext
		if c := os.Getenv("CORECTX_KUBE_CONTEXT"); c != "" {
			where = "context " + c
		}
		cfg, err = cc.ClientConfig()
	}
	return cfg, where, err
}

func serveMCP() {
	addr := os.Getenv("CORECTX_MCP_ADDR")
	if addr == "" {
		addr = ":8080"
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	srv := newMCPServer(filepath.Join(os.TempDir(), "corectx-cache"), false, ctx)
	token, set := os.LookupEnv("CORECTX_MCP_TOKEN")
	if set && token == "" {
		log.Fatal("CORECTX_MCP_TOKEN is set but empty; set a token, or unset the variable to run without one")
	}
	h, err := mcpserver.HTTPHandler(srv, token, log.Default())
	if err != nil {
		log.Fatal(err)
	}
	http.Handle("/mcp", h)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("MCP server on %s/mcp", ln.Addr())
	if err := serveHTTP(ctx, ln, nil); err != nil {
		log.Fatal(err)
	}
}

// serveHTTP runs h until ctx ends, then shuts the server down. A signal context
// stops the default signal exit, so ListenAndServe alone would ignore SIGTERM.
func serveHTTP(ctx context.Context, ln net.Listener, h http.Handler) error {
	s := &http.Server{Handler: h}
	go func() {
		<-ctx.Done()
		s.Shutdown(context.Background())
		ln.Close() // Shutdown can run before Serve tracks the listener
	}()
	err := s.Serve(ln)
	if ctx.Err() != nil || errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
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
		capture.CollectNames = len(args) == 4 && args[3] == "1"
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
