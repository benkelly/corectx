package capture

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/benkelly/corectx/internal/analyse"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

const (
	corePatternFile   = "/proc/sys/kernel/core_pattern"
	corePipeLimitFile = "/proc/sys/kernel/core_pipe_limit"
)

// Agent runs on each node. It installs the collect helper, then uploads each spooled crash.
type Agent struct {
	Dir     string // node directory as mounted in the agent pod
	HostDir string // the same directory as the kernel sees it
	Node    string
	Bucket  string
	S3      *minio.Client
	Kube    *kube // nil outside a cluster

	Events   *slog.Logger // crash events for JSON logs and OTLP; nil if off
	JSONLogs bool         // the readable log is off, because stdout carries JSON

	bucketReady bool
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// S3FromEnv returns the S3 client and bucket from S3_ENDPOINT, S3_BUCKET, S3_ACCESS_KEY,
// S3_SECRET_KEY, and S3_SECURE.
func S3FromEnv() (*minio.Client, string, error) {
	endpoint := os.Getenv("S3_ENDPOINT")
	if endpoint == "" {
		return nil, "", errors.New("S3_ENDPOINT is not set")
	}
	c, err := minio.New(endpoint, &minio.Options{
		Creds:  S3Credentials(),
		Secure: os.Getenv("S3_SECURE") == "true",
	})
	return c, env("S3_BUCKET", "corectx"), err
}

// S3Credentials returns the first credentials found in this order: S3_ACCESS_KEY and
// S3_SECRET_KEY, the AWS_* variables, the AWS credentials file, and an IAM role.
func S3Credentials() *credentials.Credentials {
	return credentials.NewChainCredentials([]credentials.Provider{
		&credentials.Static{Value: credentials.Value{
			AccessKeyID:     os.Getenv("S3_ACCESS_KEY"),
			SecretAccessKey: os.Getenv("S3_SECRET_KEY"),
			SignerType:      credentials.SignatureV4,
		}},
		&credentials.EnvAWS{},
		&credentials.FileAWSCredentials{},
		&credentials.IAM{},
	})
}

func AgentFromEnv() (*Agent, error) {
	a := &Agent{Dir: env("CORECTX_DIR", "/var/lib/corectx"), Node: os.Getenv("NODE_NAME")}
	a.HostDir = env("CORECTX_HOST_DIR", a.Dir)
	var err error
	if a.S3, a.Bucket, err = S3FromEnv(); err != nil {
		return nil, err
	}
	if a.Kube, err = newKube(); err != nil {
		log.Printf("pod lookup off: %v", err)
	}
	return a, nil
}

// Install copies this binary to the node and points kernel.core_pattern at it.
// The first original values are kept in core_pattern.orig and core_pipe_limit.orig.
func (a *Agent) Install() error {
	pattern := "|" + filepath.Join(a.HostDir, "bin", "corectx") + " collect %P %s %t"
	if os.Getenv("CORECTX_BASELINES_NAMES") == "true" {
		pattern += " 1"
	}
	if len(pattern) >= 128 {
		return fmt.Errorf("core_pattern %q is longer than the kernel limit of 127 bytes", pattern)
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	bin := filepath.Join(a.Dir, "bin", "corectx")
	if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
		return err
	}
	if err := copyFile(exe, bin+".tmp"); err != nil {
		return err
	}
	if err := os.Chmod(bin+".tmp", 0o755); err != nil {
		return err
	}
	if err := os.Rename(bin+".tmp", bin); err != nil {
		return err
	}

	// With core_pipe_limit 0, the kernel does not wait for the helper, so /proc/<pid>
	// can be gone before collect reads it. A positive value that is set already stays.
	limit, err := os.ReadFile(corePipeLimitFile)
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(limit)) == "0" {
		if err := a.setKernel(corePipeLimitFile, "16"); err != nil {
			return err
		}
	}
	return a.setKernel(corePatternFile, pattern)
}

// setKernel writes a /proc/sys file. The first original value goes to <name>.orig in
// a.Dir, so that uninstall can restore it.
func (a *Agent) setKernel(file, value string) error {
	old, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(old)) != value {
		f, err := os.OpenFile(filepath.Join(a.Dir, filepath.Base(file)+".orig"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err == nil {
			_, err = f.Write(old)
			f.Close()
		}
		if err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
	}
	if err := os.WriteFile(file, []byte(value), 0o644); err != nil {
		return err
	}
	log.Printf("%s: %s", filepath.Base(file), value)
	return nil
}

// Run uploads spooled crashes every two seconds until ctx ends.
func (a *Agent) Run(ctx context.Context) error {
	spool := filepath.Join(a.Dir, "spool")
	if err := os.MkdirAll(spool, 0o700); err != nil {
		return err
	}
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		entries, err := os.ReadDir(spool)
		if err != nil {
			log.Print(err)
		}
		for _, e := range entries {
			if e.IsDir() && !strings.HasSuffix(e.Name(), ".tmp") {
				if err := a.ship(ctx, filepath.Join(spool, e.Name())); err != nil {
					log.Printf("%s: %v (retry later)", e.Name(), err)
				}
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
	}
}

// ship enriches and analyses one crash once, uploads it, then deletes the local copy.
func (a *Agent) ship(ctx context.Context, dir string) error {
	cardPath := filepath.Join(dir, "card.md")
	if _, err := os.Stat(cardPath); errors.Is(err, os.ErrNotExist) {
		m, err := readMeta(dir)
		if err != nil {
			return err
		}
		a.enrich(ctx, m)
		md, crash := card(ctx, dir, m)
		if crash != nil {
			b, err := json.Marshal(crash)
			if err != nil {
				return err
			}
			if err := os.WriteFile(filepath.Join(dir, "crash.json"), b, 0o600); err != nil {
				return err
			}
		}
		if err := os.WriteFile(cardPath, []byte(md), 0o600); err != nil {
			return err
		}
		if err := writeMeta(dir, m); err != nil {
			return err
		}
	}
	m, err := readMeta(dir)
	if err != nil {
		return err
	}

	if !a.bucketReady {
		ok, err := a.S3.BucketExists(ctx, a.Bucket)
		if err == nil && !ok {
			err = a.S3.MakeBucket(ctx, a.Bucket, minio.MakeBucketOptions{})
		}
		if err != nil {
			return fmt.Errorf("bucket %s: %w", a.Bucket, err)
		}
		a.bucketReady = true
	}
	err = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		_, err = a.S3.FPutObject(ctx, a.Bucket, m.ID+"/"+filepath.ToSlash(rel), path, minio.PutObjectOptions{})
		return err
	})
	if err != nil {
		return err
	}
	c, _ := os.ReadFile(cardPath)
	if !a.JSONLogs {
		log.Printf("uploaded s3://%s/%s/\n%s", a.Bucket, m.ID, c)
	}
	if a.Events != nil {
		a.Events.WarnContext(ctx, "crash uploaded", crashAttrs(a.Bucket, dir, m, string(c))...)
	}
	return os.RemoveAll(dir)
}

func (a *Agent) enrich(ctx context.Context, m *Meta) {
	m.Node = a.Node
	// The helper knows only the time and the PID, and both can repeat on other nodes.
	if a.Node != "" {
		m.ID += "-" + a.Node
	}
	if a.Kube == nil || m.ContainerID == "" {
		return
	}
	pods, err := a.Kube.podsOnNode(ctx, a.Node)
	if err != nil {
		m.Errors = append(m.Errors, err.Error())
	} else if !pods.fill(m) {
		m.Errors = append(m.Errors, "no pod on this node has container "+m.ContainerID)
	}
	if m.Owner != nil && m.Owner.Kind == "ReplicaSet" {
		owner, err := a.Kube.owner(ctx, m.Namespace, m.Owner.Name)
		m.Owner = owner
		if err != nil {
			m.Errors = append(m.Errors, "owner: "+err.Error())
		}
	}
}

// analyseRun is analyse.Run. Tests replace it to see the sysroot.
var analyseRun = analyse.Run

// card returns the Markdown card, and the parsed crash if the analysis worked. It reads
// the build of binary into m. The helper has ended, so the hash does not hold the crash.
func card(ctx context.Context, dir string, m *Meta) (string, *analyse.Crash) {
	b := analyse.ReadBuild(ctx, filepath.Join(dir, "binary"), analyse.DefaultHashLimits)
	m.Build = &b
	sysroot := filepath.Join(dir, "root")
	if err := checkCopies(sysroot); err != nil {
		m.Errors = append(m.Errors, "the copies are not used: "+err.Error())
		sysroot = ""
	}
	mappedIDs(ctx, sysroot, m)
	c, err := analyseRun(filepath.Join(dir, "core"), filepath.Join(dir, "binary"), sysroot)
	if err != nil {
		return fmt.Sprintf("# corectx crash card\n\nAnalysis failed: %v\n", err), nil
	}
	c.Time = m.Time
	c.Node = m.Node
	c.Build = m.Build
	if m.Pod != "" {
		c.Pod = fmt.Sprintf("%s/%s (container %s)", m.Namespace, m.Pod, m.Container)
		c.Image = m.ImageID
	}
	m.ThreadRoles = c.ThreadRoles()
	return c.Card(), c
}

// mappedIDs reads the build ID of each mapped file from its copy in sysroot. It finds a
// copy only through analyse.CopyPath and a handle on sysroot, never by a joined path.
// The executable gets the build of binary.
func mappedIDs(ctx context.Context, sysroot string, m *Meta) {
	var root *os.Root
	reason := "the copies are not used"
	if sysroot != "" {
		if r, err := os.OpenRoot(sysroot); err == nil {
			root = r
			defer r.Close()
		} else {
			reason = "no copy folder"
		}
	}
	rels := make([]string, len(m.Mapped))
	for i := range m.Mapped {
		switch e := &m.Mapped[i]; {
		case e.Exe:
			e.ID, e.None = m.Build.ID, m.Build.None
		case e.None != "" || e.ID != "":
		case root == nil:
			e.None = reason
		default:
			rel, err := analyse.CopyPath(e.Path)
			if err != nil {
				e.None = err.Error()
				continue
			}
			rels[i] = rel
		}
	}
	for i, id := range analyse.ReadBuildIDs(ctx, root, rels, analyse.DefaultHashLimits, analyse.MappedHashTotal) {
		if rels[i] != "" {
			m.Mapped[i].ID, m.Mapped[i].None = id.ID, id.None
		}
	}
}

// checkCopies returns an error if the copy folder holds anything but folders and
// regular files. A missing folder is no error.
func checkCopies(root string) error {
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && !d.Type().IsRegular() {
			err = fmt.Errorf("%s is not a folder or a regular file", p)
		}
		return err
	})
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}
