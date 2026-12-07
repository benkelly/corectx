# corectx crash card

```text
CRASH    SIGABRT in deadlock (go)
WHERE    unknown: no thread or goroutine marked as crashing
THREADS  58 total → 8 unique stacks
  1     lock wait              sync.(*Mutex).Lock → main.waitLock
  ×50   chan receive           runtime.chanrecv2 → main.pool
  ×2    chan receive           runtime.chanrecv1 → main.ping
  1     sync.WaitGroup.Wait    sync.(*WaitGroup).Wait → main.main
  1     force gc (idle)        runtime.gopark → runtime.goparkunlock → runtime.forcegchelper
  1     GC sweep wait          runtime.gopark → runtime.goparkunlock → runtime.bgsweep
  1     GC scavenge wait       runtime.gopark → runtime.goparkunlock → runtime.(*scavengerState).park
  1     GOMAXPROCS updater (idle) runtime.gopark → runtime.goparkunlock → runtime.updateMaxProcsGoroutine
```
