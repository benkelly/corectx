# corectx crash card

```text
CRASH    SIGSEGV in uaf (c)
WHERE    uaf.c:34 apply_fill()
THREADS  8 total → 4 unique stacks
  1     crashing               apply_fill → main
  ×2    lock wait              ___pthread_mutex_lock → lock_waiter
  ×4    other                  __libc_pause → idle_worker
  1     other                  __libc_pause → canceller
```
