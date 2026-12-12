// hold keeps a 64 MiB heap and runs on. The Go runtime reserves a large address range, so
// a core of it has a length over 1 GiB and little data: the target of L3 criterion 22.
package main

import "time"

var heap []byte

func main() {
	heap = make([]byte, 64<<20)
	for i := range heap {
		heap[i] = byte(i)
	}
	for {
		time.Sleep(time.Second)
	}
}
