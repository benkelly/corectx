// idle is a healthy HTTP server with no traffic. A person sends SIGABRT to get a core.
// Run with GOTRACEBACK=crash. Its card must not call it a deadlock.
package main

import (
	"net/http"
	"sync"
)

var mu sync.Mutex

func main() {
	go func() {
		mu.Lock() // a worker that waits for work, as many servers have
		select {}
	}()
	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })
	http.ListenAndServe("127.0.0.1:8080", nil)
}
