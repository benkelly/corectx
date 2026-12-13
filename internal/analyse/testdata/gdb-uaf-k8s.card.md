# corectx crash card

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
