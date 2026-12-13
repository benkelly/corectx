// Package testbin builds target binaries for tests. Only tests import it.
package testbin

import (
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
