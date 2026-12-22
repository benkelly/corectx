# corectx

turn crash dumps into context an AI can use

corectx captures Linux core files from Kubernetes pods and writes a short Markdown
"crash card" for each one. The card fits in an LLM context window. Read
[docs/quickstart.md](docs/quickstart.md) to start.

## Status

The latest release is 0.18.0. Version 0.14.2 fixed a security hole in 0.10.0 to 0.14.1.
Read [Security](#security).

- Crash capture, crash cards, and the MCP server work for C and Go programs.
- Live inspection of a running service is a preview. It is off by default
  (`live.enabled`).
- Baselines are a preview since 0.15.0. They are off by default (`baselines.enabled`).
  The MCP server then compares the build ID, the mapped files, the thread roles, and the
  ranges of threads, resident memory, and open files of a crash with an approved
  `InspectBaseline`. `get_card` and the crash card resource add a `BASELINE` section.
  With `live.enabled`, it also compares `stats`, `stacks`, `core`, and `profile` results,
  and their cards from `get_live` get the section. A `profile` result compares its hot
  functions. The names of environment variables and arguments stay off unless
  `baselines.names` is true. The tool `compare_baseline` shows each item as the same,
  different, or not compared. Each difference is a hint (`config`, `version`, or
  `unknown`), not a verdict. `corectx baseline record` proposes a baseline from crashes
  and from `stats`, `stacks`, `core`, and `profile` results, and a second person approves
  it with `kubectl`. Read
  [Record and approve a baseline](docs/configuration.md#record-and-approve-a-baseline).
- JVM and Rust support is not built.

Read the [roadmap](#roadmap) for what comes next.

## How it works

A crash becomes a card in seconds, and the core stays in S3 for a later drill-down:

```mermaid
flowchart TD
    subgraph node["On each node"]
        direction TB
        crash["process crashes<br/>in a pod"]:::target --> kernel["kernel<br/>core_pattern pipe"]:::proc
        kernel --> collect["corectx collect<br/>core, binary, libraries"]:::proc
        collect --> spool[("node spool")]:::store
        spool --> agent["corectx agent<br/>pod lookup, gdb or dlv, card"]:::proc
    end
    agent -- "core and card" --> s3[("S3")]:::store
    agent -- "one event for each crash" --> logs["JSON logs<br/>and OTLP"]:::store
    s3 --> mcp["corectx mcp<br/>crash tools,<br/>redacted values"]:::proc
    mcp --> ai["Claude Code, OpenCode,<br/>or another agent"]:::ai
    classDef proc fill:#dbeafe,stroke:#2563eb,color:#0b1f44
    classDef store fill:#fef3c7,stroke:#d97706,color:#3b2500
    classDef ai fill:#dcfce7,stroke:#16a34a,color:#0b2e17
    classDef target fill:#fee2e2,stroke:#dc2626,color:#450a0a
```

Live inspection, a preview, looks at a process that still runs. By default, `ping` and
`stats` run with no approval (`live.autoApprove`). Every other kind waits for a person:

```mermaid
flowchart TD
    ai["agent"]:::ai -- "asks" --> mcp["corectx mcp"]:::proc
    mcp -- "creates" --> req["InspectRequest"]:::store
    person["a person"]:::person -- "approves stacks,<br/>profile, or core" --> req
    req -- "watch event" --> ctl["corectx controller"]:::proc
    ctl -- "starts" --> job["one short Job<br/>on the node of the pod"]:::proc
    job -- "reads" --> target["running process"]:::target
    job -- "card and result" --> s3[("S3")]:::store
    s3 -- "card" --> mcp
    classDef proc fill:#dbeafe,stroke:#2563eb,color:#0b1f44
    classDef store fill:#fef3c7,stroke:#d97706,color:#3b2500
    classDef ai fill:#dcfce7,stroke:#16a34a,color:#0b2e17
    classDef person fill:#fce7f3,stroke:#db2777,color:#4a0d2b
    classDef target fill:#fee2e2,stroke:#dc2626,color:#450a0a
```

## Install the CLI

From 0.16.1, each release has the CLI for macOS and Linux, amd64 and arm64, as archives on the
[releases page](https://github.com/benkelly/corectx/releases) and as a Homebrew cask in
this repository. Release 0.16.0 and older have no archives. Each release gets its cask in a
pull request after the release.

```sh
brew tap benkelly/corectx https://github.com/benkelly/corectx
brew install --cask benkelly/corectx/corectx
```

Use the full name of the cask, so that Homebrew trusts only this cask of the tap. The
binary has no Apple signature, so on macOS the cask removes the quarantine mark of the
download. On a Mac, the CLI is for `corectx mcp --stdio` and `corectx baseline record`.
`corectx analyse` needs `gdb` or `dlv` and reads Linux cores, so run it on Linux or in the
image. For 0.16.0 and older, build from source with `make build`.

## Analyse a core file

```sh
corectx analyse <core> <binary> [sysroot]
```

The binary must be the exact build that crashed. corectx uses `dlv` for Go binaries and
`gdb` 16 or later for all other binaries. Both tools must be on `PATH`. The `sysroot` is
an optional folder with the crashed program's shared libraries. The `Dockerfile` builds
an image that contains corectx, `gdb`, and `dlv`.

Example card for the C demo program in `testdata/crashers/uaf`, in a pod. It is the
golden file `internal/analyse/testdata/gdb-uaf-k8s.card.md`. The `BUILD` value is a test
value:

```text
CRASH    SIGSEGV in uaf (c)
WHEN     2026-12-07 14:27:29 UTC
POD      demo/uaf-dcmtc (container uaf)
NODE     corectx-control-plane
IMAGE    sha256:8a8b9b5e320e
BUILD    gnu:3c4f2a9e...
WHERE    uaf.c:34 apply_fill()
THREADS  8 total → 4 unique stacks
  1     crashing               apply_fill → main  [ids: 1]
  ×2    lock wait              pthread_mutex_lock → lock_waiter  [ids: 8 6]
  ×4    other                  pause → idle_worker  [ids: 5 4 3 +1]
  1     other                  pause → canceller  [ids: 7]
```

The `BUILD` line names the build that crashed. It is one of three IDs:

- `gnu:` is the GNU build ID.
- `go:` is the Go build ID, with the module, the version, and the VCS revision.
- `sha256:` is a SHA-256 of the file, for a binary with no build ID.

The card shows the first 12 characters of the ID. `meta.json` has the full value under
`build`.

The card merges threads that have the same stack. It shows the crashing thread first,
then threads that wait on a lock, then other threads, and runtime-only threads last.

## Capture crashes in Kubernetes

The Helm chart installs a privileged agent DaemonSet and an MCP server. On each node,
the agent sets `kernel.core_pattern` to `|/var/lib/corectx/bin/corectx collect %P %s %t`.
When a process crashes, the kernel gives the core to the helper. The agent then adds
the pod metadata, writes the card, and uploads everything to S3.

```sh
helm install corectx oci://ghcr.io/benkelly/charts/corectx --version 0.18.0 \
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
- [Agent guide](AGENTS.md): rules for an AI agent that works on this repository.

## Roadmap

Since M3.5, each milestone is built in small stages, test first. [docs/design.md](docs/design.md#milestones)
has the full list, with the acceptance criteria of each stage.

| Milestone | Result | Status |
| --- | --- | --- |
| M1 | `corectx analyse` for C and Go, and the crash card | done |
| M2 | capture in Kubernetes, and the kind demo | done |
| M3 | MCP server, Helm chart, Terraform module, and log outputs | done |
| M3.5 | agent access: stdio, a bearer token for HTTP, and cards as resources | done, 0.7.0 |
| M4 | redaction, Go deadlocks, C lock cycles, and one size budget | done, 0.13.0 |
| M5 | live inspection: ping, statistics, stacks, CPU profile, and core | done, 0.14.0 |
| M6 | baselines: compare a crash or a live result with the approved state of its app | done, 0.18.0 |

M6 has eight stages:

| Stage | Result | Status |
| --- | --- | --- |
| BL1 | the build ID on the cards and in `meta.json` | done |
| BL2 | the `InspectBaseline` resource, its admission policy, and its roles | done |
| BL3 | compare the build ID and the mapped files at a crash, with the tool `compare_baseline` | done, 0.15.0 |
| BL4 | `corectx baseline record`, and the approval flow end to end | done, 0.15.0 |
| BL5 | ranges for threads, resident memory, and open files | done, 0.17.0 |
| BL6 | compare at live results: `stats`, `stacks`, and `core` | done, 0.17.0 |
| BL7 | names of environment variables and arguments, off by default | done, 0.18.0 |
| BL8 | hot functions and thread roles | done, 0.18.0 |

BL1 to BL8 are built. Names stay off unless `baselines.names` is true.
Green is done:

```mermaid
flowchart TD
    bl1["BL1 (done)<br/>build ID"]:::done --> bl3["BL3 (done, 0.15.0)<br/>compare at a crash"]:::done
    bl2["BL2 (done)<br/>InspectBaseline"]:::done --> bl3
    bl3 --> bl4["BL4 (done, 0.15.0)<br/>record and approve"]:::done
    bl4 --> bl5["BL5 (done, 0.17.0)<br/>ranges"]:::done
    bl5 --> bl6["BL6 (done, 0.17.0)<br/>live results"]:::done
    bl6 --> bl7["BL7 (done, 0.18.0)<br/>names, off by default"]:::done
    bl7 --> bl8["BL8 (done, 0.18.0)<br/>hot functions,<br/>thread roles"]:::done
    classDef done fill:#dcfce7,stroke:#16a34a,color:#0b2e17
```

Later, with no milestone yet:

- JVM and Rust support.
- An identity for each user of the HTTP MCP server, for example with OAuth.
- The first card made in a pod without privileges.
- Debug symbols for a stripped image, for example with debuginfod.

Two criteria of M5 are proven on kind only, not on a real cluster node: the dump rate
of a core for 1 GiB, and a CPU profile
([issue #50](https://github.com/benkelly/corectx/issues/50)).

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
  e2e-live   Attach gdb and dlv to running processes, in a privileged container
  e2e-kind   Check the InspectRequest and InspectBaseline schemas, policies, and RBAC in kind. Changes kernel.core_pattern of the Docker host until it exits
  demo       Create the kind cluster, install the chart, crash two jobs, print the cards
  demo-mcp   Forward the MCP server to localhost:8080
  demo-ask   Ask OpenCode to explain the newest SIGSEGV, or Claude Code with AGENT=claude (uses a model)
  demo-down  Delete the cluster and restore the kernel settings
  dev        Run the demo, then keep the MCP server forwarded
```

`make lint` needs `shellcheck`, `helm`, and `terraform`. `make e2e` needs
`kernel.core_pattern=core`, so run `make demo-down` first. `make e2e-kind` needs Docker,
`kind`, `kubectl`, `helm`, and Go. It installs the node agent, which changes
`kernel.core_pattern` of the Docker host until the script exits. If you change the card format on purpose, run
`go test ./internal/analyse -update` to rewrite the golden files.

## Release

Push a tag such as `v0.15.0`. The `release` workflow builds the image for amd64 and arm64,
pushes it to `ghcr.io/benkelly/corectx:0.15.0`, and pushes the chart to
`oci://ghcr.io/benkelly/charts/corectx` with version `0.15.0`. Both packages are public, so
`helm install` and image pulls need no login.

The `binaries` workflow builds the CLI for macOS and Linux, amd64 and arm64 (`scripts/dist`),
attests the archives and `checksums.txt`, and puts them on a draft release. A tag that is not of
the form `v1.2.3` gets no archives. The run stays green and shows a notice.

1. Push the tag. `release.yml` pushes the image and the chart. The `binaries` workflow builds
   the archives and makes a draft release.
2. Wait until both the `release` and the `binaries` workflow of the tag are green.
3. Look at the draft: `gh release view v0.16.1` shows four archives and `checksums.txt`.
4. Publish the draft with your notes:
   `gh release edit v0.16.1 --verify-tag --notes-file notes.md --draft=false`.
5. Write the Homebrew cask in a branch, and merge it in a pull request:

   ```sh
   make cask VERSION=0.16.1   # writes Casks/corectx.rb from checksums.txt of the release
   ```

Do not run `gh release create` for a tag, because the workflow makes the release. The release
becomes immutable when you publish it, so its assets cannot change after that. If a release
of the tag exists when the workflow runs:

- A draft without `checksums.txt` gets the archives, then `checksums.txt`. Its title and notes
  do not change.
- A draft with `checksums.txt` stops the run with an error. Delete the draft to build it again.
- A published release stops the run with an error. Nothing changes.

The `binaries` workflow also has a manual start (`workflow_dispatch`) that takes only the tag
`v0.0.0`. It builds the dispatched commit into a draft release `v0.0.0`, to test the workflow.

### Check a release

This works for releases after 0.18.0. Older releases have no attestation, and their archives are
not reproducible.

The attestation is a signed record that the `binaries` workflow of this repository built a file.
Download an archive or `checksums.txt` from the release, then check it with the GitHub CLI:

```sh
gh attestation verify <file> --repo benkelly/corectx \
  --source-ref refs/tags/v<version> \
  --signer-workflow benkelly/corectx/.github/workflows/binaries.yml
```

The last two flags are necessary, because a test run of a branch also attests its files. The
command fails if the `binaries` workflow did not attest a file with the same bytes for that tag.

You can also rebuild the archives and compare the checksums. The rebuild needs these things:

- Linux with GNU tar and GNU gzip. `scripts/dist` refuses other tools, such as the tar and gzip
  of macOS, because they give archives with other bytes. Another version of GNU gzip might also
  give other bytes.
- A checkout with the tag, because Go writes the version of the tag into the binary.
- The Go version of the release. Extract the binary `corectx` from an archive, and run
  `go version corectx` to print it.

In this example, replace `0.19.0` and `go1.27.4` with the values of the release. Go downloads the
version in `GOTOOLCHAIN` if you have another one:

```sh
version=0.19.0
git clone --branch "v$version" https://github.com/benkelly/corectx
cd corectx
GOTOOLCHAIN=go1.27.4 scripts/dist "$version"
curl -fsSL "https://github.com/benkelly/corectx/releases/download/v$version/checksums.txt" |
  diff - dist/checksums.txt && echo same
```

The last command prints `same` if your archives have the same bytes as the published archives.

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
