# Troubleshooting

Each section starts with the symptom. [design.md](design.md) explains the causes in
more detail.

If a pod crashed but no card appears, start here:

```mermaid
flowchart TD
    start["A pod crashed,<br/>but no card appears"] --> up{"agent log has<br/>crash uploaded?"}
    up -- yes --> mcp["The card is in S3.<br/>Run list_crashes"]
    up -- no --> spool{"folder in<br/>nodeDir/spool?"}
    spool -- no --> go{"Go program?"}
    go -- yes --> gofix["See: a Go program<br/>crashes without a core"]
    go -- no --> helper["See: the helper<br/>never runs"]
    spool -- yes --> retry{"agent log has<br/>retry later?"}
    retry -- yes --> s3["Check s3.endpoint,<br/>the Secret, and the bucket"]
    retry -- no --> pod["The agent does not run on that node.<br/>Check tolerations and nodeSelector"]
```

## The helper never runs

No folder appears in `<nodeDir>/spool` after a crash.

1. Read the pattern on the node: `cat /proc/sys/kernel/core_pattern`. It must start with
   `|` and name `<kernelDir>/bin/corectx collect`.
2. If another tool changed the pattern after the agent started, restart the agent.
3. If the path in the pattern does not exist for the host kernel, set
   `agent.kernelDir`. The kernel runs the helper in the host's root namespaces, not in
   the node or the pod. In kind, the host is the Docker host. On Docker Desktop, the
   kernel sees a Mac folder as `/run/host_virtiofs/<path on the Mac>`.
4. Read `<nodeDir>/collect.log`. The helper writes its errors there, because it has no
   terminal.

## A Go program crashes without a core

- Set `GOTRACEBACK=crash`. Without it, the Go runtime exits and writes no core.
- Do not run the Go program as PID 1 in its container. The runtime kills itself with
  SIGABRT, and the kernel ignores that signal for PID 1. Use an init process such as
  `tini`, or set `shareProcessNamespace: true` on the pod.

## The card shows `??` frames or no lock waits

- Library frames need the crashed container's own libraries. The collector copies
  every executable mapping up to 512 MiB for each file and 1 GiB for each crash. Look
  for `skipped ... over the copy limit` in the `errors` of `meta.json`.
- Use gdb 16 or later. gdb 13 cannot place a PIE binary whose original path is missing.
- Stripped binaries give function names only for exported symbols.

## `owner not read` on a C card

The LOCKS line reads the owner of a mutex only from glibc, on amd64 or arm64, for a
thread in the futex system call. A musl or statically linked program, or a thread that
is not in the system call yet, gives `owner not read`. The lock wait line still shows
the stack.

## `WHERE unknown` on a Go card

A Go crash from `SIGABRT` that a person sent, for example to a server with no traffic,
has no crashing goroutine. WAITS counts the wait states of the goroutines with
application code, and the goroutine lines still show each stack. WAITS makes no deadlock
claim.

A Go deadlock also has no crashing goroutine, because the runtime aborts on its own
thread. If each goroutine with application code blocks, and no other goroutine can wake,
WHERE says `possible deadlock` instead.

WHERE stays unknown if any goroutine can wake, also one with no application code. For
example, a listener in `IO wait`, a goroutine in `sleep` or a system call, or a goroutine
in a `select` with cases. The state does not show whether a case is a timer. A program
that calls `signal.Notify` always has such goroutines, so it never gets a deadlock claim.

## The image is empty in `meta.json`

The container restarted before the agent looked up the pod. Then the pod status shows
the image of the new container, so the agent leaves the image empty. The `errors` field
says so. The `binary` and `root/` files are still the exact crashed files.

## The MCP server returns `bad crash ID`

Copy the ID from `list_crashes`. An ID is `<unix time>-<pid>` or
`<unix time>-<pid>-<node>`. The server refuses anything else, because the ID becomes an
S3 key and a cache path.

## `make demo` hangs, or Docker stops answering

- Check the free space on the Mac. Docker Desktop stops when the Mac disk is full.
- In Docker Desktop, give the VM about 8 GB of memory.
- Run `docker system df`, then `docker system prune` to remove the build cache and
  stopped containers. This also removes dangling images.
- Run `make demo-down`, restart Docker Desktop, and run `make demo` again.

## `make e2e` says it needs `kernel.core_pattern=core`

The kind demo still owns the pattern. Run `make demo-down` first.

## The kernel settings stay changed after uninstall

`helm uninstall` removes the pods, but the kernel keeps the pattern. Then the kernel
keeps sending cores to a helper that no longer exists. Follow
[Uninstall](quickstart.md#uninstall) to restore both settings on each node.

## The MCP server returns 401

The server has a token, and the request did not send the same one.

- Export `CORECTX_MCP_TOKEN` in the shell that starts Claude Code or OpenCode. `.mcp.json`
  sends `Bearer none` when it is not set.
- Read the token from the Secret that `mcp.existingSecret` names. After a change of the
  Secret, restart the `corectx-mcp` Deployment.
- The header must be `Authorization: Bearer <token>`. Other schemes get 401.

## No crash events reach the log backend

- With `logFormat: text`, stdout has readable lines only. Set `logFormat: json`.
- For OTLP, set `otel.endpoint` to the HTTP port of the collector, usually 4318. The
  exporter uses OTLP over HTTP, not gRPC.
- The agent sends OTLP records in batches. It flushes them within a few seconds, and on
  shutdown.

## An inspection request stays `Pending` or gets `Refused`

Read the status of the request. The message gives the reason:

```sh
kubectl -n <namespace> get inspectrequest <name> -o jsonpath='{.status.phase}: {.status.message}{"\n"}'
```

- `waiting for approval`: a person with the role `corectx-approver` must approve it.
- `waiting: limit of ...`: other inspection Jobs run. The request starts when one ends, or
  it expires after `live.requestTTL`.
- `pod is not opted in`: the pod needs the annotation `corectx.dev/inspect: "true"`.
- `live.maxPause ... is more than half the liveness budget`: a stop of that length could
  fail the liveness probe, and the kubelet would restart the container. Lower
  `live.maxPause`, or ask the owner of the workload for a longer liveness budget.
- `gdb can hold the target for up to ... over the liveness budget`: a core of this process
  could take longer than the liveness probe allows. gdb alone needs about 1 s, so a
  budget of 1 s refuses every core. Ask the owner of the workload for a longer liveness
  budget. If a measurement on the node shows a faster dump, raise `live.dumpRate`.
- `the Job ended before it could check the target`: the Job died, for example by
  `SIGKILL`, while the debugger was attached. On the node of the pod, find the process,
  read its state in `/proc/<pid>/stat`, and if it is `T`, run `kill -CONT <pid>`.
- `The process <pid> is still stopped (state T)`: a debugger left the process stopped,
  and the Job could not resume it. On the node, run `kill -CONT <pid>`. `RESUMED` on a card
  means that the Job did that itself.
- `the container is still starting`: its startup probe has not passed, so its liveness
  probe is off. Ask again when the container is ready.
- `the pod had a stopping inspection less than 60s ago`: wait for the time in the
  message. Each pod has a cooldown of 60 s after a stack or core snapshot.
- `waiting: one stopping inspection on each node at a time`: another stack or core
  snapshot runs on the node. The request starts when it ends.
- `the admission policy ...` is missing, has no validations, does not deny, or has
  `matchResources`: install the chart again with `live.enabled`. The controller starts no
  Job without the policy.
- No status at all: the controller does not run. Read its log with
  `kubectl -n corectx logs deploy/corectx-controller`. If the Job pods do not start, the
  release namespace needs the Pod Security level `privileged`.

## A target that was stopped on purpose runs again after a snapshot

After the debugger of a stack snapshot ends, the Job watches the target for one second.
Each time the target goes to state `T` in that second, the Job sends `SIGCONT`, because
a debugger can leave a late `SIGSTOP`. The Job cannot tell that signal from a `SIGSTOP`
that a person or a tool sends on purpose in the same second. So it resumes the target
in both cases. The note of the result then says that the Job resumed the process with
`SIGCONT`: the card shows it on the `RESUMED` line, or the status message of the
request shows it if the snapshot failed.

A target that is in state `T` before the snapshot stays stopped. If you must stop the
target, wait until the request is `Done`, then send `SIGSTOP` again.

## The MCP server lists no live tools

- Set `CORECTX_LIVE_ENABLED=true`. The chart sets it with `live.enabled`.
- Over HTTP, the live tools also need `CORECTX_MCP_TOKEN`. Without a token, the server
  logs a warning at start and lists none.
- In stdio mode, the server reads your kubeconfig at start. If it cannot reach the API
  server, it stops with the error.

## A stats request fails with "no process in the container"

- The container restarted after the controller built the Job, so the container ID is
  old. Ask again.
- `/proc` on the node is mounted with `hidepid`. Then the Job, which runs as user 65534
  for `stats` without `full`, cannot see other processes. Use `full: true`, which runs as
  root with two capabilities and needs an approval, or remove `hidepid` on the node.

## A snapshot of a C target shows a short stack

Before 0.13.1, the `stacks` Job had no `DAC_OVERRIDE`. For a target that runs as another
user than root, gdb then read no memory of the target. The stack stopped after the first
frame or two, before `main`. Upgrade to 0.13.1 or later. A Go target is not affected.

## The profile shows short stacks, or no function names

- `most stacks have 2 frames or fewer`: perf follows frame pointers. C and C++ code built
  with `-fomit-frame-pointer`, the default of `-O2` on amd64, has none. Build it with
  `-fno-omit-frame-pointer`. Go keeps frame pointers.
- `most samples have no symbols`: the binary is stripped, for Go with `-ldflags="-s -w"`.
  The profile then names only the modules, such as `[app]`.
- A frame can be missing when the compiler turned a call into a jump (a tail call), for
  example `main` at `-O2`. That is not an error of corectx.
- The profile Job fails, or the request says that the Job ended early: `perf script`
  keeps all samples in memory, and on a node with many cores a long profile can pass the
  1 GiB limit of the Job. Ask for fewer seconds.
