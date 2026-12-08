// serve keeps running with a few goroutines, so that a live inspection has goroutines to list.
package main

import "time"

func worker(id int, ch chan int) {
	for v := range ch {
		_ = v * id
	}
}

func main() {
	ch := make(chan int)
	for i := range 4 {
		go worker(i, ch)
	}
	for i := 0; ; i++ {
		ch <- i
		time.Sleep(10 * time.Millisecond)
	}
}
