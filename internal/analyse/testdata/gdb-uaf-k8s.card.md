# corectx crash card

```text
CRASH    SIGSEGV in uaf (c)
WHEN     2026-12-07 14:27:29 UTC
POD      demo/uaf-dcmtc (container uaf)
NODE     corectx-control-plane
IMAGE    sha256:8a8b9b5e320e
WHERE    uaf.c:34 apply_fill()
THREADS  8 total → 4 unique stacks
  1     crashing               apply_fill → main
  ×2    lock wait              pthread_mutex_lock → lock_waiter
  ×4    other                  pause → idle_worker
  1     other                  pause → canceller
```
