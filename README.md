# corectx

turn crash dumps into context an AI can use

corectx captures Linux core files from Kubernetes pods and writes a short Markdown
"crash card" for each one. The card fits in an LLM context window. Read
[docs/quickstart.md](docs/quickstart.md) to start.

## How it works

A crash becomes a card in seconds, and the core stays in S3 for a later drill-down:

```mermaid
flowchart LR
    crash["process crashes<br/>in a pod"] --> kernel["kernel<br/>core_pattern pipe"]
    kernel --> collect["corectx collect<br/>core, binary, libraries"]
    collect --> spool[("node spool")]
    spool --> agent["corectx agent<br/>pod lookup, gdb or dlv, card"]
    agent --> s3[("S3")]
    agent --> logs["JSON logs<br/>and OTLP"]
    s3 --> mcp["corectx mcp<br/>six read-only tools"]
    mcp --> ai["Claude Code, OpenCode,<br/>or another agent"]
```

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

The example is from a version before the `BUILD` line. A card now has a `BUILD` line
after `IMAGE`, for example `BUILD    gnu:56100a8c...`. It names the build that crashed:
the GNU build ID (`gnu:`), the Go build ID (`go:`) with the module, version, and VCS
revision, or a SHA-256 of the file (`sha256:`). The card shows the first 12 characters of the ID. `meta.json` has the
full value under `build`.

The card merges threads that have the same stack. It shows the crashing thread first,
then threads that wait on a lock, then other threads, and runtime-only threads last.

## Capture crashes in Kubernetes

The Helm chart installs a privileged agent DaemonSet and an MCP server. On each node,
the agent sets `kernel.core_pattern` to `|/var/lib/corectx/bin/corectx collect %P %s %t`.
When a process crashes, the kernel gives the core to the helper. The agent then adds
the pod metadata, writes the card, and uploads everything to S3.

```sh
helm install corectx oci://ghcr.io/benkelly/charts/corectx --version 0.14.2 \
  -n corectx --set s3.endpoint=s3.eu-west-1.amazonaws.com --set s3.secure=true
```

The chart needs a Secret `corectx-s3` with the keys `access-key` and `secret-key`.
`deploy/terraform` installs the same chart with Terraform. Each crash also gives one
"crash uploaded" log event, as JSON on stdout, and as an OTLP log record if you set
`otel.endpoint`.

## Ask an agent

`corectx mcp` is an MCP server for agents. It reads the crashes from S3 and runs without
privileges. It has six read-only tools: `list_crashes`, `get_card`, `get_thread`,
`get_frame`, `get_locals`, and `compare_crashes`. `get_frame` and `get_locals` run the
debugger and redact the values. With `baselines.enabled`, it also has `compare_baseline`,
and a crash card gets a `BASELINE` section: the differences from the approved baseline of
the workload. Each difference is a hint, not a verdict.

> [!WARNING]
> Without a token, the HTTP MCP server accepts every request. Anyone who can reach its
> Service can read every crash, including variable values from the cores. Set a token
> with the chart value `mcp.existingSecret`. Even with a token, keep the Service inside
> the cluster, never expose it with an Ingress or a LoadBalancer, and reach it with
> `kubectl port-forward`. The token is shared, so it gives no identity for each user.

The server also has two prompts, `explain_crash` and `triage_crashes`, and two resources:
the crash list at `corectx://crashes` and each card at `corectx://crash/<id>/card`. The
resource list names the cards of the 20 newest crashes.

With `live.enabled` (a preview), the server also has live tools: `ping_pod` asks for a
short Job on the node of a pod, `process_stats` samples the CPU, memory, and threads of a
running process, `snapshot_stacks` reads its stacks and `profile_cpu` samples where it
spends CPU time, each after a person approves, and `get_live` and `list_live` read the
results. With `live.allowCore` and `live.bucket`, `snapshot_core` writes a core of the
running process, and `get_frame` and `get_locals` work on it. Each
request is a Kubernetes object that a person can approve. Read
[Approve an inspection](docs/quickstart.md#approve-an-inspection).

An agent connects in one of two ways:

- stdio: the agent starts `corectx mcp --stdio` itself, on your machine. It reads S3 with
  your own credentials, so no port-forward and no shared server are needed.
- HTTP: forward the server in the cluster to `http://localhost:8080/mcp`, then start your
  agent in this repository. `.mcp.json` connects Claude Code, and `opencode.jsonc`
  connects OpenCode.

In Claude Code, type `/mcp__corectx__explain_crash` to explain the newest crash. Read the
[quickstart](docs/quickstart.md#ask-claude-code) for more.

## Documentation

- [Quickstart](docs/quickstart.md): the demo, a cluster install, and uninstall.
- [Configuration](docs/configuration.md): chart values, Terraform variables, environment
  variables, and log outputs.
- [Troubleshooting](docs/troubleshooting.md): known problems and their fixes.
- [Design](docs/design.md): architecture, diagrams, and findings from each milestone.

## Development

Run `make` to list the targets:

```text
  help       Show the targets
  build      Build bin/corectx
  fmt        Format the Go and Terraform files
  lint       Check formatting, go vet, shell scripts, the Helm chart, and Terraform
  test       Run go vet, unit tests, and the golden crash cards
  cover      Write coverage.out and print the total coverage
  e2e        Crash the demo programs in Docker and print their cards
  demo       Create the kind cluster, install the chart, crash two jobs, print the cards
  demo-mcp   Forward the MCP server to localhost:8080
  demo-ask   Ask OpenCode to explain the newest SIGSEGV, or Claude Code with AGENT=claude (uses a model)
  demo-down  Delete the cluster and restore the kernel settings
  dev        Run the demo, then keep the MCP server forwarded
```

`make lint` needs `shellcheck`, `helm`, and `terraform`. `make e2e` needs
`kernel.core_pattern=core`, so run `make demo-down` first. If you change the card format
on purpose, run `go test ./internal/analyse -update` to rewrite the golden files.

## Release

Push a tag such as `v0.4.0`. The `release` workflow builds the image for amd64 and arm64,
pushes it to `ghcr.io/benkelly/corectx:0.4.0`, and pushes the chart to
`oci://ghcr.io/benkelly/charts/corectx` with version `0.4.0`. Both packages are public, so
`helm install` and image pulls need no login.

## Security

Report a security hole through GitHub's private reporting: open the
[Security tab](https://github.com/benkelly/corectx/security) and select "Report a
vulnerability". Do not open a public issue or pull request for it.

Published advisories:

- [GHSA-483w-jg46-2mm4](https://github.com/benkelly/corectx/security/advisories/GHSA-483w-jg46-2mm4):
  in versions 0.10.0 to 0.14.1, a crashing process could make the collect helper write a
  file anywhere on the node. Version 0.14.2 fixes it.

## Limits

- Linux 64-bit core files only.
- The agent runs gdb on untrusted cores in a privileged pod.
- Redaction uses rules on names and on the shape of values (URLs with passwords, tokens,
  JWTs, keys, card numbers), plus the operator's own rules. It cannot find a secret with
  no known name and no known shape. It protects what the MCP server returns, not the cores
  in S3.
- Go deadlock detection does not prove a cycle. It does not see a deadlock in a `select`
  with cases, or in a program that calls `signal.Notify`, because a goroutine that can
  wake stops the claim.
- C lock owners and cycles are read for glibc mutexes on amd64 and arm64 only, not for
  read-write locks or musl.
- A tool result or a resource read over 16,000 characters (`mcp.maxResult`) is cut at a
  line. The last line says how much was cut, and how to narrow the request.
