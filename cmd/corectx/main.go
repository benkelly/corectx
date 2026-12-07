package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/benkelly/corectx/internal/analyse"
	"github.com/benkelly/corectx/internal/capture"
)

const usage = `usage:
  corectx analyse <core> <binary> [sysroot] print the crash card
  corectx collect <pid> <signal> <time>    kernel core_pattern helper (core on stdin)
  corectx agent                            node agent (configuration from environment)`

func main() {
	if len(os.Args) < 2 {
		fail(usage)
	}
	switch cmd, args := os.Args[1], os.Args[2:]; {
	case cmd == "analyse" && (len(args) == 2 || len(args) == 3):
		sysroot := ""
		if len(args) == 3 {
			sysroot = args[2]
		}
		c, err := analyse.Run(args[0], args[1], sysroot)
		if err != nil {
			fmt.Fprintln(os.Stderr, "corectx:", err)
			os.Exit(1)
		}
		fmt.Print(c.Card())
	case cmd == "collect" && len(args) == 3:
		collect(args)
	case cmd == "agent" && len(args) == 0:
		a, err := capture.AgentFromEnv()
		if err != nil {
			log.Fatal(err)
		}
		if err := a.Install(); err != nil {
			log.Fatal(err)
		}
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
		defer stop()
		if err := a.Run(ctx); err != nil {
			log.Fatal(err)
		}
	default:
		fail(usage)
	}
}

// collect has no terminal, so it writes errors to collect.log next to the spool.
func collect(args []string) {
	exe, err := os.Executable()
	if err != nil {
		os.Exit(1)
	}
	base := filepath.Dir(filepath.Dir(exe))
	pid, err1 := strconv.Atoi(args[0])
	sig, err2 := strconv.Atoi(args[1])
	unix, err3 := strconv.ParseInt(args[2], 10, 64)
	err = fmt.Errorf("bad arguments %q", args)
	if err1 == nil && err2 == nil && err3 == nil {
		err = capture.Collect(base, "/proc", pid, sig, unix, os.Stdin)
	}
	if err != nil {
		if f, ferr := os.OpenFile(filepath.Join(base, "collect.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); ferr == nil {
			fmt.Fprintf(f, "%s pid %s: %v\n", time.Now().UTC().Format(time.RFC3339), args[0], err)
			f.Close()
		}
		os.Exit(1)
	}
}

func fail(a ...any) {
	fmt.Fprintln(os.Stderr, a...)
	os.Exit(2)
}
