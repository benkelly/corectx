package capture

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/benkelly/corectx/internal/analyse"
)

// fakeAPI serves the pods on a node and two ReplicaSets. The ReplicaSet slow-abc never
// answers.
func fakeAPI(t *testing.T) *kube {
	t.Helper()
	token := filepath.Join(t.TempDir(), "token")
	os.WriteFile(token, []byte("test-token\n"), 0o600)
	pod := func(name, owner, id string) string {
		refs := "[]"
		if owner != "" {
			refs = `[{"apiVersion":"apps/v1","kind":"ReplicaSet","name":"` + owner + `","controller":true}]`
		}
		return `{"metadata":{"name":"` + name + `","namespace":"shop","ownerReferences":` + refs + `},
			"status":{"containerStatuses":[{"name":"app","imageID":"web@sha256:ab12","containerID":"containerd://` + id + `"}]}}`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" {
			http.Error(w, "no token", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/api/v1/pods":
			fmt.Fprintf(w, `{"items":[%s,%s,%s]}`, pod("web-7d9f8b6c4-x2xkq", "web-7d9f8b6c4", strings.Repeat("a", 64)),
				pod("slow-abc-1", "slow-abc", strings.Repeat("b", 64)), pod("bare-0", "", strings.Repeat("c", 64)))
		case "/apis/apps/v1/namespaces/shop/replicasets/web-7d9f8b6c4":
			fmt.Fprint(w, `{"metadata":{"ownerReferences":[
				{"apiVersion":"v1","kind":"ConfigMap","name":"other"},
				{"apiVersion":"apps/v1","kind":"Deployment","name":"web","controller":true}]}}`)
		case "/apis/apps/v1/namespaces/shop/replicasets/slow-abc":
			<-r.Context().Done()
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return &kube{base: srv.URL, client: srv.Client(), token: token}
}

// TestMetaOwner: meta.json names the owner Deployment, through the ReplicaSet. A
// ReplicaSet read that hangs ends after kubeTimeout, and the crash keeps the ReplicaSet.
func TestMetaOwner(t *testing.T) {
	old := kubeTimeout
	kubeTimeout = 200 * time.Millisecond
	t.Cleanup(func() { kubeTimeout = old })
	a := &Agent{Node: "node-a", Kube: fakeAPI(t)}
	for _, tc := range []struct {
		id    string
		owner analyse.Owner
		err   bool
	}{
		{strings.Repeat("a", 64), analyse.Owner{Kind: "Deployment", Name: "web"}, false},
		{strings.Repeat("b", 64), analyse.Owner{Kind: "ReplicaSet", Name: "slow-abc"}, true},
		{strings.Repeat("c", 64), analyse.Owner{Kind: "Pod", Name: "bare-0"}, false},
	} {
		m := &Meta{ID: "1796648520-42", ContainerID: tc.id}
		done := make(chan struct{})
		go func() {
			a.enrich(t.Context(), m)
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatalf("%s: the owner read did not end after 3 s", tc.owner.Name)
		}
		if m.Owner == nil || *m.Owner != tc.owner {
			t.Errorf("owner %+v, want %+v", m.Owner, tc.owner)
		}
		if hasErr := strings.Contains(strings.Join(m.Errors, "\n"), "owner"); hasErr != tc.err {
			t.Errorf("%s: errors %q, want an owner error: %t", tc.owner.Name, m.Errors, tc.err)
		}
	}
}

// collectMaps runs the helper on a fake /proc/42 with the maps text and the files in
// map_files, then the agent part that reads the build IDs.
func collectMaps(t *testing.T, maps string, files map[string]string) *Meta {
	t.Helper()
	base, proc := t.TempDir(), t.TempDir()
	app := filepath.Join(t.TempDir(), "app")
	os.WriteFile(app, []byte("an app with no ELF header"), 0o755)
	os.MkdirAll(filepath.Join(proc, "42", "map_files"), 0o755)
	os.Symlink(app, filepath.Join(proc, "42", "exe"))
	for name, body := range files {
		os.WriteFile(filepath.Join(proc, "42", "map_files", name), []byte(body), 0o644)
	}
	os.WriteFile(filepath.Join(proc, "42", "maps"), []byte(strings.ReplaceAll(maps, "$APP", app)), 0o644)
	if err := Collect(base, proc, 42, 11, 1796648520, strings.NewReader("CORE")); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(base, "spool", "1796648520-42")
	m, err := readMeta(dir)
	if err != nil {
		t.Fatal(err)
	}
	card(t.Context(), dir, m)
	return m
}

func hashOf(s string) string {
	sum := sha256.Sum256([]byte(s))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// TestMetaMapped: meta.json lists each executable mapping once, with its build ID, and at
// most 512. A path with control characters is cleaned, and gets no build ID.
func TestMetaMapped(t *testing.T) {
	maps := "10-20 r-xp 00000000 00:1f 1 $APP\n" +
		"20-30 r-xp 00001000 00:1f 1 $APP\n" +
		"30-40 r-xp 00000000 00:1f 2 /lib/libc.so.6\n" +
		"40-50 r--p 00000000 00:1f 2 /lib/libc.so.6\n" +
		"50-60 r-xp 00002000 00:1f 2 /lib/libc.so.6\n" +
		"60-70 r-xp 00000000 00:1f 3 /lib/evil\x1b[2J\u202e.so\n"
	files := map[string]string{"30-40": "LIBC", "50-60": "LIBC", "60-70": "EVIL"}
	for i := range 600 {
		r := fmt.Sprintf("%x-%x", 0x1000+2*i, 0x1001+2*i)
		maps += fmt.Sprintf("%s r-xp 00000000 00:1f %d /usr/lib/lib%d.so\n", r, 100+i, i)
		files[r] = fmt.Sprint("LIB", i)
	}
	m := collectMaps(t, maps, files)
	if len(m.Mapped) != 512 {
		t.Fatalf("%d mapped files, want 512", len(m.Mapped))
	}
	if !strings.Contains(strings.Join(m.Errors, "\n"), "over the limit of 512") || m.MappedMore != 603-512 {
		t.Errorf("errors %q, %d more; want the files over the limit of 512, and %d more", m.Errors, m.MappedMore, 603-512)
	}
	exe, libc, evil := m.Mapped[0], m.Mapped[1], m.Mapped[2]
	if !exe.Exe || !strings.HasSuffix(exe.Path, "/app") || m.Build == nil || exe.ID != m.Build.ID || exe.ID == "" {
		t.Errorf("executable %+v, want exe with the build ID %+v", exe, m.Build)
	}
	if libc.Path != "/lib/libc.so.6" || libc.ID != hashOf("LIBC") || libc.Exe {
		t.Errorf("libc %+v, want the hash of its copy", libc)
	}
	if evil.Path != "/lib/evil?[2J?.so" || evil.ID != "" || evil.None == "" {
		t.Errorf("a path with control characters: %+v, want it cleaned, with no build ID and a reason", evil)
	}
	if lib := m.Mapped[3]; lib.Path != "/usr/lib/lib0.so" || lib.ID != hashOf("LIB0") {
		t.Errorf("lib0 %+v, want its hash", lib)
	}
	seen := map[string]bool{}
	for _, e := range m.Mapped {
		if seen[e.Path] {
			t.Errorf("%s is listed twice", e.Path)
		}
		seen[e.Path] = true
	}
}

// TestMetaExecNoFile: meta.json counts executable memory with no file, of a deleted file,
// and of a memfd. [vdso] and [vsyscall] do not count, and a deleted memfd counts as memfd
// only.
func TestMetaExecNoFile(t *testing.T) {
	m := collectMaps(t, "10-20 r-xp 00000000 00:1f 1 $APP\n"+
		"1000-2000 rwxp 00000000 00:00 0 \n"+
		"2000-3000 r-xp 00000000 00:00 0                          [heap]\n"+
		"3000-4000 rwxp 00000000 00:00 0                          [stack]\n"+
		"4000-5000 r-xp 00000000 00:00 0                          [vdso]\n"+
		"ffffffffff600000-ffffffffff601000 --xp 00000000 00:00 0  [vsyscall]\n"+
		"5000-6000 r-xp 00000000 00:01 9 /memfd:jit (deleted)\n"+
		"6000-7000 r-xs 00000000 00:01 10 /memfd:code\n"+
		"7000-8000 r-xp 00000000 00:1f 11 /usr/lib/old.so (deleted)\n"+
		"8000-9000 rw-p 00000000 00:00 0 \n"+
		"9000-a000 r--p 00000000 00:01 12 /memfd:data (deleted)\n", map[string]string{"7000-8000": "OLD"})
	if m.ExecMemory == nil || *m.ExecMemory != (analyse.ExecMemory{NoFile: 3, Deleted: 1, Memfd: 2}) {
		t.Errorf("exec memory %+v, want 3 with no file, 1 deleted, 2 memfd", m.ExecMemory)
	}
	var paths []string
	for _, e := range m.Mapped {
		paths = append(paths, e.Path)
	}
	if len(paths) != 2 || paths[1] != "/usr/lib/old.so" {
		t.Errorf("mapped %q, want the executable and /usr/lib/old.so, and no memfd", paths)
	}
}

// TestMetaMappedCleanedPath: two files whose paths clean to the same text. The file with
// control characters gets the reason and no build ID, never the ID of the other file.
func TestMetaMappedCleanedPath(t *testing.T) {
	m := collectMaps(t, "10-20 r-xp 00000000 00:1f 1 $APP\n"+
		"30-40 r-xp 00000000 00:1f 2 /lib/x\x01.so\n"+
		"50-60 r-xp 00000000 00:1f 3 /lib/x?.so\n", map[string]string{"30-40": "ODD", "50-60": "GOOD"})
	if len(m.Mapped) != 3 {
		t.Fatalf("mapped %+v, want the executable and two files", m.Mapped)
	}
	odd, good := m.Mapped[1], m.Mapped[2]
	if odd.Path != "/lib/x?.so" || odd.ID != "" || !strings.Contains(odd.None, "control characters") {
		t.Errorf("the file with a control character: %+v, want the reason and no build ID", odd)
	}
	if good.Path != "/lib/x?.so" || good.ID != hashOf("GOOD") {
		t.Errorf("the file /lib/x?.so: %+v, want its own build ID %s", good, hashOf("GOOD"))
	}
}
