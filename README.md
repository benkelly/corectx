# corectx

turn crash dumps into context an AI can use

corectx captures Linux core files from Kubernetes pods and writes a short Markdown
"crash card" for each one. The card fits in an LLM context window. Read
[docs/design.md](docs/design.md) for the full plan, the diagrams, and the M2 findings.

## Analyse a core file

```sh
corectx analyse <core> <binary> [sysroot]
```

The binary must be the exact build that crashed. corectx uses `dlv` for Go binaries and
`gdb` 16 or later for all other binaries. Both tools must be on `PATH`. The `sysroot` is
an optional folder with the crashed program's shared libraries. The `Dockerfile` builds
an image that contains corectx, `gdb`, and `dlv`.

Example output for the C demo program in `testdata/crashers/uaf`, captured from a pod:

```text
CRASH    SIGSEGV in uaf (c)
WHEN     2026-12-07 18:52:42 UTC
POD      demo/uaf-ln22z (container uaf)
NODE     corectx-control-plane
IMAGE    sha256:5891155db791a361caa77749d09687b1ae2edd24474c6d9ab818ae0038494559
WHERE    uaf.c:34 apply_fill()
THREADS  8 total → 4 unique stacks
  1     crashing               apply_fill → main  [ids: 1]
  ×2    lock wait              pthread_mutex_lock → lock_waiter  [ids: 8 7]
  ×4    other                  pause → idle_worker  [ids: 6 4 3 +1]
  1     other                  pause → canceller  [ids: 5]
```

The card merges threads that have the same stack. It shows the crashing thread first,
then threads that wait on a lock, then other threads, and runtime-only threads last.

## Capture crashes in Kubernetes

`deploy/corectx.yaml` installs a privileged DaemonSet. On each node, the agent sets
`kernel.core_pattern` to `|/var/lib/corectx/bin/corectx collect %P %s %t`. When a process
crashes, the kernel gives the core to the helper. The agent then adds the pod
metadata, writes the card, and uploads everything to S3.

Before you apply the manifest, create the Secret `corectx-s3` in the namespace
`corectx`, with the keys `access-key` and `secret-key`. Then set `S3_ENDPOINT` in the
DaemonSet. The agent reads this configuration from the environment:

| Variable | Default | Meaning |
| --- | --- | --- |
| `S3_ENDPOINT` | none (required) | S3 host and port |
| `S3_BUCKET` | `corectx` | bucket, created if missing |
| `S3_ACCESS_KEY`, `S3_SECRET_KEY` | none | S3 credentials |
| `S3_SECURE` | `false` | set `true` for HTTPS |
| `CORECTX_DIR` | `/var/lib/corectx` | node folder, as mounted in the agent pod |
| `CORECTX_HOST_DIR` | same as `CORECTX_DIR` | the same folder, as the host kernel sees it |
| `NODE_NAME` | none | set from `spec.nodeName` |

A Go program writes a core file only with `GOTRACEBACK=crash`, and only if it is not
PID 1 in its container.

The agent also sets `kernel.core_pipe_limit` to 16 if it is 0. Then the kernel waits for
the helper, and the helper can read `/proc/<pid>` before the process is removed.

To uninstall, delete the DaemonSet. Then, on each node, write the content of
`/var/lib/corectx/core_pattern.orig` back to `/proc/sys/kernel/core_pattern`. If
`core_pipe_limit.orig` exists, write it back to `/proc/sys/kernel/core_pipe_limit`. If you
do not, the kernel keeps sending cores to the helper.

## Ask an agent

`deploy/mcp.yaml` runs `corectx mcp`, an MCP server for agents. It reads the crashes from
S3 and runs without privileges. It has six read-only tools: `list_crashes`, `get_card`,
`get_thread`, `get_frame`, `get_locals`, and `compare_crashes`. `get_frame` and
`get_locals` run the debugger and redact the values.

The server has no authentication. Keep its Service inside the cluster, and reach it with
`kubectl port-forward`. The `opencode.jsonc` in this repository connects OpenCode to
`http://localhost:8080/mcp`.

| Variable | Default | Meaning |
| --- | --- | --- |
| `CORECTX_MCP_ADDR` | `:8080` | listen address |
| `CORECTX_CACHE` | `$TMPDIR/corectx-cache` | folder for downloaded crashes |

The server also reads the `S3_*` variables of the agent.

## Demo

You need Docker, `kind`, and `kubectl`. `make demo-ask` also needs OpenCode with a model.

```sh
make demo        # kind cluster, crash two jobs, print the two cards
make demo-ask    # OpenCode explains the newest SIGSEGV with the corectx tools
make demo-mcp    # forward the MCP server to localhost:8080 for your own session
make demo-down   # delete the cluster and restore core_pattern and core_pipe_limit
```

The demo changes `kernel.core_pattern` and `kernel.core_pipe_limit` for the whole Docker
host until `make demo-down`.

## Development

```sh
make test   # unit tests and golden crash cards
make e2e    # crash the demo programs in Docker, then print their cards
```

`make e2e` needs `kernel.core_pattern=core`, so run `make demo-down` first. If you change
the card format on purpose, run `go test ./internal/analyse -update` to rewrite the
golden files.

## Limits

- Linux 64-bit core files only.
- The agent runs gdb on untrusted cores in a privileged pod.
- Redaction uses fixed rules on variable names and token-like strings only.
- No token budget or deadlock detection yet. These come in M4.
