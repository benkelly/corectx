# corectx: turn crash dumps into context an AI can use

## The problem

When a process crashes or deadlocks in production, the most useful evidence is the
core file. But core files are huge (tens or hundreds of MB), binary, and short-lived
(the pod is replaced straight away). You can't paste one into an LLM.

**corectx** captures core files before they vanish, pulls out what matters, and
produces a small, structured "crash card" that fits in an LLM context window. An MCP
server lets an agent dig deeper only when it needs to.

## Goals

1. **Capture:** never lose a core file from a crashing container.
2. **Reduce:** turn a 100 MB core file into a 2 to 8k-token crash card.
3. **Explain:** give agents (OpenCode, Claude, etc.) tools to ask follow-up questions.
4. **Safe:** no SSH into hosts; no secrets or customer data in the output.

## Non-goals (v1)

- Fixing the bug. Teams own their code; we give them good context.
- Replacing logging, metrics or profiling.

## How it works

```mermaid
flowchart LR
    crash["a process<br/>crashes"]:::target --> capture["1. capture"]:::proc
    capture --> store[("store")]:::store
    store --> analyse["2. analyse"]:::proc
    analyse --> reduce["3. reduce"]:::proc
    reduce --> card["4. crash card"]:::store
    card --> agent["agent or ticket"]:::ai
    agent -. "5. MCP: drill down" .-> analyse
    live["6. live mode:<br/>a running process"]:::target -. "stacks, profile,<br/>or core" .-> store
    classDef proc fill:#dbeafe,stroke:#2563eb,color:#0b1f44
    classDef store fill:#fef3c7,stroke:#d97706,color:#3b2500
    classDef ai fill:#dcfce7,stroke:#16a34a,color:#0b2e17
    classDef target fill:#fee2e2,stroke:#dc2626,color:#450a0a
```

The numbers are the sections below.

### 1. Capture (Kubernetes)

- A DaemonSet sets `kernel.core_pattern` to pipe cores to a small collector on the
  node (like `systemd-coredump`), so the core survives the pod being replaced.
- The collector adds metadata: pod, namespace, container image digest, node,
  signal, time. It uploads the core and the matching binary to object storage
  (S3 or MinIO).
- Optional: a "hold" annotation keeps the crashed pod around for a few minutes.

M2 implements capture in two parts of one binary. The kernel runs the helper,
`corectx collect`. The helper only writes to local disk, so a slow network cannot hold
the crashing process. The node agent, `corectx agent`, does all network work later.

```mermaid
sequenceDiagram
    participant P as crashing process
    participant K as kernel
    participant C as corectx collect
    participant D as spool on node
    participant A as corectx agent
    participant API as Kubernetes API
    participant S as S3

    P->>K: fatal signal
    K->>C: run core_pattern helper, core on stdin
    C->>C: read /proc/PID/cgroup, exe, maps
    C->>D: write ID.tmp/, then rename to ID/
    A->>D: scan every 2 s
    A->>API: list pods on this node
    API-->>A: pod, container, image digest
    A->>A: gdb or dlv, then crash card
    A->>S: upload ID/...
    A->>D: delete ID/
```

The agent writes this pattern when it starts. It keeps the old pattern in
`core_pattern.orig`, so that uninstall can restore it:

```text
|/var/lib/corectx/bin/corectx collect %P %s %t
```

The kernel gives the host PID (`%P`), the signal number (`%s`), and the Unix time
(`%t`). The agent also sets `kernel.core_pipe_limit` to 16 if it is 0, and keeps the old
value in `core_pipe_limit.orig`. With 0, the kernel does not wait for the helper.
The collector reads `/proc/<pid>` before it reads the core, because the process
is gone when stdin is empty. One crash in the bucket has this layout:

```text
s3://corectx/1796653023-10255-corectx-control-plane/
├── core            # the full core file
├── binary          # copy of /proc/<pid>/exe
├── root/           # executable files the process mapped, used as gdb sysroot
│   └── usr/lib/aarch64-linux-gnu/{libc.so.6, ld-linux-aarch64.so.1}
├── meta.json
└── card.md
```

Example `meta.json` from the kind demo:

```json
{
  "id": "1796653023-10255-corectx-control-plane",
  "time": "2026-12-07T14:17:03Z",
  "pid": 10255,
  "signal": 11,
  "container_id": "0d548e181fbfa370e5904be05421a0a74cdd48bea9a054447355fecd154cafc7",
  "node": "corectx-control-plane",
  "namespace": "demo",
  "pod": "uaf-jq4pb",
  "container": "uaf",
  "image": "docker.io/library/corectx-crashers:dev",
  "image_id": "sha256:8a8b9b5e320e54be82859e2b7b7f7a3419c9f0a01754591c25f9cf8b796ab195"
}
```

The crash ID is `<unix time>-<pid>-<node>`. The agent adds the node name, because the
time and the PID can repeat on another node.

The collector copies only executable mappings, at most 512 MiB for each file and 1 GiB
for each crash. It records each skipped file in `meta.json`. If a write fails, it removes
the partial folder.

The agent finds the pod from the last 64-hex ID in `/proc/<pid>/cgroup`. A container
that restarted keeps its old ID only in `lastState.terminated.containerID`, so the agent
checks that field too. For such a match, the image fields describe the new container,
so the agent leaves the image empty. The agent reads the service account token for each
request, because the kubelet rotates it.

### 2. Analyse (per language)

| Runtime | Backend | What we extract |
| --- | --- | --- |
| C, C++, Rust | `gdb` or `lldb` in batch mode | signal, crashing thread, `bt full` for all threads, registers, mutex owners |
| Go | `dlv core` | goroutines grouped by state and stack, the panicking goroutine, blocked channel ops |
| JVM | `hs_err_pid*.log` plus `jhsdb` | crash frame, thread dump, heap summary, recent GC events |
| Python | `py-spy dump` (live) or `gdb` with Python extensions | Python stack per thread |

M1 and M2 implement the C and Go rows. `corectx analyse` selects the debugger from
the binary: if the binary has Go build information, it uses `dlv`, else `gdb`.

```mermaid
flowchart TD
    run["analyse.Run(core, binary, sysroot)"] --> notes["read ELF notes of the core:<br/>signal, process name"]
    notes --> isgo{"Go build info<br/>in binary?"}
    isgo -- yes --> dlv["dlv core: goroutines -t 50"] --> pd[parseDLV]
    isgo -- no --> gdb["gdb -batch: thread apply all bt<br/>with sysroot and auto-load off"] --> pg[parseGDB]
    pd --> threads["[]Thread"]
    pg --> threads
    threads --> groups["Groups: merge, rank"] --> card[Card]
```

The gdb command that `analyse.Run` builds for a core from the kind demo:

```sh
gdb -batch -nx -iex "set auto-load off" \
    -iex "set sysroot <id>/root" -iex "set solib-search-path <every folder in root>" \
    -ex "set pagination off" -ex "set width 0" -ex "thread apply all bt" \
    <id>/binary <id>/core
```

`set auto-load off` stops gdb from running scripts or `libthread_db` from the crashed
container's files inside the privileged agent.

### 3. Reduce (the interesting part)

- **Deduplicate stacks:** 200 threads waiting in the same pool become one line, "×200".
- **Rank threads:** crashing thread first, then lock holders and waiters, then the rest.
- **Detect deadlocks:** build a wait-for graph from mutex owner and waiter info, and report cycles.
- **Trim:** keep the top N frames of your own code (not runtime or library code), and short, redacted local values.
- **Budget:** fit into a token limit, with "more available" pointers instead of dumping everything.
- **Redact:** mask anything that looks like a secret, token or customer identifier.

M1 implements deduplication, ranking, and a cap of 20 stack lines. Threads merge when
their state and all their frames (function, file, line) are the same. Go `gowrapN`
frames are removed first, so `go f()` from two call sites merges.

```mermaid
flowchart TD
    t[thread] --> c{crashing?}
    c -- yes --> r0["0: crashing"]
    c -- no --> l{"frame calls a lock?<br/>mutex_lock, rwlock_,<br/>Mutex).Lock, Mutex).RLock"}
    l -- yes --> r1["1: lock wait"]
    l -- no --> o{"any frame in<br/>application code?"}
    o -- yes --> r2["2: Go wait reason, or 'other'"]
    o -- no --> r3["3: runtime only"]
```

Inside a rank, larger groups come first. Each line shows the library call that the
application made, then up to three application frames. Application code means:

- Go: `main.*`, or a package path whose first element has a dot, such as `github.com/...`.
- C: a frame with a source file that does not start with `./`, `../`, or `/usr/`.

### 4. Output: the crash card

Markdown for people, and JSON for tools. Example:

```
CRASH  SIGSEGV in order-router (image sha256:ab12…) on node ie-dub-07
WHEN   2026-12-07 13:02 UTC   uptime 6d 4h
WHERE  router.c:212 apply_fill()   ← null pointer: fill->book
THREADS 214 total → 9 unique stacks
  1  crashing   apply_fill → on_message → worker_loop
  ×180 idle     epoll_wait → event_loop
  ×2 blocked    pthread_mutex_lock(book_lock) held by thread 17
LIKELY CAUSE  book freed in thread 17 (cancel_all) while thread 3 applied a fill
NEXT          ask: get_frame(3, 0), get_thread(17)
```

Real output from the kind demo, from before M6 BL1. Since BL1, a `BUILD` line follows
`IMAGE`, for example `BUILD    gnu:56100a8c...`. The C use-after-free, captured from a pod:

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

The Go deadlock. A deadlock has no crashing goroutine, because the runtime aborts on
its own thread. Since M4 D1, WHERE names a possible deadlock, and WAITS counts the wait
states.

```text
CRASH    SIGABRT in deadlock (go)
WHEN     2026-12-07 18:52:40 UTC
POD      demo/deadlock-szgl4 (container deadlock)
NODE     corectx-control-plane
IMAGE    sha256:5891155db791a361caa77749d09687b1ae2edd24474c6d9ab818ae0038494559
WHERE    possible deadlock: all 54 goroutines with application code wait
WAITS    52 chan receive
         1 sync.Mutex.Lock
         1 sync.WaitGroup.Wait
THREADS  58 total → 8 unique stacks
  1     lock wait              sync.(*Mutex).Lock → main.waitLock  [ids: 68]
  ×50   chan receive           runtime.chanrecv2 → main.pool  [ids: 18 19 20 +47]
  ×2    chan receive           runtime.chanrecv1 → main.ping  [ids: 69 70]
  1     sync.WaitGroup.Wait    sync.(*WaitGroup).Wait → main.main  [ids: 1]
  1     force gc (idle)        runtime.gopark → runtime.goparkunlock → runtime.forcegchelper  [ids: 2]
  1     GC sweep wait          runtime.gopark → runtime.goparkunlock → runtime.bgsweep  [ids: 3]
  1     GC scavenge wait       runtime.gopark → runtime.goparkunlock → runtime.(*scavengerState).park  [ids: 4]
  1     GOMAXPROCS updater (idle) runtime.gopark → runtime.goparkunlock → runtime.updateMaxProcsGoroutine  [ids: 17]
```

The core file is 59 MB. The card is under 1 KB.

### 5. MCP server

Tools an agent can call: `list_crashes`, `get_card`, `get_thread`, `get_frame`,
`get_locals`, `compare_crashes` (same root cause as last week?). All read-only,
all redacted.

M3 implements all six tools in `corectx mcp`. The server uses the MCP Streamable HTTP
transport at `/mcp`. It runs as its own Deployment, without privileges. It reads crashes
from S3, so it never touches the nodes.

```mermaid
sequenceDiagram
    participant O as OpenCode
    participant M as corectx mcp
    participant S as S3
    participant D as gdb or dlv

    O->>M: list_crashes
    M->>S: meta.json, card.md of each crash
    O->>M: get_card, get_thread, compare_crashes
    M->>S: card.md, crash.json
    O->>M: get_frame, get_locals
    M->>S: download core, binary, root/ (once, cached)
    M->>D: batch command on the core
    D-->>M: raw values
    M-->>O: redacted, shortened values
```

| Tool | Input | Source | Debugger |
| --- | --- | --- | --- |
| `list_crashes` | `namespace`, `limit` | `meta.json`, `card.md` | no |
| `get_card` | `id` | `card.md` | no |
| `get_thread` | `id`, `thread` | `crash.json` | no |
| `get_frame` | `id`, `thread`, `frame` | core | yes: `info args` |
| `get_locals` | `id`, `thread`, `frame` | core | yes: `info locals` |
| `compare_crashes` | `a`, `b` | `crash.json` | no |

The agent writes `crash.json` next to the card. It holds every parsed thread and frame,
so four tools need no debugger. Each card line now ends with `[ids: ...]`. These are gdb
thread numbers for C, and goroutine IDs for Go. The agent passes one as `thread`.
`get_thread` shows the frame numbers for `frame`.

A real session against a demo crash:

```text
> get_thread {"id": "1796658679-4644", "thread": "1"}
thread 1 crashing
#0   apply_fill at /src/testdata/crashers/uaf/uaf.c:34
#1   main at /src/testdata/crashers/uaf/uaf.c:46

> get_frame {"id": "1796658679-4644", "thread": "1", "frame": 0}
frame #0 apply_fill at /src/testdata/crashers/uaf/uaf.c:34
args:
f = 0xaaaaca3d00a0 <the_fill>
```

Inputs are checked before use, because they come from a model. A crash ID must match
`^[0-9]+-[0-9]+(-[a-z0-9][a-z0-9.-]*)?$`, and a thread must be digits. Then neither one
can change an S3 key, a cache path, or a debugger command.

`get_thread` shows at most 80 frames: the innermost 60 and the outermost 20. A stack
overflow has thousands of frames, and agents cut or refuse a long tool result.

The server also has prompts and resources. Claude Code shows a prompt as the slash
command `/mcp__corectx__<name>` and a resource as an `@` mention.

| Kind | Name | Input | Result |
| --- | --- | --- | --- |
| prompt | `explain_crash` | `id` (optional) | steps to find the root cause of one crash |
| prompt | `triage_crashes` | `namespace` (optional) | steps to group the recent crashes |
| resource | `corectx://crashes` | none | the 20 newest crashes |
| resource | `corectx://crash/{id}/card` | `id` | the crash card. `resources/list` names the 20 newest (M3.5 S3) |
| tool | `snapshot_stacks` | `namespace`, `pod`, `container`, `process`, `reason` | the stacks of a running process, after a person approves (M5 L2) |

Prompt arguments and resource URIs get the same checks as tool inputs. Each tool has a
title and the hints read-only, idempotent, and closed world.

Redaction in M3 had two rules: secret names at the start of a line, and runs of 32 or
more token characters. Lines stop at 200 characters and output stops at 100 lines. M4 R1
replaces the rules with the ones in "R1: redaction" below.

### 6. Live mode

For a live-locked or deadlocked process: take a `gcore` snapshot, then run the same
pipeline. The process keeps running.

M5 built this, and added live stacks, CPU profiles, and process statistics. Each
request is a Kubernetes object. A person approves each request, except the kinds in
`live.autoApprove`. Read "Next: live inspection (M5)" below.

## Demo

A `kind` cluster with four small programs that fail on purpose:

1. C: use-after-free across two threads.
2. Go: deadlock on two channels.
3. Rust: panic with `panic = "abort"`.
4. Java: out of memory and a JVM crash.

`make demo` crashes each one, shows the crash card, and asks OpenCode to explain it
using the MCP server.

The demo runs programs 1 and 2. Programs 3 and 4 are not built. JVM and Rust moved to a
later milestone.

```mermaid
graph TB
    subgraph host["Docker host kernel (Docker Desktop VM)"]
        cp["kernel.core_pattern"]
        subgraph node["kind node: corectx-control-plane"]
            subgraph ns1["namespace corectx"]
                agent["DaemonSet corectx-agent<br/>privileged"]
                s3["Deployment s3<br/>Versity Gateway"]
                mcp["Deployment corectx-mcp<br/>no privileges"]
            end
            subgraph ns2["namespace demo"]
                uaf["Job uaf"]
                dl["Job deadlock"]
            end
        end
        dir[".demo/ on the Mac<br/>bin/corectx, spool/"]
    end
    agent -- "writes" --> cp
    cp -- "runs .demo/bin/corectx collect" --> dir
    agent -- "reads spool<br/>(hostPath /var/lib/corectx)" --> dir
    agent -- "uploads" --> s3
    mcp -- "reads" --> s3
    oc["OpenCode on the Mac"] -- "port-forward :8080" --> mcp
```

```sh
make demo        # build images, create the kind cluster, crash both jobs, print the cards
make demo-ask    # OpenCode explains the newest SIGSEGV with the corectx MCP tools
make demo-ask AGENT=claude   # the same, with Claude Code
make demo-mcp    # forward the MCP server to localhost:8080 for your own agent session
make demo-down   # delete the cluster and restore core_pattern and core_pipe_limit
```

`opencode.jsonc` in the repository adds the server as `corectx`, at
`http://localhost:8080/mcp`. `.mcp.json` does the same for Claude Code.

A real `make demo-ask` run. OpenCode made 10 tool calls in six rounds:

```text
corectx_list_crashes
corectx_get_card {"id":"1796669562-10321"}
corectx_get_thread {"id":"1796669562-10321","thread":"1"}
corectx_get_thread {"id":"1796669562-10321","thread":"5"}
corectx_get_frame {"id":"1796669562-10321","thread":"1","frame":0}
corectx_get_locals {"id":"1796669562-10321","thread":"1","frame":0}
corectx_get_frame {"id":"1796669562-10321","thread":"5","frame":1}
corectx_get_locals {"id":"1796669562-10321","thread":"5","frame":1}
corectx_get_locals {"id":"1796669562-10321","thread":"1","frame":1}
corectx_get_frame {"id":"1796669562-10321","thread":"1","frame":1}
```

Its answer, unchanged:

> The main thread (thread 1) crashed with SIGSEGV in `apply_fill()` at `uaf.c:34`, which
> `main()` called at `uaf.c:46`. Its argument `f` is `0xaaaabb7900a0 <the_fill>`, a global
> object. A global is never freed, so the bad address must come from a pointer stored
> inside `the_fill`. The most likely candidate is the `canceller` thread (thread 5), the
> only thread with unique work. It is now in `pause()` at `uaf.c:30`, which means it
> finished its earlier lines before the crash, and those lines most likely freed or reset
> that pointer. The root cause is probably a race. `canceller` frees memory that
> `the_fill` still points to, and `main` then uses that pointer in `apply_fill` with no
> lock and no check that the memory is still valid.

This is the real bug in `testdata/crashers/uaf/uaf.c`. The model also said what it could
not prove: the tools do not show the fields inside `the_fill`. M4 can add struct
members to `get_frame`.

The demo prints the agent log. Each crash shows as `uploaded s3://corectx/<id>/`, then
the card.

## Tech

This list shows what exists today:

- One static Go binary for the CLI, the collect helper, the agent, the MCP server, the
  controller, and the inspection Jobs.
- gdb 16 and dlv in a Debian trixie image. lldb and jhsdb come with JVM and Rust, in a
  later milestone.
- GitHub Actions: `make lint`, unit tests with golden cards, and the e2e crashes in Docker.
  The `release` workflow publishes the image and the chart for each `v*` tag.
- `AGENTS.md`, so that OpenCode can work on the repository.

Code layout:

```mermaid
graph LR
    main["cmd/corectx<br/>analyse · collect · agent · mcp<br/>controller · inspect"]
    analyse["internal/analyse<br/>Run, FrameVars, parseGDB, parseDLV,<br/>readCore, Groups, Card"]
    capture["internal/capture<br/>Collect, Agent, kube, S3FromEnv,<br/>Logging (JSON, OTLP)"]
    mcpserver["internal/mcpserver<br/>crash tools, live tools, Store, redact"]
    live["internal/live<br/>controller, Jobs, snapshot,<br/>profile, core, prune"]
    baseline["internal/baseline<br/>Baselines, CompareCrash, Record,<br/>BASELINE section text"]
    main --> analyse
    main --> capture
    main --> mcpserver
    main --> live
    main --> baseline
    capture --> analyse
    mcpserver --> analyse
    mcpserver --> live
    mcpserver --> baseline
    baseline --> analyse
    baseline --> live
    live --> analyse
    capture --> minio["minio-go<br/>(any S3 store)"]
    mcpserver --> minio
    mcpserver --> sdk["MCP Go SDK"]
    capture --> otel["OpenTelemetry SDK"]
```

## Install and outputs

```mermaid
graph LR
    tf["Terraform module<br/>deploy/terraform"] --> chart["Helm chart<br/>oci://ghcr.io/benkelly/charts/corectx"]
    helm["helm install"] --> chart
    chart --> ds["DaemonSet corectx-agent"]
    chart --> dep["Deployment corectx-mcp"]
    chart --> ctl["Deployment corectx-controller<br/>with live.enabled"]
    ds -- "core, binary, card" --> s3[(S3)]
    ds -- "JSON on stdout" --> logs["Loki, Datadog,<br/>CloudWatch, Elastic"]
    ds -- "OTLP/HTTP" --> otel["OpenTelemetry Collector"]
```

The `release` workflow publishes the image and the chart to GitHub Packages for each
`v*` tag. [configuration.md](configuration.md) lists every value and variable.

## Next: agent access (M3.5)

M3.5 is done (see "Milestones").

M3 gives an agent one way to reach the crashes: HTTP through `kubectl port-forward`,
with no authentication. M3.5 adds a second way that needs no port-forward for the MCP
server, and makes the HTTP way safe to share.

```mermaid
graph LR
    cc["Claude Code,<br/>OpenCode"]
    cc -- "S1: stdio" --> local["corectx mcp --stdio<br/>on the laptop"]
    cc -- "S2: HTTP + token" --> pod["corectx mcp<br/>in the cluster"]
    local --> s3[("S3")]
    pod --> s3
```

M3.5 has three stages. Each stage is one PR, and the stages do not depend on each other.

| Stage | Result | Size |
| --- | --- | --- |
| S1 | `corectx mcp --stdio`: the agent starts the server itself | small |
| S2 | bearer token for the HTTP server | medium |
| S3 | the newest crash cards show in the agent's `@` menu | small |

### How we build each stage

Each stage uses test-driven development:

1. **Red.** Write one test for each acceptance criterion. Use the test name from the
   table. Run the tests and see each one fail for the right reason. Commit the tests.
2. **Green.** Write the smallest code that makes the tests pass. Commit.
3. **Refactor.** Clean the code while the tests stay green. Commit.

Rules:

- No production code without a failing test first.
- A criterion marked "manual" has no unit test. The PR shows the command and its output.
- The PR text shows the red run and the green run.
- A stage is done when all its tests pass, `make lint` passes, and the docs in its
  "Docs" row are updated.
- If a criterion turns out to be wrong, change this document in the same PR and say why.

### S1: stdio transport

`corectx mcp --stdio` serves the same server on stdin and stdout. The agent starts it
as a child process, so nobody runs `kubectl port-forward` for the MCP server. The
process reads S3 with the user's own credentials, so S3 access control decides who can
read crashes.

```sh
claude mcp add corectx -e S3_ENDPOINT=s3.eu-west-1.amazonaws.com -e S3_SECURE=true \
  -- corectx mcp --stdio
```

`get_frame` and `get_locals` need gdb or dlv. A user without them runs the image. Use a
release tag, because the image has no `latest` tag. The container reads the user's
AWS credentials file through a read-only mount:

```sh
claude mcp add corectx -e S3_ENDPOINT=s3.eu-west-1.amazonaws.com -e S3_SECURE=true \
  -- docker run -i --rm -e S3_ENDPOINT -e S3_SECURE -v "$HOME/.aws:/root/.aws:ro" \
  ghcr.io/benkelly/corectx:0.5.0 corectx mcp --stdio
```

Decisions:

- S3 credentials come from a chain. `S3_ACCESS_KEY` and `S3_SECRET_KEY` come first, as
  today. Then the standard AWS sources: `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY`,
  `~/.aws/credentials`, and an IAM role. Today corectx reads the two `S3_*` keys only, so
  the examples above need this change. The agent keeps its behavior, because its keys
  stay first in the chain.
- Never put keys in the agent configuration. `claude mcp add -e` stores each value in
  plain text.
- stdout carries only MCP messages. All logs go to stderr.
- The serve code moves from `cmd/corectx` to a function that takes a reader and a
  writer, so that a test can drive it.
- The server reports the release version. Today it always says `0.3.0`.

| # | Acceptance criterion | Test |
| --- | --- | --- |
| 1 | A client on stdio can initialize and call `list_crashes` | `TestStdioListCrashes` |
| 2 | Each line on stdout is a JSON-RPC message, also when the store fails | `TestStdioStdoutIsOnlyJSON` |
| 3 | The server stops without an error when stdin closes | `TestStdioStopsOnEOF` |
| 4 | `get_frame` without gdb and dlv on `PATH` gives an error that names the missing tool | `TestFrameWithoutDebugger` |
| 5 | `initialize` reports the version that the build sets | `TestServerVersion` |
| 6 | `corectx mcp` with any other argument prints the usage and exits with code 2 | `TestMCPUsage` |
| 7 | With no `S3_*` keys, the server reads `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY` | `TestS3CredentialChain` |
| 8 | Claude Code lists the stdio server as connected | manual: `claude mcp list` |

Docs: README ("Ask an agent"), quickstart ("Ask Claude Code"), `docs/configuration.md`.

### S2: bearer token for HTTP

The HTTP server checks a shared token. This closes the open question "the MCP server
has no authentication" for use inside one team. It does not give each user an identity.

Decisions:

- The token comes from the environment variable `CORECTX_MCP_TOKEN`. The chart value
  `mcp.existingSecret` names a Secret with the key `token`. The Terraform variable is
  `mcp_existing_secret`.
- A request must send `Authorization: Bearer <token>`. If it does not, the server
  answers `401` with a `WWW-Authenticate: Bearer` header, before any MCP code runs.
- The server compares tokens in constant time, and never logs a token.
- A token must have 32 characters or more. With a shorter one, the server does not start.
- If the variable is set but empty, for example from a Secret with an empty `token` key,
  the server does not start. If the token starts or ends with spaces or a newline, as from
  `kubectl create secret --from-file`, the server does not start. It does not trim them,
  because a silent trim hides the cause.
- With no token, the server works as today and logs one warning at start. The chart
  default stays without a token in 0.x, so that an upgrade breaks nothing.
- stdio mode ignores the token. The process already runs as the user.
- To change the token, change the Secret and restart the Deployment.
- The server uses its own small middleware, not the SDK's `auth.RequireBearerToken`.
  The SDK sends `WWW-Authenticate` only when OAuth metadata or scopes are set, so it
  could not meet criterion 2, and it needs an expiry for each token. Changed in the S2
  PR, as "How we build each stage" allows.

`.mcp.json` and `opencode.jsonc` send the token from the user's environment. Each tool
has its own syntax for an environment variable:

```json
{ "type": "http", "url": "http://localhost:8080/mcp",
  "headers": { "Authorization": "Bearer ${CORECTX_MCP_TOKEN:-none}" } }
```

```jsonc
"corectx": { "type": "remote", "url": "http://localhost:8080/mcp", "oauth": false,
  "headers": { "Authorization": "Bearer {env:CORECTX_MCP_TOKEN}" } }
```

| # | Acceptance criterion | Test |
| --- | --- | --- |
| 1 | With a token set, a request with the right token can call `list_crashes` | `TestTokenAccepted` |
| 2 | With a token set, a request with no header gets `401` and `WWW-Authenticate: Bearer` | `TestTokenMissing` |
| 3 | A wrong token, and a right token with a scheme other than `Bearer`, get `401` | `TestTokenWrong` |
| 4 | A `401` answer and the server log never contain the token | `TestTokenNotLogged` |
| 5 | A token shorter than 32 characters stops the server at start, with a clear error | `TestTokenTooShort` |
| 6 | With no token, requests work and the log has one warning | `TestNoTokenWarns` |
| 7 | With `mcp.existingSecret`, the chart sets `CORECTX_MCP_TOKEN` from the Secret. Without it, the variable is absent | `helm template` check in `make lint` |
| 8 | The readiness probe passes with a token set | manual: `make demo` with a token |
| 9 | Claude Code and OpenCode connect when the variable is set, and when it is not set and the server has no token | manual: `claude mcp list` and `opencode mcp list` |

Docs: `.mcp.json`, `opencode.jsonc`, README warning, quickstart, `docs/configuration.md`
(chart value, Terraform variable, environment variable), troubleshooting ("the MCP
server returns 401"), and the open question below.

### S3: crash cards in the resource list

Today the resource list has only `corectx://crashes`. A card is a resource template,
and Claude Code does not show templates in the `@` menu. S3 adds the newest cards to
the list.

Decisions:

- `resources/list` returns `corectx://crashes`, then the 20 newest crashes as
  `corectx://crash/<id>/card`. The title of each one is its CRASH line and its pod.
- The server reads the store on each list request. It keeps no list in memory, so a
  new crash shows without a restart.
- The template stays, so an agent can still read an older card by ID.
- A crash without a card is not in the list, because each listed URI must be readable.
  `list_crashes` still shows it as "no card".
- The process name in the CRASH line comes from the crashed program. Titles and
  `list_crashes` lines replace control and format characters with spaces, and a title
  has 120 characters at most.
- `list_crashes` returns 100 crashes at most, because a model sets `limit`.
- The server reads 8 crashes at a time. It sends no `list_changed` notice, so a client
  sees a new crash the next time it asks for the list.

| # | Acceptance criterion | Test |
| --- | --- | --- |
| 1 | The list has `corectx://crashes` first, then the cards, newest first | `TestResourceListHasCards` |
| 2 | The list has at most 21 entries when the store has more crashes | `TestResourceListLimit` |
| 3 | A crash written after the server started shows in the next list | `TestResourceListIsFresh` |
| 4 | A crash folder with a bad ID in the store does not show, and the list does not fail | `TestResourceListSkipsBadIDs` |
| 5 | Each listed URI can be read | `TestResourceListReadable` |
| 6 | The cards show in the `@` menu of Claude Code | manual |

Docs: quickstart table in "Ask Claude Code", and the table in section 5.

### Not in M3.5

- OAuth, and an identity for each user. The token in S2 is shared.
- A limit on the size of the download cache, and one lock for each crash ID. Both
  matter when many agents share one server. They come after S2.
- TLS in the server. Use the port-forward, or a proxy that ends TLS.

## Next: live inspection (M5)

M5 is done in 0.14.0 (see "Milestones").

M1 to M3 start from a crash. M5 inspects a service that still runs. An agent asks for
the stacks, a core, a CPU profile, or the process statistics of one container, and gets
a card back. The service keeps running. Two kinds stop it for a short time, within the
limits in "Pause limits" below.

Nothing runs until a request is approved. A request is a Kubernetes object. A person
approves it. Then a controller starts one short Job on the node of the pod, and the Job
ends after one action. No component has standing access to other pods, and an idle
cluster makes no calls.

```mermaid
sequenceDiagram
    participant M as corectx mcp
    participant K as Kubernetes API
    participant H as approver
    participant C as corectx controller
    participant J as Job on the pod's node
    participant S as S3

    M->>K: create InspectRequest
    H->>K: approve (the admission policy checks who)
    K-->>C: watch event
    C->>C: check: approved, not expired, not used, opted in, pause limits
    C->>K: create the Job (hostPID, one node, no retry)
    J->>S: write live/ID/
    C->>K: status: done, result ID
    M->>S: read live/ID/card.md
```

### What corectx guarantees, and what it assumes

Each company has other systems around corectx, and the design cannot cover all of them.
This section shows where the design stops.

corectx guarantees these, and tests each one:

| Guarantee | How |
| --- | --- |
| Model input is checked before use | The schema of the custom resource checks each field. The controller checks again before it builds the Job |
| Jobs have a limit | One running Job for each pod, and a maximum for each node and for the cluster |
| No Job has more capabilities than its kind needs | No Job is privileged. Each kind gets only the Linux capabilities that it needs. This does not make a Job harmless: see "The controller" |
| Only the controller writes `status` | The status subresource, and RBAC. The controller also deletes old requests |
| An approval covers one pod, not one pod name | The approval holds the pod UID. The controller refuses when the UID changed |
| The HTTP live tools need a token | The MCP server lists them only with a token (M3.5 S2) and `live.enabled` |
| The model never gets a ready approval command | The tool returns the request name and a short text for a person |
| One full record of each request | The controller's log event holds the requester, the approver, the break-glass flag, the pod UID, the kind, and the result |

corectx assumes these, and the operator owns them:

| Topic | What corectx does | What the operator owns |
| --- | --- | --- |
| Agent and approver | It separates two Kubernetes identities | No identity that an agent session can use has approver rights |
| Requester in HTTP mode | With the shared token, the requester is the MCP service account | An identity for each user, from the operator's own sign-in system |
| Approval channel | It gives an object to approve | Slack, PagerDuty, a ticket system, or `kubectl` |
| Audit log | It writes its own full log event | The Kubernetes audit log: on or off, and where it goes |
| Cluster policy | It needs Jobs with `hostPID` and a few capabilities, in one namespace | Pod Security levels, and if such Jobs are allowed at all |
| Redaction (M4) | It redacts the text that the MCP server gives to an agent | The cores in S3 hold every value. Who has the bucket keys. In stdio mode the server runs with the developer's keys, so `redaction.*` is the developer's setting there. Operator rules hold only in HTTP mode |
| The file system of the target | The copy of the mapped files needs the device and inode of `fstat` to equal `/proc/<pid>/maps`. Else it skips the file, and the card names the reason | On some file systems, such as btrfs, the two devices differ, so the copy skips every file. The stack then has no function names |
| The admission policy | Before each Job, it checks that the policy has validations and `failurePolicy: Fail`, and that the binding denies and leaves out no request. It refuses an owner reference, a finalizer, and a self-approval without `breakGlass` itself | Who can edit the policy. A person who can edit the policy, for example its expressions, can pass it |
| Number of requests | Its MCP server keeps at most `live.maxOpenRequests` open in each namespace | A `ResourceQuota` on `count/inspectrequests.corectx.dev` for all other clients |

The first assumption matters most. An AI agent often has a shell with the user's
kubeconfig. If that identity has approver rights, the agent can approve a request
itself, and the admission policy allows it, because the identities differ. The same is
true for break-glass when the user is in `corectx:oncall`. The design makes this harder,
because the tool gives no approval command, but it cannot stop it. So give approver
rights only to identities that no agent session uses. For production, approve through a
second channel, such as Slack or PagerDuty. A deny rule in Claude Code does not help: it
matches the start of a command, and `kubectl -n <namespace> patch`, `kubectl apply`, or a
script makes the same change. The review of L1a-3 showed this, so the quickstart has no
deny rule.

M5 has five stages. Each stage is one PR.

| Stage | Result | Size | Needs |
| --- | --- | --- | --- |
| L1a | `InspectRequest`, the approval policy, the controller, and a `ping` Job | large | M3.5 S1 and S2 |
| L1b | `process_stats`, and the choice of container and process | medium | L1a |
| L2 | `snapshot_stacks`: the stacks of a running process | medium | L1b |
| L3 | `snapshot_core`: `get_frame` and `get_locals` on a running process | medium | L1b, M4 redaction |
| L4 | `profile_cpu`: where a process spends CPU time | medium | L1b |

The milestone list puts M5 after M4, but that is not a build order. Only L3 needs M4.

The rules in "How we build each stage" of M3.5 apply. Tests that need gdb, dlv, perf,
or ptrace run on Linux in a new target, `make e2e-live`. It runs the container with
`--privileged`, because a debugger that is not the parent of its target needs
`CAP_SYS_PTRACE`, and the default seccomp profile blocks `perf_event_open`. CI gets an
`e2e-live` job with the same flags. Tests of the admission policy and the controller run
against a kind cluster in `make e2e-kind`.

### What we checked before this proposal

In one privileged container from the corectx image (Docker Desktop, arm64, Debian
trixie, with the Debian package `linux-perf`):

| Check | Result |
| --- | --- |
| `perf record -e cpu-clock -F 99 -g -p <pid>` for 3 s on a C loop | 297 samples, each with the stack `hot_inner` → `hot_loop` → `main` |
| `gdb -p <pid> -batch -ex "thread apply all bt"` | 140 ms wall time, gdb start included. The process kept running |
| `gcore -o core <pid>` | a 267 KB core. The process kept running |
| `dlv attach <pid>`, then `goroutines` and `quit -c` | the goroutine list. The Go service kept running |
| `kill -9` of a gdb that is attached to a process | the process went from "tracing stop" to "running", with no SIGCONT |

Across pods in the kind demo, from the agent pod with `hostPID: true` into three other
pods:

| Check | Result |
| --- | --- |
| Find the process through `/proc/*/cgroup` and the container ID | the right PID in each pod |
| `gdb -p <pid>` alone | `??` frames only. gdb cannot open the executable path, because it exists only in the target's mount namespace |
| `gdb /proc/<pid>/exe -p <pid>`, with a sysroot copied through `/proc/<pid>/map_files` | full stacks: `hot_inner () at /tmp/b.c:2` → `hot_loop` → `main`, 155 ms |
| The same on a stripped shell in a Debian bookworm image | `??` frames, no error, 83 ms |
| `perf record` into the C pod and into the shell pod | 297 samples each. perf names `hot_inner` itself. The stripped shell gives `[unknown]` and the libc functions |
| `dlv attach <pid> /proc/<pid>/exe`, then `goroutines` and `quit -c`, on a Go service | the goroutine list, 577 ms. The service kept running |
| Each target after the checks | running, with zero restarts |

For the controller design, in the kind demo (Kubernetes 1.37):

| Check | Result |
| --- | --- |
| A privileged Job with `hostPID`, pinned to the node, image already on the node, from create to complete | 2.79 to 2.99 s in five runs. Each Job saw the 46 processes of the node |
| The admission policy below, with users impersonated by `kubectl --as` | all eight cases as expected. See "The approval" |

Least privilege for each kind, in Docker on the same VM. The target ran as uid 1000. The
inspector had `--pid=host`, all capabilities dropped, then only the ones in the table:

| Capabilities | `/proc/<pid>/stat` | `fd`, `io` | gdb attach | perf samples | Copy of `/proc/<pid>/map_files` |
| --- | --- | --- | --- | --- | --- |
| none | yes | no | no | no | no |
| `SYS_PTRACE` | yes | no | no | no | no |
| `DAC_READ_SEARCH`, `SYS_PTRACE` | yes | yes | yes, with symbols | no | no |
| `DAC_READ_SEARCH`, `SYS_PTRACE`, `PERFMON` | yes | yes | yes | yes, 99 of 99 | no |

`map_files` needs `SYS_ADMIN`, which is close to full root. So the Job does not use it.
A later check on the same overlayfs compared the device and inode from `fstat` of each
copied file with `/proc/<pid>/maps`: all six files of a C and a Go target matched. The
same check showed that `dlv attach` works with `DAC_READ_SEARCH` and `SYS_PTRACE`, and
the Go service kept running. gdb's `gcore` command also saved the core, but gdb could not
open `/proc/<pid>/mem`, because it opens it for read and write. The L3 measurement showed
that gdb 16 then reads no memory at all: see "L3: core snapshot".
It opens `/proc/<pid>/root` as a directory, and opens each mapped file inside it with
`openat2` and `RESOLVE_IN_ROOT | RESOLVE_NO_MAGICLINKS`. An absolute symlink then
resolves inside the container, not on the host. With the three capabilities above,
this copied the executable and both libraries. gdb named `hot_inner () at /tmp/b.c:3`,
and `perf script --symfs` named `hot_inner` in 99 of 99 samples. Both checks ran with
Docker's default seccomp profile and with none. Kubernetes uses the `RuntimeDefault`
profile of containerd, so L1a and L4 check the result in kind.

The VM has no hardware performance counters, so the plan uses the software event
`cpu-clock`. A plain `quit` in dlv offers to kill the process. L2-3a found that `quit -c`
works only with an `--accept-multiclient` server: on `dlv attach`, it fails, and dlv then
asks "Would you like to kill the process? [Y/n]" with yes as the default. So the Job sends
`exit`, then `n`. dlv also shortened the Go source paths, as in the M3 findings, because the
agent's working directory is `/src`. The live debugger runs in an empty working folder.

### The request

An inspection is a namespaced custom resource, `InspectRequest` in the API group
`corectx.dev`, in the namespace of the target pod:

| Field | Set by | Meaning |
| --- | --- | --- |
| `spec.requester` | requester | the user name of the requester. The policy checks it |
| `spec.pod`, `spec.container`, `spec.process` | requester | the target. See "Which pod, container, and process" |
| `spec.kind`, `spec.seconds` | requester | `ping`, `stats`, `stacks`, `core`, or `profile`, and a length for `stats` and `profile` |
| `spec.reason` | requester | free text for the approver and the audit log |
| `spec.approval.by`, `spec.approval.breakGlass`, `spec.approval.podUID` | approver | who approved, whether it was a self-approval, and the pod UID that the approver saw |
| `status.phase`, `status.podUID`, `status.resultID`, `status.message` | controller | `Pending`, `Running`, `Done`, `Failed`, or `Refused`, the UID of the target pod, and the result |

The schema of the custom resource checks each field that comes from a model:

- `kind` is an enum. `seconds` has a range for each kind, in a CEL rule of the schema.
- `pod`, `container`, and `process` each have a pattern and a maximum length.
  `reason` has a maximum length of 500 characters.
- The controller checks the same rules again before it builds the Job, because an
  operator can change the custom resource.
- If the container ID is gone when the Job starts, for example because the container
  restarted, the Job fails. It never picks another container.

The MCP server creates the request and waits for its status with a watch. While the
request waits for approval, the tool returns the request name and a short text for a
person: "A person with the approver role must approve request `<name>` in namespace
`<namespace>`." It does not return a command that the model can run. After a time
limit, the tool returns the request name, and `get_live` returns the result later.
`list_live` lists results.

### The approval

A ValidatingAdmissionPolicy in the API server enforces these rules. The kind check above
tested each one:

- On create, `spec.requester` must be the user name of the caller, and the request must
  have no approval.
- On update, only `spec.approval` can change.
- `spec.approval.by` must be the user name of the caller.
- The approver must not be the requester. The exception is break-glass: a member of the
  group `corectx:oncall` can approve their own request, with `breakGlass: true`.
- An approval cannot change after it is set.
- `spec.approval.podUID` must equal `status.podUID`. The controller writes
  `status.podUID` when it first sees the request, so the approver approves one pod, not
  a pod name. In a StatefulSet, `web-0` can be a new pod after the approval.

The custom resource uses the status subresource. Only the controller has rights on
`inspectrequests/status`, so no user can create a request that is already `Done`, or
change its result.

RBAC gives two roles. `corectx-requester` can create, get, list, and watch requests.
`corectx-approver` can also update them. Neither role can delete a request, because the
cooldown and the single use come from finished objects. The controller deletes a
finished request after `live.keepRequests` (default 24 hours), which is longer than the
cooldown and the TTL. An approval is a normal update of the object, so Slack,
PagerDuty, ServiceNow, or Teleport can make it too.

Other rules, in the controller:

- An approval is good for one request, one pod, and one kind. The controller runs each
  request once.
- A request expires `live.requestTTL` (default 15 minutes) after its creation, approved
  or not.
- `ping` and `stats` read `/proc` only, so the controller runs them with no approval and
  with no capabilities. The chart value `live.autoApprove` (default `[ping, stats]`)
  lists these kinds. `stats` with `full: true` also reads open files and I/O. That needs
  two capabilities, so it always needs an approval.
- The controller logs one "live request" event for each request. It holds the
  requester, the approver, the break-glass flag, the pod UID, the kind, the result, and
  the pause time, so it is a full record without the Kubernetes audit log. Managed
  clusters often have the audit log off by default. The controller also adds a
  Kubernetes Event to the target pod. A break-glass approval logs at level ERROR, so that
  alerts can follow it.

The identity of the requester depends on the transport:

- In stdio mode (M3.5 S1), the MCP server runs on the user's machine with the user's own
  kubeconfig. The request carries the user's identity, so the rule of two people holds.
- In HTTP mode, the MCP server uses one shared token (M3.5 S2), so every request comes
  from the MCP service account. Then the rule means "a named person approves each
  request". An identity for each user of the HTTP server needs OAuth, which stays an
  open question.

The pod annotation stays. It is the standing consent of the workload owner. The
approval is the consent for each use.

### The controller

- `corectx controller` is a new subcommand in the same binary and image. The chart
  installs it as a Deployment, with the custom resource, the admission policy, and the
  RBAC rules, only when `live.enabled` is `true`. A cluster that wants only crash cards
  gets none of them.
- It watches `InspectRequest` objects. For each new approved or auto-approved request,
  it checks the fields, the expiry, the single use, the pod annotation, the pod UID, the
  pause limits, and the Job limits. Then it creates one Job, or sets `Refused` with the
  reason.
- The Job limits do not limit the number of `InspectRequest` objects. The MCP server
  refuses a new request when `live.maxOpenRequests` (default 20) requests are open in the
  namespace. Other clients are the operator's part: a `ResourceQuota` on
  `count/inspectrequests.corectx.dev`.
- Job limits: one running Job for each pod, `live.maxJobsPerNode` (default 2), and
  `live.maxJobsPerCluster` (default 10). A request over a limit stays `Pending` until a
  Job ends, or until it expires. This covers `ping` and `stats` too, which need no
  approval.
- The Job runs in the `corectx` namespace, never in the namespace of the target. It has
  `nodeName` set to the node of the pod, `hostPID: true`, `backoffLimit: 0` so that a
  stopping action never runs twice, `activeDeadlineSeconds` from the kind,
  `ttlSecondsAfterFinished`, no service account token, and the `RuntimeDefault`
  seccomp profile.
- No Job is privileged. Each kind drops all capabilities, then adds only these, from
  the check above:

  | Kind | Capabilities | Approval |
  | --- | --- | --- |
  | `ping` | none | no |
  | `stats` | none | no |
  | `stats` with `full: true` | `DAC_READ_SEARCH`, `SYS_PTRACE` | yes |
  | `stacks` | `DAC_READ_SEARCH`, `SYS_PTRACE`, `KILL` (L2-3b), `DAC_OVERRIDE` (0.13.1) | yes |
  | `core` | `DAC_READ_SEARCH`, `SYS_PTRACE`, `KILL`, `DAC_OVERRIDE` (0.13.1) | yes |
  | `profile` | `DAC_READ_SEARCH`, `SYS_PTRACE`, `PERFMON` | yes |

- A Job with `hostPID` and `SYS_PTRACE` is as strong as root on its node. It can attach
  to any process of the node and run code in it, and with `DAC_READ_SEARCH` it can read
  any file of the node through `/proc/1/root`. The capability lists reduce the kernel
  surface. They do not make these Jobs safe. So the kinds that need these capabilities
  need an approval, and the namespace needs the `privileged` Pod Security level.
- Even with no capabilities, a Job with `hostPID` can read `/proc/<pid>/cmdline` of every
  process on the node, and command lines can hold secrets. The Job reads only the
  processes in the cgroup of the target container, never `cmdline` or `environ`, and the
  card shows only those processes.

- The controller gives the Job its parameters as arguments: the container ID, the kind,
  the limits, and the result ID. The Job reads S3 credentials from the agent's Secret,
  writes `live/<id>/`, and exits.
- The controller sets the status from the Job result, and deletes old finished Jobs.
- The controller can create pods with `hostPID` and these capabilities, so it is the
  component to protect. It has no Service and no network port. Its RBAC allows Jobs only
  in the `corectx` namespace, and only that namespace needs the `privileged` Pod
  Security level. It can also get pods in every namespace, to read the annotation, the
  UID, the node, and the probes. That shows every pod spec to the controller.

The node agent keeps crash capture, with no change. The kernel gives the core to a
helper on the node when a process dies, so that part runs on each node already.

The MCP server needs Kubernetes access for the first time. It can create, get, list,
and watch `InspectRequest` objects, and nothing else. It never creates Jobs or pods. It
still only reads S3.

### Which pod, container, and process

- A pod opts in with the annotation `corectx.dev/inspect: "true"`. The controller refuses
  every other pod. The owner of the workload decides, not the person who asks.
- The container: the `container` input, else the pod annotation
  `kubectl.kubernetes.io/default-container`, else the only container. If the pod has
  more than one container and neither names one, the request fails and lists the
  container names. The first container is often a sidecar.
- The process: the `process` input names it. Without it, the Job takes the only
  process of the container. If the container has more, and its oldest process in the
  cgroup of the container has exactly one child, the Job takes that child. That is the
  common case with an init such as `tini`. Else it takes the process with the most CPU
  time. The card names the chosen process and the reason.
- With `shareProcessNamespace`, PID 1 is the pause container, so the Job uses the oldest
  process in the cgroup, not PID 1.
- The Job finds the processes through `/proc/<pid>/cgroup`. It checks that the chosen
  PID is in the cgroup of that container.
- PIDs can be reused. The Job reads the start time from `/proc/<pid>/stat` before and
  after it attaches. If the two differ, it stops and reports an error.
- Only the inspection Job has `hostPID: true`, for the seconds that it runs. The node
  agent keeps its present settings.
- The debugger gets `/proc/<pid>/exe` as the executable, and a sysroot of the mapped
  files. The Job copies them with `openat2` and `RESOLVE_IN_ROOT` inside
  `/proc/<pid>/root`, because `map_files` needs `SYS_ADMIN`. A path is not always the
  mapped file: an image update in place, or a hostile container, can put another file
  at that path. So the Job opens each file with `O_NONBLOCK`, accepts only regular files,
  skips mappings marked `(deleted)`, and compares the device and inode from `fstat` with
  the ones in `/proc/<pid>/maps`. It skips a file when they differ, and the card names
  each skipped file. Without this check, `DAC_READ_SEARCH` could read a file that the
  target process itself cannot read. An absolute symlink then
  resolves inside the container, so the M2 risk does not come back. This needs Linux 5.6
  or later.

### Pause limits

`snapshot_stacks` and `snapshot_core` stop the process. A long stop can fail the
liveness probe, and then the kubelet restarts the container.

- The liveness budget is `(failureThreshold − 1) × periodSeconds + timeoutSeconds` of the
  container's liveness probe. A probe can start just after the pause starts, so this is
  the shortest time to a restart. The Kubernetes defaults give 21 s. With
  `failureThreshold: 1`, the budget is `timeoutSeconds`, 1 s by default.
- A container with no liveness probe has no budget. Then only `live.maxPause` applies.
- A readiness probe can also fail during a pause. Then the pod leaves the Service for a
  short time and comes back. The card and the docs say so.
- `live.maxPause` (default 5 s) is the time limit of `snapshot_stacks`. The controller
  refuses the request when `live.maxPause` is more than half the liveness budget.
- For `snapshot_core`, the estimate is the target size divided by a dump rate. It
  refuses when gdb could hold the target past the liveness budget: when twice the
  estimate plus 1 s is over the budget. The controller has
  no hostPID, so it cannot read the target size. It passes the rate and the budget to
  the Job, and the Job refuses before the dump.
- The Job starts each debugger directly, never through a wrapper script, in its own
  process group. A time limit kills the whole group. `gcore` is a shell script that
  starts gdb, so L3 runs `gdb -batch -ex "gcore <file>"` itself.
- The Job starts each debugger with `Pdeathsig: SIGKILL`. If the Job's process dies, or
  Kubernetes kills the Job pod, the debugger dies too, and the kernel resumes the target.
  The check above showed that.
- In Go, the kernel sends `Pdeathsig` when the OS thread that started the child ends, not
  the process (Go issue 27505). The goroutine that starts and waits for the debugger
  calls `runtime.LockOSThread`, so the Go runtime cannot end that thread early.
- After a stopping request, the pod has a cooldown of 60 s. Each node runs one stopping
  request at a time. `process_stats` and `profile_cpu` never stop the process, so they
  have no cooldown.
- The controller reads the cooldown from the finished `InspectRequest` objects, so a
  controller restart does not clear it.

### Results for each kind

| Kind | Files in `live/<id>/` | `get_thread`, `compare_crashes` | `get_frame`, `get_locals` |
| --- | --- | --- | --- |
| stats | `card.md`, `meta.json`, `stats.json` | error: "a stats result has no stacks" | same error |
| stacks | `card.md`, `meta.json`, `crash.json` | yes | error: "use snapshot_core" |
| core | the same files as a crash | yes | yes |
| profile | `card.md`, `meta.json`, `profile.folded` | error: "a profile result has no stacks of threads" | same error |

Live results stay in S3 until a bucket lifecycle rule on `live/` removes them. The
docs give the rule, with a default of 7 days. A live core holds current secrets of a
healthy service, so it is more sensitive than a crash core. The MCP download cache also
holds it, until the MCP pod restarts.

`list_crashes` skips `live/`. Today `S3Store.IDs` lists every top-level folder, so a
`live/` folder would show as a crash named `live`. Live IDs have their own pattern and
their own checks, like crash IDs.

### L1a: request, approval, controller, and a ping

L1a builds the whole path with the kind `ping`. The Job answers with its node name and
the number of processes that it can see. This tests the object, the policy, the
controller, and the Job before any tool reads a target process.

L1a is three PRs:

| PR | Result | Criteria |
| --- | --- | --- |
| L1a-1 | the custom resource, the admission policy, the two roles, and the chart value `live.enabled` | 1, 2, 23 |
| L1a-2 | the controller and the `ping` Job, with client-go | 3 to 13, 17, 25 |
| L1a-3 | the live MCP tools | 14 to 16, 18 to 22, 24 |

L1b decided these points:

- The controller picks the container and passes its ID to the Job, because it has the
  pod. A pod with two containers and no choice gets `Refused`, with the names.
- The Job picks the process, because it sees `/proc`. A `process` input matches the name
  in `/proc/<pid>/comm`. If several match, the one with the most CPU time wins.
- The Job reads `/proc` through `fs.FS`, so a test can record each file it opens.
- CPU percent uses 100 clock ticks each second, the value of Linux on amd64 and arm64.
  It divides by the planned second, not by the time that passed, so a busy thread can
  show a little more than 100 percent, for example 100.3 in `make e2e-kind`.
- The tool allows 1 to 30 seconds. The schema keeps 1 to 60 for `stats` and `profile`.
- An empty or malformed container ID fails, because an empty ID is in every cgroup line.
- `get_thread`, `get_frame`, `get_locals`, and `compare_crashes` with a live ID return
  "a <kind> result has no stacks". L2 makes them work for `stacks`.
- If a stats Job cannot finish, for example because the process ended, the card says
  after how many seconds.
- `get_live` without a namespace, for a user who cannot list across the cluster, says
  to pass the namespace (a note from the review of L1a-3).
- From the review of L1b: a process name is text from the target, so `ReadProc` replaces
  its control and format characters with `?`. A card and an error name 20 processes at
  most, with the chosen one always in. The controller picks the container only after the
  pod runs, so a request for a starting pod waits.

L1a-3 decided these points:

- The tool for the kind `ping` is `ping_pod(namespace, pod, reason)`.
- A live ID is `<creation time in Unix seconds>-<request UID>`. The MCP server knows it
  from the create answer, so it returns it at once. The controller passes it to the Job,
  and sets `status.resultID` when the Job starts.
- The requester is the user name that a `SelfSubjectReview` returns: the kubeconfig user
  in stdio mode, the service account of the MCP server over HTTP.
- `ping_pod` reads the request each second for `CORECTX_LIVE_WAIT` (30 s). It returns the
  card, a text for a person while the request waits for approval, or the request name and
  the live ID.
- The MCP server gets the role `corectx-requester` in every namespace. The pod annotation
  and the approval still limit what it can start.
- `make e2e-kind` runs `corectx mcp --stdio` against the test cluster and calls
  `ping_pod`, so the whole path runs: the MCP server, the policy, the controller, the Job,
  S3, and back.
- `get_live` takes an optional `namespace`. With it, the server lists the requests of that
  namespace only, so a stdio user with the requester role in one namespace can use it.
  `ping_pod` names the namespace in its answer.
- The chart value `live.namespaces` lists the namespaces where the MCP server can create
  requests, with one RoleBinding each. Empty means every namespace, with a
  ClusterRoleBinding.
- In stdio mode, `CORECTX_KUBE_CONTEXT` picks the context, and the server logs the
  context and the API server address. If the cluster does not answer, the server starts
  without the live tools and logs a warning, as over HTTP with no token.
- `live.WaitingForApproval` is the start of the status message of a request that waits
  for a person. The controller writes it, and `ping_pod` reads it.
- A create error from the API server is cut to 300 characters.

L1a-2 decided these points:

- The `ping` Job writes "node <name>, <n> processes" to its termination message, and the
  controller copies it to `status.message`. Writing results to `live/<id>/` in S3 moves
  to L1a-3, with `get_live`, which reads them.
- `live.autoApprove` lists only `ping` and `stats`. Another name stops the controller at
  start. An empty list turns auto-approval off. `stats` with `full: true` needs
  capabilities, so it always needs an approval.
- Kinds with no capabilities run as user and group 65534. As root with no capabilities,
  a Job could read `/proc/<pid>/environ` of each root container on the node that dropped
  all capabilities. `make e2e-kind` proves both sides.
- The break-glass Event comes when the Job starts, so the pod owner sees the access when
  it happens. A failed create is tried again on the next reconcile. A break-glass
  request that is refused starts no Job, so it gets the log event at `ERROR` but no
  Event.
- The controller cuts each status message to 1000 characters, and replaces control
  characters. A Job message can have 4096 bytes.
- The node label of a Job holds a hash of the node name, because a label value can have
  63 characters and a node name 253.
- No watch sees a pod start, so a request that waits for its pod wakes after 10 s.
- The controller refuses a kind that this version cannot run yet, after the approval.
- The Job name comes from the UID of the request, so a controller restart finds the Job
  and does not start a second one.
- The controller reconciles after each change of a request or of an inspection Job, and
  at the next expiry or clean-up. It does not poll.
- client-go makes the binary 25 MB larger: 45.4 MB instead of 20.0 MB on arm64.
- In kind, under `RuntimeDefault`: dlv reads its commands from a pipe only with
  `--allow-non-terminal-interactive=true`. perf records with `PERFMON`, but names the
  functions only with a copy of the executable in `--symfs`. `--symfs /proc/<pid>/root`
  names none. L4 copies a sysroot, as planned.

L1a-1 decided the schema: `seconds` is only for `stats` and `profile`, from 1 to 60, and
`full` is only for `stats`. `make e2e-kind` uses its own cluster, `corectx-e2e`, and applies
only `templates/live.yaml`, so it never changes kernel settings. Criterion 23 checks the
node agent in L1a-1. It checks the controller in L1a-2.

The review of L1a-1 found two ways around the approval rules. Both are closed in layers:

- The schema holds each rule that needs no user name: a new request has no approval, only
  `spec.approval` can change, and an approval cannot change. These rules apply when the
  policy is missing. `make e2e-kind` fails if a field of `spec` is not in the rule.
- The policy holds the rules that need the user name of the caller. The controller trusts
  these rules, so it checks before each Job that the policy is active (criterion 25).
- The policy refuses an owner reference and a finalizer on create. On update, the owner
  references cannot change and no finalizer can be added. With an owner reference, the
  garbage collector deletes the request, which clears the cooldown, the single use, and
  the record. A finalizer can go away, because a foreground delete sets one and the
  garbage collector removes it with an update.

| # | Acceptance criterion | Test |
| --- | --- | --- |
| 1 | The admission policy and RBAC give the eight results of the kind check, and refuse: a change to an approval, an approval with the wrong pod UID or before `status.podUID` is set, an owner reference, a new finalizer, a user write to `status`, and a user delete | `make e2e-kind`: `policy` |
| 2 | The API server refuses a bad kind, bad `seconds`, a name with a space or a slash, and a `reason` over 500 characters | `make e2e-kind`: `schema` |
| 3 | The controller checks the fields again, and refuses a request that the schema did not stop | `TestControllerRevalidates` |
| 4 | The controller creates no Job for a request without an approval, except for a kind in `live.autoApprove` | `TestControllerWaitsForApproval` |
| 5 | A request expires after `live.requestTTL`, and its status says so | `TestControllerExpiry` |
| 6 | The controller runs a request once, also after a restart | `TestControllerRunsOnce` |
| 7 | A pod without the annotation gives `Refused`, "pod is not opted in" | `TestControllerRefusesWithoutOptIn` |
| 8 | A pod whose UID differs from the approval gives `Refused` | `TestControllerPodUIDChanged` |
| 9 | The Job limits for each pod, node, and cluster hold. A request over a limit stays `Pending` | `TestControllerJobLimits` |
| 10 | The controller deletes finished requests after `live.keepRequests` | `TestControllerDeletesOldRequests` |
| 11 | The Job has `nodeName`, `hostPID`, `backoffLimit: 0`, a deadline, a TTL, no token, the `corectx` namespace, `RuntimeDefault` seccomp, no `privileged`, and the capabilities of its kind | `TestControllerJobSpec` |
| 12 | Each kind works in kind with only its capabilities, under `RuntimeDefault`, for C and for Go: gdb attach, gdb `gcore`, dlv attach, and perf | `make e2e-kind`: `capabilities` |
| 13 | A `ping` returns the node name and the process count | `make e2e-kind`: `ping` |
| 14 | The MCP server creates the request with all fields, waits, and returns the request name and the text for a person, with no command | `TestMCPCreatesRequest` |
| 15 | The MCP server refuses a new request when `live.maxOpenRequests` are open in the namespace | `TestMCPOpenRequestLimit` |
| 16 | In stdio mode, the request carries the user name of the kubeconfig | `TestStdioRequestIdentity` |
| 17 | The "live request" event holds the requester, the approver, the break-glass flag, the pod UID, the kind, and the result. A break-glass approval logs at level ERROR and adds an Event to the pod | `TestLiveRequestEvent` |
| 18 | Without `live.enabled`, or in HTTP mode without a token, the MCP server lists no live tools | `TestLiveToolsNeedToken` |
| 19 | `list_crashes` does not show `live/` | `TestListCrashesSkipsLive` |
| 20 | A live ID with a bad pattern or a path trick fails | `TestLiveIDChecked` |
| 21 | After a timeout, the tool returns the request name, and `get_live` returns the result later | `TestGetLiveAfterTimeout` |
| 22 | `list_live` lists live results, newest first | `TestListLive` |
| 23 | The chart installs the custom resource, the policy, the controller, and the RBAC only with `live.enabled`, and the node agent stays without `hostPID` | `helm template` check in `make lint` |
| 24 | The quickstart and `scripts/demo` allow the read-only tools by name, not `mcp__corectx` | check in `make lint` |
| 25 | Before each Job, the controller checks that the admission policy and its binding exist, and that the action of the binding is `Deny`. If not, it sets `Refused` with that reason | `TestControllerRefusesWithoutPolicy` |

Docs: `docs/configuration.md` (the `live.*` values, the annotation, and the two roles),
a quickstart section "Approve an inspection", and
troubleshooting.

### L1b: process statistics, and the choice of container and process

`process_stats(namespace, pod, container, process, seconds, full)` reads `/proc` once
each second, for 1 to 30 seconds (default 10). The card lists the processes of the
container, then shows for the chosen one: CPU percent (average and maximum), resident
memory (start, end, and maximum), threads, process states, and context switches. With
`full: true`, it also shows open files and I/O, and needs an approval. It reads `/proc`
only, so the process never stops.

| # | Acceptance criterion | Test |
| --- | --- | --- |
| 1 | The Job finds the processes from the container ID in `/proc/<pid>/cgroup` | `TestFindContainerPID` |
| 2 | The container choice follows the input, the annotation, or the only container. Else the error lists the names | `TestPickContainer` |
| 3 | The process choice follows the input, the only process, the one child of the oldest process, or the most CPU time. The card says why | `TestPickProcess` |
| 4 | With `shareProcessNamespace`, the choice never picks the pause container | `TestPickProcessSharedNamespace` |
| 5 | `process_stats` lists the processes and returns the statistics for 1 to 30 s. Other values fail | `TestProcessStats` |
| 6 | `get_thread`, `get_frame`, and `get_locals` on a kind without stacks give the errors in the table above | `TestLiveToolWrongKind` |
| 7 | `stats` without `full` runs with no capabilities and no approval. `stats` with `full: true` waits for an approval and gets its two capabilities | `TestProcessStatsFull` |
| 8 | The Job reads only the processes of the target container, never `cmdline` or `environ`, and the card shows only those | `TestStatsOnlyTargetProcesses` |

`process_stats` without `full` needs no approval, because it reads `/proc` only. The
controller still checks the annotation, and records the request.

Docs: a quickstart section "Inspect a running service", and the README tool list.

### L2: live stack snapshot

`snapshot_stacks(namespace, pod, container, process)` reads the stacks of all threads.
For C, the Job runs gdb with the lock commands of D2 and `thread apply all bt`, then
detaches. For Go, it runs
`dlv attach` with `goroutines -t 50`, then `exit` and `n` (see L2-3a below).

The card starts with `SNAPSHOT  stacks of <process> (<runtime>)`, then WHEN, POD, NODE,
and IMAGE. The thread groups use the M1 merge and rank. No thread is crashing. The card
shows the pause time.

| # | Acceptance criterion | Test |
| --- | --- | --- |
| 1 | For a C target, the card shows each stack with function, file, and line | `TestSnapshotStacksC` |
| 2 | For a Go target, the card groups the goroutines as in M1, with full source paths | `TestSnapshotStacksGo` |
| 3 | The target runs after the snapshot, for C and for Go | `TestSnapshotTargetSurvives` |
| 4 | The card shows the pause time | `TestSnapshotPauseTime` |
| 5 | At `live.maxPause`, the Job stops the debugger, and the target runs on | `TestSnapshotTimeout` |
| 6 | If the Job pod is killed while the debugger is attached, the target runs on, for gdb and for dlv | `TestSnapshotJobKilled` |
| 7 | The controller refuses when `live.maxPause` is more than half the liveness budget. With no liveness probe, only `live.maxPause` applies | `TestSnapshotProbeBudget` |
| 8 | A second stopping request for the pod within 60 s fails, and names the time left | `TestSnapshotCooldown` |
| 9 | A node runs one stopping request at a time | `TestSnapshotOnePerNode` |
| 10 | If the start time of the PID changes, the Job stops and reports an error | `TestSnapshotPIDReuse` |
| 11 | On a Go service with 1000 goroutines and a large binary, the pause stays under `live.maxPause` | `TestSnapshotPauseLargeTarget` |
| 12 | `get_thread` works with a snapshot ID | `TestGetThreadLive` |
| 13 | A stripped binary, such as busybox, gives addresses and the module name, and no error | `TestSnapshotStripped` |
| 14 | The copy skips a file whose device and inode differ from `/proc/<pid>/maps`, a file that is not regular, and a `(deleted)` mapping, and the card names each one. This holds on overlayfs in kind | `TestCopyMappedFileChecksInode` |
| 15 | For a C target, the card has the LOCKS line of D2, with the owners and the cycles (issue #49) | `TestSnapshotLocksC`, `TestLiveSnapshotLocks` |

Docs: the quickstart section, and the tool table in section 5.

L2 is three PRs:

| PR | Result | Criteria |
| --- | --- | --- |
| L2-1 | the safe copy of the mapped files, with `openat2` and the inode check | 14 |
| L2-2 | the pause rules of the controller: the liveness budget, the cooldown, one stopping request for each node | 7, 8, 9 |
| L2-3 | the snapshot Job and the tool: gdb and dlv, the time limit, the PID check, the card, `get_thread` | 1 to 6, 10 to 13 |

L2-3 is two PRs: L2-3a has criteria 1 to 4, 10, and 12, and L2-3b has the robustness
checks 5, 6, 11, and 13 with real targets in `make e2e-live`.

Issue #49 decided these points:

- The C snapshot sends the lock commands of D2 (`LockCommands` in `internal/analyse`)
  before `thread apply all bt 64`, and the card gets the LOCKS line of the crash card.
  The Go snapshot does not change.
- The lock commands add no pause that a measurement can see. `TestLiveSnapshotLocks`
  takes 7 snapshots with them and 7 without, on a C target with 11 threads in lock
  waits. On an Apple M4 in Docker Desktop 28.3.2 (arm64, 10 CPUs), with gdb 16.3, the
  medians of four runs were 104, 108, 106, and 95 ms without, and 104, 115, 100, and
  100 ms with. The range was 82 to 228 ms. The one value over 146 ms was the first
  snapshot of a run.
- An owner LWP that is not in the process gets the text of the crash card,
  `not in the core`.

L2-3b decided these points, from `make e2e-live`:

- At `live.maxPause`, the Job kills the debugger group, and the target runs on, for gdb
  and dlv, with a limit of 20 ms, shorter than the start of either debugger.
- A dead debugger can leave the target stopped. When the Job died at the first stop of
  the attach, dlv left the target in state `T` in 1 of 20 runs, and in 3 of 30 runs in a
  second check. gdb left none in 50 runs. The attach of dlv sends `SIGSTOP` thread by
  thread, and a debugger that dies before it takes the signal leaves it pending.
- So after every end of the debugger, the Job reads the state of the target. A target
  that ran before and is in `T` now gets `SIGCONT`, and the card or the error says so.
  A target that its owner stopped stays stopped. `stacks` and `core` get `CAP_KILL`, so the
  Job can resume a target with another user ID.
- Since 0.13.1, `stacks` and `core` also get `DAC_OVERRIDE` (issue #56). gdb opens
  `/proc/<pid>/mem` for read and write. For a target with another user ID, that open
  needs `DAC_OVERRIDE`. Without it, gdb reads no memory of the target, and the stack of
  a C target stops before `main`. dlv is not affected. `make e2e-live` runs a target with
  uid 1000 and a Job with only the capabilities of `stacks`. The kind checks run gdb on
  a target with uid 1000, with and without `DAC_OVERRIDE`, and read a stack from the core
  of `gcore`.
- The Job turns `SIGTERM` into a canceled context. Kubernetes sends `SIGTERM` first, when
  the pod is deleted and at `activeDeadlineSeconds`. The Job then kills the debugger group
  and resumes the target, before `SIGKILL`.
- A `SIGSTOP` that dlv leaves can arrive after the debugger ended, and after a first look
  at the target (issue #64). With one look, `SIGTERM` at the first stop left a dlv target
  in `T` 2 times in 120 runs of `TestLiveSnapshotJobStopped` (ten rounds each). So the
  Job watches the target for one second after the debugger, and sends `SIGCONT` each
  time it goes to `T`. With that, 120 of 120 runs passed, and in 97 rounds the Job
  resumed a target.
- With `SIGKILL` after the attach, `Pdeathsig` kills the debugger, and the kernel resumes
  the target. The test fails without `Pdeathsig`: the debugger stays attached, and the
  target stays in `t`.
- A risk remains: a `SIGKILL` with no grace time, during the attach of dlv, can leave the
  target stopped, and no process is left to resume it. Then `kill -CONT <pid>` on the node
  resumes it. The troubleshooting page says so.
- From the review of L2-3b: a stopping Job that failed with no termination message, or
  with exit code 137, died before it could check the target. The request then says that
  the process may be stopped, and names `kill -CONT`, so the agent can tell a person.
  An idea for later: the node agent runs on each node, and could resume a target when it
  sees that a stopping Job died.
- `settle` sends no signal when the PID has another start time. The note says that the
  PID may name another process.
- If the owner of a process stops it during the snapshot, the Job resumes it, because it
  ran before. That is rare, and the note says what happened.
- The whole debugger output is parsed before the limit of 10,000 threads. The memory
  limit of the Job, 1 GiB, bounds it.
- A Go service with 1,000 goroutines and a 5 MB binary: the snapshot took about 1.3 s
  in all, under `live.maxPause`, and `crash.json` had 537 KB. A snapshot keeps the first
  10,000 threads, about 5 MB, and the card names the limit.
- A stripped binary gives `?? (<module>+<offset>)` for each frame with no symbol: gdb
  keeps the address, and the Job finds the module in `/proc/<pid>/maps`. The check uses a
  stripped C program, not busybox, which the image does not have. A stripped Go binary is
  not checked: dlv needs its debug information.

L2-3a decided these points:

- The card header is `SNAPSHOT stacks of <process> (<runtime>)`, then WHEN, POD, NODE,
  `PAUSE <n> ms`, WHY, and one `SKIPPED` line for each file that the copy left out. It
  shares the thread groups with the crash card, and has no WHERE line.
- The pause time is the run time of the debugger, from start to exit. It includes the
  start of gdb or dlv, so it is an upper bound of the time that the process stood still.
- gdb gets `/proc/<pid>/exe` as the executable and the copy as the sysroot. dlv gets
  `/proc/<pid>/exe`. The Job runs the debugger in an empty folder, in its own process
  group, with `Pdeathsig: SIGKILL` from a locked OS thread, and kills the group at
  `live.maxPause`.
- dlv gets `exit`, then `n`: `quit -c` fails on `dlv attach`, and at the end of its input
  dlv asks whether to kill the process, with yes as the default.
- Every text of the debugger output that reaches the card or `crash.json` passes
  through `CleanName`.
- The Job of `stacks` and `core` gets an `emptyDir` at `/tmp` with a `sizeLimit` of 3 GiB,
  an `ephemeral-storage` limit of 3 GiB, a memory limit of 1 GiB, and `HOME=/tmp`.
- `make e2e-live` runs Go tests with the tag `live` in a privileged container from the
  corectx image. They build a C and a Go target, attach the real debuggers, and check the
  card, the full source paths, and that the target runs on. CI runs it.
- In kind, `snapshot_stacks` of `spin`, approved by another user, paused the process for
  482 ms, with the two capabilities of `stacks` under `RuntimeDefault`.
- From the review of L2-3a: dlv is pinned in the `Dockerfile`, because the safety of a Go
  target depends on its exit prompt. `TestLiveSnapshotGo` fails if the target does not
  run after the snapshot, so the version goes up only with a green `make e2e-live`.
- The start time from the choice of the process counts. The Job checks it at the start,
  directly before the attach, and at the end. A PID can still change between the last
  read and the attach. Only a pidfd closes that gap.
- After a time limit, the error states the state of the target from `/proc`. A stopped
  target is named, with `kill -CONT <pid>`. ptrace(2) calls the resume of a tracee whose
  tracer dies buggy, so the text is a checked fact, not a promise.
- gdb gets `thread apply all bt 64`, and dlv `goroutines -t 50`. Each function name and
  path is cut to 300 characters.
- The Jobs set small requests (64 MiB of memory, and 100 MiB of disk for `stacks`), and
  keep the limits, so the kubelet of a full node admits them.
- For L2-3b: the test for a killed Job (criterion 6) must fail without `Pdeathsig`. No
  test in L2-3a covers that flag.
- For L2-3b: a limit on the number of threads in `crash.json`. The time limit already
  bounds the output, and a cap changes the merge of equal stacks on the card, so L2-3b
  measures it with the target of 1,000 goroutines (criterion 11) first.

L2-2 decided these points:

- The stopping kinds are `stacks` and `core`. The rules apply to them only, after the
  choice of the container, because the liveness probe belongs to that container.
- The liveness budget uses the defaults of Kubernetes for a field that is not set:
  `failureThreshold` 3, `periodSeconds` 10, `timeoutSeconds` 1.
- A request over the budget, or in the cooldown, gets `Refused` with the numbers. A
  request that waits for another stopping Job on its node stays `Pending`, like the other
  Job limits.
- The cooldown counts stopping requests that ran: `Done` and `Failed`, not `Refused`.
- A Job of a stopping kind has the label `corectx.dev/stops: "true"`, so the controller
  can count them on each node.
- The tests let the controller run `stacks` for themselves. L2-3 adds the Job, and the
  kind becomes available then.
- From the review of L2-2: a stopping kind gets `Refused` while the chosen container is
  still starting (`started: false`). The liveness probe is off until the startup probe
  passes, so the budget does not show how close a restart is.
- A request that waited for a stopping Job on the same pod gets `Refused` by the
  cooldown when that Job ends. The message says when to try again, so it stays so.
- `core` got the rule of `live.maxPause` until L3, because it stops the process. L3
  replaced it with the estimate from the memory size, as "Pause limits" says.
- The controller rule helps only if the Job keeps the limit. L2-3 passes `live.maxPause`
  to the Job, and the Job stops the debugger at that time.

L2-1 decided these points:

- `ParseMaps` returns each file of `/proc/<pid>/maps` once. A path can hold spaces, so it
  is the rest of the line after the inode.
- `CopyMapped` puts each copy at its path in the container, inside the output folder,
  for any path in `maps`. The card of L2-3 names each skipped file and the reason.
- `corectx inspect copy <pid> <dir>` runs the copy. `make e2e-kind` runs it on `spin` with
  the capabilities of `stacks`: on overlayfs it copied the executable and libc, and
  skipped nothing. perf then named `hot_inner` with the copy as its symbol folder.
- The test for the copy runs on Linux only: in CI, and on macOS in Docker as user
  `nobody`, so that root does not hide a missing permission.
- From the review of L2-1: the copy takes only files with an executable mapping, so a
  mapped database or key file never reaches S3. It has limits for one file (1 GiB), for
  all files (2 GiB), and for the number of files (512). It opens each file with `O_PATH`
  first, and opens only the checked regular file for reading.
- For L2-3: the paths and the skip reasons are text from the target, so the card cleans
  them like process names. The snapshot Job gets an `emptyDir` with a `sizeLimit` and an
  `ephemeral-storage` limit, as a second line after the limits of the copy.

### L3: core snapshot

`snapshot_core(namespace, pod, container, process)` writes a core of the running
process with `gdb -batch -ex "gcore <file>"`, for C and for Go. It does not use the
`gcore` script, so that a kill reaches gdb. The Job uploads it like a crash, so
`get_frame` and `get_locals` work on it.

- The chart value `live.allowCore` (default `false`) turns this tool on, apart from the
  other live tools.
- The `core` kind needs `live.bucket`. Only in live-bucket mode does the controller delete
  a live result after `live.keepCores`, and decision 2 says that a live core goes after
  24 hours. Without a live bucket, nothing would delete it. So the controller refuses a
  `core` request with no live bucket: the request gets `Refused`, with the message
  `the core kind needs live.bucket, so that the controller deletes the core after
  live.keepCores`. The MCP server lists `snapshot_core` only with `live.allowCore` and
  `CORECTX_LIVE_BUCKET`. The chart fails when `live.allowCore` is set and `live.bucket`
  is not.
- Without `live.allowCore`, the controller also refuses a `core` request, with the
  message `the core kind needs live.allowCore, and this cluster has it off`. So
  `allowCore: false` means no cores in the cluster, also for a request made with
  `kubectl` (issue #73, option a).
- The controller checks the rules in this order, all before the approval step: the live
  bucket, `live.allowCore`, then the kinds that the version can run. So nobody approves
  a request that cannot run.
- Stage A has `live.CorePID`: it writes the core with `gdb gcore` to `<dir>/core`, and
  the mapped files to `<dir>/root`, the layout of a crash. It has the guards of a stack
  snapshot, in one shared function. The Job command `corectx inspect core` calls it, and
  `make e2e-kind` runs a real Job.
- Step 4 of the last stage adds `corectx inspect core`. It reads the limits from the
  Job environment, dumps the core, uploads it as data extents, and deletes it, also after
  a failed upload. The core goes up before `card.md` and `meta.json`, so a result with
  `meta.json` always has its whole core. A liveness budget that is not a duration
  refuses the dump.
- Step 5a gives a core result the files of a crash: `core`, `binary`, `root/`,
  `crash.json`, `card.md`, and `meta.json`. `binary` is a link to the copy of the
  executable in `root/`, the copy that passed the device and inode check. The Job
  analyses the core with gdb or dlv for `crash.json`, as the node agent does. If the
  analysis fails, the core still goes up, with no `crash.json`. Then the Job deletes
  `core`, `binary`, and `root/`, also after a failed upload or dump.
- The dump, the analysis, and the upload share the Job deadline of 300 s. With the
  defaults, the data is at most 2 GiB, so the estimate is at most 16 s, and gdb stops by
  32 s. A much lower `live.dumpRate` moves the gdb limit toward its cap of 270 s, and
  leaves less time for the analysis and the upload.
- Stage B checks the size before the dump. `live.maxCoreSize` (default 2 GiB) limits
  the data of the core: the resident size plus swap, not VmSize. The Job refuses when
  that size is over the limit, and the error names both numbers. A Go process reserves a
  large address range, so its file length is far above its data. Since issue #91, the
  upload and the MCP cache hold only the data, so the file length has no limit.
- A live run of a Go target gave a file length of 1262 MiB and 65 MiB on disk. The
  pause was 268 ms. VmSize tracks the file length. The pause tracks the resident size,
  not VmSize.
- The free-space check uses the resident size plus swap, not the file length. The Job
  refuses when the free space of the output folder is less than twice that disk
  estimate. The error names both numbers. The check runs immediately before the dump.
- The scratch folder of a core Job is `live.maxCoreSize` plus the per-file copy limit
  (1 GiB) plus 512 MiB. With the defaults, that is 3.5 GiB. The core file is deleted
  after the upload, also after a failed upload, and after a failed dump. The Job
  command passes `live.maxCoreSize` into the size test.
- Stage C estimates the pause before the dump. The estimate is the resident size plus
  swap, divided by `live.dumpRate` (default 128 MiB each second). The dump time tracks
  that size, not VmSize. The Job refuses when twice the estimate plus 1 s, the time at
  which gdb is killed, is over the liveness budget. So the kill can never pass the
  budget. The error names the estimate, that kill limit, and the budget.
- With no liveness probe, the estimate refuses nothing. The Job still kills gdb at
  twice the estimate plus 1 s, and never later than 270 seconds. The 1 s covers the
  start and the detach of gdb, 70 to 170 ms in the measurement below. Without it, a core
  of a small Go pod in kind failed: its estimate was 12 ms, and gdb was killed at 25 ms. That is 30 s under the core Job
  deadline of 300 seconds, so the Job can still delete the core and report.
  `CoreDumpLimit` returns that limit, and `CorePID` passes it to `RunDebugger`.
- The controller has no hostPID, so it cannot read the target size. It does not apply
  `live.maxPause` to core. It passes the rate and the budget to the Job. A failed
  container choice is not a budget of 0. The controller refuses that Job. The Job
  command passes the rate, the budget, and the kill limit into the dump.
- Stage D drops a cached live core after `live.keepCores`. The drop runs at start and
  on a timer, and also on fetch. The age is the creation time in the ID, the same rule
  as the controller. A crash folder stays, and an old live ID is not downloaded again.
  A `keepCores` of 0 drops nothing. The chart passes the same value to the MCP server,
  and a delete error is logged with the ID.
- Issue #69: the chart and the controller refuse a `live.keepCores` shorter than the
  longest Job deadline plus the shortest prune gap. The floor is computed from
  `deadline` and that gap. The chart number is compared with that result.
- Before the dump, the Job reads the resident size plus swap of the target. It refuses
  when that size is over `live.maxCoreSize` (default 2 GiB), when the free space is
  less than twice that size, or when the pause estimate is over the liveness rule above.
- L3 needs M4 redaction (R1 and R2), because `get_locals` on a live core shows current
  values of a healthy service. Redaction protects only what the MCP server returns. The
  decisions below settle the storage of live cores: who can read `live/` cores, how long
  they stay, and whether they are encrypted.
- gdb opens `/proc/<pid>/mem` for read and write. Without `DAC_OVERRIDE`, it cannot open
  it for a target with another user ID. The measurement below shows that gdb 16 then
  reads no memory, so the core is empty. It does not fall back to slower ptrace reads.

The five decisions below are decided (see "Decisions"). Each one keeps its options, its
recommendation, and the evidence.

#### Decisions

Ben decided these on 10 December 2026: 1b, 2c with 24 hours, 3a, 4b, and 5a. The
options and the reasons stay below, for the record.

The diagram shows the path of a live core with decisions 1 to 3.

```mermaid
flowchart LR
  J[core Job] -- write-only key --> B[(live bucket)]
  B -- read key --> M[MCP server and its cache]
  M -- strict redaction R2 --> A[agent]
  C[controller] -- delete key, after live.keepCores --> B
  L[lifecycle rule, where the store has one] -. backstop .-> B
```

Today one Secret, `s3.existingSecret`, holds the only S3 keys. The node agent, the MCP
server, and every inspection Job use it, with one bucket, `s3.bucket`. The node agent and
the Job call `MakeBucket` with no options when the bucket is missing. The chart sets no
bucket rule, and the Terraform module has only the Helm provider, so neither can set a
lifecycle rule (a bucket rule that deletes old objects), an encryption setting, or a key
policy. `docs/configuration.md` tells the operator to add a lifecycle rule on `live/`.

1. Who can read live cores.

   | Option | What it means | Cost |
   | --- | --- | --- |
   | a. As today | One bucket and one key. The node agent, the MCP server, each Job, and each stdio user read every live core | none |
   | b. A separate bucket with its own keys | A new value `live.bucket`, and a new Secret `live.s3.existingSecret`. The Jobs get a key that can only write. The MCP server gets a key that can read. The node agent gets no key for it | the operator makes one more bucket and two more keys. A key that can only write cannot check for the bucket, so the Job stops its `MakeBucket` call for live results |
   | c. The same bucket, with a policy on `live/` | Keys whose policy allows `live/*` only | the policy language differs for each store. The operator writes and tests it |
   | d. The operator only | The MCP server cannot read live cores | `get_frame` and `get_locals` do not work on a live core, which is the purpose of L3 |

   Recommendation: b. A bucket is the unit that every S3 store can give its own keys.
   Lifecycle rules and default encryption are bucket settings in AWS S3 and MinIO, so
   decisions 2 and 3 apply to live cores only. A Job with a write-only key cannot read
   crash cores or other live cores. In stdio mode the developer's own keys decide, as for
   redaction (M4), and the docs say so.

   Decided: b.

   It ships in three PRs: the Jobs write with the write key, then the MCP server reads
   with the read key and the chart gets `live.bucket` and `live.s3.existingSecret`, then
   the controller deletes with the delete key.

   On an upgrade, nothing changes without `live.bucket`. With it, each new result goes to
   the live bucket. A Job that started before the upgrade still writes to the crash
   bucket. The old results under `live/` in the crash bucket stay there:

   - `list_live` and `get_live` no longer show them, because the MCP server reads
     `live/` from the live bucket only,
   - the controller does not delete them, because its delete key has rights in the
     live bucket only,
   - each holder of the crash key, such as the node agent, can still read them.

   So the operator deletes them after the switch, for example with
   `aws s3 rm s3://<crash bucket>/live/ --recursive`, or lets the lifecycle rule on
   `live/` remove them.

2. How long live cores stay.

   | Option | What it means | Limits |
   | --- | --- | --- |
   | a. A lifecycle rule only | The operator adds an expiry rule, in days | the shortest time is one day, and AWS S3 deletes some time after the expiry. The docs of the demo store, Versity Gateway, list the lifecycle calls as not implemented. MinIO has rules (`mc ilm rule add --expire-days`). The chart and Terraform cannot set it |
   | b. A time limit in the controller | A new value `live.keepCores`. The controller deletes `live/<id>/` after it, as it deletes old requests after `live.keepRequests` | the controller needs a key that can list and delete in the live bucket. Today it has no S3 key. While the controller is down, nothing is deleted |
   | c. Both | b first, a as a backstop | both costs |

   Recommendation: c, with `live.keepCores` at 24 hours by default, the same as
   `live.keepRequests`. A live core holds current secrets, so hours matter, and only b
   works on every store, also in the demo. The rule of a catches the cores that a
   controller outage leaves. The MCP download cache keeps the same limit. Stage D drops a live core after that
   time. Over HTTP it is an `emptyDir` until the pod restarts. In stdio mode it is the
   user's cache folder on the laptop.

   Decided: c, with `live.keepCores` at 24 hours by default.

3. Whether live cores are encrypted at rest, and how.

   | Option | What it means | Cost |
   | --- | --- | --- |
   | a. The store's own encryption | AWS S3 encrypts each new object with SSE-S3 (server-side encryption with keys that S3 manages) since 5 January 2023, at no cost, and it cannot be turned off. MinIO encrypts only with a KMS (key management service) through KES. The docs of Versity Gateway list the bucket encryption calls as not implemented | none for corectx. It protects the disks, not the data against a holder of the S3 keys |
   | b. SSE-KMS | The Job sends a KMS key ID with each upload. minio-go has `encrypt.NewSSEKMS` | a read also needs the right to decrypt with that key, and the KMS logs each use. KMS requests cost money. The store must support it |
   | c. SSE-C | The Job sends its own key with each upload | the key sits in a Secret next to the S3 keys, so it adds little. AWS S3 needs HTTPS for it |
   | d. Client-side encryption | The Job encrypts the core with a public key before the upload. The MCP server holds the private key | new code and a new key to manage. Works on every store. It runs after the dump, so the pause stays the same |

   Recommendation: a for L3, and a note in the docs that encryption at rest is the
   operator's part. The real risk is a holder of the keys, and decision 1 handles that.
   b and d protect against a stolen S3 key, but the MCP server must decrypt each core to
   use it. Add b or d in a later stage if a user asks for it.

   Decided: a.

4. The capabilities of the `core` Job.

   | Option | What it means | Measured result |
   | --- | --- | --- |
   | a. `DAC_READ_SEARCH`, `SYS_PTRACE`, `KILL` (today's plan) | no change | the core of a target with another user ID holds none of its memory. gdb prints "Memory read failed" and writes zeros |
   | b. a and `DAC_OVERRIDE` | one more capability for `core` | full cores. gdb took 1.7 to 2.2 s for 1 GiB |
   | c. gdb runs with the user and group ID of the target | the Job reads the IDs in `/proc/<pid>/status` and starts gdb with them | full cores with no capability for a target with uid 1000. gdb with no capability cannot attach to a root target with Docker's default capabilities, so gdb also needs `SYS_PTRACE`, and the Job needs `SETUID`, `SETGID`, and ambient capabilities. More code. It trades one capability for three, so it loses to b |
   | d. `dlv dump` for Go targets | dlv attaches and writes the core itself | a full core of a Go target with the capabilities of a. C targets still need b or c |
   | e. Only targets that run as root | refuse a target whose user ID is not 0 | full cores. Every target that runs as another user fails |

   Recommendation: b. It is one line in `capabilities`, and the measurement shows that a
   gives an empty core. A Job with `hostPID` and `SYS_PTRACE` is as strong as root on its
   node already (see "The controller"). `DAC_OVERRIDE` adds the right to write files
   past their modes. The Job keeps `readOnlyRootFilesystem`.

   Decided: b. 0.13.1 already gives `core` `DAC_OVERRIDE` (#57).

   For the estimate in "Pause limits", the recommendation is a dump rate of 128 MiB each
   second, in a new chart value `live.dumpRate`, so that an operator can correct it
   without a new release. The slowest full dump took 7.9 s for 1 GiB, about 130 MiB each second. With
   the default liveness budget of 21 s, the Job allows an estimate of up to 10 s, about
   1.25 GiB of resident size plus swap. With `failureThreshold: 1`, the budget is 1 s,
   and the Job refuses every core, because gdb needs about 1 s on its own.

5. The same limit in `snapshot_stacks` (L2), a finding of this measurement. With the
   capabilities of `stacks`, gdb on a C target with uid 1000 showed `hot_inner` and
   `hot_loop` but not `main`. With `DAC_OVERRIDE`, it showed all three. dlv showed full
   stacks of a Go target in both cases. The kind checks run their targets as root, so they did not see it. The kind
   check "gdb gcore, C (core)" tests only that the core file is not empty, and an empty
   core of zeros passes it.

   | Option | What it means |
   | --- | --- |
   | a. Add `DAC_OVERRIDE` to `stacks` too | one PR before L3, with a target with uid 1000 in `make e2e-live` |
   | b. Keep it | the card of a C target with another user ID has short stacks, and says so |

   Recommendation: a, for the same reason as 4b. The kind check of `gcore` must also
   test the memory in the core, not only its size.

   Decided: a, as its own PR for a 0.13.1 release, before L3 (issue #56).

#### The core file on the node

gdb writes the core to a file, and the Job uploads the file after the dump. Today a Job
that copies files has a scratch folder `/tmp`: an `emptyDir` on the node disk, with a
size limit of 3 GiB, and an ephemeral storage limit of 3 GiB. A finished Job stays for
3600 s (`ttlSecondsAfterFinished`), and its pod and `emptyDir` stay with it.

- The core goes to the `emptyDir` on disk, not in memory (`medium: Memory`). A memory
  `emptyDir` counts against the memory limit of the Job, 1 GiB, so a 2 GiB core cannot
  fit.
- The scratch size of `core`, the `emptyDir` size limit and the ephemeral storage limit,
  is `live.maxCoreSize` plus the copy limit of the mapped files (1 GiB), plus 512 MiB.
  With the defaults, that is 3.5 GiB, not the 3 GiB of the other kinds. So the largest
  core always fits in the scratch folder.
- The size limit and the free space of the node disk are two separate checks. The
  kubelet evicts the pod when `/tmp` passes its size limit, and `statfs` of `/tmp` shows
  the free space of the node disk under it. Before the dump, the Job refuses when the
  resident size plus swap is over `live.maxCoreSize`, or when the free space is less than
  twice that size (see the start of this section). Both must pass, so the stricter one wins.
  The kubelet counts the sparse core by its data, so the scratch size covers it.
  The card names the numbers.
- The Job deletes the core file after the upload, and also after a failed upload.
- A Job that the deadline or a person kills cannot delete the file. So a `core` Job gets
  a `ttlSecondsAfterFinished` of 60 s, and the controller deletes a failed `core` Job at
  once, after it writes the result into the request. Done in step 5b. The controller
  Role has `delete` on Jobs for this. Until then, the core holds the secrets of the
  target on the node disk, as a crash core does in the node folder before its upload.

#### The upload of a sparse core (issue #91)

`gcore` writes pages that the target never touched as holes, so the core is a sparse
file (a file whose length is larger than its data on disk). A Go process reserves a
large address range. Its core can have a length of 1.3 GiB and 65 MiB of data. S3 has
no holes, so an upload of the file sends the full length. The MCP server then downloads the full
length and writes it to its cache.

Options:

| Option | Upload | MCP download |
| --- | --- | --- |
| a. As today | the whole file | `FGetObject`, the whole length on disk |
| b. gzip, standard library, `BestSpeed` | the file through gzip | gunzip, and skip blocks of zeros |
| c. zstd, `klauspost/compress`, `SpeedFastest` | the file through zstd | unzstd, and skip blocks of zeros |
| d. Data extents | each data range from `SEEK_DATA` and `SEEK_HOLE`, as offset, length, and bytes, then the file length | seek to each offset, write, then set the length |

`klauspost/compress` is in the module graph already, through `minio-go`. Option d needs
only `golang.org/x/sys/unix`, which corectx uses already.

Measurement: `TestLiveUploadSparseCore`, 3 runs of each option on each target. The
target is a Go program that holds 64 MiB. Each core goes to a Versity Gateway 1.11.0
store on the same Docker network, and comes back. After each round trip, the core is
equal byte for byte. Docker Desktop 28.3.2, arm64 VM with 10 CPUs and 8 GiB, gdb 16.3,
Go 1.27.5. The table gives the median, and the range in brackets.

Heap of random bytes, the worst case for compression. The core has a length of
1293.5 MiB and 65.0 MiB on disk:

| Option | Object | Upload | Download | MCP cache on disk |
| --- | --- | --- | --- | --- |
| a | 1293.5 MiB | 3.66 s (3.32 to 5.02) | 2.00 s (1.68 to 2.41) | 1293.5 MiB |
| b | 65.3 MiB | 1.31 s (1.13 to 1.64) | 0.35 s (0.35 to 0.38) | 67.1 MiB |
| c | 64.3 MiB | 0.83 s (0.74 to 1.21) | 0.32 s (0.32 to 0.38) | 67.1 MiB |
| d | 65.0 MiB | 0.28 s (0.25 to 0.38) | 0.05 s (0.04 to 0.05) | 65.0 MiB |

Heap of ones, the best case for compression. The core has a length of 1261.8 MiB and
65.0 MiB on disk. The objects are 1261.8 MiB (a), 1.3 MiB (b), 0.3 MiB (c), and
65.0 MiB (d). The order of the times is the same as above.

What the numbers show:

- Option a moves 20 times the data. Each other option moves about the disk size, or
  less when the heap compresses.
- Options b and c read the whole length, holes included, so their CPU time grows with
  the address range of the target. Option d reads only the data. It is the fastest in
  each run, for both heaps.
- Compression helps only when the memory compresses. Random bytes do not, and an
  encrypted or compressed payload in a heap acts the same.
- The store and the Job are on one machine, so the times are a lower bound. On a real
  network, the object size counts more.

Recommendation: d. It sends the data of the core and nothing else, and its time follows
the data, not the length. It adds about 70 lines and no dependency. The cost: the object
is not a plain core, so only corectx can read it. The MCP server already fetches every
core through corectx.

What d does not give: d does not compress. For a target with 1.5 GiB of data, d sends
1.5 GiB. This measurement does not show how well a normal heap compresses. zstd over
the data of each extent is a possible later step, and the format version leaves room
for it.

The format of the stream:

- A header of 16 bytes: the ASCII text `CTXEXTNT`, then the format version as a
  little-endian 32-bit number (1), then 4 bytes of zero.
- For each data extent, in file order: the offset and the length, each a little-endian
  64-bit number, then the bytes.
- An end record: the file length, then a length of 0.
- `meta.json` names the format, as `"coreFormat": "extents/1"`.

With d, the MCP server reads an object that a Job wrote, so it checks the stream before
it keeps a byte. It refuses the stream in each of these cases:

- The header has another magic text, another version, or reserved bytes that are not
  zero. An object without the header is not read as a plain core.
- `meta.json` names another format.
- An offset is lower than the end of the extent before it, so the offsets do not go
  up, or two extents overlap.
- An extent ends after the file length.
- The file length differs from `coreLength` in `meta.json`, or is over 1 TiB.
- The sum of the extent lengths is over `live.maxCoreSize`.
- The stream has more than 1,048,576 (2^20) extents. The Job refuses to upload more.
  On amd64 with gdb 15.1 and ext4, a core of `hold`, the Go target of criterion 22, has
  84 extents: 65 MiB of data in a length of 3310 MiB. The limit of 2^20 leaves a wide margin.
- The stream does not end exactly after the end record: bytes follow it, or a read
  stops early.

The server writes the core into the temporary folder of the fetch. It renames the folder
only after all checks pass, as it does for a crash today. If a check fails, the fetch
fails, and the temporary folder is deleted. The other files of a live result, such as
`binary` and `root/*`, have one more limit of `live.maxCoreSize` together (issue #99).

With d, the length of the core costs no upload, no bucket space, and no cache space. So
the last stage changes `live.maxCoreSize` to limit the resident size plus swap, not
VmSize. A Go service with a large address range then needs no higher limit. These
change in the same PR (done in step 3 of the last stage):

- `deploy/helm/corectx/values.yaml`: the comment of `live.maxCoreSize`.
- `deploy/terraform/variables.tf`: the description of `live_max_core_size`.
- `docs/configuration.md`: the rows of `live.maxCoreSize` and
  `CORECTX_LIVE_MAX_CORE_SIZE`.
- `coreLimits`: the size test and its error text name the resident size plus swap.
- The scratch size of a core Job, from `coreScratch`, after the kubelet check below.
- The chart passes `CORECTX_LIVE_MAX_CORE_SIZE` to the MCP server too, for the limit on
  the extent data.
- This design: the stage B notes, "The core file on the node", and criterion 3.

The first step of the last stage is a check of the scratch folder, before any other
code. If the kubelet counts the `emptyDir` by the file length, not by its data, a Go
core evicts its own Job. Done: in kind with Kubernetes 1.37.0, the kubelet counts the
data. A file with a length of 2 GiB and 8 MiB of data stays in a scratch folder of
64 MiB, and 96 MiB of data in the same folder is evicted. `make e2e-kind` checks both.

Also done in the last stage:

- The measurement test keeps only options a and d. `klauspost/compress` goes back to
  `// indirect` in `go.mod`.
- Criterion 22 gets a test that runs in `make e2e-kind`, with a real store.

Decided: d, data extents (issue #91).

#### Unfinished uploads

Criterion 9 streams the core to S3, so the Job uses a multipart upload (an upload in
parts, which S3 joins at the end). An upload has no expiry. Until a client completes or
stops it, its parts stay in the bucket. If the Job is killed during the upload, the
parts stay. They hold memory of the target, a normal list of objects does not show
them, and a delete of `live/<id>/` does not remove them.

- The controller lists the unfinished uploads under `live/`, and stops each one that is
  older than `live.keepCores`, when it deletes old live results.
- The lifecycle backstop of decision 2 also has an `AbortIncompleteMultipartUpload`
  rule, where the store has one. `docs/configuration.md` gives both rules.
- AWS S3 has a call that reads a part of an unfinished upload: `GetPart`, for uploads
  that start after 29 November 2026. It needs `s3:GetObject` and also
  `s3:GetIncompleteUpload` (see the `GetPart` page of the S3 API reference). The read
  key of the MCP server has `s3:GetObject`, so it must not get `s3:GetIncompleteUpload`.
  It also gets neither `s3:ListBucketMultipartUploads` nor `s3:ListMultipartUploadParts`,
  so it cannot find unfinished uploads. Other stores can lack `GetPart`. Criterion 18
  checks the demo store.

#### The rights of each key

These are the S3 actions of decision 1, with the names of AWS S3 policies. The AWS docs
say that `s3:PutObject` alone allows a multipart upload: create, upload a part, and
complete. A store can need more, so a test against the store proves each key.

| Key | Holder | Actions | On |
| --- | --- | --- | --- |
| write | each `core`, `stacks`, `stats`, `profile`, and `ping` Job | `s3:PutObject`, `s3:AbortMultipartUpload` (to stop its own upload after an error) | `live/*` |
| read | the MCP server | `s3:GetObject` on `live/*`, `s3:ListBucket` with the prefix `live/` (for `list_live`) | the live bucket |
| delete | the controller | `s3:ListBucket` with the prefix `live/`, `s3:DeleteObject`, `s3:ListBucketMultipartUploads`, `s3:AbortMultipartUpload` | the live bucket |

Each of the three keys also gets `s3:GetBucketLocation` on the bucket, so that minio-go
can find the region of the bucket on AWS S3.

The node agent gets none of them. It keeps the key of `s3.existingSecret`, which it
shares with the MCP server for crashes, and that key has no rights on the live bucket.
On the demo store, it is the user `corectx-agent` with the role `user`. The admin API
makes it the owner of the crash bucket, so it has all rights there and none on other
buckets. No key gets `s3:GetIncompleteUpload`,
`s3:ListMultipartUploadParts`, or bucket settings.

`deploy/live-bucket-policy.json` is this table as a bucket policy, with the placeholders
`${BUCKET}`, `${JOB_KEY}`, `${MCP_KEY}`, and `${CONTROLLER_KEY}`. On the demo store, a
principal is the access key ID, and each user must have the role `user`. With the role
`admin`, the job user reads, lists, and writes the crash bucket. On AWS S3, a principal
is the ARN of an IAM user or role, and that user or role must have no identity policy
that gives more S3 rights. A bucket policy only adds rights.

`make e2e-kind` checks the policy on the demo store, pinned to Versity Gateway v1.11.0.
`make lint` refuses a `latest` tag there. Each live key must also fail to read or list
the crash bucket, and to use a file outside `live/`. There:

- an `s3:prefix` condition is refused on `s3:ListBucketMultipartUploads`, so that right
  has its own statement, with no condition,
- `GetPart` does not exist. A request for it returns the list of parts, and for the
  read key `AccessDenied`,
- `s3:GetIncompleteUpload` is an unknown action, and a policy with it is refused,
- the write key needs `s3:AbortMultipartUpload` to stop its own upload.

All Job kinds share the write key. So a Job of one request can overwrite the result of
another request under `live/<other id>/`. A Job is as strong as root on its node
already, so this adds little. "Risks" lists it.

#### Measurements

These measure decision 4. Docker Desktop is not a real node: the VM, its disk, and its
page cache differ from a node. So use the numbers as a lower bound and a guide, and
check criterion 15 on a real node.

- Hardware: Apple M4 Mac, 16 GiB, macOS 26.4.1, Docker Desktop 4.43.2 (Engine 28.3.2), VM
  with 10 CPUs and 7.7 GiB, Linux 6.10.14-linuxkit, arm64.
- Software: the corectx image (Debian 13.8), gdb 16.3 (Debian 16.3-1), dlv 1.27.2, Go
  1.27.5.
- Target: a C program that allocates a heap of the given size, writes a pattern to each
  byte, then sleeps 1 ms in a loop. It prints each stop longer than 5 ms. It runs as
  uid 1000 under `--init`, unless the table says root.
- Inspector: a second container with `--pid=container:<target>` and the capabilities in
  the table. It runs `gdb -batch -nx -iex "set auto-load off" -iex "set sysroot
  /tmp/empty" -ex "gcore /tmp/core" /proc/<pid>/exe -p <pid>` and times it.
- "Heap in core" counts the bytes in the core that are not zero. A full 1 GiB core has
  about 1,069,575,800. An empty one has about 10,400. A read of the heap address in
  each core showed the pattern, or zeros.
- "gdb time" includes the start of gdb. "Longest stop" is the longest gap that the
  target saw, and 0 means under 5 ms. Three runs each.

| Size | Capabilities of the inspector | Heap in core | gdb time, ms | Longest stop, ms |
| --- | --- | --- | --- | --- |
| 256 MiB | `DAC_READ_SEARCH`, `SYS_PTRACE`, `KILL` | no | 95, 75, 104 | 18, 11, 9 |
| 256 MiB | the same and `DAC_OVERRIDE` | yes | 478, 348, 237 | 373, 236, 168 |
| 256 MiB | `SYS_PTRACE` only | no | 70, 162, 125 | 7, 19, 32 |
| 256 MiB | Docker defaults (no `SYS_PTRACE`) | attach fails: "ptrace: Operation not permitted." | 99, 94, 77 | 0, 0, 0 |
| 256 MiB | Docker defaults and `SYS_PTRACE` | yes | 328, 427, 349 | 241, 334, 236 |
| 256 MiB | none, as uid 1000 | yes | 296, 260, 314 | 210, 194, 207 |
| 256 MiB, root target | `DAC_READ_SEARCH`, `SYS_PTRACE`, `KILL` | yes | 2170, 473, 199 | 2023, 326, 102 |
| 1 GiB | `DAC_READ_SEARCH`, `SYS_PTRACE`, `KILL` | no | 311, 106, 127 | 45, 26, 33 |
| 1 GiB | the same and `DAC_OVERRIDE` | yes | 2198, 1657, 1782 | 2100, 1486, 1643 |
| 1 GiB | `SYS_PTRACE` only | no | 159, 112, 83 | 37, 22, 16 |
| 1 GiB | Docker defaults (no `SYS_PTRACE`) | attach fails | 60, 65, 60 | 0, 5, 0 |
| 1 GiB | Docker defaults and `SYS_PTRACE` | yes | 1945, 1423, 1759 | 1834, 1321, 1645 |
| 1 GiB | none, as uid 1000 | yes | 1811, 2045, 2857 | 1652, 1895, 2580 |
| 1 GiB, root target | `DAC_READ_SEARCH`, `SYS_PTRACE`, `KILL` | yes | 7875, 1793, 2047 | 7747, 1658, 1925 |
| 2 GiB | `DAC_READ_SEARCH`, `SYS_PTRACE`, `KILL` | no | 306, 375, 183 | 65, 82, 52 |
| 2 GiB | the same and `DAC_OVERRIDE` | yes | 6043, 2509, 2154 | 5933, 2410, 2063 |
| 256 MiB, Go, `dlv dump` | `DAC_READ_SEARCH`, `SYS_PTRACE`, `KILL` | yes | 831, 554, 496 | 755, 484, 408 |

What the numbers show:

- Without `DAC_OVERRIDE`, gdb attaches and stops the target, but reads no memory of a
  target with another user ID. The core has the right size and holds zeros. There is no
  slow path to measure.
- A full dump stops the target for about 0.1 to 0.4 s for 256 MiB, 1.3 to 2.6 s for
  1 GiB, and 2.1 to 2.4 s for 2 GiB on a warm target.
- The first full dump of each target was the slowest run of its group, in all five
  groups where it came first: up to 7.7 s for 1 GiB. The estimate uses that worst case.
- gdb takes about 70 to 170 ms more than the stop, for its start and its detach.
- gdb with no capability cannot attach to a root target with Docker's default
  capabilities: "ptrace: Operation not permitted."

The PR of this design has the commands that repeat the measurement.

| # | Acceptance criterion | Test |
| --- | --- | --- |
| 1 | `snapshot_core` returns a card, and `get_frame` and `get_locals` work with its ID. Done in step 5a: the Job uploads the files of a crash, and the MCP server reads a core result like a stacks result | `TestSnapshotCore`, `TestCoreResult`, `TestUploadCoreDir`, `TestLiveCoreExtents` in `make e2e-live` |
| 2 | The target runs after the dump. Done in stage A: a core of 64 MiB, and its stack reaches `main` | `TestLiveSnapshotCoreTargetSurvives` in `make e2e-live` |
| 3 | Too much memory, or too little free disk, fails before the dump and names both numbers. Done in stage B. Since step 3 of the last stage, both checks use the resident size plus swap, and a target with 1 GiB of VmSize and 1 MiB resident gets its dump | `TestSnapshotCoreLimits` |
| 4 | A pause estimate over the liveness rule fails before the dump. Done in stage C: the estimate uses the resident size plus swap. at 128 MiB each second and a budget of 4 s, 192 MiB runs and 200 MiB is refused, and gdb does not start. An estimate of 10.4 s, just under half a budget of 21 s, is refused, because 2 x 10.4 s + 1 s is over 21 s | `TestSnapshotCoreProbeBudget` |
| 5 | Without `live.allowCore`, the server does not list the tool, and the controller refuses a `core` request before the approval step, also one made with `kubectl` (issue #73) | `TestSnapshotCoreListed`, `TestSnapshotCoreNeedsLiveBucket`, `TestControllerCoreNeedsAllowCore`, and `make e2e-kind` |
| 6 | The card shows the dump time. Done in stage A, with the size | `TestSnapshotCorePause` |
| 7 | When the dump passes its time limit, the Job kills the debugger group, and the target runs on. Done in stage A, with a target of 1 GiB and a limit of 100 ms. The core limit is twice the estimate plus 1 s, and never later than 270 seconds, 30 s under the Job deadline | `TestSnapshotCoreTimeout`, `TestLiveSnapshotCoreTimeout` in `make e2e-live`, `TestCoreDumpLimit`, `TestCoreRunLimit` |
| 8 | If the Job pod is killed during the dump, the target runs on. Done in stage A | `TestLiveSnapshotCoreJobKilled` in `make e2e-live` |
| 21 | Without `live.bucket`, the controller refuses a `core` request with a message that names `live.bucket`, the MCP server does not list `snapshot_core`, and the chart fails on `live.allowCore` alone. Done. Since step 5b of the last stage, a `core` request with a live bucket and `live.allowCore` waits for a person to approve it | `TestControllerCoreNeedsLiveBucket`, `TestSnapshotCoreListed`, `TestSnapshotCoreNeedsLiveBucket` (with the stdio case), `make lint`, and `make e2e-kind` |
| 9 | The Job streams the core from its file to S3, so a 2 GiB core uploads within the Job memory limit of 1 GiB. Done: `UploadCore` sends the extent stream in parts of 16 MiB. For 192 MiB of data, the heap grows by less than 128 MiB | `TestUploadFileStreams` |
| 10 | From decision 4: for a target with uid 1000, the core holds the heap of the target, not zeros. Done in stage A: a Job with only the capabilities of `core` writes a core whose stack reaches `main` | `TestLiveSnapshotCoreOtherUser` in `make e2e-live` |
| 11 | From decision 4: the estimate uses the measured dump rate, and refuses a target over the budget with both numbers. Done in stage C. The error names the estimate, the kill limit, and the budget | `TestSnapshotCoreProbeBudget` |
| 12 | From decision 1: the Job writes to the live bucket with its own key, and the node agent's key cannot read it. Done. The Jobs and the MCP server: `live.bucket` and `live.s3.existingSecret`. The node agent: in the demo and in `make e2e-kind`, the Secret `corectx-s3` holds the key of the user `corectx-agent`, which owns the crash bucket. Against the demo store, that key writes, reads, and lists the crash bucket, and cannot list, read, or write the live bucket. A user key with no statement in the policy of a bucket has no rights there: the crash bucket checks of the live keys | `TestControllerLiveBucketKeys`, `TestS3StoreLiveBucket`, `TestLiveBucketKeys` in `make e2e-kind` |
| 13 | From decision 2: the controller deletes `live/<id>/` after `live.keepCores`, and the MCP server drops a live core from its cache after the same time. Done for the controller: the age comes from the creation time in the ID, and it prunes every `live.keepCores` divided by two, at most every hour. Done for the cache in stage D: the drop runs at start and on a timer, with no fetch | `TestPruneLive`, `TestS3LivePrune`, `TestPruneLiveCache`, `TestPruneLiveCacheIdle`, and the prune check in `make e2e-kind` |
| 14 | From decision 5: for a C target with uid 1000, `snapshot_stacks` shows every frame, and the kind check of `gcore` finds the memory of the target in the core (done in 0.13.1, #57) | `TestSnapshotStacksOtherUser`, `make e2e-kind`: `capabilities` |
| 15 | The dump rate holds on a real node, for 1 GiB. Not proven on a real cluster node: the rate is measured in Docker on one machine, and the core flow runs in kind only. See issue #50 | manual |
| 16 | From decision 2: the controller stops an unfinished upload under `live/` that is older than `live.keepCores`. Done | `TestPruneLive`, `TestS3LivePrune` |
| 17 | The Job deletes the core file after the upload, also after a failed one. It refuses before the dump when `/tmp` has less free space than twice the memory size. Done in stage B. A failed dump deletes a partial core too. The Job command that calls the delete comes in the last stage | `TestSnapshotCoreFile` |
| 18 | From decision 1: against the demo store, the write key of a Job can upload a core in parts, and cannot read or list `live/`. Done | `TestLiveBucketKeys` in `make e2e-kind` |
| 19 | From decision 4: `live.dumpRate` changes the estimate. Done in stage C: the same target is allowed at four times the rate | `TestSnapshotCoreProbeBudget` |
| 20 | From decision 1: against the demo store, the read key of the MCP server cannot read a part of an unfinished upload under `live/` with `GetPart`, or the store has no `GetPart`. Done: the demo store has no `GetPart`, and the read key can neither list the uploads nor their parts | `TestLiveBucketKeys` in `make e2e-kind` |

| 22 | From issue #91: for a Go target with a file length over 1 GiB, the object holds the data, not the length, and the MCP cache file is sparse. The core after the round trip is equal byte for byte, and dlv reads a stack down to `main.main`. Done in step 5b: `make e2e-kind` takes the core of `hold`, which has a 64 MiB heap and a 2 GiB readable reservation that it never touches. On the amd64 CI runner, the core had a length of 2257610432 bytes (2.10 GiB), the object 68606992 bytes, and the MCP cache 68608000 bytes on ext4. The check needs an object and a cache under one eighth of the length, and a cache of at most the object plus 64 MiB, because APFS fills gaps under about 64 MiB. ext4 keeps the holes | `TestLiveUploadSparseCore`, `TestLiveCoreExtents` in `make e2e-live`, and `make e2e-kind` |
| 23 | From issue #91: the MCP server refuses an extent stream, and leaves no file, for each case of "The upload of a sparse core": a bad header, another format in `meta.json`, offsets out of order or overlapping, an extent past the length, a length that differs from `meta.json` or is over 1 TiB, extent data over `live.maxCoreSize`, more than 2^20 extents, and bytes after the end record or a short read. Also an extent of length 0 before the end record. Done in step 2 of the last stage | `TestFetchExtentsRefused` |

Docs: `docs/configuration.md`, and the quickstart section.

### L4: CPU profile

`profile_cpu(namespace, pod, container, process, seconds)` samples the process for 1 to
60 seconds (default 10) with `perf record -e cpu-clock -F 99 -g -p <pid>`. The card shows
the 20 stacks with the most samples, and the functions with the most samples of their
own. The Job also uploads `profile.folded`, one folded stack for each line, which
flame graph tools such as speedscope read.

- The software event `cpu-clock`, because many VMs have no hardware performance
  counters.
- Frame-pointer stacks. Go keeps frame pointers on amd64 and arm64. C and C++ need
  `-fno-omit-frame-pointer`. Without frame pointers, or without symbols, the card says
  so. DWARF unwinding gives deeper stacks, but much more data. It comes later.
- perf reads symbols with `--symfs` from the files that the Job copied, so it needs no
  `SYS_ADMIN` to enter the mount namespace of the target.
- The image adds the Debian package `linux-perf`.

| # | Acceptance criterion | Test |
| --- | --- | --- |
| 1 | For a busy C target with frame pointers, the top stack is `hot_inner` → `hot_loop` → `main` | `TestProfileCPUC` |
| 2 | For a busy Go target, the top stack names the busy function | `TestProfileCPUGo` |
| 3 | `seconds` outside 1 to 60 fails | `TestProfileSeconds` |
| 4 | `profile.folded` is in S3, in the folded stack format | `TestProfileFolded` |
| 5 | For a C target without frame pointers, and for a Go binary built with `-ldflags="-s -w"`, the card says why the stacks are short or unnamed | `TestProfileNoFramePointers` |
| 6 | The target runs during and after the profile | `TestProfileNoPause` |
| 7 | The profile works on a real node, where the kernel and the `linux-perf` version can differ. Not proven on a real cluster node, only on kind. See issue #50 | manual |

Docs: the quickstart section, and a troubleshooting entry "the profile shows short
stacks".

L4 decided these points:

- L4 comes before L3, because L3 needs the redaction of M4, and L4 needs only L1b.
- The Job copies the mapped files with `CopyMapped`, records with `perf record -q -e
  cpu-clock -F 99 -g -N -p <pid> -- sleep <seconds>`, and reads with `perf script --symfs`
  and the copy. `-N` keeps no build-id cache under `$HOME`.
- `ParsePerf` folds each sample from the root to the leaf, with the process name first.
  A frame with no symbol is named by its module, such as `[libc.so.6]`. Each symbol
  passes through `clip`, and a `;` in a symbol becomes `:`, because `;` separates the
  frames.
- The card notes short stacks when half or more of the samples have 2 frames or fewer,
  and a stripped binary when half or more end with no symbol.
- `RunDebugger` returns stdout only. perf writes warnings such as `unwind:
  get_proc_name unsupported` to stderr, and they landed inside the lines of stdout.
  stderr goes into the error.
- On arm64, gcc keeps frame records in functions that call others, also with
  `-fomit-frame-pointer`, so the stacks of the test stay long. The check for criterion 5
  with C runs on amd64 in CI, where the stacks are short and the card says so.
- The Job of `profile` gets `/tmp` with a size limit and `HOME=/tmp`, like `stacks`. It
  never stops the process, so the pause rules do not apply.
- From the review of L4: `RunDebugger` puts stderr after a mark line, after all of
  stdout. The callers split it off before they parse, and the error for an empty result
  shows it. The two PID checks of the profile have a test.
- The Job deadline is `seconds + 60`, and the copy of up to 2 GiB runs before perf. For a
  large target and 60 s, it can be tight. Check it with criterion 7 on a real node.

Criterion 7 is partly met. CI run 48481909012 on main (commit 989afde) ran the profile
on a GitHub runner, an Azure VM, not a production node. The kernel and the perf version
differ there:

- Runner image `ubuntu-26.04` 20261129.15.1. Its release notes (tag
  `ubuntu26/20261129.15` of `actions/runner-images`) give the kernel `7.0.0-1020-azure`.
  The CI log does not show the kernel.
- The image installs `linux-perf` 6.12.121-1 from Debian trixie. The jobs `e2e` and
  `e2e-live` of the same run show this version.
- `make e2e-kind` printed `ok` for `profile_cpu over MCP, approved by bob, names hot_inner,
  and profile.folded is in S3`, and `198 samples in hot_inner` for the perf probe.
- `make e2e-live` passed `TestLiveProfileC`, `TestLiveProfileGo`,
  `TestLiveProfileNoFramePointers`, and `TestLiveProfileNoPause`.

A real node is still open: a managed Kubernetes node kernel, a target larger than the
test programs, and a 60 s profile against the Job deadline.

### Demo

`make demo-live` starts opted-in pods in the kind cluster: a busy C program with frame
pointers, a busy Go service behind `tini` with a log sidecar, and a plain busybox pod
that runs `sh -c 'while :; do :; done'`. Then it creates requests through MCP, approves
each one as a second user with `kubectl --as`, and prints the cards. Each stage adds its
kind to the demo.

### Not in M5

- Continuous profiling, and profiles kept over days. M5 works on demand.
- Memory (heap) profiles. A Go heap profile needs the pprof endpoint of the app, and C
  needs another tool.
- JVM and Python. They follow M4.
- Profiles of a whole node.
- An analysis Job without privileges for the first crash card. The controller could
  start it for each crash, which closes the open question about gdb in the privileged
  agent. Each card would arrive a few seconds later. This is a follow-up.

### Risks

"What corectx guarantees, and what it assumes" above lists the limits that the operator
owns. These risks remain after the fixes:

- A Job with `hostPID` and `SYS_PTRACE` is as strong as root on its node, and the
  controller can create such Jobs. A bug in its checks is a path to root on any node with
  an opted-in pod. Its tests come first in L1a.
- gdb, dlv, and perf parse ELF files that the target container controls, as root with
  `SYS_PTRACE` in a Job. This is the same risk as the open question about gdb in the
  agent.
- A pause can still be longer than the estimate, for example on a node under heavy load.
  gdb is killed at twice the estimate plus 1 s, and that time is never over the budget.
- The capability lists come from Docker's seccomp profile. Kubernetes `RuntimeDefault`
  can differ. L1a checks this in kind before any tool ships.
- The admission policy needs Kubernetes 1.30 or later, and `openat2` needs Linux 5.6.
- With L3, all Job kinds share one write key for the live bucket. A bug or an attacker
  in one Job can overwrite the result of another request, for example a `ping` Job can
  replace a core. A key for each request needs a key service, so L3 does not add one.
- The controller reads the age of a live result from its ID. A Job holds the write key,
  so a broken or hostile Job can write under an ID from the future, and the controller
  never deletes it. A Job is as strong as root on its node already, and the lifecycle
  rule on the live bucket is the backstop.

Two criteria are proven on kind only, not on a real cluster node. L4 criterion 7, the
profile, ran in kind on a GitHub runner. L3 criterion 15, the dump rate for 1 GiB, is
measured in Docker on one machine, and the core flow runs in kind. Issue #50 stays open
until there is a throwaway cluster to run both.

## Next: redaction, deadlocks, and output size (M4)

All stages of M4 are built and released in 0.12.0 and 0.13.0.

M4 had four topics: deadlock detection, JVM and Rust, redaction, and a token budget.
This proposal builds three of them, in this order, and moves JVM and Rust to a later
milestone:

| Stage | Result | Size | Needs |
| --- | --- | --- | --- |
| R1 | redaction that the operator can configure, and that catches the leaks below | medium | nothing |
| R2 | a strict mode for live cores, and a record of each read of values | small | R1 |
| D1 | Go deadlocks: WHERE names a deadlock when every goroutine with application code waits | small | nothing |
| D2 | C lock cycles: the owner of each mutex that a thread waits for | medium | D1 |
| B1 | one size budget for each tool result, with a note when the result is cut | small | nothing |

R1 comes first, because M5 L3 (the core snapshot) waits for it. R2 is needed for L3 too,
and the decisions of L3 settle the storage of live cores (see L3).

What redaction is, and what it is not: it protects the text that the MCP server gives to
an agent, in tool results, resources, errors, and logs. It does not protect the core. The
core is in S3 with every value in it, and anyone with the bucket keys reads it. In stdio
mode, the server runs on the developer's machine with those keys, so the `redaction.*`
values there are the developer's settings, not the operator's. Operator rules hold in
HTTP mode only. "What corectx guarantees, and what it assumes" says so.
The rules in "How we build each stage" of M3.5 apply: test first, one PR for each stage.

### What leaks today

`testdata/secrets` holds a C and a Go program with fake secrets in their locals. Each one
crashes. I read the frame values of their cores with gdb 16 and dlv 1.27.2 in the corectx
image, then ran the redaction of M3 over the output. These values passed it:

| Value in the program | gdb or dlv output | Why the M3 rules miss it |
| --- | --- | --- |
| a struct field `password` | `c = {cred = {user = … "bob", password = … "hunter2", port = 5432}, …}` | the name rule looks only at the start of a line |
| a password in a URL | `dsn = … "postgres://bob:s3cr3t@db:5432/app"` | no rule for URLs |
| a short bearer token | `header = "Authorization: Bearer abc123def456"` | the token has fewer than 32 characters |
| a JWT | `jwt = … "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxIn0.c2lnbmF0dXJl"` | the dots split it into parts shorter than 32 characters |
| a card number | `note = … "card 4111 1111 1111 1111"` | no rule for card numbers |

The name rule caught `api_key` and `apiKey`, because they are at the start of a line.

The stacks of a crash card and of a snapshot carry no values. gdb prints arguments in
each frame of `bt`, for example `use (c=…, api_key=… "AKIAIOSFODNN7EXAMPLE")`, but the
parser keeps only the function, the file, and the line. A test must keep it so.

```mermaid
flowchart LR
  T[get_frame, get_locals] --> D[gdb or dlv]
  D --> R[redaction R1: names, shapes, operator rules]
  R --> S{strict mode R2?}
  S -- yes --> N[names and types only, no string values]
  S -- no --> B[size budget B1]
  N --> B
  B --> A[agent]
  R -. counts, never values .-> L[log event: values read]
```

### R1: redaction

- The name rule works on every pair of a name and a value, also inside a struct. gdb
  prints `{user = … "bob", password = … "hunter2", port = 5432}` on one line. dlv prints
  `main.Login {User: "bob", Password: "hunter2", Port: 5432}`, and spreads a larger struct
  over several lines (checked with `print *c` on the Go core). A pair with a secret name
  shows `<redacted>` as its value, and the rest of the struct stays.
- Shape rules, for any text:
  - a URL with a password: `scheme://user:<redacted>@host`,
  - `Authorization:` or `Bearer` and the rest of the value,
  - a JWT: three base64url parts with dots, the first one starting with `eyJ`,
  - AWS access key IDs (`AKIA` or `ASIA` and 16 characters),
  - PEM blocks (`-----BEGIN … PRIVATE KEY-----`),
  - card numbers of 13 to 19 digits, with spaces or dashes, that pass the Luhn check,
  - runs of 32 or more token characters, as today. In normal mode, a run that starts
    with `/` stays when every part between slashes has fewer than 32 characters, so a
    long file path stays (issue #47). Strict mode, and its errors, redact every long run.
- The operator adds rules with chart values: `redaction.names` (more secret names) and
  `redaction.patterns` (regular expressions in Go syntax, RE2, so no pattern can take
  exponential time). The chart passes each list as one JSON array in
  `CORECTX_REDACT_NAMES` and `CORECTX_REDACT_PATTERNS`, because a pattern can hold commas
  and quotes. Each list has 100 entries at most, of 500 characters at most. The MCP
  server refuses to start with a list that breaks these limits, or with a pattern that
  does not compile. No chart value turns a built-in rule off.
- Redaction runs in one function in `internal/mcpserver`, on every text from a debugger
  run that reads values: the output of `get_frame` and `get_locals`, and their errors. It
  runs before the size limits.
- No stack run prints values. Each gdb run for stacks, for a crash and for a snapshot,
  gets `-iex "set print frame-arguments none"`. Checked with gdb 16 on the core of
  `testdata/secrets`: the frames show `use (c=..., api_key=...)`, and all 7 frames still
  parse. With `-ex` instead of `-iex`, the line of frame #0 that gdb prints when it loads
  the core still holds values, so it must be `-iex`. `info args` still shows values, so
  `get_frame` works, and redaction applies there. dlv prints no arguments in
  `goroutines -t`. So the two error texts that quote raw stack output ("returned no
  stacks", and the error of `RunDebugger`) hold no values either.
- The name rule covers these forms too:
  - a secret name whose value is a whole struct, or spreads over several lines in dlv:
    the whole value is redacted, up to its closing brace,
  - a Go map with a secret key: `map[string]string ["password": "hunter2"]`,
  - a name and a value inside one string: `"DB_PASSWORD=hunter2"`, as in `environ`,
    `envp`, and `argv`, and `?token=…` in a URL,
  - the headers `Cookie`, `Set-Cookie`, and `X-Api-Key`, besides `Authorization`,
  - a string with escaped quotes and braces, such as `"a\", password = \"x"`: the parser
    keeps its place, so it neither redacts the rest of the line nor misses a secret
    after it.

| # | Acceptance criterion | Test |
| --- | --- | --- |
| 1 | The five leaks in the table above are redacted, for gdb and for dlv, with the real outputs of `testdata/secrets` as fixtures | `TestRedactLeaks` |
| 2 | Each shape rule redacts its shape and keeps a near miss, for example a card number that fails the Luhn check, or a URL with no password | `TestRedactShapes` |
| 3 | A struct with a secret field keeps its other fields | `TestRedactStructFields` |
| 4 | `redaction.names` and `redaction.patterns` add rules. A bad pattern stops the server with an error that names it | `TestRedactConfig` |
| 5 | A crash card, a snapshot card, and `crash.json` hold no frame argument values, and every gdb stack run has `-iex "set print frame-arguments none"` | `TestCardsHoldNoValues`, `TestStackRunsPrintNoValues` |
| 7 | Errors of `get_frame` and `get_locals` are redacted like their output | `TestRedactErrors` |
| 8 | A secret name with a struct value, on one line (gdb) and over several lines (dlv), is redacted up to its closing brace | `TestRedactWholeValue` |
| 9 | A Go map with a secret key, `NAME=value` in a string, `?token=` in a URL, and the headers `Cookie`, `Set-Cookie`, and `X-Api-Key` are redacted | `TestRedactMoreForms` |
| 10 | A string with escaped quotes and braces neither hides a later secret nor redacts the values after it | `TestRedactEscapes` |
| 6 | The chart passes the two values as JSON arrays, also a pattern with a comma and a quote, and Terraform has `redaction_names` and `redaction_patterns` | `helm template` check in `make lint`, `TestRedactConfigLimits` |

Redaction by shape cannot be complete. A secret with no known name and no known shape
passes. The docs say so, and R2 gives a mode for the cases where that is not good enough.

R1 decided these points:

- The name rule is a scanner, not a regular expression, because it must know where a
  value ends: at a comma, a closing bracket, or a new line at its own depth, outside
  strings and char literals. So a struct value over several lines goes as a whole, and a
  comma or a brace inside a secret string does not cut it short.
- A name counts at the start of the text, or after a space, a new line, `{`, `(`, `[`,
  or `,`. The separators are ` = ` (gdb), and `: ` (dlv fields and map keys).
- The shape rules run after the name rule, on the whole text, also inside strings.
- Operator names add to the built-in secret words. Operator patterns run last.
- `get_locals` on a real core of `testdata/secrets`, through gdb 16 and the MCP server,
  showed `password = <redacted>`, `"postgres://bob:<redacted>@db:5432/app"`, and
  `"Authorization: <redacted>"`, and kept `user = … "bob"` and `port = 5432`.
- From the review of R1: dlv prints a slice as `[]uint8 len: 7, cap: 7, [104,…]`, so a
  value that starts with that head goes as a whole. A URL password may have no user
  (`redis://:pw@host`), and runs to the last `@` before the host. `\"name\":\"value\"`
  in a string (a JSON body) and `NAME='value'` or `NAME=\"value\"` are redacted, also for
  operator names. `pwd` is a built-in name. An operator pattern that matches the empty
  text stops the server.
- Issue #90: a JSON object or array after a secret name in a string, such as
  `\"token\":{…}` or `\"token\":[1,2]`, shows `<redacted>` up to its matching closing
  brace or bracket. Nested braces and brackets count. A brace or bracket inside a JSON
  string does not count, also after an escaped quote. The keys after the value stay. A
  cut value is redacted to the end of the outer string or of the text. Strict mode
  hides the whole string, so it does not change. Test: `TestRedactJSONContainers`.
- Issue #103: a quoted value reads each gdb escape as one character, like the container
  rule. So a JSON value that ends with an escaped backslash (`\\\\` in a gdb string) ends at
  its own quote, and the comma and the quote of the next key stay. Strict mode does not
  change. Test: `TestRedactJSONStrings`.
- Issue #111: gdb cuts a long string and prints `...` after it. A quoted value that the cut
  leaves with no closing quote is redacted to the end of the outer string or of the text,
  like a cut object or array. This applies to `\"name\":\"value` and `NAME=\"value`.
  Before, the start of the secret showed in normal mode (0.14.0). Strict mode does not
  change. Test: `TestRedactJSONStrings`.
- Known limits, on purpose:
  - `NAME=value` without quotes ends at a space, so `DB_PASSWORD=two words` keeps
    `words`.
  - The form `password=0xaaaa "hunter2"` of a gdb frame line keeps the string. No frame
    line holds values, because of `frame-arguments none`.
  - A name and a value in two fields, such as `name = "Authorization", value = "Basic …"`,
    pass. That is a secret with no known name and no known shape.
  - A path of 32 or more token characters was redacted, because `/` is a token character
    (the M3 rule). Issue #47 keeps a run that starts with `/` when every part between
    slashes has fewer than 32 characters. A base64 value that starts with `/`, or a URL path
    such as `//host/a/b`, passes the same way when its parts are short.

### R2: strict mode and a record of reads

- The chart value `redaction.strict` (default `false`) and the MCP environment variable
  `CORECTX_REDACT_STRICT` turn on an allow-list that fails closed. It keeps only a number
  of a single value, a boolean, a pointer, `nil`, and the names and types. It replaces
  everything else with its kind and size, for example `<string, 24 bytes>` or `<array, 16
  items>`. That covers arrays and Go `[]byte`, which dlv prints as a list of numbers. A
  line that the parser does not understand shows `<value not shown>`. The live core of L3
  always uses strict mode, whatever this value says.
- A crash core keeps `redaction.strict: false` by default, because a card with no string
  values loses much of its use.
- Each call of `get_frame` or `get_locals` logs one event "values read": the crash or
  live ID, the thread, the frame, the number of values, and the number of redactions for
  each rule. It never holds a value. Over HTTP it has no identity of the user, because
  of the shared token, the same limit as for requests (M3.5 S2).

| # | Acceptance criterion | Test |
| --- | --- | --- |
| 1 | Strict mode shows no string value, and keeps numbers, pointers, and names | `TestRedactStrict` |
| 4 | Strict mode shows a Go `[]byte` and a C `char[]` as their size only | `TestRedactStrictArrays` |
| 5 | In strict mode, an output in a form the parser has never seen shows no value | `TestRedactStrictUnknown` |
| 2 | A live result always uses strict mode | `TestLiveValuesStrict` |
| 3 | The "values read" event has the counts and no value | `TestValuesReadEvent` |

R2 decided these points:

- Strict mode on the real fixtures shows, for gdb,
  `c = {cred = {user = 0x… <string, 3 bytes>, password = 0x… <string, 7 bytes>, port = 5432}, dsn = 0x… <string, 33 bytes>}`,
  and for dlv, `SecretKey: []uint8 <array, 7 items>, Tokens: []string <array, 2 items>`.
- A gdb char array such as `"abc", '\000' <repeats 29 times>` is one string, with all its
  bytes. A top-level value runs to the end of its line, so its comma does not split it.
- Strict output does not go through the name rule again: it holds no text of the
  program, and the name rule would hide the sizes, which help.
- Errors of `get_frame` and `get_locals` keep the normal redaction in strict mode too.
  They are not structured, so strict mode would show nothing of them. One difference:
  in strict mode, they redact a long path too (issue #47).
- The event names its rules: `name`, `json`, `name-value`, `url`, `header`, `bearer`,
  `jwt`, `aws`, `pem`, `long-token`, `card`, `operator-<n>`, and `strict`. It has the
  number of values at the top level.
- A live result is strict through `strictFor`. L3 routes live cores through `get_frame`
  and `get_locals`, so the rule holds there by construction. L3 adds a test through the
  MCP client for a live core, as `TestServerStrict` does for a crash core.
- From the review of R2: strict mode never shows a value that normal mode hides. Under a
  secret name, built-in or operator, it shows no number or pointer, and of a string only
  its size. A kept number that passes the Luhn check is redacted.
- Strict mode shows the names of functions, fields, types, and the symbol that gdb names
  for a pointer, such as `0x… <the_fill>`. These are code, not data.
- A failed read writes a "values read" event too, with `"error": true` and no text.
- `CORECTX_REDACT_STRICT` must be `true`, `false`, or empty. Another value stops the
  server, so a typo never turns strict mode off by surprise.
- Later: gdb cuts a long string as `"abc"...`, and dlv as `"abc"...+100 more`. Strict
  mode shows both as `<value not shown>`, which is safe. `<string, more than N bytes>`
  would help the agent.

### D1: Go deadlocks

The Go runtime prints "all goroutines are asleep - deadlock!" to stderr, and that text is
not in the core. But the goroutine states are. In the deadlock demo, each goroutine with
application code waits: 52 in `chan receive`, one in `sync.Mutex.Lock`, and one in
`sync.WaitGroup.Wait`. None runs. The runtime goroutines wait too.

- If a Go crash has no crashing goroutine, and each goroutine with application code
  waits on a channel, a lock, a `select` with no timer, or a `WaitGroup`, WHERE says
  `possible deadlock: all <n> goroutines with application code wait`, and the card adds
  one line for each wait state, with the count. "Possible", because D1 proves no cycle.
- Any goroutine that runs, is runnable, or can wake by itself means no deadlock, also
  one with no application code: `IO wait`, `sleep`, a system call, or a `select` with a
  timer. A healthy server with no traffic waits in `IO wait` on its listener. That
  listener often runs in its own goroutine with only `net/http` frames, as in
  `go srv.ListenAndServe()`. A `SIGABRT` dump of such a server is not called a deadlock.
  Then WHERE stays as today.
- The runtime's own idle states do not stop the claim: `force gc (idle)`,
  `GC sweep wait`, `GC scavenge wait`, `finalizer wait`, `cleanup wait`,
  `GOMAXPROCS updater (idle)`, `GC worker (idle)`, and `GC worker (active)`. A dead
  goroutine of an extra M (status `_Gdeadextra`, used by cgo) does not stop it either.
  dlv shows it with only a `runtime.goexit` frame and no state.
- Known limit: a program that calls `signal.Notify` always has a goroutine in `select`
  (`runtime.ensureSigM`), and one with no state (the `os/signal` loop, in a system
  call). So it never gets a deadlock claim. The Go runtime does not report such a
  deadlock either.
- After a GC, dlv adds the raw `waitsince` value of the runtime to the state, for
  example `[chan receive 5528134198806]`. corectx drops the number.
- D1 does not apply to `snapshot_stacks`. When no goroutine can run, the Go runtime stops
  the process itself, so a running process always has a goroutine that can wake. A hung
  service is a partial deadlock, which needs a cycle proof. A snapshot card shows a
  `WAITS` line with the count of each wait state instead, and no deadlock claim.
- D1 does not prove a cycle. The channel addresses would need the locals of each
  goroutine. A later stage can add them.
- A `select` with cases has the state `select`, with or without a timer case. The state
  does not show the timer, so D1 counts `select` as a goroutine that can wake. A deadlock
  in a `select` is then not named. `select (no cases)` blocks.
- The wait states that block are `chan receive`, `chan send`, both `(nil chan)` forms,
  `select (no cases)`, `semacquire`, `sync.Cond.Wait`, `sync.Mutex.Lock`,
  `sync.RWMutex.Lock`, `sync.RWMutex.RLock`, and `sync.WaitGroup.Wait`. A goroutine with
  no state runs, is runnable, or is in a system call.
- The crash card shows WAITS only for a possible deadlock. The snapshot card of a Go
  process always shows it, with each state of the goroutines with application code.

| # | Acceptance criterion | Test |
| --- | --- | --- |
| 1 | The deadlock demo card says `possible deadlock: all 54 goroutines with application code wait` | golden card `dlv-deadlock.card.md` |
| 4 | An idle HTTP server that got `SIGABRT` is not called a deadlock | `TestDeadlockIdleServer`, with a new crasher |
| 5 | A snapshot card has a `WAITS` line and no deadlock claim | `TestSnapshotWaits` |
| 2 | A crash where one goroutine with application code runs keeps WHERE unknown | `TestDeadlockNeedsAllWaiting` |
| 3 | A crash with a crashing goroutine is never a deadlock | `TestDeadlockNotCrash` |
| 6 | A server whose listener runs in a goroutine with no application code is not called a deadlock | `TestDeadlockWakerWithoutOwnCode`, with the crasher `shutdown` |
| 7 | The runtime's idle states and a dead goroutine of an extra M keep the claim | `TestDeadlockRuntimeIdle` |
| 8 | A state with the `waitsince` of dlv reads as the plain state | `TestParseDLVWaitSince` |

### D2: C lock cycles

The card already ranks lock waits (`pthread_mutex_lock`). D2 adds the owner. For each
thread in a lock wait, gdb finds the mutex and prints its owner field (see "How D2
works" below). If thread A waits for a mutex that thread B holds, and B waits for one
that A holds, the card names the cycle.

The owner field must be read with the layout of the target's libc, not the image's. The
`libc6-dbg` of the image fits only a target with the same glibc. The start of
`pthread_mutex_t` (`__lock`, `__count`, `__owner`) is the same in glibc for amd64 and
arm64, so D2 reads `__owner` as a raw 32-bit number at its offset, and does not need
debug symbols of the target's libc. A target with musl has another layout, so D2 reads
the owner only when the target's libc is glibc.

Two things needed a check before this stage. The results:

- The raw read of `__owner` gives the LWP of the owner, from a core, on amd64 and
  arm64. Checked with glibc 2.41 on arm64 here, and on amd64 on a GitHub runner. A core
  from amd64 emulation on an arm64 Mac is the core of the emulator, so it proves nothing.
- The mutex argument is readable in the lock frame only with the debug symbols of the
  target's glibc. A target in Kubernetes seldom has them. So D2 reads the address of the
  mutex from frame 0 instead. A thread that waits for a mutex is in the futex system
  call, and its first argument register holds the address of the lock word, at offset 0
  of `pthread_mutex_t`. That is `$rdi` on amd64 (system call 202 in `$orig_rax`), and
  `$x0` on arm64 (system call 98 in `$x8`). Checked on both, without the libc symbols.

How D2 works:

- gdb prints one line for each thread: its system call number, and, only for futex, the
  third int at the address in the register (`__owner`). gdb reads no other memory.
- A thread gets that owner only if glibc's own lock function (`pthread_mutex_lock`,
  `___pthread_mutex_lock`, and the like) is one of frames 0 to 4. Without the libc
  symbols it is frame 1, and with them frame 3. Other futex waits, such as
  `pthread_join`, a condition, or a semaphore, are not lock waits, also inside a function
  whose name contains `pthread_mutex_lock`.
- The owner is read only if the process loaded `libc.so.6` (glibc). Otherwise the card
  says `owner not read`.
- The card adds a LOCKS line: each cycle, starting at its lowest thread, then each other
  waiter with its owner, or with `LWP <n>, not in the core`, or `owner not read`.
  Waiters with the same owner share one line.

```text
LOCKS    cycle: thread 2 → thread 3 → thread 4 → thread 2
         thread 5 waits for thread 2
```

- gdb numbers the threads in a different order in each run, so the e2e checks match any
  thread number.
- Limits: D2 reads mutexes only, not `pthread_rwlock_t`. A statically linked glibc
  program has no `libc.so.6`, so its owner is not read. `snapshot_stacks` reads owners
  since issue #49 (see L2).

| # | Acceptance criterion | Test |
| --- | --- | --- |
| 1 | A C program where two threads take two locks in the opposite order gets a card that names the cycle and both threads | `TestLockCycleC`, with a new crasher |
| 2 | A lock wait with no cycle shows the owner thread | `TestLockOwner` |
| 3 | If the owner is not readable, for example in a musl target, the card says so, and keeps the lock wait as today | `TestLockOwnerUnknown` |
| 4 | A cycle of three threads is named, with all three | `TestLockCycleThree` |
| 5 | A thread that waits for a mutex that it owns itself is named | `TestLockSelf` |
| 6 | Only a futex wait on amd64 or arm64 gives an owner, and gdb reads memory only for it | `TestLockOwnerAMD64`, `TestLockCommands` |
| 7 | An owner LWP that is not in the core is named as such | `TestLockOwnerNotInCore` |
| 8 | A thread that waits into a cycle does not change how the cycle is named | `TestLockWaiterIntoCycle` |
| 9 | Only glibc's lock function in frames 0 to 4 makes a lock wait | `TestLockFrameNearTop`, `TestLockWithLibcSymbols` |

### B1: one size budget

Today each tool has its own limits: 80 frames, 100 lines, 200 characters in a line. B1
keeps them, and adds one budget for the whole text of a tool result and of a resource
read, 16,000 characters by default (`CORECTX_MCP_MAX_RESULT`). Prompts are fixed text of
a few hundred characters, so the budget does not cover them. A result over the budget is
cut at a line, with a last line that says how much was cut, and how to narrow the
request: a `limit` or a `namespace` for the lists, one thread with `get_thread` for a
card. No tool has an offset today, and B1 adds none, so the note never promises "the
rest".

- The note is the last line. For example, `list_crashes` with a limit of 100 on 63
  crashes, with a budget of 1000, ends with
  `… 4453 of 5293 characters not shown (result limit 1000). Pass a smaller limit, or a namespace.`
  Characters are Unicode characters, not bytes.
- The hint for `list_live` names only `limit`, because `list_live` does not filter by
  namespace. The hint for the crash list resource names `list_crashes`. The hint for a
  card is for any result that has `[ids: ...]`. Other results get no hint.
- An error result keeps the budget too. The cut runs after redaction, at a line, so it
  never cuts a redaction marker.
- A first line longer than the budget is dropped. Then the note is the only line.
- If the cut is inside a code block (a line that starts with ```` ``` ````), a closing
  ```` ``` ```` line goes before the note, so the note does not show as code. This line
  counts in the budget, but not in the cut count of the note.
- `CORECTX_MCP_MAX_RESULT` must be a number of 1000 or more. Another value stops the
  server. The chart value is `mcp.maxResult`.

| # | Acceptance criterion | Test |
| --- | --- | --- |
| 1 | No tool result has more characters than the budget | `TestResultBudget`, for each tool |
| 2 | A cut result ends with a note that says how to narrow the request | `TestResultBudgetNote` |
| 4 | A resource read keeps the budget | `TestResourceBudget` |
| 3 | The budget never cuts inside a line, and never inside a redaction | `TestResultBudgetLines` |
| 5 | A cut inside a code block closes the block before the note | `TestResultBudgetFence` |

### Not in M4

- JVM and Rust. Each needs its own debugger (`jhsdb` for the JVM, and `rust-gdb` or
  demangling checks for Rust), its own crasher, and its own image size check. They move
  to a later milestone, after a check of what gdb 16 shows for a Rust core.
- Struct members in `get_frame` beyond what gdb and dlv print today.
- Redaction of cores themselves. The core stays in S3 as it is. Redaction applies to what
  the MCP server returns.

### Risks

- Shape rules redact some values that are not secrets, for example a long hex ID. That
  costs a little detail. A missed secret costs more, so the rules lean to redact.
- A pattern from an operator can redact too much. The "values read" event shows the
  counts for each rule, so an operator can see which rule fires.

## Next: baselines (M6)

M6 is done in 0.18.0 (see "Milestones").

A baseline is the approved, expected state of one app: its build, the files that it
maps, and normal ranges for a few counts. Users and orgs configure it. At a crash, or at
a live inspection, corectx compares what it saw with the baseline. Each difference gets
a hint: a wrong configuration, a new version, or a cause that corectx does not know, for
example a possible exploit.

```mermaid
sequenceDiagram
    participant R as recorder
    participant S as S3
    participant K as Kubernetes API
    participant H as approver
    participant M as corectx mcp

    R->>S: read meta.json and stats.json of N results
    R->>K: create InspectBaseline, with no approval
    H->>K: approve (the admission policy checks who)
    Note over K: the baseline is active only after the approval
    M->>S: read meta.json of a crash or a live result
    M->>K: get the approved baselines of the namespace
    M->>M: compare, and give each difference a hint class
```

### Limits

- No continuous monitoring. corectx compares only at a crash, or at a live inspection
  that a person or an agent asks for. An idle cluster makes no comparison.
- No process values in a baseline: no environment values, no argument values, no memory
  contents, and no file contents. A baseline holds names, counts, ranges, paths, and
  build IDs.
- Every difference is a hint, not a verdict. The card and the tool say so in one short
  line. corectx never blocks, kills, or changes a workload because of a difference.

### What a baseline holds

A build ID is a number that the linker writes into an executable, and that changes with
each build. corectx records it in one of three forms:

- `gnu:<hex>`: the ELF note `NT_GNU_BUILD_ID`. Most C, C++, and Rust builds have it.
- `go:<id>`: the Go build ID note. A Go binary has a GNU build ID only when it is linked
  with `-B`.
- `sha256:<hex>`: the hash of the whole file, when the file has neither note.

The hash has two limits: 512 MiB of file, and 10 s of time. 512 MiB is the copy limit
of the crash helper for one mapped file (`maxMappedFile`). SHA-256 reads at least 100 MiB
each second on one core of a current server, so 512 MiB takes at most about 5 s, and
10 s leaves a margin for a busy node. A file over a limit gets no build ID, and
`meta.json` names the reason, for example `none: file over 512 MiB`. Then the image
digest stands in for the build ID in the comparison. The node agent hashes after the
helper ends. A live Job hashes after the debugger ends, so the hash never adds to the
pause. It also stops the hash when the Job deadline is less than 30 s away, so the Job
can still upload and report.

A crash can map 512 files, so the limits of one file are not enough: 512 hashes of 10 s
each take more than an hour. The hashes of all mapped files of one crash share a total
limit of 1 GiB and 30 s (`MappedHashTotal`). 1 GiB is the copy limit of the helper for
all mapped files (`maxMappedTotal`), so the byte limit only applies if that limit
changes. At 100 MiB each second, 1 GiB takes about 10 s. A file with a build ID note needs
no hash, so the total limit does not apply to it. A file over the total limit gets no
build ID, and `meta.json` names the reason, for example `over the total hash limit of
1024 MiB for all mapped files`. The executable keeps the limits of one file. So the
hashes of one crash take 40 s at most.

The items, where each one comes from today, and what M6 adds:

| Item | Source today | What a stage adds |
| --- | --- | --- |
| Build ID of the executable | `build.id` in `meta.json` of a crash and of a stacks, core, or profile result (BL1) | BL1 reads the note from `binary` (crash) and from the copy of the executable (live) |
| Go build information: module, version, VCS revision, and the modified flag | `build.module`, `build.version`, `build.revision`, and `build.modified` in the same `meta.json` (BL1) | BL1 keeps `Main.Path`, `Main.Version`, `vcs.revision`, and `vcs.modified` |
| Image digest | `image_id` in `meta.json` of a crash. `ResultMeta` has none | BL3 adds `imageID` to `ResultMeta`, from the pod status that the controller reads |
| Owner workload and container | `container` in `meta.json` of a crash. No owner anywhere | BL3 records the owner of the pod, for example the Deployment |
| Mapped files, with the build ID of each library | The helper reads `/proc/<pid>/maps` and copies the executable mappings to `root/`, but writes no list. The live copy (`CopyMapped`) has the same files | BL3 writes the list of executable mappings and their build IDs to `meta.json` |
| Executable memory with no file, of a deleted file, or of a memfd | `maps` shows it, but no code counts it | BL3 writes a count of each kind to `meta.json` |
| Ranges: threads, resident memory, open files | Live: `threads` and `rssKB` for each second in `stats.json`. Open files only on the card, with `full`. Crash: nothing | BL5 adds `files` to `stats.json`, and the helper reads `Threads`, `VmRSS`, and the count of `/proc/<pid>/fd` at a crash |
| Names of environment variables and arguments | `names` in `meta.json` when `baselines.names` is true. The helper reads `cmdline` and `environ`. A live Job reads them only for stacks and core | BL7, off by default. See "Names of environment variables and arguments" |
| Hot functions | `hot_functions` in `meta.json` of a profile: the functions with at least 5% of the samples as their own, at most 10 | BL8 |
| Thread roles | `thread_roles` in `meta.json` of a crash, a stacks result, and a core result: the role, the stack summary, and the count | BL8 |

Not every result has every item. A live Job reads `/proc/<pid>/exe` and `maps` only
with `SYS_PTRACE`, so `stats` without `full` gives threads and resident memory only. The
tool names each item that a result cannot give, as "not compared".

Every name, path, and version string in this list is text from the target. The
recorder, the node agent, and the Job pass each one through `CleanName`, and cut it to
300 characters. They keep at most 512 mapped files, the limit of `CopyMapped`. The ELF notes
come from files that the target controls, and the node agent that reads them is
privileged. So corectx reads with fixed limits. It reads the ELF header itself first, and
refuses a file with more than 256 program headers or more than 4,096 section headers.
Only then do `debug/elf` and `buildinfo.ReadFile` see the file. It reads only the
`PT_NOTE` program headers, and at most 4 KiB of notes for each file.

When a crash, a `stacks` result, or a `core` result has more than 512 executable mappings,
its list stops at 512. `meta.json` then has `mapped_more` with the count of the other
files, and the note `mapped: N more files over the limit of 512 are not listed`. The card
of a `stacks` or `core` result shows the note on a `LIMIT` line. A cut list is never a
plain "same": the `mapped` line says `same in the list`, and `compare_baseline` always
shows the line `mapped cut` with `not compared:`. That line counts the files of the
process after the cut, and the files of the baseline that are not in the list. The
comparison does not give such a file of the baseline as missing.

A source of a baseline can have a cut list too. The files are in the order of
`/proc/<pid>/maps`, which is by address. Two runs of one program can place their files in
a different order, so the cut can keep different files. `corectx baseline record` prints a
note that names each source with `mapped_more`, and the count of its other files. It still
creates the baseline, because a process with more than 512 mapped files always has a cut
list. A refusal leaves such an app with no baseline of its mapped files and its executable
memory.

A cut list holds 512 files, and the recorder refuses a union of more than 512. So a
recording with a cut list passes only if no source lists a file outside the same 512. The
baseline then has exactly 512 mapped files. A comparison shows a file outside them as
`new`, with the class `unknown` for the same image digest, and `version` for a new one. A
path outside the image is always `unknown`. The object has no field for the cut. Exactly
512 mapped files are a sign of it, but a whole list can also have 512 files.

Executable memory with no file behind it is the strongest sign of code that the image
did not bring. BL3 counts three kinds of executable mappings in `maps`: no path (an
anonymous mapping, also `[heap]` or `[stack]`, but not `[vdso]` or `[vsyscall]`), a path
that ends with ` (deleted)`, and a path that starts with `/memfd:`. A memfd mapping
counts as memfd only, also when it is deleted. A JIT runtime, such as the JVM, Node.js,
or a regular expression engine with a JIT, has such memory in normal use. So the
baseline records the count range from its sources, and a difference is a count above
that range.

### Names of environment variables and arguments

A name says which settings an app got, without the values. Names add no value to
`meta.json`, the card, the tool, or the logs. The core file is a copy of memory. It
holds `argv` and `environ`, as it always did.

Environment: each entry of `environ` is cut at the first `=`. The part before it is the
name.

Arguments, from `cmdline`:

- `argv[0]` is skipped. The executable path comes from the mapped files.
- A token with two dashes keeps the part before the first `=`.
  `--db-url=postgres://...` gives `--db-url`.
- A token with one dash keeps only the dash and its first letter, always.
  `-pMyPass=word` gives `-p`. `-kQUJDREVGRw==` gives `-k`. `-Xmx2g` gives `-X`.
- A bare token, such as `serve` or the `8080` of `--port 8080`, is a positional argument.
  corectx counts positional arguments, and never keeps them. It cannot know if a flag
  takes the next token as its value.
- `--` ends the flags. Each token after it counts as positional. A lone `-` is
  positional.

Each name must match `^-{0,2}[A-Za-z_][A-Za-z0-9_.-]{0,63}$` after the cut, and must not
hold a run of 32 or more token characters (the R1 rule). A name that fails is counted as
"other", and not shown. Then `CleanName` runs as a second line. A result keeps at most
256 names of each kind, and counts the rest.

The helper of a crash reads `/proc/<pid>/cmdline` and `/proc/<pid>/environ` only when
`baselines.names` is true. A live Job reads names only for stacks and core, not for
profile, ping, or stats. It reads them only when `baselines.names` is true. BL8 can add
names on a profile Job. This changes the L1b rule "never `cmdline` or `environ`" for the
chosen process only, and only with `baselines.names: true`.

AGENTS.md says that the helper reads files of the crashed process only through
`/proc/<pid>/exe` and `/proc/<pid>/map_files`. BL5 reads `status` and `fd`, and BL7
reads `cmdline` and `environ`. These are views of the kernel, not files of the target.
The helper keeps names only. It never keeps a value. The count of `/proc/<pid>/fd` only
lists the names in the folder. It never follows, opens, or reads a link.

### The InspectBaseline object

A baseline is a namespaced custom resource, `InspectBaseline` in the API group
`corectx.dev`, in the namespace of the app:

| Field | Set by | Meaning |
| --- | --- | --- |
| `spec.selector.kind`, `spec.selector.name`, `spec.selector.container` | recorder | the owner workload, such as `Deployment` `checkout`, and the container name |
| `spec.recorder` | recorder | the user name of the recorder. The policy checks it |
| `spec.sources` | recorder | the crash IDs and live IDs that the proposal came from, 20 at most |
| `spec.expected` | recorder | the items: `image`, `build`, `mapped`, `execMemory`, `ranges`, `names`, `hotFunctions`, `threadRoles` |
| `spec.compare`, `spec.tolerance` | recorder | a stricter list of items, or smaller tolerances, than the org default |
| `spec.replaces`, `spec.keepReplaced` | recorder | the name of the baseline of the old version, and how long it stays active |
| `spec.approval.by`, `spec.approval.at` | approver | who approved, and when |

An example:

```yaml
apiVersion: corectx.dev/v1alpha1
kind: InspectBaseline
metadata:
  name: checkout-v1-8
  namespace: shop
spec:
  selector: {kind: Deployment, name: checkout, container: app}
  recorder: alice
  sources: [1796653023-10255-node-a, 1796731140-0c09f38d-c8b7-4181-a171-d6c586e4bae8]
  expected:
    image: sha256:5891155db791a361caa77749d09687b1ae2edd24474c6d9ab818ae0038494559
    build: {id: "go:Xk3...", module: example.com/checkout, version: v1.8.2, revision: a1b2c3d}
    mapped:
      - {path: /usr/lib/x86_64-linux-gnu/libc.so.6, buildID: "gnu:3f2a9c0e..."}
    execMemory:
      noFile: {min: 0, max: 0}
    ranges:
      threads: {min: 12, max: 40}
      rssMiB: {min: 60, max: 180}
  approval: {by: bob, at: "2026-12-14T09:00:00Z"}
```

The schema checks each field, as for `InspectRequest`. Each string has a pattern and a
maximum length, and each list has a maximum count. A build ID has a pattern for each
form. A new baseline has no approval, only `spec.approval` can change, and an approval
cannot change.

The chart values `baselines.*` hold the org defaults:

```yaml
baselines:
  enabled: false
  # Items to compare. names is off, because of its privacy risk (decision 6).
  compare: [build, mapped, threads, rss, files, hotFunctions, threadRoles]
  names: false
  # The recorded range is widened by this part on each side.
  tolerance: {threads: 50%, rss: 100%, files: 50%}
  # Hint classes that a card shows. The tool always shows all of them.
  show: [config, version, unknown]
  # A proposal needs at least this many sources.
  recordings: 5
  # How long a replaced baseline stays active after its successor is approved.
  keepReplaced: 168h
```

A baseline can tighten the org default: compare more items, or use a smaller
tolerance. It cannot loosen it in the first stages (decision 2). The MCP server applies
the stricter value of the two. The chart passes the values to the MCP server, which does
the comparison (decision 8).

`baselines.enabled` needs Kubernetes access for the MCP server, but not `live.enabled`.
The chart then gives the MCP server the role `corectx-baseline-reader`, in
`live.namespaces` or in every namespace.

### Record, then approve

A recording builds a proposed baseline from N crashes or live results of one app. It is
a CLI command, not an MCP tool:

```sh
corectx baseline record --namespace shop --name checkout-v1-8 \
    --from 1796731140-0c09f38d-c8b7-4181-a171-d6c586e4bae8 --from ...
```

- It reads `meta.json` of each source from S3, with the user's own keys, as in stdio
  mode. BL6 adds `stats.json`. It creates the object with the user's own kubeconfig.
- All sources must have the same owner, the same container, the same build ID, and the
  same image digest, and each mapped path one build ID. Else it stops and names the
  difference, so that each version gets its own baseline.
- The admission policy needs at least `baselines.recordings` sources. The command takes
  20 at most.
- `build` and `image` come from the sources. `mapped` is the union of the files of all
  sources. A range is the lowest and the highest value of all sources, and from BL6 of
  all samples of a `stats` result.
- The command prints the proposal for the approver. Each mapped file and each name that
  is not in every source carries a mark, for example "in 2 of 5 sources". A note names each
  source whose mapped list stops at 512 files.

The approval follows the rules of `InspectRequest`, in a second admission policy:

- On create, `spec.recorder` must be the user name of the caller, and the baseline must
  have no approval.
- `spec.approval.by` must be the user name of the caller, and must not be the recorder.
  No break-glass: no baseline is urgent.
- The MCP server ignores a baseline with no approval. A baseline is never active before
  the approval.
- The approval time is the time of the one `metadata.managedFields` entry that set
  `spec.approval.at`. The API server writes that time. `spec.approval.at` is for people
  only (issue 116).
- A client can write `metadata.managedFields` in an update. The API server reverts a
  change of the times only, but it keeps a change that also renames a manager. So the
  policy refuses each update of an approved baseline, also of its metadata. A delete in
  progress can still remove its finalizers. To change a baseline, record a new one.
- The MCP server also ignores a baseline with no such entry or with two, with a time more
  than 1 minute after its own clock, or with a time before `metadata.creationTimestamp`.
  This rule applies when the policy is missing.

Four roles:

| Role | Verbs | Who |
| --- | --- | --- |
| `corectx-baseline-reader` | get, list, watch | the MCP server, and people who read baselines |
| `corectx-baseline-recorder` | the reader verbs, and create | app owners and agents |
| `corectx-baseline-approver` | the recorder verbs, and update and patch | people who know the app. No identity that an agent session uses |
| `corectx-baseline-admin` | the reader verbs, and delete | a small group. A delete turns a comparison off, so it hides differences |

### Comparison and output

The MCP server compares, when it reads a result (decision 8). The files in S3 do not
change. A baseline that a person approves after a crash also applies to that crash.

- `get_card`, `get_live`, and the resource `corectx://crash/{id}/card` add a `BASELINE`
  section to a crash card and to the stats, stacks, and core cards.
- The new tool `compare_baseline(namespace, id)` takes a crash ID or a live ID. It shows
  each item: the same, different, or not compared, and why. It is read-only, idempotent,
  and closed world, like `get_card`.
- The ID must match the crash ID pattern or `live.IDPattern`. `namespace` must equal the
  namespace in `meta.json`, so a model cannot compare a result with the baseline of
  another namespace.
- A baseline matches when its selector equals the owner and the container in
  `meta.json`. If two approved baselines match, the one of the same build as the result
  wins, and else the newest approval. A replaced baseline still counts until its
  `keepReplaced` ends.

```mermaid
flowchart TD
    m[meta.json of the result] --> b{approved baseline for<br/>the owner and the container?}
    b -- no --> n[no BASELINE section]
    b -- yes --> o{build ID as in<br/>the baseline?}
    o -- yes --> i[compare each item in the effective list]
    o -- no --> ob["compare build and mapped files only.<br/>Other items: not compared, other build"]
    ob --> d
    i --> d{item differs?}
    d -- no --> s[count it as the same]
    d -- yes --> f{"path under /tmp, /dev/shm, /proc,<br/>or executable memory with no file?"}
    f -- yes --> u[hint: unknown]
    f -- no --> img{image digest as<br/>in the baseline?}
    img -- "differs, item is build or mapped" --> v[hint: version]
    img -- "same, item is a name or a range" --> c[hint: config]
    img -- "any other case" --> u
```

A result of another build: when the build ID differs from the baseline, the MCP server
compares the build and the mapped files only. It shows one `build` line, and marks the
ranges, the names, the hot functions, and the thread roles as "not compared: other
build". A new version changes them all, so after a rollout each of them only adds
noise. If one of the two has no build ID, the image digest stands in for it.

A rebuilt binary is one difference. The executable of another build ID counts on the
`build` line only, and not again under `mapped`. The `mapped` line of `compare_baseline`
names the files that differ, such as `different: other build ID of /lib/libc.so.6`. It
gives the counts only when they differ, such as `expected 14 files, seen 15`.

The `build` line cuts a build ID after 12 characters when the two IDs are the same. When
they differ, it shows the start and the last 8 characters of each. When those are the
same too, it shows the full IDs. So two IDs that differ never look the same.

The hint classes, in this order:

- `unknown` for a path outside the image: a new mapped file under `/tmp`, `/dev/shm`, or
  `/proc`, also when the image digest changed. A rollout does not explain a file there.
- `unknown` for executable memory with no file, of a deleted file, or of a memfd, when
  its count is above the range of the baseline.
- `version`: the image digest differs from the baseline, and the item is the build ID or
  a mapped file. A rollout explains it.
- `config`: the image digest and the build ID are the same, and the item is a name or a
  range. The cause is outside the binary: configuration, environment, or load.
- `unknown`: every other case. For example, a new build ID or a new mapped file with the
  same image digest. That is a binary that changed inside the same image, which a manual
  fix, `LD_PRELOAD`, or an exploit can cause.

The card names no exploit (decision 7). Each line gives a fact, not a verdict.

A crash card with the section:

```text
CRASH    SIGSEGV in checkout (go)
WHEN     2026-12-14 09:12:40 UTC
POD      shop/checkout-7d9f8b6c4-x2xkq (container app)
NODE     ip-10-0-3-17
IMAGE    sha256:5891155db791a361caa77749d09687b1ae2edd24474c6d9ab818ae0038494559
BUILD    go example.com/checkout v1.8.2, vcs a1b2c3d, go:Xk3f9aB2c...
WHERE    handler.go:88 main.applyFill()
BASELINE shop/checkout-v1-8, approved by bob. 3 of 7 items differ. Each line is a hint, not a verdict.
  mapped     expected 14 files     seen 15, new /tmp/.cache/libhook.so, no build ID   unknown
  threads    expected 6 to 60      seen 212                                           config
  env names  expected 23 names     seen 24, new FEATURE_CHECKOUT_V2                   config
THREADS  58 total → 8 unique stacks
```

The `env names` line appears only with `baselines.names: true` (BL7).

A result of another build, after a rollout:

```text
BASELINE shop/checkout-v1-8, approved by bob. 1 of 3 items differ, 4 not compared: other build. Each line is a hint, not a verdict.
  build      expected v1.8.2 go:Xk3f9...   seen v1.9.0 go:Pq7a2...   version
```

Size limits, inside the B1 budget:

- The card section has the head line and at most 10 lines of differences. Each line
  shows at most 3 new or missing names or files, then "and n more". Each line stops at
  200 characters. The whole section stops at 2,000 characters.
- Differences of a class that `baselines.show` leaves out are counted in the head line,
  not shown.
- `compare_baseline` shows every item. Its result keeps the B1 budget, and a cut result
  ends with the B1 note.
- `compare_baseline` names the matching baselines that wait for an approval, in one note,
  at most 5 names, then "and n more". A name passes through `Clip`. The note holds the
  names only. No value of such a baseline reaches the output, and the comparison never
  uses it.
- No line holds a value of the process. A line holds names, counts, ranges, paths, and
  build IDs only.

### A new version

A new release has a new build ID, and often new libraries. The options are in decision
4. Decision 4b: the recorder records a new baseline for the new version, with
`spec.replaces` set to the old one. A person approves it. The old baseline stays active
for `keepReplaced` (default 7 days) after that approval, so both versions match during a
slow rollout. The MCP server ignores the old one after that time. No controller writes a
status for this. The time comes from the approval time of the successor, from
`metadata.managedFields`. The shorter of `baselines.keepReplaced` and the
`spec.keepReplaced` of the successor applies. While both count, the baseline of the same
build as the result wins, and else the newest approval.

A successor counts only if its `spec.selector` is the same as the selector of the
baseline that it replaces: the kind, the name, and the container. A successor of another
workload ends nothing, because its `spec.replaces` is probably a wrong name.
`compare_baseline` then has a note with the names of the two baselines, for a result of
either workload. `corectx baseline record` refuses such a `--replaces`, and also one that
names no baseline of the namespace. A baseline that a person writes with `kubectl` can
still have a wrong name, so the MCP server does not depend on the check of the recorder.

Until a person approves the new baseline, each crash of the new version shows its build
ID with the hint `version`. The image digest changed too.

### Security and trust

- A baseline is data that the target influenced. Names, paths, and versions in it are
  model input for the agent that reads the card. They pass through `CleanName` and the
  length limits when corectx records them, and again when the MCP server shows them.
- An attacker who controls the app at recording time can shape the proposal, for example
  with an extra library. So a recording is only a proposal, and a person approves it. The
  marks for items that are not in every source help the approver to see an outlier.
- A baseline shows the software of an app: library paths and versions. Only the reader
  role can see it. The MCP server shows it to each agent that can call the tool, the
  same as crash cards today. The chart value `live.namespaces` limits the namespaces.
- A false difference is a hint. A missed difference is possible too: an attacker who
  runs inside a mapped library with the right build ID gives no difference. The docs say
  that a baseline is not an intrusion detection system.
- The "values read" event of R2 does not apply, because a comparison reads no values. The
  MCP server logs one "baseline compared" event with the result ID, the baseline name,
  and the count for each hint class.

### How we build M6

Each stage is one PR, built test first, with the rules in "How we build each stage" of
M3.5.

| Stage | Result | Size | Needs |
| --- | --- | --- | --- |
| BL1 | the build ID and Go build information on the cards and in `meta.json` | small | nothing |
| BL2 | the `InspectBaseline` object, its schema, policy, roles, and chart values. No comparison | medium | nothing |
| BL3 | the owner, the image, and the mapped files in `meta.json`. Compare build ID and mapped files at a crash, and `compare_baseline` for crash IDs | medium | BL1, BL2 |
| BL4 | `corectx baseline record`, and the approval flow end to end | medium | BL3 |
| BL5 | ranges for threads, resident memory, and open files | small | BL3 |
| BL6 | compare at live results: `compare_baseline` for live IDs, the section on live cards, and a recording from `stats` results with `stats.json` | small | BL5 |
| BL7 | names of environment variables and arguments, off by default | medium | BL6 |
| BL8 | hot functions from L4, and thread roles from the stack cards | medium | BL6 |

BL1 is useful alone: the card names the build that crashed. BL3 is useful with a
baseline that a person writes and approves with `kubectl`, before the recorder exists.

Stop point after BL4. We build BL1 to BL4 first, and use them on the demo. Then Ben
decides on BL5 to BL8, from what the demo shows. BL4 is built, so the stop point is
reached. Ben decided on BL5 and BL6, and BL6 is built. Ben decided to build BL7 and BL8
now, without a real cluster. BL7 is built. Names stay off unless `baselines.names` is
true. BL8 is built. Hot functions and thread roles move with load and traffic. A
difference of either item is `config` when the image and the build match.

### BL1: the build ID

The node agent reads the build ID and the Go build information from `binary`, after the
helper wrote it. The helper stays short. A live Job reads them from its copy of the
executable. The card gets one `BUILD` line after `IMAGE`. The build ID on the card stops
after 12 characters. `meta.json` has the full value.

| # | Acceptance criterion | Test |
| --- | --- | --- |
| 1 | A C binary with `NT_GNU_BUILD_ID` gives `gnu:<hex>`, equal to `readelf -n` | `TestBuildIDGNU` |
| 2 | A Go binary gives `go:<id>`, the module, the version, the VCS revision, and the modified flag | `TestBuildInfoGo` |
| 3 | A binary with no note gives `sha256:<hex>` of the file | `TestBuildIDHash` |
| 4 | A note over 4 KiB, a bad ELF file, an ELF file with 65,535 program headers, and control characters in a version string give no error and no raw text on the card. The agent refuses the large header count before `debug/elf` reads the file | `TestBuildIDHostileELF` |
| 5 | The crash card has a `BUILD` line, and `meta.json` has `build` | golden cards, `TestMetaBuild` |
| 6 | The stacks, core, and profile cards have a `BUILD` line. `stats` without `full` has none, and says why in `meta.json` | `TestLiveMetaBuild` |
| 7 | The crashers in `make e2e` print a `BUILD` line for C and for Go | `make e2e` |
| 8 | A file over 512 MiB, or a hash that runs over 10 s, gives no build ID, and `meta.json` names the reason. A live Job stops the hash 30 s before its deadline | `TestBuildIDHashLimits` |

What BL1 built:

- `analyse.ReadBuild` in `internal/analyse/build.go` reads the build. The limits are
  named constants in that file: `maxProgHeaders`, `maxSectHeaders`, `maxNoteBytes`,
  `maxText`, and `DefaultHashLimits`. `analyse.IsGo` uses the same header check, so
  `analyse.Run`, `FrameVars`, and `live.SnapshotPID` never give a target file to
  `debug/elf` without it. `debug/elf` reads the file through a reader with a budget of
  64 MiB (`maxGoInfoBytes`). Both functions refuse a file that is not a regular file,
  and never wait on a FIFO. The card cuts the module and the version to 80 characters
  (`cardTextRunes`). `meta.json` keeps 300.
- A Go binary with a Go build ID note gets `go:<id>`, also when it has a GNU note. A file
  with a bad header gets no note and no Go information, but it still gets the hash.
- `meta.json` has `build` with `id`, or with `none` and the reason, for example
  `"none": "file over 512 MiB"`. The card shows that as `none: file over 512 MiB`.
- The controller gives the stacks, core, profile, and stats Jobs their deadline in
  `CORECTX_LIVE_DEADLINE`. The controller sets it before it creates the Job, so the time
  is never later than the real deadline.
- `stats` reads no executable, also with `full`. Its `meta.json` has
  `"none": "stats reads no executable"`. BL5 changes this for `full`.
- `go build main.go` records no main module. So the card of the Go crasher in `make e2e`
  has only the Go build ID, and the check of criterion 7 accepts that.

### BL2: the InspectBaseline object

The chart installs the custom resource, the second admission policy, and the four roles
only with `baselines.enabled`. The MCP server does not read the object yet.

| # | Acceptance criterion | Test |
| --- | --- | --- |
| 1 | The policy refuses: a recorder that is not the caller, a new baseline with an approval, an approver that is the recorder, an approver that is not the caller, a change to an approval, an owner reference, and a new finalizer | `make e2e-kind`: `baseline-policy` |
| 2 | The API server refuses a bad build ID, a path over 300 characters, more than 512 mapped files, more than 20 sources, and a range with `min` over `max` | `make e2e-kind`: `baseline-schema` |
| 3 | Only `spec.approval` can change after create, also when the policy is missing | `make e2e-kind`: `baseline-schema` |
| 4 | The four roles have the verbs in the table above, and no role but the admin can delete | `make e2e-kind`: `baseline-rbac` |
| 5 | The chart installs nothing of M6 without `baselines.enabled`, and refuses a bad `baselines.*` value | `helm template` check in `make lint` |

What BL2 built:

- `deploy/helm/corectx/templates/baselines.yaml` holds the resource, the policy
  `corectx-inspectbaseline` and its binding, and the four roles. It also checks each
  `baselines.*` value, also when `baselines.enabled` is false.
- `spec.expected` holds `image`, `build`, `mapped`, and `ranges` (`threads`, `rssMiB`,
  `files`). BL7 adds `names`, and BL8 adds `hotFunctions` and `threadRoles`. The rule
  "only spec.approval can change" compares `spec.expected` as a whole, so a new item
  needs no new rule.
- `spec.sources` is optional, so that a person can write a baseline with `kubectl` before
  the recorder of BL4 exists.
- A name, a version, or a user name has no control or format character
  (`^[^\p{Cc}\p{Cf}]+$`). A mapped path starts with `/`. `image` is a digest, with an
  optional image name before `@`.
- The MCP server gets the reader role in `live.namespaces`, or in every namespace, also
  without `live.enabled`.

### BL3: compare build ID and mapped files at a crash

The node agent records the owner of the pod: the controller owner reference, and for a
ReplicaSet, the owner of the ReplicaSet. That needs `get` on ReplicaSets. It writes the
list of executable mappings, each with its build ID, to `meta.json`, and the count of
executable memory with no file, of a deleted file, and of a memfd. The controller
passes the owner and the image digest to the live Job for `ResultMeta`.

| # | Acceptance criterion | Test |
| --- | --- | --- |
| 1 | `meta.json` of a crash names the owner Deployment, through the ReplicaSet. A read that hangs ends after 5 s. The controller passes the owner and the image digest to a live Job | `TestMetaOwner`, `TestJobOwner` |
| 2 | `meta.json` lists each executable mapping once, with its build ID, and at most 512 | `TestMetaMapped` |
| 3 | A baseline with no approval gives no section and no comparison, also with a `managedFields` entry that claims `spec.approval.at` | `TestBaselineNeedsApproval` |
| 4 | A new build ID with a new image digest gives `version`. A new build ID or a new mapped file with the same image digest gives `unknown` | `TestBaselineHints` |
| 5 | The card section has the head line with "a hint, not a verdict", at most 10 lines, and at most 2,000 characters | `TestBaselineSection`, `TestBaselineSectionLimits` |
| 6 | `compare_baseline` refuses a bad ID, and a namespace that differs from `meta.json` | `TestCompareBaselineInputs` |
| 7 | `compare_baseline` shows each item as the same, different, or not compared, within the B1 budget | `TestCompareBaseline` in `server_test.go` |
| 8 | A path with control characters, from a fixture, shows cleaned on the card and in the tool | `TestBaselineCleansNames` |
| 9 | Of two matching baselines, the newest approval wins. A replaced one counts until `keepReplaced` ends | `TestBaselineChoice` |
| 10 | `meta.json` counts executable memory with no file, of a deleted file, and of a memfd. `[vdso]` and `[vsyscall]` do not count, and a deleted memfd counts as memfd only | `TestMetaExecNoFile` |
| 11 | A count above the range of the baseline gives `unknown` with its fact line. A JIT fixture within its range gives no line | `TestBaselineExecNoFile` |
| 12 | A new mapped file under `/tmp`, `/dev/shm`, or `/proc` gives `unknown`, also when the image digest changed | `TestBaselinePathOutsideImage` |
| 13 | A baseline with an approval time in the future does not win over a newer real approval. The time comes from `metadata.managedFields`, not from `spec.approval.at`. A time before the creation does not count, and two entries that set `spec.approval.at` do not count (issue 116) | `TestBaselineApprovalTime` |
| 14 | The hashes of all mapped files of one crash stay within 1 GiB and 30 s. A file over the total gets no build ID and a reason. A file with a build ID note keeps its build ID | `TestMappedHashTotal` |
| 15 | The API server writes the approval time. The policy refuses each update of an approved baseline, also of `metadata.managedFields`. Without the policy, a client can forge the time. An approval that carries a forged entry in the same update, and a planted entry at create before a real approval, each give one entry with the time of the API server, or a baseline that the MCP server ignores | `make e2e-kind`: `baseline-approval-time` |

Criterion 1 got the controller part, because the stage text above asks for it. Criteria
13 to 15 are new: 13 and 15 for issue 116, and 14 for the total hash limit. The review of
the PR added the planted entry to 3, the two entries to 13, and the two kind checks to 15.

What BL3 built:

- `analyse.ExecMaps` and `analyse.ReadBuildIDs` in `internal/analyse/maps.go`. The helper
  writes `mapped` and `exec_memory` to `meta.json`. The node agent then reads each build
  ID from the copy under `root/`, with the limits of BL1 for each file and the total
  limit `MappedHashTotal`. It reads no Go build information of a mapped file, so
  `debug/elf` never sees one.
- BL3 sits on the fix of 0.14.2 (GHSA-483w-jg46-2mm4). The helper copies through
  `analyse.CopyPath` and `analyse.CreateCopy`. The node agent finds each copy only through
  `analyse.CopyPath` and an `os.Root` handle on `root/`, opens it with `O_NOFOLLOW`, and
  reads no build ID if `checkCopies` refuses the folder.
- `meta.json` lists a memfd only in the count, never in `mapped`, and the helper copies no
  memfd. A path that `Clip` changes gets no build ID, because the node agent finds the
  copy by the path in `meta.json`. `exe: true` marks the executable, which has the build ID
  of `binary`.
- The node agent gets `get` on ReplicaSets. It reads the owner with a limit of 5 s
  (`kubeTimeout`). If the read fails, the owner is the ReplicaSet, and `meta.json` names
  the error. A pod with no controller has the owner `Pod` and its own name.
- The controller gets `get` on ReplicaSets. It passes `CORECTX_LIVE_OWNER_KIND`,
  `CORECTX_LIVE_OWNER_NAME`, and `CORECTX_LIVE_IMAGE_ID` to the Job, and `ResultMeta`
  has `owner`, `container`, and `imageID`.
- The schema of BL2 had no place for the count range of executable memory. BL3 adds
  `spec.expected.execMemory` with `noFile`, `deleted`, and `memfd`. Inside `execMemory`,
  a missing range means 0. BL6 added: a baseline with no `execMemory` at all gives "not
  compared: the baseline has no count of executable memory".
- The baseline types, the comparison, and the recorder of BL4 are in `internal/baseline`.
  The tool `compare_baseline` and the card section are in `internal/mcpserver/compare.go`.
- The MCP server lists `compare_baseline` only with `baselines.enabled`. It compares the
  build, the mapped files, and, with the item `mapped`, the executable memory. Each other
  item of the effective list is "not compared", with the reason. The chart passes
  `baselines.compare`, `show`, `names`, and `keepReplaced`. BL4 and BL5 pass the other
  values when they use them.
- The section comes after the `WHERE` line. A name on the card keeps its last 40
  characters, so that the line still shows the fact and the class. The tool shows every
  name, the approval time, and a note for each matching baseline that does not count.
- A crash of BL3 gives 8 lines of differences at most, so a direct test of the section,
  `TestBaselineSectionLimits` in `internal/baseline`, checks the limits of 10 lines and
  2,000 characters.

### BL4: record and approve

| # | Acceptance criterion | Test |
| --- | --- | --- |
| 1 | `corectx baseline record` builds the proposal from the sources: `build` and `image` from the sources, the union of mapped files, and the ranges of executable memory only (`noFile`, `deleted`, `memfd`), each from the lowest to the highest count. It writes no thread, resident memory, or open file range (BL5). `spec.sources` lists the IDs, and each text from a source is cleaned again | `TestRecordProposal` |
| 2 | Sources with two build IDs, two image digests, two owners, or two containers, and a mapped path with two build IDs across sources, give an error that names the difference and the sources. A union of more than 512 mapped files gives an error with the count | `TestRecordRefusesMixed` |
| 3 | An item that is not in every source has a mark in the printed proposal. A file with no build ID shows the reason from the source, cleaned | `TestRecordMarksOutliers` |
| 4 | The created object has no approval, and the recorder of the kubeconfig from a `SelfSubjectReview`. `--dry-run` creates nothing. `--replaces` sets `spec.replaces`. It must name a baseline of the same workload, also with `--dry-run`. A refusal of the API server shows as it is | `TestRecordCreates`, `TestRecordReplaces` |
| 5 | Record, approve as a second user with `kubectl --as`, then `compare_baseline` on a crash of the demo gives no difference. A crash of a new image and build gives a `version` hint | `make e2e-kind`: `baseline-flow` |
| 6 | The command refuses, before it reads S3 or calls the API server: a live ID, a bad crash ID, the same crash ID twice, more than 20 sources, and a bad `--namespace`, `--name`, or `--replaces`. It refuses, before it calls the API server: a `meta.json` whose `id` differs from the requested ID, a namespace that differs from `--namespace`, and a `meta.json` over the size limit | `TestRecordInputs` |
| 7 | A source with no mapped list, no owner, no build ID, no image digest, or no count of executable memory gives an error that names the source and what is missing. A crash from before BL3 is such a source. A source whose mapped list has the same path twice gives an error that names the source and the path | `TestRecordIncompleteSource` |
| 8 | The admission policy refuses a create and an update of a baseline whose `spec.sources` has fewer entries than `baselines.recordings`. A baseline with no `spec.sources` is allowed. The API server refuses the same source twice. The rendered rule holds the chart value | `make e2e-kind`: `baseline-recordings`, `helm template` check in `make lint` |

Criterion 1 said "the ranges". BL4 records only the ranges of executable memory, because
a crash has no thread count, resident memory, or open files before BL5. Criterion 2 lost
"fewer than `baselines.recordings`": the CLI does not read the chart values, so the
admission policy checks the count (criterion 8). Criterion 2 got the image digest and
the mapped path with two build IDs, because a mixed proposal hides a version change.
Criteria 6 to 8 are new: 6 and 7 for the inputs from S3 and the command line, and 8 for
the count rule. The review added the same path twice to 7, because BL3 lists a path with
control characters cleaned, next to a real file with the same cleaned path. The review
also added the reason of a file with no build ID to 3, because the approver needs it.

What BL4 built:

- `corectx baseline record` in `cmd/corectx`, and `baseline.Record` in
  `internal/baseline/record.go`. The command reads S3 with `capture.S3FromEnv`, as stdio
  mode does, and the API server with `kubeConfig(true)`, in the context
  `CORECTX_KUBE_CONTEXT` or the current context.
- It checks every flag before it reads S3: the namespace, `--name` and `--replaces` as
  DNS-1123 subdomains, each `--from` against the crash ID pattern, no live ID, no ID
  twice, and 20 sources at most. It reads each `meta.json` with a limit of 4 MiB
  (`maxMetaBytes`). A `meta.json` with 512 mapped files holds about 1 MiB.
- It reads only `meta.json`, because a crash has no `stats.json`. The ranges of threads,
  resident memory, and open files come in BL5.
- `image` is the digest only, without the image name, because the schema pattern allows
  no capital letters in a name. `build` comes from the first source. All sources have
  its build ID.
- The order of the checks: each source is complete, then the owner, the container, the
  build ID, the image digest, and the build ID of each mapped path, then 512 mapped
  files at most. The first failed check stops the command.
- The recorder is the user name from a `SelfSubjectReview`. `--dry-run` also does the
  review, so that the proposal names the recorder, but it creates nothing.
- The admission policy refuses `spec.sources` with fewer entries than
  `baselines.recordings`, on create and on update, except during a delete. The rule
  stops a mistake. The approver is the real gate, because a baseline with no
  `spec.sources` passes. `spec.sources` is a set (`x-kubernetes-list-type: set`), so no
  source counts twice. In a set, the order of the sources can change after create.
- `make e2e-kind` now installs the node agent in the section `baseline-flow`, so it
  changes `kernel.core_pattern` of the host, and restores it at the exit.

### BL5: ranges

The helper reads `Threads` and `VmRSS` from `/proc/<pid>/status`, and counts
`/proc/<pid>/fd`, before it reads the core. `stats` with `full` writes `files` to
`stats.json`. A range compares the value at a crash. BL6 compares each sample of a stats
result. The count of `fd` lists the names in the folder, and never follows a link. The PR
changes the helper rule in AGENTS.md, as "Names of environment variables and arguments"
says.
`stats` with `full` records the build in `meta.json` in BL5, so a range can tell a result
of another build.

| # | Acceptance criterion | Test |
| --- | --- | --- |
| 1 | `meta.json` of a crash has the thread count (`threads`), the resident memory (`rss_kb`), and the open files (`files`). The helper reads at most 64 KiB of `status` | `TestCollectCounts` |
| 2 | `stats.json` with `full` has `files` in each sample, and `meta.json` of `stats` with `full` has `build` | `TestStatsFiles` |
| 3 | The range is the recorded range widened by the tolerance, and a baseline can only narrow the org tolerance | `TestBaselineTolerance`, and `TestRSSMiB` for the rule of `rss_kb` to MiB |
| 4 | A value out of range, with the same build, gives `config` | `TestBaselineRangeHint` |
| 5 | A result with another build ID shows one `build` line, and marks the ranges as "not compared: other build" | `TestBaselineOtherBuild` |
| 6 | The count of `/proc/<pid>/fd` lists the folder only. A fixture with a link to a FIFO and to a missing file gives the right count, and opens neither | `TestCollectFDCountNoFollow` |
| 7 | The PR changes the helper rule in AGENTS.md: `status` and `fd` are views of the kernel, not files of the target | manual: the AGENTS.md diff in the PR |
| 8 | `corectx baseline record` writes ranges for threads, resident memory, and open files from its crash sources | `TestRecordRanges` |
| 9 | The `meta.json` of a real crash has `threads`, `rss_kb`, and `files` above zero | `make e2e-kind`: `baseline-flow` |

Criteria 1 and 2 got the names in `meta.json`, the 64 KiB limit, and the build of `stats`.
Criteria 8 and 9 are new. The review asked for criterion 9 in `make e2e`. But `make e2e`
uses `kernel.core_pattern=core` and `corectx analyse`, and never runs the helper, so it
has no `meta.json`. The section `baseline-flow` of `make e2e-kind` checks a real crash of
the Deployment `crashy` that the node agent captured. A recording from `stats.json` moved
to BL6, so that this text and the message of the recorder ("A baseline from live results
comes in BL6") agree.

What BL5 built:

- `analyse.CountFDs` in `internal/analyse/fdcount.go` counts the names in a folder with
  `Readdirnames`, in chunks of 1,024. It never calls `Lstat`, `Readlink`, or `open` on an
  entry, because an entry of `fd` can link to a FIFO or a device. It stops at
  `maxFDCount`, 1,048,576 names. The helper and `stats` both use it.
- The helper writes `threads`, `rss_kb`, and `files` to `meta.json`. It reads `status`
  through a limited reader of 64 KiB (`maxStatus`). A failed read leaves the value out,
  and the `errors` list of `meta.json` names the reason. A count that stops at the limit
  is in that list too. The capture never stops for these values.
- `stats` with `full` writes `files` in each sample of `stats.json`, and the `FILES` line
  of the card comes from the last sample. It copies only the executable into
  `/tmp/stats` with `CopyExe`. `CopyExe` uses `CopyMapped`, the safe path of stacks, with
  the mapping of the executable only and a limit of 512 MiB (`exeLimits`). Then it reads
  the build of the copy with the BL1 limits. Without `full`, `stats` reads no
  executable, as before.
- The copy and the hash together stop `hashMargin` (30 s) before the Job deadline
  (`CORECTX_LIVE_DEADLINE`), so the Job can still upload. At the limit, the result keeps
  its samples and its card, and `meta.json` has `"none": "the copy of the executable ran
  over the time limit"`.
- The Job of `stats` with `full` gets a `/tmp` of 1Gi (`statsScratch`), not the 3Gi of
  stacks. It holds one executable of at most 512 MiB, the BL1 hash limit, with a margin.
  The `/tmp` of stacks, core, and profile does not change.
- The chart passes `baselines.tolerance` to the MCP server as JSON in
  `CORECTX_BASELINES_TOLERANCE`. A missing item keeps the default of decision 5. For each
  item, the MCP server uses the smaller of the org value and `spec.tolerance` of the
  baseline.
- The widened range: low = floor(min × (1 − t)), high = ceil(max × (1 + t)), and low
  never below 0. So 12 to 40 threads at 50% gives 6 to 60.
- Resident memory compares in MiB: `baseline.RSSMiB` gives ceil(`rss_kb` / 1024). So 0 kB
  is 0, 1 kB and 1,024 kB are 1, and 1,025 kB is 2. The recorder and the comparison both
  use it.
- With the same build, `compare_baseline` and the card compare `threads`, `rss`, and
  `files` when the item is in the effective list. A value out of range gives a line such
  as `threads  expected 6 to 60 seen 212  config`. The class is `config` with the same
  build and the same image digest, and `unknown` with the fact in every other case. A
  crash with no value keeps the reason "a crash result has no …". A baseline with no
  range for the item gives "not compared: the baseline has no range".
- `corectx baseline record` writes `spec.expected.ranges` with `threads`, `rssMiB`, and
  `files`, from the lowest to the highest value of all sources. If a source has no value
  for an item, the proposal has no range for that item, and a note names the source. The
  proposal always notes that ranges from `stats` results are better, because all its
  sources are crashes (decision 5).

### BL6: live results

`corectx baseline record` takes live IDs, and reads `stats.json` of a `stats` result. A
range is then the lowest and the highest value of all samples. This part moved from BL5.

BL6 comes in two PRs. The first PR is for `stats` results. The second PR adds `stacks`
and `core` results: their mapped list, their cards, and their live IDs in the recorder.

| # | Acceptance criterion | Test |
| --- | --- | --- |
| 1 | `compare_baseline` takes a live ID of a `stats` result | `TestCompareBaselineLive` |
| 2 | The stats, stacks, and core cards from `get_live` have the section. A ping or a profile card has none | `TestLiveCardsBaseline` |
| 3 | A `stats` result without `full` names build and mapped files as "not compared", with the reason. Its `files` line has its own reason: a `stats` result without `full` counts no open files | `TestBaselineNotCompared` |
| 4 | At a `stats` result, each sample is compared with the range. The line counts the samples out of range, and shows the highest or the lowest value, for example `threads expected 6 to 60, 3 of 60 samples above, highest 212` | `TestBaselineSamples` |
| 5 | A `stacks` or `core` result has a mapped list with build IDs, at most 512, and a count of executable memory in `meta.json`, and compares them. Its ranges are "not compared: a stacks result has no ranges" | `TestLiveMetaMapped`, `TestCompareBaselineLiveStacks` |
| 6 | `corectx baseline record` takes live IDs of `stats` results, reads `meta.json` and `stats.json` with a size limit, and makes each range from the lowest and the highest sample. It refuses a live source whose namespace differs from `--namespace`. With no mapped list in any source, the proposal has no mapped files, and a note says so | `TestRecordLive` |
| 7 | `compare_baseline` refuses a bad live ID, a live ID when live inspection is off ("live results need live.enabled"), and a namespace that differs from `meta.json` | `TestCompareBaselineLiveInputs` |
| 8 | A `stats` result with `full` has a build ID in `meta.json`, and `compare_baseline` for that live ID shows the ranges as compared. A `stacks` result lists the executable with a build ID, and counts executable memory. A recording from two `stats` results and one `stacks` result compares a second `stacks` result with mapped files and executable memory as the same | `make e2e-kind`: `baseline-live` |
| 9 | A hash of the mapped files that reaches the margin of 30 s before the Job deadline keeps the result: the card, `crash.json` of a `stacks` result, the upload of a `core` result, and a reason for each file with no build ID. The hash starts after the target is resumed, and `PAUSE` does not hold its time | `TestLiveMappedSlowHash`, `TestLiveHashAfterResume` |
| 10 | A mapped path that the cleaning changes gets a reason and no build ID, as at a crash. Of `/lib/x\x01.so` and `/lib/x?.so`, only the second gets its build ID | `TestLiveMappedCleanedPath` |
| 11 | `compare_baseline` refuses a `profile` or `ping` result with a message that names the kinds it takes | `TestCompareBaselineLiveInputs` |
| 12 | `corectx baseline record` takes live IDs of `stacks` and `core` results. They give mapped files and executable memory, a `stats` result gives ranges, and a crash gives both. All sources have the same build. It refuses a `profile` or `ping` result | `TestRecordLiveStacks` |

Criterion 1 got "of a `stats` result", because of the split in two PRs. The second PR
moved the stacks and core cards back into criterion 2. Criteria 4 to 8 are new. The
review of the second PR added criteria 9 to 11, and the second PR added 12 and the
`stacks` part of 8. The review changed criterion 6:
a proposal needs no source with a mapped list, so that a baseline can come from `stats`
results only.

Two decisions of the review:

1. A `stats` result without `full` has no build ID. The rule of `sameBuild` applies: the
   same image digest counts as the same build, and the ranges are compared. With
   another image digest, the ranges are "not compared: other build". With no digest on
   one side, they are "not compared: no build ID, and no image digest on one side".
2. A `stats` source needs no mapped list. With no mapped list in any source, the proposal
   has no mapped files, and a note says so. All sources still need the same build, so
   the recorder refuses a `stats` source without `full` as an incomplete source.

What BL6 built, part 1:

- `baseline.ReadLive` in `internal/baseline/live.go` reads `meta.json` of a live result
  with the limit of 4 MiB (`maxMetaBytes`), and `stats.json` of a `stats` result with a
  limit of 1 MiB (`maxStatsBytes`). 31 samples hold about 6 KiB. The MCP server and the
  recorder both use it. The MCP server reads with the read key of the live bucket, as
  `get_live` does. The `Store` interface got `Open` for the limited read.
- One comparison, `CompareResult`, for a crash and a `stats` result. The rules for a
  crash do not change, except one reason: a baseline with no mapped files gives "not
  compared: the baseline has no mapped files", and a result with none gives "not
  compared: the result has no mapped files".
- A `stats` result without a build ID shows the build as "not compared", with the reason
  from `meta.json`, for example `stats reads no executable`. Mapped files are "not
  compared: a stats result copies only the executable" with `full`, and "a stats result
  without full reads no executable" without it. Executable memory is "not compared: a
  stats result has no count of executable memory". The Job reads no new files.
- A range compares each sample. All samples in range give
  `same: 11 samples from 20 to 20, expected 6 to 60`. Else the line counts the samples
  above and below, with the highest and the lowest value, for example
  `threads  expected 6 to 60, 3 of 60 samples above, highest 212   config`.
- `get_live` adds the section at the end of a `stats` card, which has no `WHERE` line. Other
  kinds of live result get no section in this part.
- `compare_baseline` takes a crash ID or a live ID. It refuses a live ID with "live results
  need live.enabled" when live inspection is off, and another kind than `stats`.
- `corectx baseline record` takes live IDs of `stats` results, and reads the live bucket
  as the MCP server does in stdio mode (`CORECTX_LIVE_BUCKET`). It refuses a `stacks` or
  `core` result with a message that names the second PR, and other kinds as results with
  no items. A range comes from all values of all sources. The note of decision 5 shows
  only when all sources are crashes. A mark on a mapped file counts the sources with a
  mapped list. With no count of executable memory in any source, the proposal has no
  `execMemory`, and a note says so. So a baseline from `stats` results only does not
  compare executable memory: the comparison shows "not compared: the baseline has no
  count of executable memory". A part missing inside `execMemory` still counts as 0.
- `ReadLive` refuses a bad live ID before any read of the store. A `stats.json` with no
  samples gives no values. The comparison shows each range as "not compared: the result
  has no samples". The recorder follows the rule of BL5: a source with no value for an
  item gives no range for that item, and a note names the source.
- The schema and the admission policy of `InspectBaseline` need no change: neither
  requires `spec.expected.mapped` or `spec.expected.execMemory`.
- The second PR adds the mapped list of `stacks` and `core` results, their cards, and
  their live IDs in the recorder.

What BL6 built, part 2:

- The `stacks` and `core` Jobs write `mapped` and `exec_memory` to `meta.json`, with the
  JSON names of a crash. The copy function (`CopyFiles`) returns the text of
  `/proc/<pid>/maps` that it read, and `readMapped` in `internal/live/snapshot.go` uses
  that same text with `analyse.ExecMaps`. The Job reads nothing new from the target.
- `readMapped` runs after the debugger ended and the Job resumed the target, so the hash
  never adds to the pause. It reads each build ID from the copy with
  `analyse.ReadBuildIDs`, with the BL1 limits for each file and `MappedHashTotal` for all
  files. The hash stops `hashMargin` (30 s) before the Job deadline. The result then goes
  up as normal, and each file with no build ID has the reason, for example `the Job
  deadline is less than 30 s away`.
- A path goes through `Clip`, as at a crash. A path that `Clip` changes gets no build ID,
  so two files that clean to the same text never share one. A file that the copy skipped
  gets the reason of the copy, for example `not copied: deleted: the file is gone from its
  path`. The executable gets the build of `build`.
- `CompareResult` compares the build, the mapped files, and the executable memory of a
  `stacks` or `core` result as for a crash. Each range is "not compared: a stacks result
  has no ranges", or the same with `core`.
- `compare_baseline` takes crash IDs and live IDs of `stats`, `stacks`, and `core`
  results. Another kind gets `compare_baseline takes crash IDs and live results of the
  kinds stats, stacks, and core. Live result <id> is a profile result.`
- `get_live` adds the section at the end of the text block of a `stacks` or `core` card.
- `corectx baseline record` takes live IDs of `stacks` and `core` results. Such a source
  needs a mapped list and a count of executable memory, as a crash does. It gives no
  ranges, so the ranges come from the crash and `stats` sources only. With no such
  source, the proposal has no ranges, and a note says so. A `profile` or `ping` result
  gets a message that names the kinds the command takes.
- The S3 policy of the recorder does not change: it already reads `meta.json` of each
  live result.

### BL7: names of environment variables and arguments

| # | Acceptance criterion | Test |
| --- | --- | --- |
| 1 | The split of arguments follows the rules above, also for `--`, a lone `-`, `-Xmx2g`, and `--port 8080` | `TestArgNames` |
| 2 | A name that fails the pattern, or that holds a long token run, is counted, not shown | `TestNameRules` |
| 3 | No value reaches `meta.json`, the card, the tool, or a log. The fixture has `AWS_ACCESS_KEY_ID=AKIAIOSFODNN7EXAMPLE` | `TestNamesHoldNoValues` |
| 4 | Without `baselines.names`, no helper and no Job reads `cmdline` or `environ` | `TestNamesOff` |
| 5 | A live Job reads names only for stacks and core, not for profile, ping, or stats | `TestLiveNamesOnlyApproved` |
| 6 | A result with another build ID marks the names as "not compared: other build" | a case in `TestBaselineOtherBuild` |
| 7 | The PR changes the helper rule in AGENTS.md: `cmdline` and `environ` are views of the kernel, not files of the target | manual: the AGENTS.md diff in the PR |

What BL7 built:

- `analyse.ArgNames` keeps a token with one dash as the dash and its first letter only.
  `-pMyPass=word` gives `-p`, and `-kQUJDREVGRw==` gives `-k`. A token with two dashes
  keeps the part before `=`. `--db-url=postgres://...` gives `--db-url`.
- `analyse.EnvNames` cuts an entry at the first `=`. An entry with no `=` is counted as
  other, and it is not shown. A name that fails the pattern, or that holds a run of 32
  token characters, is counted as other too.
- `analyse.ReadProcText` reads at most 256 KiB (`MaxProcText`). At that limit, the read
  removes the last incomplete entry, and `ProcNames.Cut` says that the list is cut. A
  result keeps at most 256 names of each kind (`MaxNames`).
- The helper reads `/proc/<pid>/cmdline` and `/proc/<pid>/environ` only when
  `baselines.names` is true. The agent adds ` 1` to `core_pattern`, and the helper sets
  `CollectNames` from that argument. It writes names to `meta.json`. It never writes a
  value. A failed read names the reason, and the capture continues.
- The controller sets `CORECTX_BASELINES_NAMES=true` on a Job only for stacks and core,
  and only when `baselines.names` is true. ping, profile, and stats do not read the two
  files. BL8 can add names on a profile Job.
- With `baselines.names` off, a comparison shows "not compared: baselines.names is off".
  Another build shows "not compared: other build". A new name or a missing name is a
  hint. The same build and the same image digest give the class `config`.
- `corectx baseline record` writes the union of names. A source with no list for a kind
  gives no list for that kind, and a note names the source.
- The chart value `baselines.names` is false by default. The chart sets
  `CORECTX_BASELINES_NAMES` on the agent and the controller only when `baselines.enabled`
  and `baselines.names` are both true. The MCP server gets the variable when
  `baselines.enabled` is true. The Terraform variable `baselines_names` sets the chart value. The section `baseline-names`
  of `make e2e-kind` uses a crash of `uaf` with the fake secret `AKIAIOSFODNN7EXAMPLE`.
  The values `AKIAIOSFODNN7EXAMPLE`, `postgres://`, and `MyPass` are not in `meta.json`,
  the card, the tool, or the agent logs. The core file holds those values, as it always
  did. The kind check skips the core for that reason. The names `AWS_ACCESS_KEY_ID`,
  `--db-url`, and `-p` are in `meta.json`.

### BL8: hot functions and thread roles

Hot functions are the functions of a profile with at least 5% of the samples as their
own, at most 10. A difference is a function in the top 5 of a result that is not in the baseline. Thread
roles are the groups of a stack card: the role, the stack summary, and a count range. A
difference is a new stack with application code, or a count out of range.

| # | Acceptance criterion | Test |
| --- | --- | --- |
| 1 | A profile with a new top function gives one difference, with the function name cleaned | `TestBaselineHotFunctions` |
| 2 | A stack card with a new group of application code, or a count out of range, gives one difference | `TestBaselineThreadRoles` |
| 3 | A second profile of the C target in kind compares with a baseline that is recorded from a first profile, with no difference | `make e2e-kind`: `baseline-profile` |
| 4 | A result with another build ID marks the hot functions and the thread roles as "not compared: other build" | a case in `TestBaselineOtherBuild` |

What BL8 built:

- A profile stores its hot functions in `meta.json`, as `hot_functions`: the functions with at least 5% of the samples as their own, at most 10. Each name goes through `CleanName` and then `Clip`. A difference is a function in the top 5 of a result that is not in the baseline. A function that leaves the top 5 is not a difference.
- A crash, a stacks result, and a core result store the groups of the stack card, at most 20 (`maxGroups`). Each group keeps the role, the stack summary, the count, and whether the stack has application code. The existing `own` rule decides that. A difference is a new stack with application code, or a count outside the baseline range. A new stack that is only runtime or library code is not a difference.
- A profile has hot functions and no thread roles. A crash, a stacks result, or a core result has thread roles and no hot functions. A stats result has neither. The comparison uses the sentences "has no profile" and "has no thread roles".
- Another build ID marks both items "not compared: other build". The names are not shown.
- When the image and the build match, a difference is `config`. Load is already a cause of that hint for a name or a range, and these two items move with load. When the image or the build does not match, the difference is `unknown`. There is no new hint class.
- `compare_baseline` takes a profile result, and the profile card from `get_live` gets the `BASELINE` section. A ping result stays refused.
- `corectx baseline record` takes a profile result. The proposal is the union of hot function names. For thread roles, the proposal is the union of stacks, with a count range from the sources. A source with no list for a kind gives no list for that kind, and a note names the source.
- `spec.expected` adds `hotFunctions` and `threadRoles`. A function name, a role, and a stack summary use the clean-text pattern. The maximum length is 300 characters, the limit already used for a name from the target. A count range uses `corectx.baselineRange`. The rule "only spec.approval can change" compares `spec.expected` as a whole, so it needs no new rule.
- The default compare list includes `hotFunctions` and `threadRoles`. These items are on when baselines are on. They do not need `baselines.names`. There is no new chart flag.
- A crashing stack is not a thread role. The comparison and the recorder leave it out.
- Two stacks are the same when their function names are the same. An address, a line number, and an offset are not part of the key. A stack that is missing from a result is not a difference.
- A profile with fewer than 50 samples (`MinProfileSamples`) is not compared. The sentence is `not compared: too few samples`.
- A function name and a role go through `CleanName`. The length limit is 300 characters. They do not use the pattern of environment names. A C++ name and a Go name are kept.
- The recorder keeps at most 20 stacks (`MaxThreadRoles`). A note names that cap.
- The count range of a thread group is widened by the tolerance for threads, as the ranges of BL5 are. Sources with 4 and 4 at 50% give 2 to 6. The recorder writes the plain minimum and maximum.
- A baseline that holds 20 stacks does not judge a new stack. A result stores at most 20 groups, so a stack that is not in such a baseline can be a stack that missed the cut. The comparison then shows the line `new stacks` with `not compared: the baseline holds the limit of 20 stacks`. The count ranges of the known stacks still compare.
- `corectx baseline record` refuses a profile with fewer than 50 samples (`MinProfileSamples`), and the message names the source and both numbers.
- A function is hot only when its own samples are at least 5% of the samples of the profile (`hotSharePercent`). The profile Job applies the rule when it writes `hot_functions`. So one stray sample does not make a hot function. The card still shows the 10 top functions.
- A profile with 50 samples or more and no function at 5% has no `hot_functions` in `meta.json`. The comparison shows `same: 0 functions`, because such a profile has no new hot function. The recorder names it as a source with no list.
- `meta.json` holds the names and not the count of each function. So the comparison cannot apply the 5% rule to a result that is already stored.
- A frame with no symbol and no module has the name `[unknown]`. A frame with no symbol and a module keeps the name of the module, such as `[libc.so.6]`.
- The recorder keeps at most 10 hot functions (`MaxHotFunctions`), the limit of the schema. The names in the most sources come first, then the order seen. A note names both numbers when the recorder cuts the list.
- The section `baseline-profile` of `make e2e-kind` records one profile of `spin` and compares a second profile. It does not compare a profile with itself. No difference.

### Open decisions

Ben decided these on 12 December 2026: 1a, 2a, 3a, 4b, 5b, 6a, 7c, and 8a. The options and
the reasons stay below, for the record.

1. The selector: how a baseline matches a pod.

   | Option | What it means | Cost |
   | --- | --- | --- |
   | a. Owner workload and container | `Deployment` `checkout`, container `app` | the node agent gets `get` on ReplicaSets. A bare pod has no owner, so it matches by pod name |
   | b. Labels and container | a label selector, as a Service uses | `meta.json` must hold the labels of the pod. Two apps with the same labels share a baseline |
   | c. Image repository and container | `ghcr.io/shop/checkout`, without a tag | no Kubernetes lookup. Two workloads of one image with different settings share a baseline |

   Recommendation: a. It names one app, and it stays the same across versions.

   Decided: a. Owner workload and container.

2. Whether a baseline can loosen an org default.

   | Option | What it means |
   | --- | --- |
   | a. Tighten only | a baseline can add items and narrow tolerances, never remove or widen |
   | b. Loosen too | a baseline can remove an item or widen a tolerance |
   | c. Loosen when the org allows it | a chart value `baselines.allowLoosen`, default `false` |

   Recommendation: a. It is the smallest rule, and c can come later if a team asks.

   Decided: a. Tighten only.

3. Where baselines live.

   | Option | What it means | Cost |
   | --- | --- | --- |
   | a. Kubernetes objects only | RBAC and the admission policy protect them | a stdio user with no cluster access gets no comparison |
   | b. Also a copy in S3, next to the crashes | `baselines/<namespace>/<name>.json` after each approval | a second copy to keep in step, and a writer with an S3 key |

   Recommendation: a. `meta.json` already keeps the facts of each crash, so a comparison
   works later while the object exists.

   Decided: a. Kubernetes objects only.

4. How a new version is accepted.

   | Option | What it means | Cost |
   | --- | --- | --- |
   | a. A person adds the new build ID to the baseline | one object for all versions | the rule "an approval cannot change" breaks. The policy needs a second approval path |
   | b. A new baseline for each version, with `spec.replaces` | the old one stays for `keepReplaced` | one more recording for each release |
   | c. Accept a new build ID when the image digest changed too | no object changes, and the hint is `version` | mapped files and ranges of the new version are not checked until a new baseline exists |

   Recommendation: b, and the hint rule of c always applies.

   Decided: b. A new baseline for each version, with `spec.replaces`. The hint rule of c always applies.

5. How many recordings make a proposal, and the default tolerance of each range.

   | Option | What it means |
   | --- | --- |
   | a. 3 sources, 50% for each range | quick to start, more false differences |
   | b. 5 sources. Threads 50%, resident memory 100%, open files 50% | memory moves most with load |
   | c. No ranges by default | the recorder sets each range by hand |

   Recommendation: b. A crash shows the process in a bad state, so ranges from `stats`
   results are better than ranges from crashes. The recorder says so when all its
   sources are crashes.

   Decided: b. 5 sources. Threads 50%, resident memory 100%, open files 50%.

6. When the names of environment variables and arguments come.

   | Option | What it means |
   | --- | --- |
   | a. BL7, off by default with `baselines.names: false` | the other items ship first. An org turns names on |
   | b. In BL3, on by default | more hints early. The live Jobs read `cmdline` and `environ` from the start |
   | c. Never | no change to the L1b rule |

   Recommendation: a. A name can still tell much, for example `PAYMENT_PROVIDER_ACME_KEY`,
   and the reads change a rule of L1b.

   Decided: a. BL7, off by default with `baselines.names: false`.

7. The hint classes, and whether a card ever says "possible exploit".

   | Option | What it means |
   | --- | --- |
   | a. `config`, `version`, `unknown`, and never "exploit" | the card states the class only |
   | b. A fourth class, `possible exploit`, for some facts | for example a mapped file that is deleted, a memfd, or a new library with the same image digest |
   | c. a, and each `unknown` line names its fact | for example "new file, no build ID, same image digest". No verdict |

   Recommendation: c. A false "exploit" on a card costs an incident. The fact lets the
   agent and the person decide.

   Decided: c. The classes of a, and each `unknown` line names its fact.

   The fact lines of an `unknown` difference:

   | Fact | Example line |
   | --- | --- |
   | a path outside the image | `mapped  new /tmp/.cache/libhook.so, a path outside the image  unknown` |
   | a new file, same image digest | `mapped  new /usr/lib/libx.so.1, no build ID, same image digest  unknown` |
   | a new build ID, same image digest | `build  seen gnu:77b01e..., same image digest  unknown` |
   | executable memory with no file | `exec memory  expected 0 to 2 regions with no file, seen 5  unknown` |
   | executable memory of a deleted file or a memfd | `exec memory  expected 0 memfd regions, seen 1  unknown` |

   A JIT runtime, such as the JVM or Node.js, has executable memory with no file in
   normal use. Its baseline then has a range above 0, and only a count above that range
   gives a line.

8. Where the comparison runs.

   | Option | What it means | Cost |
   | --- | --- | --- |
   | a. The MCP server, when it reads a result | one place for crashes and live results. A later baseline applies to old crashes | the section is not in `card.md` in S3 |
   | b. The node agent and the Job, at capture | the section is in `card.md` | the privileged agent and each Job need Kubernetes reads of baselines. A Job has no token today |

   Recommendation: a. It gives no new rights to the privileged components.

   Decided: a. The MCP server, when it reads a result.

### Not in M6

- An MCP tool to record a baseline. Recording is a CLI command first.
- Continuous checks, alerts, or a controller that compares on a timer.
- Values of any kind, and hashes of values.
- JVM and Python apps, which follow M4.
- A comparison between two results without a baseline. `compare_crashes` compares
  stacks only.

### Risks

- An app that changes often gives many `version` hints until each new baseline is
  approved.
- A recording during an attack can approve the attack. The approval and the outlier
  marks reduce this risk. They do not remove it.
- Names of environment variables and arguments can still reveal private facts.
  Decision 6 keeps them off by default.
- The comparison is only as good as the facts that a result holds. A `stats` result
  without `full` gives a small part of the items.

## Milestones

1. **M1 (done):** CLI: `corectx analyse core binary` for C and Go, Markdown card, dedupe and ranking.
2. **M2 (done):** Kubernetes capture (DaemonSet, core_pattern, MinIO) and the `kind` demo.
   The demo uses Versity Gateway instead of MinIO, because the public MinIO images are
   no longer available. The agent works with any S3 store.
3. **M3 (done):** MCP server and the OpenCode demo.
   - **Tooling (done):** Helm chart, Terraform module, JSON and OTLP log outputs, and
     the release workflow to GitHub Packages.
   - **Claude Code (done):** `.mcp.json`, prompts, resources, and tool hints.
4. **M3.5 (done):** agent access. Each stage is built test first.
   - **S1 (done):** stdio transport, the S3 credential chain, and the build version.
   - **S2 (done):** bearer token for HTTP.
   - **S3 (done):** crash cards in the resource list.
5. **M4 (done):** redaction, deadlocks, and output size. Each stage is built test
   first. JVM and Rust move to a later milestone.
   - **R1 (done, 0.12.0):** redaction that the operator can configure.
   - **R2 (done, 0.12.0):** strict mode for live cores, and a record of each read of values.
   - **D1 (done, 0.13.0):** Go deadlocks.
   - **D2 (done, 0.13.0):** C lock cycles.
   - **B1 (done, 0.13.0):** one size budget for each tool result.
6. **M5 (done, 0.14.0):** live inspection of a running service. Each stage is built test
   first. Two criteria are proven on kind only, not on a real cluster node: L3 criterion
   15 and L4 criterion 7 (issue #50).
   - **L1a (done, 0.8.0):** `InspectRequest`, the approval policy, the controller, and a
     `ping` Job.
   - **L1b (done, 0.9.0):** process statistics, and the choice of container and process.
   - **L2 (done, 0.10.0):** live stack snapshot.
   - **L3 (done, 0.14.0):** core snapshot. The Job uploads the core as data extents to
     the live bucket, with three keys: write for the Job, read for the MCP server, and
     delete for the controller.
   - **L4 (done, 0.11.0):** CPU profile. Criterion 7, a profile on a real node, is proven
     on kind only. A GitHub runner with kernel 7.0.0 and perf 6.12 passed.
7. **M6 (done, 0.18.0):** baselines. corectx compares a crash or a live result with the
   approved, expected state of its app, and gives each difference a hint. BL1 to BL8
   are built.
   Ben decided to build BL7 and BL8 now, without a real cluster. Names stay off unless
   `baselines.names` is true. BL7 reads the names of environment variables and arguments.
   A name can reveal a private fact, so names stay off by default. BL8 is the stage most
   likely to give false differences. Hot functions and thread roles move with load, and
   only real traffic shows that noise.
   - **BL1 (done):** BL1 is built. The build ID and the Go build information are on the
     cards and in `meta.json`.
   - **BL2 (done):** BL2 is built. The chart installs the `InspectBaseline` resource,
     its admission policy, and its four roles with `baselines.enabled`.
   - **BL3 (done, 0.15.0):** BL3 is built. A crash card compares the build ID and the mapped
     files with an approved baseline, and `compare_baseline` shows each item.
   - **BL4 (done, 0.15.0):** BL4 is built. `corectx baseline record` proposes a baseline from
     crashes, and a second person approves it with `kubectl`.
   - **BL5 (done, 0.17.0):** BL5 is built. A crash records its thread count, resident memory, and
     open files, and the MCP server compares them with the ranges of the baseline.
   - **BL6 (done, 0.17.0):** BL6 is built. `compare_baseline`, the cards from `get_live`, and the
     recorder take `stats`, `stacks`, and `core` results. Each sample of a `stats` result
     compares with the ranges, and a `stacks` or `core` result compares its mapped files
     and its executable memory.
   - **BL7 (done, 0.18.0):** BL7 is built. The helper and the stacks and core Jobs
     record the names of environment variables and arguments when `baselines.names` is
     true. Names stay off by default. They never record a value.
   - **BL8 (done, 0.18.0):** BL8 is built. A profile stores the functions with at
     least 5% of the samples as their own, at most 10. A crash, a stacks result, and a core result store the
     groups of the stack card. A difference is a new top function, a new stack with
     application code, or a count outside the baseline range. The hint is `config` when
     the image and the build match.

## Findings from M2

These facts changed the design. Each one has a test or a demo step that shows it.

- The kernel runs the `core_pattern` helper in the host's root namespaces, not in the
  node or the pod. In kind, the "host" is the Docker host, so `core_pattern` changes
  every container on that Docker host. `make demo-down` restores it. On Docker Desktop,
  the kernel sees the Mac folder `.demo/` as `/run/host_virtiofs/<path>`, so the demo
  sets the chart value `agent.kernelDir` to that path.
- The kernel limits `core_pattern` to 127 bytes. The agent refuses a longer pattern.
- A pipe in `core_pattern` ignores `ulimit -c 0`. Pods need no change for C crashes.
- A Go program that is PID 1 cannot dump a core. The runtime sends SIGABRT to itself,
  and the kernel ignores that signal for PID 1. Then the program exits without a core.
  Run the program under an init process, or set `shareProcessNamespace: true`.
- gdb 13 (Debian bookworm) cannot relocate a PIE binary if the binary is not at its
  original path. gdb 16 (Debian trixie) can. The image uses trixie.
- The agent image has a different libc from the crashed container. Without the
  container's own libraries, library frames show as `??` and lock waits are missed.
  The collector copies the executable mappings, within size limits. It reads them from
  `/proc/<pid>/map_files/<range>` and not from `/proc/<pid>/root/<path>`, because an
  absolute symlink under `root` resolves on the host. A hostile container could use that
  to copy host files into the bucket.
- The loader names `/lib/.../libc.so.6`, but `/proc/<pid>/maps` gives the real path
  `/usr/lib/.../libc.so.6`, because `/lib` is a symlink. corectx adds every sysroot
  folder to gdb's `solib-search-path`, so gdb finds the library by file name.
- gdb 16 on arm64 writes `[PAC]` (pointer authentication) in some frames. The parser
  accepts it.

## Findings from M3

- dlv shortens each source path. It replaces the first match of its working
  directory in the path with `.`. With the working directory `/src`, the path
  `/usr/local/go/src/runtime/proc.go` became `/usr/local/go./runtime/proc.go`. corectx
  runs the debugger in the crash folder, which no source path contains.
- dlv writes a warning about its history file when the user has no home folder. The
  MCP pod runs as user 65534, so corectx removes that line from the output.

## Open questions

- Best way to get the exact binary and debug symbols for an image (debuginfod?).
  M2 copies the binary and its shared libraries at crash time. This gives exact files,
  but no debug symbols if the image strips them.
- The agent runs gdb on untrusted cores in a privileged pod. M3 runs the drill-down
  debugger in a pod without privileges, but the agent still makes the first card.
  Move that step to the MCP pod or a similar pod before production use.
- The HTTP MCP server has a shared token since M3.5 S2. Without it, anyone who can reach
  the Service can read every crash. An identity for each user, for example with OAuth,
  stays open.
- How much of each local variable is safe and useful to include.
- Streaming partial cores versus waiting for the full file.
