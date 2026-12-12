// hold keeps a 64 MiB heap and a 2 GiB reservation that it never touches, and runs on.
// The reservation is readable, so gcore writes it into the core as holes. That gives a
// core length over 1 GiB with little data on every platform: the target of L3 criterion 22.
package main

import (
	"syscall"
	"time"
)

var heap, reserved []byte

func main() {
	var err error
	reserved, err = syscall.Mmap(-1, 0, 2<<30, syscall.PROT_READ|syscall.PROT_WRITE,
		syscall.MAP_PRIVATE|syscall.MAP_ANON|syscall.MAP_NORESERVE)
	if err != nil {
		panic(err)
	}
	heap = make([]byte, 64<<20)
	for i := range heap {
		heap[i] = byte(i)
	}
	for {
		time.Sleep(time.Second)
	}
}
