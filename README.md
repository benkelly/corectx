# corectx

turn crash dumps into context an AI can use

corectx reads a Linux core file and writes a short Markdown "crash card". The card
fits in an LLM context window. Read [docs/design.md](docs/design.md) for the full plan.

## Usage

```sh
corectx analyse <core> <binary>
```

The binary must be the exact build that crashed. corectx uses `dlv` for Go binaries and
`gdb` for all other binaries. Both tools must be on `PATH`. The `Dockerfile` builds an
image that contains corectx, `gdb`, and `dlv`.

Example output for the C demo program in `testdata/crashers/uaf`:

```text
CRASH    SIGSEGV in uaf (c)
WHERE    uaf.c:34 apply_fill()
THREADS  8 total → 4 unique stacks
  1     crashing               apply_fill → main
  ×2    lock wait              ___pthread_mutex_lock → lock_waiter
  ×4    other                  __libc_pause → idle_worker
  1     other                  __libc_pause → canceller
```

The card merges threads that have the same stack. It shows the crashing thread first,
then threads that wait on a lock, then other threads, and runtime-only threads last.

## Development

```sh
make test   # unit tests and golden crash cards
make e2e    # crash the demo programs in Docker, then print their cards
```

If you change the card format on purpose, run `go test ./internal/analyse -update` to
rewrite the golden files.

## Limits

- Linux 64-bit core files only.
- Go programs write a core file only with `GOTRACEBACK=crash`.
- No JSON output, redaction, token budget, or deadlock detection yet. These come in later milestones.
