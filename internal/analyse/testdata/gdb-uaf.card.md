# corectx crash card

```text
CRASH    SIGSEGV in uaf (c)
WHERE    uaf.c:34 apply_fill()
THREADS  8 total → 4 unique stacks
  1     crashing               apply_fill → main  [ids: 1]
  ×2    lock wait              ___pthread_mutex_lock → lock_waiter  [ids: 7 5]
  ×4    other                  __libc_pause → idle_worker  [ids: 6 4 3 +1]
  1     other                  __libc_pause → canceller  [ids: 8]
```
