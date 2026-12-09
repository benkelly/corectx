// shutdown is a healthy HTTP server in the usual layout for a graceful shutdown: the
// listener runs in its own goroutine, main waits on a context, and workers wait for jobs.
// A person sends SIGABRT to get a core. Run with GOTRACEBACK=crash. Its card must not call
// it a deadlock.
package main

import (
	"context"
	"net/http"
	"runtime"
	"time"
)

var sink []byte

func worker(jobs <-chan int) {
	for j := range jobs {
		_ = j
	}
}

func main() {
	ctx, cancel := context.WithCancel(context.Background())
	jobs := make(chan int)
	for range 2 {
		go worker(jobs)
	}
	http.HandleFunc("/quit", func(http.ResponseWriter, *http.Request) { cancel() })
	srv := &http.Server{Addr: "127.0.0.1:8080"}
	go srv.ListenAndServe()
	time.Sleep(100 * time.Millisecond)
	for range 5 { // a GC sets the wait time of each waiting goroutine, and dlv prints it
		runtime.GC()
		for range 1000 {
			sink = make([]byte, 1<<16)
		}
		time.Sleep(50 * time.Millisecond)
	}
	<-ctx.Done()
	srv.Shutdown(context.Background())
}
