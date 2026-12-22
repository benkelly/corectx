# corectx agent guide

- Design, milestones, and the findings from M2 and M3: `docs/design.md`. Read the
  findings before you change capture or debugger code.
- CLI entry point: `cmd/corectx`, with the subcommands `analyse`, `collect`, `agent`, `mcp`,
  `controller`, `inspect`, and `baseline record`.
- Analysis, parsing, and card rendering: `internal/analyse`.
- Kernel helper, node agent, pod lookup, and log outputs: `internal/capture`.
- Live inspection, its controller, and the Jobs of `corectx inspect`: `internal/live`.
- The README has a "Status" section and a "Roadmap" section. Keep both in step with
  "Milestones" in `docs/design.md` when a stage or a release is done.
- Install: the Helm chart in `deploy/helm/corectx` and the Terraform module in `deploy/terraform`.
  The kind demo installs the chart. Keep chart values, Terraform variables, and
  `docs/configuration.md` in step.
- Homebrew cask: `scripts/cask` writes `Casks/corectx.rb` from `checksums.txt` of a release
  (`make cask VERSION=x.y.z`). Never edit the cask by hand. If you change the script, run
  `UPDATE=1 scripts/cask-test`, then review the diff of `scripts/testdata/corectx.rb`. The
  archives come from `scripts/dist`, which the `binaries` workflow runs on a tag push. It
  attests them, puts them on a draft release with `scripts/draft-release`, and never publishes.
  Run `scripts/draft-release-test` if you change the workflow or the script.
- Release archives are reproducible: two builds of one commit with the same Go version give the
  same bytes. `scripts/dist` needs GNU tar and GNU gzip, and refuses on a Mac without them.
  `scripts/dist-test` in `make lint` compares two builds. On such a Mac it checks only the
  refusal, so CI is the proof.
- Build each stage of a "Next:" section in `docs/design.md` test first: write a failing
  test for each acceptance criterion, with the name from the table, before the code.
  Tests that need gdb, dlv, perf, or ptrace on a running process go in `make e2e-live`,
  which runs the container with `--privileged`.
  Tests of the M5 admission policy and controller run against kind in `make e2e-kind`.
  Its section `baseline-flow` installs the node agent, which changes `kernel.core_pattern`
  of the Docker host. The script restores it at the exit, but not with `KEEP=1`.
- Run `make lint` before a commit. It checks Go, shell scripts, the chart, and Terraform.
- Baselines (M6): `internal/baseline`. The tool `compare_baseline` and the card section: `internal/mcpserver`.
- MCP server and its tools: `internal/mcpserver`. `server_test.go` calls the tools through a
  real MCP client. Add a case there for each tool change.
- Tool inputs come from a model. Check every crash ID, thread, and frame before it reaches
  an S3 key, a path, or a debugger command.
- Text from a target process, such as its name in `/proc/<pid>/comm`, is model input for
  the agent that reads the card. Clean it before it reaches a card: no control or format
  characters, and a limit on the number of lines.
- `make test` runs unit tests with the race detector. Golden cards are in `internal/analyse/testdata/*.card.md`.
  The inputs are real `gdb` and `dlv` outputs in the same folder.
- `make e2e` needs Docker and `kernel.core_pattern=core`. It builds the image, crashes the
  programs in `testdata/crashers`, and prints the cards.
- `make demo` needs Docker, `kind`, `kubectl`, and `helm`. It changes `kernel.core_pattern`
  and `kernel.core_pipe_limit` for the whole Docker host. Always run `make demo-down` when you finish. `make demo-ask` starts
  OpenCode, or Claude Code with `AGENT=claude`, and uses a model, so it costs tokens.
- `.mcp.json` connects Claude Code to the forwarded MCP server, and `opencode.jsonc` connects
  OpenCode. MCP prompts and resources are in `internal/mcpserver/extras.go`. Prompt arguments and
  resource URIs are model input too, so check them like tool inputs.
- Use `kubectl --context kind-corectx` for the demo cluster. Never rely on the current context.
- If you change the card format, run `go test ./internal/analyse -update`, then review the diff of the golden files.
- Add a new debugger output format as a fixture `.txt` file and a case in `TestCards`.
- The collect helper runs as root on the host. Read files of the crashed process only through
  `/proc/<pid>/exe` and `/proc/<pid>/map_files`, never through a path under `/proc/<pid>/root`.
  The helper also reads `/proc/<pid>/status` and lists the names in `/proc/<pid>/fd`. These are
  views of the kernel, not files of the target. List the names in `fd` only: never follow,
  open, stat, or read a link in it.
  The helper also reads `/proc/<pid>/cmdline` and `/proc/<pid>/environ` when `baselines.names` is true.
  These are views of the kernel, not files of the target. It keeps names only, never a value.
  The M5 inspection Jobs have no `SYS_ADMIN` for `map_files`. They open files inside
  `/proc/<pid>/root` only with `openat2` and `RESOLVE_IN_ROOT | RESOLVE_NO_MAGICLINKS`, with
  `O_NONBLOCK`, regular files only, and a check that the device and inode from `fstat`
  match `/proc/<pid>/maps`.
- Never merge a PR or push a release tag while any CI check is red, also a check that
  failed once and passed on a rerun. Stop, find the cause, and report it first.
- Fix a security hole only in the temporary private fork of a draft advisory. Until a fixed
  release is out, put nothing about the hole in a public branch, pull request, issue,
  commit message, or CI log. `SECURITY.md` says how people report a hole.
- Test fixtures hold only documented fake secrets, such as `AKIAIOSFODNN7EXAMPLE` or the
  test card number `4111 1111 1111 1111`, so that no reader or secret scanner is in doubt.
