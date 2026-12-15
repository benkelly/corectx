package live

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/benkelly/corectx/internal/analyse"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TestStatsFiles: BL5 criterion 2. stats.json with full has files in each sample, and
// meta.json of stats with full has build. The count never follows a link in fd, and the
// Job of stats with full has a /tmp for the copy of the executable.
func TestStatsFiles(t *testing.T) {
	p := newFakeProc(t)
	p.add(7, 1, "checkout", cgroupOf(cid), 20, 1000, 3, 100)
	fd := filepath.Join(p.dir, "7", "fd")
	os.MkdirAll(fd, 0o755)
	os.Symlink(filepath.Join(t.TempDir(), "gone"), filepath.Join(fd, "0"))
	os.WriteFile(filepath.Join(fd, "1"), nil, 0o644)
	n := 1
	sleep := func(time.Duration) {
		n++
		os.WriteFile(filepath.Join(fd, fmt.Sprint(n)), nil, 0o644)
	}
	body := []byte("a file with no ELF header, so only a hash names it")
	o := StatsOptions{Seconds: 2, Full: true, Sleep: sleep, Dir: t.TempDir(), Copy: copyExe(t, p, body), Deadline: time.Now().Add(5 * time.Minute)}
	files, _, err := Stats(p.fs(), cid, "", o, ResultMeta{Kind: "stats"})
	if err != nil {
		t.Fatal(err)
	}
	var s struct{ Samples []map[string]any }
	if err := json.Unmarshal(files["stats.json"], &s); err != nil {
		t.Fatal(err)
	}
	var got []any
	for _, sm := range s.Samples {
		got = append(got, sm["files"])
	}
	if fmt.Sprint(got) != "[2 3 4]" {
		t.Errorf("files in the samples %v, want [2 3 4]:\n%s", got, files["stats.json"])
	}
	if b := metaOf(t, files).Build; b == nil || !strings.HasPrefix(b.ID, "sha256:") {
		t.Errorf("meta.json build %+v, want the hash of the copy of the executable", b)
	}

	files, _, err = Stats(p.fs(), cid, "", StatsOptions{Seconds: 1, Sleep: func(time.Duration) {}}, ResultMeta{Kind: "stats"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(files["stats.json"]), `"files"`) {
		t.Errorf("stats.json without full has files:\n%s", files["stats.json"])
	}

	e := newEnv(t, nil)
	for _, full := range []bool{false, true} {
		r := &Request{ObjectMeta: metav1.ObjectMeta{Name: "r1", Namespace: "shop", UID: "uid-r1"}, Spec: Spec{Kind: "stats", Pod: "web-0", Full: full}}
		ps := e.c.job(r, pod("web-0", "n1", "u1", true), analyse.Owner{}).Spec.Template.Spec
		mounts := ps.Containers[0].VolumeMounts
		if has := len(mounts) == 1 && mounts[0].MountPath == "/tmp" && len(ps.Volumes) == 1 && ps.Volumes[0].EmptyDir != nil; has != full {
			t.Errorf("stats Job with full %t: mounts %+v, want a /tmp: %t", full, mounts, full)
		}
	}
}
