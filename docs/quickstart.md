# Quickstart

This page has three paths. Try the demo on your machine, install corectx in a cluster,
or analyse one core file by hand.

## Try the demo

You need Docker, `kind`, `kubectl`, and `helm`. Give Docker Desktop about 8 GB of memory,
and keep about 15 GB of disk free.

```sh
make demo        # kind cluster, chart install, two crashes, two cards
make demo-ask    # OpenCode explains the C crash with the MCP tools (uses a model)
make demo-ask AGENT=claude   # the same, with Claude Code
make demo-down   # delete the cluster and restore the kernel settings
```

The demo changes `kernel.core_pattern` and `kernel.core_pipe_limit` for the whole Docker
host. Always run `make demo-down` when you finish.

## Install in a cluster

1. Create an S3 bucket, or use an existing one. The agent creates the bucket if it is
   missing and the credentials allow it.
2. Create the Secret with the S3 credentials:

   ```sh
   kubectl create namespace corectx
   kubectl -n corectx create secret generic corectx-s3 \
     --from-literal=access-key=<key> --from-literal=secret-key=<secret>
   ```

3. Install the chart from GitHub Packages. Replace the version with the latest release:

   ```sh
   helm install corectx oci://ghcr.io/benkelly/charts/corectx --version 0.17.0 \
     -n corectx --set s3.endpoint=s3.eu-west-1.amazonaws.com --set s3.secure=true
   ```

4. Make sure that the agent runs on each node:

   ```sh
   kubectl -n corectx get pods -l app.kubernetes.io/component=agent -o wide
   ```

To install with Terraform, use the module in `deploy/terraform`. Read
[configuration](configuration.md#terraform-variables).

For the next crash in any pod, the agent log shows one "crash uploaded" event. The
crash folder in the bucket has the core, the binary, the libraries, `meta.json`,
`crash.json`, and `card.md`.

Go programs need `GOTRACEBACK=crash`, and they must not run as PID 1. Read
[troubleshooting](troubleshooting.md#a-go-program-crashes-without-a-core).

## Connect an agent

> [!WARNING]
> Without a token, the HTTP MCP server accepts every request. Reach it only through
> `kubectl port-forward`, and do not expose its Service outside the cluster.

To require a token, use chart 0.6.0 or later. Older charts ignore `mcp.existingSecret`
without an error, and the server stays open. Create a Secret with a token of 32
characters or more, and set the chart value `mcp.existingSecret`:

```sh
kubectl -n corectx create secret generic corectx-mcp-token --from-literal=token="$(openssl rand -hex 32)"
helm upgrade corectx oci://ghcr.io/benkelly/charts/corectx --version 0.17.0 -n corectx \
  --reuse-values --set mcp.existingSecret=corectx-mcp-token
export CORECTX_MCP_TOKEN="$(kubectl -n corectx get secret corectx-mcp-token -o jsonpath='{.data.token}' | base64 -d)"
```

`.mcp.json` and `opencode.jsonc` in this repository send `CORECTX_MCP_TOKEN` as a bearer
token. Export it before you start Claude Code or OpenCode. To change the token, change
the Secret and restart the `corectx-mcp` Deployment.

```sh
kubectl -n corectx port-forward svc/corectx-mcp 8080:8080
```

If you set a token, make sure that the server refuses a request without it. In a second
shell, while the port-forward runs:

```sh
curl -s -o /dev/null -w '%{http_code}\n' -X POST http://localhost:8080/mcp
```

Expected output: `401`. If you get another code, the server has no token.

Then add `http://localhost:8080/mcp` as a remote MCP server. In this repository,
`.mcp.json` does this for Claude Code and `opencode.jsonc` does this for OpenCode. Ask,
for example: "Use the corectx tools. Explain the newest crash."

### Ask Claude Code

The simplest way is stdio: Claude Code starts the server itself, and the server reads S3
with your own credentials. Install `corectx` with Homebrew
([Install the CLI](../README.md#install-the-cli)) or build it (`make build` gives
`bin/corectx`), then:

```sh
claude mcp add corectx -e S3_ENDPOINT=s3.eu-west-1.amazonaws.com -e S3_SECURE=true \
  -- corectx mcp --stdio
```

The server finds your S3 keys itself: first `S3_ACCESS_KEY` and `S3_SECRET_KEY`, then
`AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY`, then `~/.aws/credentials`, then an IAM
role. In the credentials file, the profile is `AWS_PROFILE`, or `default`. A profile can
hold static keys, an AWS SSO configuration (run `aws sso login` first), or a
`credential_process`. Do not put keys in the `claude mcp add` command, because Claude
Code stores each `-e` value in plain text.

`get_frame` and `get_locals` need gdb or dlv on your machine. Without them, run the
image, with your AWS folder mounted read-only. `--stdio` is new in 0.5.0, so use 0.5.0
or later:

```sh
claude mcp add corectx -e S3_ENDPOINT=s3.eu-west-1.amazonaws.com -e S3_SECURE=true \
  -e AWS_PROFILE=default \
  -- docker run -i --rm -e S3_ENDPOINT -e S3_SECURE -e AWS_PROFILE \
  -v "$HOME/.aws:/root/.aws:ro" ghcr.io/benkelly/corectx:0.17.0 corectx mcp --stdio
```

In the image, a `credential_process` must name a command that exists in the image.

The stdio server keeps the cores that `get_frame` and `get_locals` download in your user
cache folder: `~/Library/Caches/corectx` on macOS, and `~/.cache/corectx` on Linux. A
core can be large. Delete the folder to free the space, or set `CORECTX_CACHE` to use
another folder. With the image above, the cache is inside the container and goes away
when the session ends.

To use the server in the cluster over HTTP instead:

1. Keep the port-forward running. `make demo-mcp` does this for the demo cluster.
2. Start `claude` in this repository and approve the `corectx` server. In another
   folder, add the server first:

   ```sh
   claude mcp add --transport http corectx http://localhost:8080/mcp
   ```

3. Type `/mcp` to check that the server is connected.

| You type | Result |
| --- | --- |
| `/mcp__corectx__explain_crash` | Claude finds the root cause of the newest crash |
| `/mcp__corectx__explain_crash <id>` | the same, for one crash |
| `/mcp__corectx__triage_crashes [namespace]` | Claude groups the recent crashes by crash site |
| `@corectx:corectx://crashes` | adds the list of the 20 newest crashes to your message |
| `@corectx:corectx://crash/<id>/card` | adds the card of one crash to your message. Since 0.7.0, the resource list names the 20 newest |

Claude can read the card of an older crash too, as the resource `corectx://crash/<id>/card`.
The server sends no notice when a new crash arrives. A client shows the new card the next
time it asks for the resource list. A crash without a card, for example after a failed
analysis, is not in the resource list. `list_crashes` shows it as "no card".

To skip the permission prompt for the six crash tools, add them by name to
`permissions.allow` in `.claude/settings.json`. They are read-only. Do not allow all of
the server, because the live tool `ping_pod` creates a request in the cluster.

```json
{ "permissions": { "allow": ["mcp__corectx__list_crashes", "mcp__corectx__get_card",
  "mcp__corectx__get_thread", "mcp__corectx__get_frame", "mcp__corectx__get_locals",
  "mcp__corectx__compare_crashes"] } }
```

## Approve an inspection

Live inspection is a preview, since 0.8.0. An agent can ping a pod: a short Job on the
node of the pod returns the node name and the number of processes. Since 0.9.0, it can
also sample the statistics of a process (see "Inspect a running service"). Since 0.10.0,
it can take a stack snapshot, which stops the process for a short time and always needs
a person to approve. Since 0.11.0, it can profile the CPU (see "Profile the CPU").
Since 0.14.0, it can write a core of a running process, so that `get_frame` and
`get_locals` work on it. A core needs `live.bucket`, `live.allowCore`, and a person to
approve (see "The live bucket" in [configuration](configuration.md#the-live-bucket)).

1. Install the chart with `live.enabled`. The Jobs run in the release namespace with
   `hostPID`, so that namespace needs the Pod Security level `privileged`:

   ```sh
   kubectl label namespace corectx pod-security.kubernetes.io/enforce=privileged
   helm upgrade corectx oci://ghcr.io/benkelly/charts/corectx --version 0.17.0 -n corectx \
     --reuse-values --set live.enabled=true
   ```

2. The owner of a workload opts in with an annotation on the pod template:
   `corectx.dev/inspect: "true"`. The controller refuses every other pod.
3. Bind the roles in each namespace with pods to inspect. Give the approver role only to
   people:

   ```sh
   kubectl -n shop create rolebinding corectx-requesters --clusterrole corectx-requester --group dev-team
   kubectl -n shop create rolebinding corectx-approvers --clusterrole corectx-approver --group sre-team
   ```

4. Start the agent. In stdio mode, export `CORECTX_LIVE_ENABLED=true`, and the requests
   carry the user name of your kubeconfig. Over HTTP, the server in the cluster needs a
   token (`mcp.existingSecret`), and the requests come from its service account.
5. Ask for a ping, for example "ping the pod web-0 in namespace shop". The tool
   `ping_pod` returns the card. If the request needs an approval, the tool returns the
   request name and a live ID. Then a person approves:

   ```sh
   POD_UID=$(kubectl -n shop get inspectrequest <name> -o jsonpath='{.status.podUID}')
   ME=$(kubectl auth whoami -o jsonpath='{.status.userInfo.username}')
   kubectl -n shop patch inspectrequest <name> --type merge \
     -p "{\"spec\":{\"approval\":{\"by\":\"$ME\",\"podUID\":\"$POD_UID\"}}}"
   ```

   Then the agent calls `get_live` with the live ID and the namespace. `list_live` lists
   the results.

The approver must be another person than the requester. A member of the group
`corectx:oncall` can approve their own request with `"breakGlass": true`. That logs at
level `ERROR` and adds an Event to the pod.

An agent often has a shell with your kubeconfig. If your user has approver rights, the
agent can approve its own requests. Use an approver identity that no agent session uses,
or approve through another channel, such as Slack or PagerDuty. A deny rule in
`.claude/settings.json` does not help here: it matches the start of a command, and
`kubectl -n shop patch ...`, `kubectl apply`, or a script can make the same change.

In stdio mode, the server uses the current context of your kubeconfig. To pin a cluster,
set `CORECTX_KUBE_CONTEXT` in the `env` of the server in `.mcp.json`. The server logs the
context and the API server address at start. If the cluster does not answer, it starts
without the live tools, and logs a warning.

## Inspect a running service

After the steps in "Approve an inspection", ask the agent for the statistics of a
process, for example "how much CPU does the java process in web-0 use?". The tool
`process_stats` reads `/proc` once each second, for 1 to 30 seconds (default 10). The
process never stops. The card shows:

- the processes of the container, and which one it chose and why,
- CPU percent (average and maximum), resident memory (start, end, and maximum), threads,
  process states, and context switches.

The tool picks the container from its `container` input, the pod annotation
`kubectl.kubernetes.io/default-container`, or the only container. It picks the process
from its `process` input (the name in `/proc/<pid>/comm`), the only process, the only
child of the oldest process (as under `tini`), or the process with the most CPU time.

Without `full`, the request needs no approval and its Job has no capabilities. With
`full: true`, the card also shows open files and I/O. That needs two capabilities, so a
person must approve the request first. The Job reads only the processes of the chosen
container, and never their command lines or environments.

### Take a stack snapshot

Since 0.10.0, the tool `snapshot_stacks` reads the stacks of all threads or goroutines of
one process, with gdb for C and dlv for Go. It stops the process for a short time, at
most `live.maxPause` (5 s), so a person must always approve it. The card is like a crash
card, with the pause time, and `get_thread` works on its live ID. The controller refuses
a snapshot when the pause could fail the liveness probe, while the container starts, and
within 60 s after another snapshot of the pod.

### Profile the CPU

Since 0.11.0, the tool `profile_cpu` samples where one process spends CPU time, with
`perf record -e cpu-clock -F 99 -g`, for 1 to 60 seconds (default 10). The process never
stops, but a person must approve the request, because perf can read the process. The card
shows the 20 stacks with the most samples, and the functions with the most samples of
their own. The result also has `profile.folded`, which flame graph tools such as
speedscope read. Read it from S3 at `live/<id>/profile.folded`.

## Analyse one core file

You need gdb 16 or later for C, C++, and Rust, or dlv for Go.

```sh
make build
bin/corectx analyse core.1234 ./myprogram
```

If the core comes from another machine, also give a folder with that machine's shared
libraries, as the third argument.

## Uninstall

1. Remove the release:

   ```sh
   helm uninstall corectx -n corectx
   ```

2. Restore the kernel settings on each node. Each debug pod copies the saved values
   back and removes the `.orig` files. If you changed `agent.nodeDir`, replace
   `/var/lib/corectx`:

   ```sh
   for node in $(kubectl get nodes -o name); do
     kubectl debug "$node" --profile=sysadmin --image=busybox -- chroot /host sh -c \
       'd=/var/lib/corectx; for n in core_pattern core_pipe_limit; do [ -f $d/$n.orig ] && cat $d/$n.orig > /proc/sys/kernel/$n && rm $d/$n.orig; done; echo restored'
   done
   ```

   Each debug pod logs `restored`. If you skip this step, the kernel keeps sending cores
   to the removed helper.

3. Delete the finished debug pods:

   ```sh
   kubectl get pods -o name | grep node-debugger | xargs kubectl delete
   ```
