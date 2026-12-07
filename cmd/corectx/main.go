package main

import (
	"fmt"
	"os"

	"github.com/benkelly/corectx/internal/analyse"
)

func main() {
	if len(os.Args) != 4 || os.Args[1] != "analyse" {
		fmt.Fprintln(os.Stderr, "usage: corectx analyse <core> <binary>")
		os.Exit(2)
	}
	c, err := analyse.Run(os.Args[2], os.Args[3])
	if err != nil {
		fmt.Fprintln(os.Stderr, "corectx:", err)
		os.Exit(1)
	}
	fmt.Print(c.Card())
}
