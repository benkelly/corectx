// Package testbin builds target binaries for tests. Only tests import it.
package testbin

import (
	"bufio"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Module and Tag are the module path and the git tag of the binary that Go builds.
const (
	Module = "example.com/checkout"
	Tag    = "v1.8.2"
)

// MemfdName is the name of the memfd that MemfdTarget maps.
const MemfdName = "x/../../../../ESCAPE"

const memfdSource = `#define _GNU_SOURCE
#include <stdio.h>
#include <sys/mman.h>
#include <unistd.h>

int main(void) {
	int fd = memfd_create("` + MemfdName + `", 0);
	if (fd < 0 || write(fd, "ESCAPE", 6) != 6 || ftruncate(fd, 4096) != 0) {
		perror("memfd");
		return 1;
	}
	if (mmap(0, 4096, PROT_READ | PROT_EXEC, MAP_PRIVATE, fd, 0) == MAP_FAILED) {
		perror("mmap");
		return 1;
	}
	puts("ready");
	fflush(stdout);
	pause();
	return 0;
}
`

// MemfdTarget builds and starts a C program with an executable mapping of a memfd named
// MemfdName. It returns the PID when the mapping exists, and stops the program at the end
// of the test. It needs gcc and Linux.
func MemfdTarget(t testing.TB) int {
	t.Helper()
	if _, err := exec.LookPath("gcc"); err != nil {
		t.Skip("gcc is not on PATH")
	}
	dir := t.TempDir()
	src, bin := filepath.Join(dir, "memfd.c"), filepath.Join(dir, "memfd")
	if err := os.WriteFile(src, []byte(memfdSource), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("gcc", "-o", bin, src).CombinedOutput(); err != nil {
		t.Fatalf("gcc: %v\n%s", err, out)
	}
	cmd := exec.Command(bin)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil || line != "ready\n" {
		t.Fatalf("the memfd target did not start: %q, %v", line, err)
	}
	return cmd.Process.Pid
}

// Go builds a linux/amd64 Go binary from a git repository with the tag Tag and one
// change after the commit, so the build information has a VCS revision and modified
// true. It returns the path of the binary and the commit hash. It needs go and git.
func Go(t testing.TB) (path, revision string) {
	t.Helper()
	for _, tool := range []string{"go", "git"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not on PATH", tool)
		}
	}
	src := t.TempDir()
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(src, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run := func(name string, args ...string) string {
		cmd := exec.Command(name, args...)
		cmd.Dir = src
		cmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH=amd64", "CGO_ENABLED=0", "GOFLAGS=-buildvcs=true",
			"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(string(out))
	}
	write("go.mod", "module "+Module+"\n\ngo 1.24\n")
	write("main.go", "package main\n\nfunc main() { println(\"checkout\") }\n")
	run("git", "init", "-q")
	run("git", "add", "go.mod", "main.go")
	run("git", "-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "-q", "-m", "checkout")
	run("git", "tag", Tag)
	revision = run("git", "rev-parse", "HEAD")
	write("main.go", "package main\n\nfunc main() { println(\"checkout 2\") }\n")
	path = filepath.Join(t.TempDir(), "checkout")
	run("go", "build", "-o", path, ".")
	return path, revision
}
