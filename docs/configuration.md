# Configuration reference

corectx reads its configuration from environment variables. The Helm chart sets them
from chart values. The Terraform module sets the chart values.

## Chart values

| Value | Default | Meaning |
| --- | --- | --- |
| `image.repository` | `corectx` | image that contains corectx, gdb, and dlv |
| `image.tag` | `dev` | image tag |
| `image.pullPolicy` | `IfNotPresent` | pull policy |
| `s3.endpoint` | none (required) | S3 host and port, without a scheme |
| `s3.bucket` | `corectx` | bucket for crashes, created if missing |
| `s3.secure` | `false` | use HTTPS |
| `s3.existingSecret` | `corectx-s3` | Secret with the keys `access-key` and `secret-key` |
| `logFormat` | `json` | `json` or `text` |
| `otel.endpoint` | empty | OTLP/HTTP endpoint for crash events |
| `agent.nodeDir` | `/var/lib/corectx` | folder on each node |
| `agent.kernelDir` | empty | the same folder as the host kernel sees it |
| `agent.resources` | `{}` | agent resources |
| `agent.nodeSelector` | `{}` | nodes for the agent |
| `agent.tolerations` | every taint | taints the agent tolerates |
| `mcp.enabled` | `true` | install the MCP server |
| `mcp.existingSecret` | empty | Secret with the key `token` (32 characters or more). Each HTTP request must then send `Authorization: Bearer <token>`. Since 0.6.0 |
| `mcp.port` | `8080` | MCP server port |
| `mcp.cacheSizeLimit` | `2Gi` | size limit of the crash download cache |
| `mcp.maxResult` | `16000` | the size budget of each tool result and resource read, in characters, 1000 or more. A longer result is cut at a line, with a note |
| `mcp.resources` | `{}` | MCP server resources |
| `live.enabled` | `false` | install the `InspectRequest` resource, its admission policy, the roles `corectx-requester` and `corectx-approver`, and the controller. Preview since 0.8.0: this version runs the kinds `ping`, `stats` (since 0.9.0), `stacks` (since 0.10.0), `profile` (since 0.11.0), and `core` (since 0.14.0, with `live.bucket` and `live.allowCore`) |
| `live.autoApprove` | `[ping, stats]` | kinds that run with no approval: `ping`, `stats`, or both. `[]` means every request needs an approval. Another name stops the controller at start |
| `live.requestTTL` | `15m` | a request expires this long after its creation |
| `live.keepRequests` | `24h` | the controller deletes a finished request after this time |
| `live.maxJobsPerNode` | `2` | running inspection Jobs on one node |
| `live.maxJobsPerCluster` | `10` | running inspection Jobs in the cluster |
| `live.maxPause` | `5s` | the time limit of a kind that stops the process. The controller refuses such a request when this is more than half the liveness budget of the container |
| `live.namespaces` | `[]` | namespaces where the MCP server can create requests, with one RoleBinding each. Empty means every namespace. With `baselines.enabled`, also the namespaces where the MCP server can read baselines |
| `live.maxOpenRequests` | `20` | the MCP server refuses a new request when this many are open in the namespace |
| `live.bucket` | empty | a separate bucket for live results. Set it with `live.s3.existingSecret`, or leave both empty. Empty: live results go to `live/` in `s3.bucket`, with the keys of `s3.existingSecret` |
| `live.s3.existingSecret` | empty | Secret with the keys of `live.bucket`: `write-access-key` and `write-secret-key` for the inspection Jobs, `read-access-key` and `read-secret-key` for the MCP server, `delete-access-key` and `delete-secret-key` for the controller. See "The live bucket" |
| `live.allowCore` | `false` | allow cores of running processes. With it, the MCP server lists `snapshot_core`, and the controller accepts a `core` request. Without it, the controller refuses every `core` request, also one made with `kubectl`. It needs `live.bucket`, and the chart fails without it. |
| `live.maxCoreSize` | `2Gi` | the data of a core: the resident size plus swap of the target, not VmSize. The Job refuses a larger target before the dump, and the MCP server refuses a core with more data. The upload, the bucket, and the MCP cache hold only this data of the core. The MCP server also refuses a live result when its other files, such as `binary` and `root/*`, hold more than this size together. So one live result can use up to twice this size in the MCP cache: the core, plus the other files. The scratch folder of a core Job is this size plus 1 GiB plus 512 MiB |
| `live.dumpRate` | `128Mi` | bytes each second for the core pause estimate. The estimate uses the resident size plus swap. gdb can hold the target for twice the estimate plus 1 s, and never later than 270 seconds, 30 s under the core Job deadline. The Job refuses a dump when that time is over the liveness budget |
| `live.keepCores` | `24h` | with `live.bucket`, the controller deletes a live result this long after its request, and stops an unfinished upload of the same age. The MCP server drops a cached live core after the same time. The chart and the controller refuse a shorter value than the longest Job deadline plus the shortest prune gap |
| `live.controller.resources` | `{}` | controller resources |
| `baselines.enabled` | `false` | install the `InspectBaseline` resource, its admission policy, and the roles `corectx-baseline-reader`, `-recorder`, `-approver`, and `-admin`. The MCP server gets the reader role. It does not need `live.enabled`. The MCP server then compares each crash, and each `stats`, `stacks`, `core`, and `profile` result, with the approved baseline of its workload: the card gets a `BASELINE` section, and the tool `compare_baseline` shows each item. A live result needs `live.enabled` |
| `baselines.compare` | `[build, mapped, threads, rss, files, hotFunctions, threadRoles]` | the items to compare: `build`, `mapped`, `threads`, `rss`, `files`, `names`, `hotFunctions`, `threadRoles`. A baseline can add items, never remove them. `hotFunctions` and `threadRoles` are on when baselines are on. They do not need `baselines.names` |
| `baselines.names` | `false` | record and compare the names of environment variables and arguments. The helper and the stacks and core Jobs read names only when this value is true and `baselines.enabled` is true. Names add no value to `meta.json`, the card, the tool, or the logs. The core file holds the values, as it always did. The value stays false, because a name can reveal a private fact |
| `baselines.tolerance` | `{threads: 50%, rss: 100%, files: 50%}` | the part by which a recorded range is widened on each side, from `0%` to `999%`. The low end is the minimum × (1 − tolerance), rounded down and never below 0. The high end is the maximum × (1 + tolerance), rounded up. So 12 to 40 threads at 50% gives 6 to 60. The tolerance for `threads` also widens the count range of each thread group. A baseline can set a smaller value in `spec.tolerance`, never a larger one |
| `baselines.show` | `[config, version, unknown]` | the hint classes that a card shows. The tool always shows all of them |
| `baselines.recordings` | `5` | the number of sources that a baseline needs, from 1 to 20. The admission policy refuses a create or an update of a baseline whose `spec.sources` has fewer entries. A baseline with no `spec.sources` passes |
| `baselines.keepReplaced` | `168h` | how long a replaced baseline stays active after its successor is approved, in `h`, `m`, and `s` |
| `redaction.names` | `[]` | more secret names for the values of `get_frame` and `get_locals`. A name matches any variable, field, or key that contains it, in any case |
| `redaction.strict` | `false` | show no string, array, or map value of a crash core, only numbers, pointers, names, and types. Live cores always use it |
| `redaction.patterns` | `[]` | more regular expressions (Go RE2). Each match shows `<redacted>`. 100 entries at most, of 500 characters at most. The built-in rules always stay |
| `extraEnv` | `[]` | more environment variables for both containers |

Leave `agent.kernelDir` empty on normal nodes. Set it only when the kernel sees the node
folder under another path. kind on Docker Desktop is one such case. Read
[troubleshooting](troubleshooting.md#the-helper-never-runs).

## The live bucket

A live result, such as a stack snapshot, holds data of a running service. `live.bucket`
keeps live results apart from crash cores, and gives each part of corectx a key with
only the rights it needs.

1. Make the bucket, and three users or IAM principals: one for the inspection Jobs, one
   for the MCP server, and one for the controller.
2. Apply `deploy/live-bucket-policy.json` to the bucket. Replace `${BUCKET}`,
   `${JOB_KEY}`, `${MCP_KEY}`, and `${CONTROLLER_KEY}`. On AWS S3, a principal is the ARN
   of an IAM user or role, and it must have no identity policy that gives more S3 rights.
   On Versity Gateway, a principal is the access key ID, and each user has the role
   `user`.
3. Create the Secret in the release namespace:

   ```sh
   kubectl -n corectx create secret generic corectx-live-keys \
     --from-literal=write-access-key=<job key> --from-literal=write-secret-key=<job secret> \
     --from-literal=read-access-key=<mcp key> --from-literal=read-secret-key=<mcp secret> \
     --from-literal=delete-access-key=<controller key> --from-literal=delete-secret-key=<controller secret>
   ```

4. Set `live.bucket` and `live.s3.existingSecret=corectx-live-keys`. With Terraform, set
   `live_bucket` and `live_s3_existing_secret`.

The Jobs get only the write key, and cannot read or list results. The MCP server reads
`live/` from the live bucket, and crashes from `s3.bucket` as before. The controller
deletes each result `live.keepCores` after its request, and stops each unfinished upload
of the same age. The MCP server drops a cached live core after the same time. The age is
the creation time in the ID. The chart and the controller refuse a value shorter than the longest Job deadline plus the shortest prune gap. The controller does this at the start, then every `live.keepCores` divided by two,
from once a minute to once an hour, so a result can stay up to one hour longer.
`make e2e-kind` runs in this mode on the demo store.

The node agent and the MCP server use the key of `s3.existingSecret` for crashes. Give
that key no rights on the live bucket. In the demo, `scripts/demo` creates the user
`corectx-agent` for that key, and makes it the owner of the crash bucket only.

The policy also gives each key `s3:GetBucketLocation` on the bucket. minio-go asks for
the region of a bucket when its client has no region, and on AWS S3 a denied answer can
send the requests to the wrong region.

In stdio mode, a developer who reads live results from a live bucket sets
`CORECTX_LIVE_BUCKET`, `CORECTX_LIVE_S3_ACCESS_KEY`, and `CORECTX_LIVE_S3_SECRET_KEY` with
a read key, as for the MCP server in the cluster.

After the switch, the old results under `live/` in `s3.bucket` stay there. `list_live`
and `get_live` no longer show them, the controller does not delete them, and the crash
key can still read them. Delete them, for example with
`aws s3 rm s3://<crash bucket>/live/ --recursive`, or let the lifecycle rule on `live/`
remove them. A Job that started before the upgrade still writes there.

## Live inspection roles

With `live.enabled`, the chart installs two cluster roles. Bind them in each namespace with
pods to inspect:

- `corectx-requester` can create, get, list, and watch `InspectRequest` objects.
- `corectx-approver` can also update them, to approve a request.

Neither role can delete a request or write its status. Neither role can set an owner
reference or add a finalizer. A user name can have 512 characters at most. An admission
policy enforces the approval rules: the approver must be another person, and only a
member of the group `corectx:oncall` can approve their own request, with
`breakGlass: true`. Give approver rights only to people, never to an identity that an AI
agent can use.

```sh
kubectl -n shop create rolebinding corectx-requesters --clusterrole corectx-requester --group dev-team
kubectl -n shop create rolebinding corectx-approvers --clusterrole corectx-approver --group sre-team
```

A pod opts in with the annotation `corectx.dev/inspect: "true"`. The controller refuses
every other pod. It runs each inspection as a Job in the release namespace, with
`hostPID`. So that namespace needs the Pod Security level `privileged`:

```sh
kubectl label namespace corectx pod-security.kubernetes.io/enforce=privileged
```

The controller starts no Job if the admission policy or its binding is missing, if the
policy has no validations, or if the binding does not deny or has `matchResources`. The
request then gets `Refused`, with the reason. Jobs of `ping` and `stats` run as user
65534. Jobs of the other kinds run as root with only the capabilities of their kind.

The controller can delete Jobs in the `corectx` namespace, so that it removes a failed
`core` Job at once. RBAC cannot limit a right to some Jobs, so this right covers every Job
in that namespace.

With `live.enabled`, the MCP server gets its own service account with the role
`corectx-requester`, in the namespaces of `live.namespaces`, or in every namespace if the
list is empty. It can create requests, but each pod still needs
the annotation, and each kind with capabilities still needs a person to approve.

The Jobs write their results to `live/<id>/` in the bucket. Nothing deletes them. Add a
bucket lifecycle rule that deletes `live/` after 7 days, or the time your policy allows.

If you set `live.enabled` to `false`, or uninstall the chart, Helm deletes the resource
type. Kubernetes then deletes every `InspectRequest` object in the cluster. You lose the
open requests and the finished requests of the last 24 hours. From the release with the
controller, the lasting record of each inspection is its "live request" log event.

## Baseline roles

A baseline is the approved, expected state of one app. With `baselines.enabled`, the
chart installs four cluster roles. Bind them in each namespace with apps:

| Role | Verbs on `InspectBaseline` | Who |
| --- | --- | --- |
| `corectx-baseline-reader` | get, list, watch | the MCP server, and people who read baselines |
| `corectx-baseline-recorder` | the reader verbs, and create | app owners and agents |
| `corectx-baseline-approver` | the recorder verbs, and update and patch | people who know the app |
| `corectx-baseline-admin` | the reader verbs, and delete | a small group |

Give the approver role only to people, never to an identity that an AI agent can use.
Only the admin can delete a baseline, because a delete turns a comparison off.

An admission policy and the schema enforce these rules:

- On create, `spec.recorder` must be your own user name, and the baseline must have no
  approval.
- `spec.approval.by` must be your own user name, and must not be the recorder. A baseline
  has no break-glass.
- Only `spec.approval` can change after create, and an approval cannot change. The
  schema holds this rule, so it also applies when the policy is missing.
- A baseline cannot get an owner reference or a new finalizer.
- An approved baseline cannot change, also not its labels or `metadata.managedFields`.
  To change it, record a new baseline. A delete still works.
- If `spec.sources` is set, it must have at least `baselines.recordings` entries, on
  create and on update. No source can be in the list twice. This rule stops a recording
  from too few crashes by mistake. The approver is the real gate, because a baseline with
  no `spec.sources`, written with `kubectl`, passes.

The approval time is the time that the API server wrote into `metadata.managedFields`
when the approver set `spec.approval`. `spec.approval.at` is for people only. The MCP
server ignores a baseline with an approval time more than 1 minute in the future, or
before its creation.

Each string has a pattern and a maximum length. A build ID is `gnu:<hex>`, `go:<id>`, or
`sha256:<hex>`. A path has 300 characters at most. A baseline lists 512 mapped files and
20 sources at most. A source is a crash ID or a live ID. A range with `min` over `max` is
refused. `spec.expected.execMemory` holds the ranges of executable memory with no file
(`noFile`), of a deleted file (`deleted`), and of a memfd (`memfd`). Inside
`execMemory`, a missing range means 0. A baseline with no `execMemory` does not compare
executable memory.

To name the owner of a pod, the node agent and the controller can get ReplicaSets in
every namespace. The chart gives both roles this right, also without
`baselines.enabled`.

```sh
kubectl -n shop create rolebinding corectx-baseline-recorders --clusterrole corectx-baseline-recorder --group dev-team
kubectl -n shop create rolebinding corectx-baseline-approvers --clusterrole corectx-baseline-approver --group sre-team
```

If you set `baselines.enabled` to `false`, or uninstall the chart, Helm deletes the
resource type. Kubernetes then deletes every `InspectBaseline` object in the cluster.

## Record and approve a baseline

`corectx baseline record` proposes a baseline from crashes and `stats`, `stacks`, and
`core` results of one workload. It reads `meta.json` of each crash from S3 with your own keys, as
`corectx mcp --stdio` does. For a live result, it reads `meta.json`, and for a `stats`
result also `stats.json`, from `live/<id>/`, with the read key of `CORECTX_LIVE_BUCKET` if you set it. It creates
the `InspectBaseline` object with your own kubeconfig, in the context
`CORECTX_KUBE_CONTEXT` or the current context. You need the role
`corectx-baseline-recorder` in the namespace.

The command takes 20 sources at most: crash IDs, and live IDs of `stats`, `stacks`,
`core`, and `profile` results. It refuses a `ping` result, and a `profile` result with
fewer than 50 samples. A `profile` result gives hot functions. A `stats` result must have run
with `full`, because only then does it read the build ID. A `stacks` or `core` result
gives mapped files and executable memory, and no ranges. A `stats` result gives ranges.
A crash gives both. All
sources must have the same owner, container, build ID, and image digest, and each
mapped file must have one build ID. A crash that an older corectx captured has no owner and no mapped list, so the
command refuses it. The proposal holds the image digest, the build, the union of the
mapped files, and the lowest and the highest count of executable memory with no file,
of a deleted file, and of a memfd. It also holds the lowest and the highest thread count,
resident memory in MiB, and count of open files, of each crash and of each sample of a
`stats` result. A `stacks` or `core` source does not count for these ranges. If all
sources are `stacks` or `core` results, the proposal has no ranges, and a note says so.
If a crash or `stats` source has no value for one of these, the proposal has no range for
it, and a note names the source. If all sources are crashes, the proposal also notes that
ranges from `stats` results are better, because a crash shows the process in a bad state.

A `stats` result has no mapped list and no count of executable memory. If no source has
a mapped list, the proposal has no mapped files, and a note says so. The comparison then
shows the mapped files as "not compared". The same applies to executable memory: with no
count in any source, the proposal has no `execMemory`, and the comparison shows
executable memory as "not compared".

The mapped list of a crash, a `stacks` result, or a `core` result stops at 512 files. If
a process maps more, the proposal has a note that names each source with a cut list, and
the count of the files that are not listed:

```text
NOTE     the mapped list is cut in 1796653023-10255-node-a (90 files not listed). The baseline holds only the first 512 files of each cut list, so a comparison can show another file of the process as new
```

The command still creates the baseline. The first 512 files are the first by address, so
two runs of one program can list different files. A later comparison can show a file as
`new` only because the baseline does not hold it. If the sources list more than 512
different files together, the command refuses them.

A `stats` result with no samples gives no value. The proposal then has no range of
threads, resident memory, or open files, and a note names the source. The comparison
shows each range of such a result as "not compared: the result has no samples".

The recorder needs no other right on the live bucket. On AWS S3, give the key of the
recorder this policy, with only `meta.json` and `stats.json` of live results:

```json
{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Sid": "RecorderReadsStatsFiles",
      "Effect": "Allow",
      "Action": ["s3:GetObject"],
      "Resource": ["arn:aws:s3:::<live bucket>/live/*/meta.json", "arn:aws:s3:::<live bucket>/live/*/stats.json"]
    },
    {
      "Sid": "RecorderGetsTheRegion",
      "Effect": "Allow",
      "Action": ["s3:GetBucketLocation"],
      "Resource": ["arn:aws:s3:::<live bucket>"]
    }
  ]
}
```

Do not give a recorder the read key of the MCP server, or `s3:GetObject` on all of
`live/*`. That right also opens the cores of running processes, which hold their memory
and secrets. The `*` of the policy also matches a `/`, so the policy also opens a copied
file with the name `meta.json` or `stats.json` under `root/` of a `stacks` or `core`
result. Such a file is a copy of a file that the process mapped, not a core.

1. Find the crash IDs of the workload with `list_crashes`.
2. Show the proposal, and create nothing:

   ```sh
   corectx baseline record --namespace shop --name checkout-v1-8 \
       --from 1796653023-10255-node-a --from 1796653101-10301-node-b --dry-run
   ```

3. Read the proposal. A mark such as `in 1 of 2 sources with a mapped list` shows a
   mapped file that is not in every crash. If you do not know why a file is there, do not record.
   If a note says that a mapped list is cut, send the note to the approver, because the
   object does not hold it.
4. Run the same command without `--dry-run`. For a new version of the app, add
   `--replaces` with the name of the old baseline. The command refuses a name that does not
   exist in the namespace, and a baseline of another workload or container. It makes this
   check with `--dry-run` too.
5. Ask a second person with the role `corectx-baseline-approver` to approve. The
   command prints a `kubectl` command for the approval. It names the `--context` that the
   record used, so that the approval goes to the same cluster. The user name and the
   time are still placeholders.

If the object has exactly 512 mapped files, the mapped list of a source can be cut. Before
you approve such an object, ask the recorder for the note, or look for `mapped_more` in
the `meta.json` of each source.

The approver reads the object, then approves it as their own user:

```sh
kubectl -n shop get inspectbaseline checkout-v1-8 -o yaml
kubectl -n shop patch inspectbaseline checkout-v1-8 --type merge -p "{\"spec\":{\"approval\":{\"by\":\"$(kubectl auth whoami -o jsonpath='{.status.userInfo.username}')\",\"at\":\"$(date -u +%Y-%m-%dT%H:%M:%SZ)\"}}}"
```

If the API server refuses the object, the command shows its message as it is. For
example, with fewer crashes than `baselines.recordings`, the message is `spec.sources
must list at least 5 sources (baselines.recordings)`.

## Terraform variables

The module in `deploy/terraform` installs the chart with the `helm` provider. You
configure the provider. The module needs these variables:

| Variable | Chart value |
| --- | --- |
| `image_repository`, `image_tag` | `image.repository`, `image.tag` |
| `s3_endpoint`, `s3_bucket`, `s3_secure`, `s3_existing_secret` | `s3.*` |
| `log_format` | `logFormat` |
| `otel_endpoint` | `otel.endpoint` |
| `kernel_dir` | `agent.kernelDir` |
| `mcp_existing_secret` | `mcp.existingSecret` |
| `live_enabled` | `live.enabled` |
| `live_bucket` | `live.bucket` |
| `live_s3_existing_secret` | `live.s3.existingSecret` |
| `live_keep_cores` | `live.keepCores` |
| `live_allow_core` | `live.allowCore` |
| `live_max_core_size` | `live.maxCoreSize` |
| `live_dump_rate` | `live.dumpRate` |
| `baselines_enabled` | `baselines.enabled` |
| `baselines_names` | `baselines.names` |
| `redaction_names`, `redaction_patterns`, `redaction_strict` | `redaction.*` |
| `extra_values` | any other value, deep-merged |

`release_name`, `namespace`, and `create_namespace` control the release. The outputs give
the MCP Service address and the `kubectl port-forward` command.

```hcl
module "corectx" {
  source = "github.com/benkelly/corectx//deploy/terraform"

  image_repository = "registry.example.com/corectx"
  image_tag        = "0.18.0"
  s3_endpoint      = "s3.eu-west-1.amazonaws.com"
  s3_bucket        = "example-corectx"
  otel_endpoint    = "http://otel-collector.observability:4318"
  extra_values     = { agent = { resources = { limits = { memory = "1Gi" } } } }
}
```

## Environment variables

`corectx mcp` serves HTTP at `CORECTX_MCP_ADDR`. `corectx mcp --stdio` serves the same
tools on stdin and stdout, for an agent that starts it as a child process. In stdio mode,
every log line goes to stderr, also with `CORECTX_LOG_FORMAT=json`, because stdout
carries only MCP messages. The server reports its release version, which the build sets.

The S3 credential chain applies to the node agent and the MCP server too. With no keys
set, they used to make anonymous requests at once. Now they first try the AWS sources,
including the instance metadata service. On EKS, a pod role now works. On other
clusters, this is one more lookup when the process starts.

| Variable | Used by | Default | Meaning |
| --- | --- | --- | --- |
| `S3_ENDPOINT` | agent, mcp, record | none (required) | S3 host and port |
| `S3_BUCKET` | agent, mcp, record | `corectx` | bucket |
| `S3_ACCESS_KEY`, `S3_SECRET_KEY` | agent, mcp, record | none | S3 credentials. If they are not set, the AWS sources below apply |
| `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY` | agent, mcp, record | none | S3 credentials, second in the chain |
| `AWS_SHARED_CREDENTIALS_FILE`, `AWS_PROFILE` | agent, mcp, record | `~/.aws/credentials`, `default` | the AWS credentials file, third in the chain. An IAM role comes last |
| `S3_SECURE` | agent, mcp, record | `false` | `true` for HTTPS |
| `CORECTX_LOG_FORMAT` | agent, mcp | text | `json` for one JSON object per line |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | agent, mcp | empty | OTLP/HTTP endpoint. Empty turns OTLP off |
| `OTEL_EXPORTER_OTLP_LOGS_ENDPOINT` | agent, mcp | empty | full URL for logs only, such as `http://collector:4318/v1/logs` |
| `OTEL_SERVICE_NAME` | agent, mcp | `corectx-agent` or `corectx-mcp` | `service.name` of the records |
| `CORECTX_DIR` | agent | `/var/lib/corectx` | node folder, as mounted in the agent pod |
| `CORECTX_HOST_DIR` | agent | same as `CORECTX_DIR` | the same folder, as the kernel sees it |
| `NODE_NAME` | agent | none | node name, added to each crash ID |
| `CORECTX_MCP_ADDR` | mcp | `:8080` | listen address |
| `CORECTX_MCP_MAX_RESULT` | mcp | `16000` | `mcp.maxResult`. A value that is not a number of 1000 or more stops the server |
| `POD_NAMESPACE` | controller | none (required) | namespace of the inspection Jobs. The chart sets it |
| `CORECTX_LIVE_IMAGE` | controller | none (required) | image of the inspection Jobs. The chart sets the corectx image |
| `CORECTX_LIVE_AUTO_APPROVE` | controller | `ping,stats` | `live.autoApprove`. Set but empty means none |
| `CORECTX_LIVE_REQUEST_TTL` | controller | `15m` | `live.requestTTL` |
| `CORECTX_LIVE_KEEP_REQUESTS` | controller | `24h` | `live.keepRequests` |
| `CORECTX_LIVE_MAX_JOBS_PER_NODE` | controller | `2` | `live.maxJobsPerNode` |
| `CORECTX_LIVE_MAX_JOBS_PER_CLUSTER` | controller | `10` | `live.maxJobsPerCluster` |
| `CORECTX_LIVE_MAX_PAUSE` | controller | `5s` | `live.maxPause` |
| `CORECTX_LIVE_MAX_CORE_SIZE` | controller, mcp | `2Gi` | `live.maxCoreSize`, the limit on the data of a core. The controller sets the scratch folder of a core Job from it, and passes the value to the Job. The MCP server refuses a live core with more data |
| `CORECTX_LIVE_DUMP_RATE` | controller | `128Mi` | `live.dumpRate`. The estimate uses the resident size plus swap. The controller passes it to a core Job, which refuses when twice the estimate plus 1 s is over the liveness budget |
| `CORECTX_LIVE_OWNER_KIND`, `CORECTX_LIVE_OWNER_NAME`, `CORECTX_LIVE_IMAGE_ID` | all Jobs | not set | the owner workload of the pod and the image digest of the container, for `meta.json`. The controller sets them. A `ping` Job gets no image digest |
| `CORECTX_LIVE_DEADLINE` | stats, stacks, core, and profile Jobs | not set | the end of the Job, in RFC 3339. The controller sets it. A Job stops the hash of an executable with no build ID note 30 s before this time. Not set means no stop |
| `CORECTX_LIVE_LIVENESS_BUDGET` | core Job | `0` | the liveness budget of the chosen container. The controller sets it on the Job. `0` means no probe. A value that is not a duration is a refusal |
| `CORECTX_LIVE_S3_SECRET` | controller | none | Secret with the S3 keys, for the inspection Jobs. The chart sets `live.s3.existingSecret` with a live bucket, and `s3.existingSecret` without |
| `CORECTX_LIVE_BUCKET` | controller, mcp, record | not set | `live.bucket`. The controller gives the Jobs this bucket and the keys `write-access-key` and `write-secret-key` of `CORECTX_LIVE_S3_SECRET`. The MCP server and `corectx baseline record` read `live/` from it |
| `CORECTX_LIVE_S3_ACCESS_KEY`, `CORECTX_LIVE_S3_SECRET_KEY` | mcp, record | not set | the read key of the live bucket. With `CORECTX_LIVE_BUCKET`, both must be set, or the command stops. For `corectx baseline record`, use a key with the narrow policy of "Record and approve a baseline" |
| `CORECTX_LIVE_S3_DELETE_ACCESS_KEY`, `CORECTX_LIVE_S3_DELETE_SECRET_KEY` | controller | not set | the delete key of the live bucket. With `CORECTX_LIVE_BUCKET`, both must be set, or the controller stops |
| `CORECTX_LIVE_KEEP_CORES` | controller, mcp | `24h` | `live.keepCores`. The MCP server drops a cached live core after this time. A shorter value than the floor stops the process |
| `CORECTX_LIVE_ALLOW_CORE` | controller, mcp | not set | `live.allowCore`. `true` lets the controller accept a `core` request, and the MCP server list `snapshot_core`, only with `CORECTX_LIVE_BUCKET`. Without a live bucket, the MCP server warns and lists no `snapshot_core` |
| `CORECTX_LIVE_ENABLED` | mcp | not set | `true` lists the live tools `ping_pod`, `get_live`, and `list_live`. Over HTTP, they also need `CORECTX_MCP_TOKEN` |
| `CORECTX_LIVE_MAX_OPEN_REQUESTS` | mcp | `20` | `live.maxOpenRequests` |
| `CORECTX_KUBE_CONTEXT` | mcp, record | current context | in stdio mode and for `corectx baseline record`, the kubeconfig context for the live tools and the baselines |
| `CORECTX_BASELINES_ENABLED` | mcp | not set | `true` reads approved `InspectBaseline` objects, adds the `BASELINE` section to crash cards and to `stats`, `stacks`, `core`, and `profile` cards, and lists `compare_baseline`. `baselines.enabled` |
| `CORECTX_BASELINES_COMPARE` | mcp | `["build","mapped","threads","rss","files","hotFunctions","threadRoles"]` | `baselines.compare`, as a JSON list. A value that is not a JSON list turns the comparison off |
| `CORECTX_BASELINES_SHOW` | mcp | `["config","version","unknown"]` | `baselines.show`, as a JSON list |
| `CORECTX_BASELINES_NAMES` | agent, controller, mcp | not set | `baselines.names`. The chart sets this on the agent and the controller only when `baselines.enabled` and `baselines.names` are both true. The agent records names only when this is `true`. The controller passes `true` only to a stacks or core Job. Names add no value to `meta.json`, the card, the tool, or the logs. The core file holds the values, as it always did |
| `CORECTX_BASELINES_KEEP_REPLACED` | mcp | `168h` | `baselines.keepReplaced`. A value that is not a positive duration stops the server |
| `CORECTX_LIVE_WAIT` | mcp | `30s` | how long `ping_pod` waits for a result before it returns the live ID |
| `CORECTX_REDACT_NAMES` | mcp | `[]` | `redaction.names`, as a JSON array of strings. A bad list stops the server |
| `CORECTX_REDACT_STRICT` | mcp | not set | `true` turns strict mode on for crash cores. Another value than `true`, `false`, or empty stops the server. `redaction.strict` |
| `CORECTX_REDACT_PATTERNS` | mcp | `[]` | `redaction.patterns`, as a JSON array of strings. A bad list or pattern stops the server |
| `CORECTX_MCP_TOKEN` | mcp | not set | bearer token for HTTP, 32 characters or more, with no spaces or newline at the ends. Not set means every request is accepted, with one warning at start. Set but empty, the server does not start. stdio mode ignores it. Since 0.6.0 |
| `CORECTX_CACHE` | mcp | `$TMPDIR/corectx-cache` for HTTP, the user cache folder plus `corectx` for stdio | folder for downloaded crashes. Processes can share it |

The OpenTelemetry exporter also reads the other standard `OTEL_EXPORTER_OTLP_*`
variables, for example `OTEL_EXPORTER_OTLP_HEADERS` for an API key. Put a key in a
Secret, and reference it from `extraEnv`.

## Log outputs

Each uploaded crash gives one event, "crash uploaded", at level WARN. The table shows
where it goes:

| `logFormat` | OTLP endpoint | stdout | OTLP |
| --- | --- | --- | --- |
| `text` | empty | readable line, then the full card | nothing |
| `text` | set | readable line, then the full card | crash events only |
| `json` | empty | every log line as JSON | nothing |
| `json` | set | every log line as JSON | every log line |

With `json`, Loki, Datadog, CloudWatch, Elastic, and other collectors that read pod
stdout get the fields with no extra setup. The Kubernetes fields use the OpenTelemetry
semantic convention names:

```json
{
  "time": "2026-12-07T19:50:01.2Z",
  "level": "WARN",
  "msg": "crash uploaded",
  "corectx.crash.id": "1796671139-15254-corectx-control-plane",
  "corectx.crash.s3": "s3://corectx/1796671139-15254-corectx-control-plane/",
  "corectx.crash.time": "2026-12-07T19:18:59Z",
  "k8s.node.name": "corectx-control-plane",
  "k8s.namespace.name": "demo",
  "k8s.pod.name": "uaf-blj2c",
  "k8s.container.name": "uaf",
  "container.image.name": "docker.io/library/corectx-crashers:dev",
  "container.image.id": "sha256:5891155d…",
  "corectx.crash.signal": "SIGSEGV",
  "corectx.crash.process": "uaf",
  "corectx.crash.runtime": "c",
  "corectx.crash.where": "uaf.c:34 apply_fill()",
  "corectx.crash.card": "# corectx crash card\n\n```text\nCRASH    SIGSEGV in uaf (c)\n…"
}
```
