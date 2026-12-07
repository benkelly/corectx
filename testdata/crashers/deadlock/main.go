// Deadlock on two channels. Run with GOTRACEBACK=crash to get a core file.
package main

import "sync"

func pool(jobs chan int) {
	for range jobs {
	}
}

func waitLock(mu *sync.Mutex) {
	mu.Lock()
}

func ping(a, b chan int) {
	<-a
	b <- 1
}

func main() {
	jobs := make(chan int)
	for i := 0; i < 50; i++ {
		go pool(jobs)
	}
	var mu sync.Mutex
	mu.Lock()
	go waitLock(&mu)

	a, b := make(chan int), make(chan int)
	go ping(a, b)
	go ping(b, a)

	var wg sync.WaitGroup
	wg.Add(1)
	wg.Wait()
}
