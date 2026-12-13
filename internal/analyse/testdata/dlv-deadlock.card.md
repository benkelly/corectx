# corectx crash card

```text
CRASH    SIGABRT in deadlock (go)
BUILD    go example.com/deadlock v1.8.2, vcs a1b2c3d, go:Xk3f9aB2c...
WHERE    possible deadlock: all 54 goroutines with application code wait
WAITS    52 chan receive
         1 sync.Mutex.Lock
         1 sync.WaitGroup.Wait
THREADS  58 total → 8 unique stacks
  1     lock wait              sync.(*Mutex).Lock → main.waitLock  [ids: 56]
  ×50   chan receive           runtime.chanrecv2 → main.pool  [ids: 6 7 8 +47]
  ×2    chan receive           runtime.chanrecv1 → main.ping  [ids: 57 58]
  1     sync.WaitGroup.Wait    sync.(*WaitGroup).Wait → main.main  [ids: 1]
  1     force gc (idle)        runtime.gopark → runtime.goparkunlock → runtime.forcegchelper  [ids: 2]
  1     GC sweep wait          runtime.gopark → runtime.goparkunlock → runtime.bgsweep  [ids: 3]
  1     GC scavenge wait       runtime.gopark → runtime.goparkunlock → runtime.(*scavengerState).park  [ids: 4]
  1     GOMAXPROCS updater (idle) runtime.gopark → runtime.goparkunlock → runtime.updateMaxProcsGoroutine  [ids: 5]
```
