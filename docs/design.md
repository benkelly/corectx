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
    crash --> capture --> store --> analyse --> reduce --> card[crash card]
    card --> agent[agent / ticket]
    agent -. "MCP: drill down" .-> analyse
```

### 1. Capture (Kubernetes)

- A DaemonSet sets `kernel.core_pattern` to pipe cores to a small collector on the
  node (like `systemd-coredump`), so the core survives the pod being replaced.
- The collector adds metadata: pod, namespace, container image digest, node,
  signal, time. It uploads the core and the matching binary to object storage
  (S3 or MinIO).
- Optional: a "hold" annotation keeps the crashed pod around for a few minutes.

### 2. Analyse (per language)

| Runtime | Backend | What we extract |
| --- | --- | --- |
| C, C++, Rust | `gdb` or `lldb` in batch mode | signal, crashing thread, `bt full` for all threads, registers, mutex owners |
| Go | `dlv core` | goroutines grouped by state and stack, the panicking goroutine, blocked channel ops |
| JVM | `hs_err_pid*.log` plus `jhsdb` | crash frame, thread dump, heap summary, recent GC events |
| Python | `py-spy dump` (live) or `gdb` with Python extensions | Python stack per thread |

M1 implements the C and Go rows. `corectx analyse` selects the debugger from
the binary: if the binary has Go build information, it uses `dlv`, else `gdb`.

```mermaid
flowchart TD
    run["analyse.Run(core, binary)"] --> notes["read ELF notes of the core:<br/>signal, process name"]
    notes --> isgo{"Go build info<br/>in binary?"}
    isgo -- yes --> dlv["dlv core: goroutines -t 50"] --> pd[parseDLV]
    isgo -- no --> gdb["gdb -batch: thread apply all bt"] --> pg[parseGDB]
    pd --> threads["[]Thread"]
    pg --> threads
    threads --> groups["Groups: merge, rank"] --> card[Card]
```

The gdb command that `analyse.Run` builds:

```sh
gdb -batch -nx -ex "set pagination off" -ex "set width 0" -ex "thread apply all bt" <binary> <core>
```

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

Real output of `make e2e`. The C use-after-free:

```text
CRASH    SIGSEGV in uaf (c)
WHERE    uaf.c:34 apply_fill()
THREADS  8 total → 4 unique stacks
  1     crashing               apply_fill → main
  ×2    lock wait              ___pthread_mutex_lock → lock_waiter
  ×4    other                  __libc_pause → idle_worker
  1     other                  __libc_pause → canceller
```

The Go deadlock. A deadlock has no crashing goroutine, because the runtime aborts on
its own thread, so WHERE is unknown. M4 deadlock detection will fill this gap.

```text
CRASH    SIGABRT in deadlock (go)
WHERE    unknown: no thread or goroutine marked as crashing
THREADS  58 total → 8 unique stacks
  1     lock wait              sync.(*Mutex).Lock → main.waitLock
  ×50   chan receive           runtime.chanrecv2 → main.pool
  ×2    chan receive           runtime.chanrecv1 → main.ping
  1     sync.WaitGroup.Wait    sync.(*WaitGroup).Wait → main.main
  1     force gc (idle)        runtime.gopark → runtime.goparkunlock → runtime.forcegchelper
  1     GC sweep wait          runtime.gopark → runtime.goparkunlock → runtime.bgsweep
  1     GC scavenge wait       runtime.gopark → runtime.goparkunlock → runtime.(*scavengerState).park
  1     GOMAXPROCS updater (idle) runtime.gopark → runtime.goparkunlock → runtime.updateMaxProcsGoroutine
```

The C core file is 42 MB. The card is under 1 KB.

### 5. MCP server

Tools an agent can call: `list_crashes`, `get_card`, `get_thread`, `get_frame`,
`get_locals`, `compare_crashes` (same root cause as last week?). All read-only,
all redacted.

### 6. Live mode (later)

For a live-locked or deadlocked process: take a `gcore` snapshot (with an approval
step), then run the same pipeline. The process keeps running.

## Demo

A `kind` cluster with four small programs that fail on purpose:

1. C: use-after-free across two threads.
2. Go: deadlock on two channels.
3. Rust: panic with `panic = "abort"`.
4. Java: out of memory and a JVM crash.

`make demo` crashes each one, shows the crash card, and asks OpenCode to explain it
using the MCP server.

## Tech

- Go CLI and collector (one static binary).
- `gdb`, `lldb`, `dlv` and `jhsdb` as analysis backends, in a container image.
- MCP server in Go.
- GitHub Actions: build, run the demo crashes, check the cards don't change unexpectedly (golden files).
- `AGENTS.md` so OpenCode can work on the repo.

Code layout after M1:

```mermaid
graph LR
    main["cmd/corectx<br/>analyse"]
    analyse["internal/analyse<br/>Run, parseGDB, parseDLV,<br/>readCore, Groups, Card"]
    main --> analyse
```

## Milestones

1. **M1 (done):** CLI: `corectx analyse core binary` for C and Go, Markdown card, dedupe and ranking.
2. **M2:** Kubernetes capture (DaemonSet, core_pattern, MinIO) and the `kind` demo.
3. **M3:** MCP server and the OpenCode demo.
4. **M4:** deadlock detection, JVM and Rust, redaction, token budget.

## Open questions

- Best way to get the exact binary and debug symbols for an image (debuginfod?).
- How much of each local variable is safe and useful to include.
- Streaming partial cores versus waiting for the full file.
