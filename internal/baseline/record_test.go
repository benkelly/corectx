package baseline

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/benkelly/corectx/internal/analyse"
	authv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

var (
	digA = "sha256:" + strings.Repeat("a", 64)
	digB = "sha256:" + strings.Repeat("b", 64)
)

// crashFix is the meta.json of a crash, as the node agent writes it.
type crashFix struct {
	Namespace  string              `json:"namespace"`
	Pod        string              `json:"pod"`
	Container  string              `json:"container"`
	ImageID    string              `json:"image_id,omitempty"`
	Owner      *analyse.Owner      `json:"owner,omitempty"`
	Build      *analyse.Build      `json:"build,omitempty"`
	Mapped     []analyse.Mapped    `json:"mapped,omitempty"`
	MappedMore int                 `json:"mapped_more,omitempty"`
	ExecMemory *analyse.ExecMemory `json:"exec_memory,omitempty"`
	Threads    *int                `json:"threads,omitempty"`
	RSSKB      *int64              `json:"rss_kb,omitempty"`
	Files      *int                `json:"files,omitempty"`
	Names      *analyse.ProcNames  `json:"names,omitempty"`
}

// baseCrash is a complete crash of the Deployment web in the namespace shop.
func baseCrash() crashFix {
	return crashFix{Namespace: "shop", Pod: "web-7d9f8b6c4-x2xkq", Container: "app",
		ImageID: "docker.io/library/web@" + digA, Owner: &analyse.Owner{Kind: "Deployment", Name: "web"},
		Build:      &analyse.Build{ID: "go:aaaa"},
		Mapped:     []analyse.Mapped{{Path: "/app", Exe: true, ID: "go:aaaa"}, {Path: "/lib/libc.so.6", ID: "gnu:11"}},
		ExecMemory: &analyse.ExecMemory{}}
}

var recIDs = []string{"1796653001-101-node-a", "1796653002-102-node-a", "1796653003-103-node-b"}

// recFix is the meta.json of a crash with its ID.
type recFix struct {
	ID string `json:"id"`
	crashFix
}

func recCrash(id string) recFix { return recFix{ID: id, crashFix: baseCrash()} }

// memSources holds meta.json files by crash ID, and records each open.
type memSources struct {
	files  map[string][]byte
	opened []string
}

func (m *memSources) Open(_ context.Context, id, name string) (io.ReadCloser, error) {
	m.opened = append(m.opened, id+"/"+name)
	b, ok := m.files[id+"/"+name]
	if !ok && name == "meta.json" {
		b, ok = m.files[id]
	}
	if !ok {
		return nil, fmt.Errorf("no object %s/%s", id, name)
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

type recEnv struct {
	src  *memSources
	kube *kubefake.Clientset
	dyn  *dynfake.FakeDynamicClient
	out  bytes.Buffer
}

// newRecEnv holds the sources in S3, and a cluster where the caller is alice.
func newRecEnv(t *testing.T, srcs ...recFix) *recEnv {
	t.Helper()
	e := &recEnv{src: &memSources{files: map[string][]byte{}}, kube: kubefake.NewClientset(),
		dyn: dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
			map[schema.GroupVersionResource]string{Resource: "InspectBaselineList"})}
	for _, s := range srcs {
		b, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		e.src.files[s.ID] = b
	}
	e.kube.PrependReactor("create", "selfsubjectreviews", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, &authv1.SelfSubjectReview{Status: authv1.SelfSubjectReviewStatus{UserInfo: authv1.UserInfo{Username: "alice"}}}, nil
	})
	return e
}

func recOpts(ids ...string) RecordOptions {
	return RecordOptions{Namespace: "shop", Name: "web-v1", From: ids}
}

func (e *recEnv) run(o RecordOptions) error {
	return Record(context.Background(), o, e.src, e.kube, e.dyn, &e.out)
}

func (e *recEnv) apiCalls() int { return len(e.kube.Actions()) + len(e.dyn.Actions()) }

// created returns the spec of the baseline web-v1 in shop.
// exists puts a baseline of this workload in the namespace shop.
func (e *recEnv) exists(t *testing.T, name, kind, workload, container string) {
	t.Helper()
	u := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "corectx.dev/v1alpha1", "kind": "InspectBaseline",
		"metadata": map[string]any{"name": name, "namespace": "shop"},
		"spec":     map[string]any{"selector": map[string]any{"kind": kind, "name": workload, "container": container}}}}
	if err := e.dyn.Tracker().Create(Resource, u, "shop"); err != nil {
		t.Fatal(err)
	}
}

func (e *recEnv) created(t *testing.T) map[string]any {
	t.Helper()
	u, err := e.dyn.Resource(Resource).Namespace("shop").Get(context.Background(), "web-v1", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("no baseline created: %v", err)
	}
	return u.Object["spec"].(map[string]any)
}

// TestRecordInputs: BL4 criterion 6. A bad input is refused before the API server, and
// a bad flag before S3.
func TestRecordInputs(t *testing.T) {
	const live = "1796731140-0c09f38d-c8b7-4181-a171-d6c586e4bae8"
	many := make([]string, 21)
	for i := range many {
		many[i] = fmt.Sprintf("17966530%02d-1%02d-node-a", i, i)
	}
	otherID := recCrash(recIDs[0])
	otherID.ID = recIDs[2]
	huge := append([]byte(`{"id":"`+recIDs[0]+`"}`), bytes.Repeat([]byte(" "), maxMetaBytes)...)
	for _, c := range []struct {
		name  string
		o     RecordOptions
		srcs  []recFix
		raw   []byte // meta.json of recIDs[0] as it is
		want  string
		noS3  bool
		names string // the error also names this
	}{
		{name: "a bad live ID", o: recOpts(recIDs[0], strings.ToUpper(live)), want: "bad crash ID or live ID", noS3: true},
		{name: "a live ID given twice", o: recOpts(live, live), want: "twice", noS3: true, names: live},
		{name: "a bad crash ID", o: recOpts(recIDs[0], "../../etc"), want: "bad crash ID", noS3: true},
		{name: "more than 20 sources", o: recOpts(many...), want: "at most 20", noS3: true},
		{name: "no source", o: recOpts(), want: "--from", noS3: true},
		{name: "a source given twice", o: recOpts(recIDs[0], recIDs[0]), want: "twice", noS3: true, names: recIDs[0]},
		{name: "a bad --namespace", o: RecordOptions{Namespace: "Shop", Name: "web-v1", From: recIDs[:2]}, want: "--namespace", noS3: true},
		{name: "a bad --name", o: RecordOptions{Namespace: "shop", Name: "web_v1", From: recIDs[:2]}, want: "--name", noS3: true},
		{name: "a --name over 253 characters", o: RecordOptions{Namespace: "shop", Name: strings.Repeat("a", 254), From: recIDs[:2]}, want: "--name", noS3: true},
		{name: "a bad --replaces", o: RecordOptions{Namespace: "shop", Name: "web-v1", Replaces: "web/v0", From: recIDs[:2]}, want: "--replaces", noS3: true},
		{name: "an id in meta.json that differs", o: recOpts(recIDs[0], recIDs[1]), srcs: []recFix{recCrash(recIDs[1])},
			raw: mustJSON(t, otherID), want: "has the id", names: recIDs[2]},
		{name: "a namespace that differs", o: RecordOptions{Namespace: "web", Name: "web-v1", From: recIDs[:2]},
			srcs: []recFix{recCrash(recIDs[0]), recCrash(recIDs[1])}, want: "namespace", names: recIDs[0]},
		{name: "a meta.json over the size limit", o: recOpts(recIDs[0], recIDs[1]), srcs: []recFix{recCrash(recIDs[1])},
			raw: huge, want: "over", names: recIDs[0]},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newRecEnv(t, c.srcs...)
			if c.raw != nil {
				e.src.files[recIDs[0]] = c.raw
			}
			err := e.run(c.o)
			if err == nil || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), c.names) {
				t.Fatalf("err = %v, want one with %q and %q", err, c.want, c.names)
			}
			if n := e.apiCalls(); n != 0 {
				t.Errorf("%d calls to the API server, want 0", n)
			}
			if c.noS3 && len(e.src.opened) != 0 {
				t.Errorf("read %v from S3, want nothing", e.src.opened)
			}
		})
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// TestRecordIncompleteSource: BL4 criterion 7. The error names the source and what is
// missing.
func TestRecordIncompleteSource(t *testing.T) {
	preBL3, err := os.ReadFile("testdata/meta-pre-bl3.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		mut  func(*recFix)
		raw  []byte
		want []string
	}{
		{name: "no mapped list", mut: func(f *recFix) { f.Mapped = nil }, want: []string{"no mapped list"}},
		{name: "no owner", mut: func(f *recFix) { f.Owner = nil }, want: []string{"no owner"}},
		{name: "an owner with no name", mut: func(f *recFix) { f.Owner.Name = "" }, want: []string{"no owner"}},
		{name: "no build", mut: func(f *recFix) { f.Build = nil }, want: []string{"no build ID"}},
		{name: "a build with no ID", mut: func(f *recFix) { f.Build = &analyse.Build{None: "file over 512 MiB"} }, want: []string{"no build ID"}},
		{name: "no image digest", mut: func(f *recFix) { f.ImageID = "" }, want: []string{"no image digest"}},
		{name: "an image ID with a bad digest", mut: func(f *recFix) { f.ImageID = "sha256:abc" }, want: []string{"no image digest"}},
		{name: "no count of executable memory", mut: func(f *recFix) { f.ExecMemory = nil }, want: []string{"no count of executable memory"}},
		{name: "a crash from before BL3", raw: preBL3, want: []string{"no mapped list", "no owner"}},
		// BL3 lists /lib/x\x01.so as /lib/x?.so, next to a real /lib/x?.so.
		{name: "a mapped list with the same path twice", mut: func(f *recFix) {
			f.Mapped = append(f.Mapped,
				analyse.Mapped{Path: "/lib/x?.so", None: "no build ID: the path has control characters, or is over 300 characters"},
				analyse.Mapped{Path: "/lib/x?.so", ID: "gnu:33"})
		}, want: []string{"/lib/x?.so", "twice"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			bad := recCrash(recIDs[1])
			if c.mut != nil {
				c.mut(&bad)
			}
			e := newRecEnv(t, recCrash(recIDs[0]), bad)
			if c.raw != nil {
				e.src.files[recIDs[1]] = c.raw
			}
			err := e.run(recOpts(recIDs[0], recIDs[1]))
			if err == nil {
				t.Fatal("no error")
			}
			for _, w := range append(c.want, recIDs[1]) {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("err = %v, want %q in it", err, w)
				}
			}
			if strings.Contains(err.Error(), recIDs[0]) {
				t.Errorf("err = %v, names the complete source %s", err, recIDs[0])
			}
			if n := e.apiCalls(); n != 0 {
				t.Errorf("%d calls to the API server, want 0", n)
			}
		})
	}
}

// proposalSources: the second source maps one more library, and has more executable
// memory with no file. The third has a memfd region and a path with an escape character.
func proposalSources() []recFix {
	a, b, c := recCrash(recIDs[0]), recCrash(recIDs[1]), recCrash(recIDs[2])
	a.Build = &analyse.Build{ID: "go:aaaa", Module: "example.com/web\x1b[2J", Version: "v1.8.2"}
	b.Mapped = append(b.Mapped, analyse.Mapped{Path: "/lib/libextra.so", ID: "gnu:22"})
	b.ExecMemory = &analyse.ExecMemory{NoFile: 2}
	c.Mapped = append(c.Mapped, analyse.Mapped{Path: "/lib/lib\x1bx.so"})
	c.ExecMemory = &analyse.ExecMemory{NoFile: 1, Memfd: 1}
	return []recFix{a, b, c}
}

// TestRecordProposal: BL4 criterion 1.
func TestRecordProposal(t *testing.T) {
	e := newRecEnv(t, proposalSources()...)
	if err := e.run(recOpts(recIDs...)); err != nil {
		t.Fatal(err)
	}
	spec := e.created(t)
	r := func(min, max int64) map[string]any { return map[string]any{"min": min, "max": max} }
	want := map[string]any{
		"selector": map[string]any{"kind": "Deployment", "name": "web", "container": "app"},
		"recorder": "alice",
		"sources":  []any{recIDs[0], recIDs[1], recIDs[2]},
		"expected": map[string]any{
			"image": digA,
			"build": map[string]any{"id": "go:aaaa", "module": "example.com/web?[2J", "version": "v1.8.2"},
			"mapped": []any{
				map[string]any{"path": "/app", "buildID": "go:aaaa"},
				map[string]any{"path": "/lib/lib?x.so"},
				map[string]any{"path": "/lib/libc.so.6", "buildID": "gnu:11"},
				map[string]any{"path": "/lib/libextra.so", "buildID": "gnu:22"},
			},
			"execMemory": map[string]any{"noFile": r(0, 2), "deleted": r(0, 0), "memfd": r(0, 1)},
		},
	}
	if !reflect.DeepEqual(spec, want) {
		got, _ := json.MarshalIndent(spec, "", "  ")
		exp, _ := json.MarshalIndent(want, "", "  ")
		t.Errorf("spec =\n%s\nwant\n%s", got, exp)
	}
}

// TestRecordRefusesMixed: BL4 criterion 2. The error names the difference and the sources.
func TestRecordRefusesMixed(t *testing.T) {
	many := func(prefix string) []analyse.Mapped {
		var m []analyse.Mapped
		for i := range 300 {
			m = append(m, analyse.Mapped{Path: fmt.Sprintf("/lib/%s%d.so", prefix, i)})
		}
		return m
	}
	for _, c := range []struct {
		name string
		mut  func(a, b *recFix)
		want []string
	}{
		{name: "two build IDs", mut: func(_, b *recFix) { b.Build = &analyse.Build{ID: "go:bbbb"} },
			want: []string{"build ID", "go:aaaa", "go:bbbb"}},
		{name: "two image digests", mut: func(_, b *recFix) { b.ImageID = digB }, want: []string{"image digest", digA, digB}},
		{name: "two owners", mut: func(_, b *recFix) { b.Owner = &analyse.Owner{Kind: "Deployment", Name: "api"} },
			want: []string{"owner", "Deployment web", "Deployment api"}},
		{name: "two containers", mut: func(_, b *recFix) { b.Container = "sidecar" }, want: []string{"container", "app", "sidecar"}},
		{name: "a mapped path with two build IDs", mut: func(_, b *recFix) { b.Mapped[1].ID = "gnu:99" },
			want: []string{"/lib/libc.so.6", "gnu:11", "gnu:99"}},
		{name: "more than 512 mapped files", mut: func(a, b *recFix) { a.Mapped, b.Mapped = many("a"), many("b") },
			want: []string{"602", "512"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			a, b, d := recCrash(recIDs[0]), recCrash(recIDs[1]), recCrash(recIDs[2])
			c.mut(&a, &b)
			e := newRecEnv(t, a, b, d)
			err := e.run(recOpts(recIDs...))
			if err == nil {
				t.Fatal("no error")
			}
			for _, w := range c.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("err = %v, want %q in it", err, w)
				}
			}
			if c.name != "more than 512 mapped files" && !strings.Contains(err.Error(), recIDs[1]) {
				t.Errorf("err = %v, want the source %s in it", err, recIDs[1])
			}
			if n := e.apiCalls(); n != 0 {
				t.Errorf("%d calls to the API server, want 0", n)
			}
		})
	}
}

// TestRecordMarksOutliers: BL4 criterion 3.
func TestRecordMarksOutliers(t *testing.T) {
	e := newRecEnv(t, proposalSources()...)
	o := recOpts(recIDs...)
	o.DryRun = true
	if err := e.run(o); err != nil {
		t.Fatal(err)
	}
	out := e.out.String()
	marks := map[string]string{"/lib/libextra.so": "in 1 of 3 sources", "/lib/lib?x.so": "in 1 of 3 sources", "/lib/libc.so.6": "", "/app": ""}
	for path, mark := range marks {
		var line string
		for l := range strings.Lines(out) {
			if strings.Contains(l, path+" ") || strings.HasSuffix(strings.TrimSpace(l), path) {
				line = l
			}
		}
		switch {
		case line == "":
			t.Errorf("no line for %s in\n%s", path, out)
		case mark != "" && !strings.Contains(line, mark):
			t.Errorf("line %q, want %q", line, mark)
		case mark == "" && strings.Contains(line, " of 3 sources"):
			t.Errorf("line %q has a mark, but the file is in every source", line)
		}
	}
	if strings.ContainsRune(out, '\x1b') {
		t.Errorf("the proposal holds an escape character:\n%q", out)
	}

	t.Run("the reason of a file with no build ID", func(t *testing.T) {
		a, b := recCrash(recIDs[0]), recCrash(recIDs[1])
		for _, s := range []*recFix{&a, &b} {
			s.Mapped = append(s.Mapped, analyse.Mapped{Path: "/lib/up.so", None: `not copied: the path has a ".." part`},
				analyse.Mapped{Path: "/lib/cc.so", None: "bad\x1b[2Jreason"})
		}
		e := newRecEnv(t, a, b)
		o := recOpts(recIDs[0], recIDs[1])
		o.DryRun = true
		if err := e.run(o); err != nil {
			t.Fatal(err)
		}
		for path, reason := range map[string]string{"/lib/up.so": `not copied: the path has a ".." part`, "/lib/cc.so": "bad?[2Jreason"} {
			found := false
			for l := range strings.Lines(e.out.String()) {
				if strings.Contains(l, path+" ") {
					found = true
					if !strings.Contains(l, reason) || strings.ContainsRune(l, '\x1b') {
						t.Errorf("line %q, want the reason %q, cleaned", l, reason)
					}
				}
			}
			if !found {
				t.Errorf("no line for %s in\n%s", path, e.out.String())
			}
		}
	})
}

// TestRecordCreates: BL4 criterion 4.
func TestRecordCreates(t *testing.T) {
	t.Run("the object", func(t *testing.T) {
		e := newRecEnv(t, recCrash(recIDs[0]), recCrash(recIDs[1]))
		o := recOpts(recIDs[0], recIDs[1])
		o.Replaces = "web-v0"
		e.exists(t, "web-v0", "Deployment", "web", "app")
		if err := e.run(o); err != nil {
			t.Fatal(err)
		}
		spec := e.created(t)
		if _, ok := spec["approval"]; ok {
			t.Errorf("the baseline has an approval: %v", spec["approval"])
		}
		if spec["recorder"] != "alice" {
			t.Errorf("spec.recorder = %v, want alice from the SelfSubjectReview", spec["recorder"])
		}
		if spec["replaces"] != "web-v0" {
			t.Errorf("spec.replaces = %v, want web-v0", spec["replaces"])
		}
		if _, ok := spec["keepReplaced"]; ok {
			t.Errorf("spec.keepReplaced is set: %v", spec["keepReplaced"])
		}
		reviewed := false
		for _, a := range e.kube.Actions() {
			reviewed = reviewed || a.GetVerb() == "create" && a.GetResource().Resource == "selfsubjectreviews"
		}
		if !reviewed {
			t.Error("no SelfSubjectReview")
		}
	})
	t.Run("--dry-run", func(t *testing.T) {
		e := newRecEnv(t, recCrash(recIDs[0]), recCrash(recIDs[1]))
		o := recOpts(recIDs[0], recIDs[1])
		o.DryRun = true
		if err := e.run(o); err != nil {
			t.Fatal(err)
		}
		for _, a := range e.dyn.Actions() {
			if a.GetVerb() == "create" {
				t.Errorf("--dry-run created %v", a.GetResource())
			}
		}
		if !strings.Contains(e.out.String(), "dry run") || !strings.Contains(e.out.String(), "/lib/libc.so.6") {
			t.Errorf("the output has no proposal and no dry run note:\n%s", e.out.String())
		}
	})
	t.Run("a refusal of the API server", func(t *testing.T) {
		const msg = `admission webhook denied: spec.sources must list at least 5 sources (baselines.recordings)`
		e := newRecEnv(t, recCrash(recIDs[0]), recCrash(recIDs[1]))
		e.dyn.PrependReactor("create", "inspectbaselines", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, errors.New(msg)
		})
		if err := e.run(recOpts(recIDs[0], recIDs[1])); err == nil || !strings.Contains(err.Error(), msg) {
			t.Errorf("err = %v, want the message of the API server", err)
		}
	})
}

// TestRecordReplaces: --replaces must name a baseline of the same workload that exists.
// The message names both baselines, and the command creates nothing. --dry-run checks it
// too (issue 162).
func TestRecordReplaces(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		kind, workload, container string // of web-v0. An empty kind: web-v0 does not exist
		want                      string // in the error. Empty: the command creates web-v1
	}{
		{"the same workload", "Deployment", "web", "app", ""},
		{"another workload", "Deployment", "api", "app",
			"--replaces web-v0 is for Deployment api, container app, but web-v1 is for Deployment web, container app"},
		{"another kind", "StatefulSet", "web", "app", "--replaces web-v0 is for StatefulSet web, container app, but web-v1 is for Deployment web"},
		{"another container", "Deployment", "web", "side\x1bcar",
			"--replaces web-v0 is for Deployment web, container side?car, but web-v1 is for Deployment web, container app"},
		{"no such baseline", "", "", "", "--replaces web-v0 does not exist in namespace shop, so web-v1 cannot replace it"},
	} {
		for _, dry := range []bool{false, true} {
			e := newRecEnv(t, recCrash(recIDs[0]), recCrash(recIDs[1]))
			if tc.kind != "" {
				e.exists(t, "web-v0", tc.kind, tc.workload, tc.container)
			}
			o := recOpts(recIDs[0], recIDs[1])
			o.Replaces, o.DryRun = "web-v0", dry
			err := e.run(o)
			creates := 0
			for _, a := range e.dyn.Actions() {
				if a.GetVerb() == "create" {
					creates++
				}
			}
			if tc.want == "" {
				if err != nil || (creates == 1) == dry {
					t.Errorf("%s, dry run %v: err %v and %d creates, want no error, and a create only without --dry-run", tc.name, dry, err, creates)
				}
				continue
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) || creates != 0 || e.out.Len() != 0 {
				t.Errorf("%s, dry run %v: err %v, %d creates, output %q; want %q, no create, and no output", tc.name, dry, err, creates, e.out.String(), tc.want)
			}
		}
	}

	// Another error of the API server shows as it is, and is not "does not exist".
	e := newRecEnv(t, recCrash(recIDs[0]), recCrash(recIDs[1]))
	e.dyn.PrependReactor("get", "inspectbaselines", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("inspectbaselines is forbidden")
	})
	o := recOpts(recIDs[0], recIDs[1])
	o.Replaces = "web-v0"
	if err := e.run(o); err == nil || !strings.Contains(err.Error(), "is forbidden") || strings.Contains(err.Error(), "does not exist") {
		t.Errorf("err = %v, want the message of the API server", err)
	}
}

func ptr[T any](v T) *T { return &v }

// TestRecordApprovalHint: the approval hint names the --context that the record used, so
// that the approval goes to the same cluster. A context name that a shell reads in
// another way is quoted (issue 140).
func TestRecordApprovalHint(t *testing.T) {
	for _, tc := range []struct{ context, want string }{
		{"kind-corectx", "  kubectl --context kind-corectx -n shop patch inspectbaseline web-v1 --type merge"},
		{"arn:aws:eks:eu-west-1:111122223333:cluster/prod", "  kubectl --context arn:aws:eks:eu-west-1:111122223333:cluster/prod -n shop patch"},
		{"it's $HOME", `  kubectl --context 'it'"'"'s $HOME' -n shop patch`},
		{"", "  kubectl -n shop patch inspectbaseline web-v1 --type merge"},
	} {
		e := newRecEnv(t, recCrash(recIDs[0]), recCrash(recIDs[1]))
		o := recOpts(recIDs[0], recIDs[1])
		o.Context = tc.context
		if err := e.run(o); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(e.out.String(), tc.want) {
			t.Errorf("context %q: want %q in:\n%s", tc.context, tc.want, e.out.String())
		}
	}
}

// TestRecordRanges: BL5 criterion 8. The proposal has ranges for threads, resident memory
// in MiB, and open files, from the lowest to the highest value of the sources. A source
// with no value gives no range for that item, and a note that names the source.
func TestRecordRanges(t *testing.T) {
	a, b, c := recCrash(recIDs[0]), recCrash(recIDs[1]), recCrash(recIDs[2])
	a.Threads, a.RSSKB, a.Files = ptr(12), ptr(int64(60<<10)), ptr(10)
	b.Threads, b.RSSKB, b.Files = ptr(40), ptr(int64(180<<10+1)), ptr(20)
	c.Threads, c.RSSKB, c.Files = ptr(30), ptr(int64(1025)), ptr(15)
	e := newRecEnv(t, a, b, c)
	if err := e.run(recOpts(recIDs...)); err != nil {
		t.Fatal(err)
	}
	r := func(min, max int64) map[string]any { return map[string]any{"min": min, "max": max} }
	want := map[string]any{"threads": r(12, 40), "rssMiB": r(2, 181), "files": r(10, 20)}
	if got := e.created(t)["expected"].(map[string]any)["ranges"]; !reflect.DeepEqual(got, want) {
		t.Errorf("ranges %v, want %v", got, want)
	}
	for _, w := range []string{"threads 12 to 40", "resident memory 2 to 181 MiB", "open files 10 to 20", "Ranges from stats results are better"} {
		if !strings.Contains(e.out.String(), w) {
			t.Errorf("the proposal does not say %q:\n%s", w, e.out.String())
		}
	}

	c.Files = nil
	e = newRecEnv(t, a, b, c)
	if err := e.run(recOpts(recIDs...)); err != nil {
		t.Fatal(err)
	}
	want = map[string]any{"threads": r(12, 40), "rssMiB": r(2, 181)}
	if got := e.created(t)["expected"].(map[string]any)["ranges"]; !reflect.DeepEqual(got, want) {
		t.Errorf("a source with no files: ranges %v, want %v", got, want)
	}
	if out := e.out.String(); !strings.Contains(out, "no range of open files") || !strings.Contains(out, recIDs[2]) {
		t.Errorf("a source with no files: no note that names %s:\n%s", recIDs[2], out)
	}
}

var liveIDs = []string{"1796731140-0c09f38d-c8b7-4181-a171-d6c586e4bae8", "1796731150-0c09f38d-c8b7-4181-a171-d6c586e4bae9"}

// statsFix is the meta.json of a stats result, as the Job writes it.
type statsFix struct {
	Namespace string         `json:"namespace"`
	Pod       string         `json:"pod"`
	Kind      string         `json:"kind"`
	Owner     *analyse.Owner `json:"owner,omitempty"`
	Container string         `json:"container,omitempty"`
	ImageID   string         `json:"imageID,omitempty"`
	Build     *analyse.Build `json:"build,omitempty"`
}

func fullStats() statsFix {
	return statsFix{Namespace: "shop", Pod: "web-7d9f8b6c4-x2xkq", Kind: "stats", Owner: &analyse.Owner{Kind: "Deployment", Name: "web"},
		Container: "app", ImageID: "docker.io/library/web@" + digA, Build: &analyse.Build{ID: "go:aaaa"}}
}

// addStats puts a stats result in S3. Each sample is threads, rss in kB, and open files.
func (e *recEnv) addStats(t *testing.T, id string, m statsFix, samples ...[3]int64) {
	t.Helper()
	var s []map[string]any
	for i, v := range samples {
		s = append(s, map[string]any{"second": i, "threads": v[0], "rssKB": v[1], "files": v[2]})
	}
	e.src.files["live/"+id+"/meta.json"] = mustJSON(t, m)
	e.src.files["live/"+id+"/stats.json"] = mustJSON(t, map[string]any{"pid": 7, "comm": "web", "reason": "the only process", "samples": s})
}

// TestRecordLive: BL6 criterion 6, and the correction of decision 2 of the review.
// corectx baseline record takes the live IDs of stats results. It reads meta.json and
// stats.json with a size limit, and each range goes from the lowest to the highest sample
// of all sources. A stats source has no mapped list. With no mapped list in any source,
// the proposal has no mapped files and a note.
func TestRecordLive(t *testing.T) {
	r := func(min, max int64) map[string]any { return map[string]any{"min": min, "max": max} }
	t.Run("a crash and two stats results", func(t *testing.T) {
		c := recCrash(recIDs[0])
		c.Threads, c.RSSKB, c.Files = ptr(12), ptr(int64(60<<10)), ptr(10)
		e := newRecEnv(t, c)
		e.addStats(t, liveIDs[0], fullStats(), [3]int64{8, 50 << 10, 9}, [3]int64{20, 100 << 10, 12})
		e.addStats(t, liveIDs[1], fullStats(), [3]int64{30, 150 << 10, 20}, [3]int64{50, 200<<10 + 1, 25}, [3]int64{25, 90 << 10, 11})
		if err := e.run(recOpts(recIDs[0], liveIDs[0], liveIDs[1])); err != nil {
			t.Fatal(err)
		}
		spec := e.created(t)
		if got, want := spec["sources"], []any{recIDs[0], liveIDs[0], liveIDs[1]}; !reflect.DeepEqual(got, want) {
			t.Errorf("sources %v, want %v", got, want)
		}
		exp := spec["expected"].(map[string]any)
		if got, want := exp["ranges"], map[string]any{"threads": r(8, 50), "rssMiB": r(50, 201), "files": r(9, 25)}; !reflect.DeepEqual(got, want) {
			t.Errorf("ranges %v, want %v", got, want)
		}
		if got := len(exp["mapped"].([]any)); got != 2 {
			t.Errorf("%d mapped files, want the 2 of the crash", got)
		}
		out := e.out.String()
		for _, no := range []string{"of 3 sources", "Ranges from stats results are better"} {
			if strings.Contains(out, no) {
				t.Errorf("the proposal says %q:\n%s", no, out)
			}
		}
		for _, id := range liveIDs {
			for _, name := range []string{"meta.json", "stats.json"} {
				if !slices.Contains(e.src.opened, "live/"+id+"/"+name) {
					t.Errorf("did not read live/%s/%s: %v", id, name, e.src.opened)
				}
			}
		}
	})
	t.Run("stats results only", func(t *testing.T) {
		e := newRecEnv(t)
		e.addStats(t, liveIDs[0], fullStats(), [3]int64{8, 50 << 10, 9})
		e.addStats(t, liveIDs[1], fullStats(), [3]int64{30, 150 << 10, 20})
		if err := e.run(recOpts(liveIDs...)); err != nil {
			t.Fatal(err)
		}
		exp := e.created(t)["expected"].(map[string]any)
		if m, ok := exp["mapped"]; ok {
			t.Errorf("mapped %v, want none", m)
		}
		if got, want := exp["ranges"], map[string]any{"threads": r(8, 30), "rssMiB": r(50, 150), "files": r(9, 20)}; !reflect.DeepEqual(got, want) {
			t.Errorf("ranges %v, want %v", got, want)
		}
		if b, _ := exp["build"].(map[string]any); b["id"] != "go:aaaa" {
			t.Errorf("build %v, want go:aaaa", exp["build"])
		}
		if out := e.out.String(); !strings.Contains(out, "NOTE     no source has a mapped list, so the baseline has no mapped files") {
			t.Errorf("no note on the mapped files:\n%s", out)
		}
	})
	// A source with no value for an item gives no range for it, and a note that names the
	// source, as for a crash with no value.
	t.Run("a stats result with no samples", func(t *testing.T) {
		c := recCrash(recIDs[0])
		c.Threads, c.RSSKB, c.Files = ptr(12), ptr(int64(60<<10)), ptr(10)
		e := newRecEnv(t, c)
		e.addStats(t, liveIDs[0], fullStats(), [3]int64{8, 50 << 10, 9})
		e.addStats(t, liveIDs[1], fullStats())
		if err := e.run(recOpts(recIDs[0], liveIDs[0], liveIDs[1])); err != nil {
			t.Fatal(err)
		}
		if got, ok := e.created(t)["expected"].(map[string]any)["ranges"]; ok {
			t.Errorf("ranges %v, want none", got)
		}
		for _, what := range []string{"threads", "resident memory", "open files"} {
			if want := "no range of " + what + ": no value in " + liveIDs[1]; !strings.Contains(e.out.String(), want) {
				t.Errorf("no note %q:\n%s", want, e.out.String())
			}
		}
	})
	for _, c := range []struct {
		name string
		mut  func(*recEnv, *statsFix)
		want []string
	}{
		{"a namespace that differs", func(_ *recEnv, m *statsFix) { m.Namespace = "web" }, []string{"namespace", "web"}},
		{"a stats result without full", func(_ *recEnv, m *statsFix) { m.Build = &analyse.Build{None: "stats reads no executable"} },
			[]string{"no build ID"}},
		{"another build ID", func(_ *recEnv, m *statsFix) { m.Build = &analyse.Build{ID: "go:bbbb"} }, []string{"build ID", "go:bbbb"}},
		{"a ping result", func(_ *recEnv, m *statsFix) { m.Kind = "ping" }, []string{"ping"}},
		{"a stats.json over the size limit", func(e *recEnv, _ *statsFix) {
			e.src.files["live/"+liveIDs[1]+"/stats.json"] = append(append([]byte(`{"samples":[]`), bytes.Repeat([]byte(" "), 2<<20)...), '}')
		}, []string{"stats.json is over"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newRecEnv(t, recCrash(recIDs[0]))
			m := fullStats()
			e.addStats(t, liveIDs[0], fullStats(), [3]int64{8, 50 << 10, 9})
			e.addStats(t, liveIDs[1], m, [3]int64{8, 50 << 10, 9})
			c.mut(e, &m)
			if c.name != "a stats.json over the size limit" {
				e.src.files["live/"+liveIDs[1]+"/meta.json"] = mustJSON(t, m)
			}
			err := e.run(recOpts(recIDs[0], liveIDs[0], liveIDs[1]))
			if err == nil {
				t.Fatal("no error")
			}
			for _, w := range append(c.want, liveIDs[1]) {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("err = %v, want %q in it", err, w)
				}
			}
			if n := e.apiCalls(); n != 0 {
				t.Errorf("%d calls to the API server, want 0", n)
			}
		})
	}
}

var stacksIDs = []string{"1796731160-0c09f38d-c8b7-4181-a171-d6c586e4bae8", "1796731170-0c09f38d-c8b7-4181-a171-d6c586e4bae9"}

// stacksFix is the meta.json of a stacks or a core result, as the Job writes it.
type stacksFix struct {
	statsFix
	Mapped     []analyse.Mapped    `json:"mapped,omitempty"`
	MappedMore int                 `json:"mapped_more,omitempty"`
	ExecMemory *analyse.ExecMemory `json:"exec_memory,omitempty"`
}

// liveStacks is a stacks result of the build of fullStats, with the mapped files of
// baseCrash, one more library, and one region with no file.
func liveStacks(kind string) stacksFix {
	m := stacksFix{statsFix: fullStats(), Mapped: baseCrash().Mapped, ExecMemory: &analyse.ExecMemory{NoFile: 1}}
	m.Kind = kind
	m.Mapped = append(slices.Clone(m.Mapped), analyse.Mapped{Path: "/lib/libssl.so.3", ID: "gnu:22"})
	return m
}

func (e *recEnv) addLive(t *testing.T, id string, m stacksFix) {
	t.Helper()
	e.src.files["live/"+id+"/meta.json"] = mustJSON(t, m)
}

// TestRecordLiveStacks: BL6 criterion 6, second PR. corectx baseline record takes the
// live IDs of stacks and core results. They give mapped files and executable memory, a
// stats result gives ranges, and a crash gives both. All sources have the same build. A
// ping result is refused. A profile result is a source (BL8).
func TestRecordLiveStacks(t *testing.T) {
	r := func(min, max int64) map[string]any { return map[string]any{"min": min, "max": max} }
	t.Run("two stats results and a stacks result", func(t *testing.T) {
		e := newRecEnv(t)
		e.addStats(t, liveIDs[0], fullStats(), [3]int64{8, 50 << 10, 9})
		e.addStats(t, liveIDs[1], fullStats(), [3]int64{30, 150 << 10, 20})
		e.addLive(t, stacksIDs[0], liveStacks("stacks"))
		if err := e.run(recOpts(liveIDs[0], liveIDs[1], stacksIDs[0])); err != nil {
			t.Fatal(err)
		}
		exp := e.created(t)["expected"].(map[string]any)
		if got, want := exp["ranges"], map[string]any{"threads": r(8, 30), "rssMiB": r(50, 150), "files": r(9, 20)}; !reflect.DeepEqual(got, want) {
			t.Errorf("ranges %v, want %v from the stats results", got, want)
		}
		if got := len(exp["mapped"].([]any)); got != 3 {
			t.Errorf("%d mapped files, want the 3 of the stacks result", got)
		}
		if got, want := exp["execMemory"], map[string]any{"noFile": r(1, 1), "deleted": r(0, 0), "memfd": r(0, 0)}; !reflect.DeepEqual(got, want) {
			t.Errorf("execMemory %v, want %v from the stacks result", got, want)
		}
		out := e.out.String()
		for _, no := range []string{"no value in", "no source has", "of 1 sources", "Ranges from stats results are better"} {
			if strings.Contains(out, no) {
				t.Errorf("the proposal says %q:\n%s", no, out)
			}
		}
		if slices.Contains(e.src.opened, "live/"+stacksIDs[0]+"/stats.json") {
			t.Errorf("read stats.json of a stacks result: %v", e.src.opened)
		}
	})
	t.Run("a crash and a core result", func(t *testing.T) {
		c := recCrash(recIDs[0])
		c.Threads, c.RSSKB, c.Files = ptr(12), ptr(int64(60<<10)), ptr(10)
		e := newRecEnv(t, c)
		e.addLive(t, stacksIDs[0], liveStacks("core"))
		if err := e.run(recOpts(recIDs[0], stacksIDs[0])); err != nil {
			t.Fatal(err)
		}
		exp := e.created(t)["expected"].(map[string]any)
		if got, want := exp["ranges"], map[string]any{"threads": r(12, 12), "rssMiB": r(60, 60), "files": r(10, 10)}; !reflect.DeepEqual(got, want) {
			t.Errorf("ranges %v, want %v from the crash", got, want)
		}
		if got, want := exp["execMemory"], map[string]any{"noFile": r(0, 1), "deleted": r(0, 0), "memfd": r(0, 0)}; !reflect.DeepEqual(got, want) {
			t.Errorf("execMemory %v, want %v", got, want)
		}
		if out := e.out.String(); !strings.Contains(out, "/lib/libssl.so.3  gnu:22  in 1 of 2 sources with a mapped list") {
			t.Errorf("no mark on the library of the core result only:\n%s", out)
		}
	})
	t.Run("stacks results only", func(t *testing.T) {
		e := newRecEnv(t)
		e.addLive(t, stacksIDs[0], liveStacks("stacks"))
		e.addLive(t, stacksIDs[1], liveStacks("stacks"))
		if err := e.run(recOpts(stacksIDs...)); err != nil {
			t.Fatal(err)
		}
		if got, ok := e.created(t)["expected"].(map[string]any)["ranges"]; ok {
			t.Errorf("ranges %v, want none", got)
		}
		if out := e.out.String(); !strings.Contains(out, "NOTE     no range of threads, resident memory, or open files: stacks and core results have none") {
			t.Errorf("no note on the ranges:\n%s", out)
		}
	})
	for _, c := range []struct {
		name string
		mut  func(*stacksFix)
		want []string
	}{
		{"another build ID", func(m *stacksFix) { m.Build = &analyse.Build{ID: "go:bbbb"} }, []string{"build ID", "go:bbbb"}},
		{"no build ID", func(m *stacksFix) { m.Build = &analyse.Build{None: "no copy of the executable"} }, []string{"no build ID"}},
		{"no mapped list", func(m *stacksFix) { m.Mapped = nil }, []string{"no mapped list"}},
		{"no count of executable memory", func(m *stacksFix) { m.ExecMemory = nil }, []string{"no count of executable memory"}},
		{"a ping result", func(m *stacksFix) { m.Kind = "ping" }, []string{"is a ping result"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newRecEnv(t)
			e.addStats(t, liveIDs[0], fullStats(), [3]int64{8, 50 << 10, 9})
			m := liveStacks("stacks")
			c.mut(&m)
			e.addLive(t, stacksIDs[0], m)
			err := e.run(recOpts(liveIDs[0], stacksIDs[0]))
			if err == nil {
				t.Fatal("no error")
			}
			for _, w := range append(c.want, stacksIDs[0]) {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("err = %v, want %q in it", err, w)
				}
			}
			if n := e.apiCalls(); n != 0 {
				t.Errorf("%d calls to the API server, want 0", n)
			}
		})
	}
}

// TestRecordMappedCut: the proposal names each source whose mapped list stops at 512
// files, with the count of the other files. The record still creates the baseline. A
// source with a whole list gets no note (issue 158).
func TestRecordMappedCut(t *testing.T) {
	list := []analyse.Mapped{{Path: "/app", Exe: true, ID: "go:aaaa"}}
	for i := len(list); i < analyse.MaxMapped; i++ {
		list = append(list, analyse.Mapped{Path: fmt.Sprintf("/lib/lib%d.so", i)})
	}
	for _, c := range []struct {
		name                string
		crash, stacks, core int // mapped_more of each source
		want                string
	}{
		{name: "a crash", crash: 90, want: recIDs[0] + " (90 files not listed)"},
		{name: "a stacks result", stacks: 1, want: stacksIDs[0] + " (1 file not listed)"},
		{name: "a core result", core: 7, want: stacksIDs[1] + " (7 files not listed)"},
		{name: "two sources", crash: 90, core: 7, want: recIDs[0] + " (90 files not listed), " + stacksIDs[1] + " (7 files not listed)"},
		{name: "no source"},
	} {
		t.Run(c.name, func(t *testing.T) {
			crash, stacks, core := recCrash(recIDs[0]), liveStacks("stacks"), liveStacks("core")
			crash.Mapped, crash.MappedMore = list, c.crash
			stacks.Mapped, stacks.MappedMore = list, c.stacks
			core.Mapped, core.MappedMore = list, c.core
			e := newRecEnv(t, crash)
			e.addLive(t, stacksIDs[0], stacks)
			e.addLive(t, stacksIDs[1], core)
			if err := e.run(recOpts(recIDs[0], stacksIDs[0], stacksIDs[1])); err != nil {
				t.Fatal(err)
			}
			if got := len(e.created(t)["expected"].(map[string]any)["mapped"].([]any)); got != analyse.MaxMapped {
				t.Errorf("%d mapped files, want %d", got, analyse.MaxMapped)
			}
			var got []string
			for l := range strings.Lines(e.out.String()) {
				if strings.Contains(l, "mapped list") {
					got = append(got, l)
				}
			}
			var want []string
			if c.want != "" {
				want = []string{"NOTE     the mapped list is cut in " + c.want + ". The baseline holds only the first 512 files of each cut list, " +
					"so a comparison can show another file of the process as new\n"}
			}
			if !slices.Equal(got, want) {
				t.Errorf("notes on the mapped list %q, want %q", got, want)
			}
		})
	}
}

// TestRecordHotFunctions: the proposal is the union of hot function names, and the union
// of thread roles with a count range. A source with no list gives no list, and a note
// names the source.
func TestRecordHotFunctions(t *testing.T) {
	profile := func(e *recEnv, id string, hot []string) {
		t.Helper()
		m := map[string]any{
			"namespace": "shop", "kind": "profile", "container": "app",
			"owner":   map[string]any{"kind": "Deployment", "name": "web"},
			"imageID": "docker.io/library/web@" + digA, "build": map[string]any{"id": "go:aaaa"},
			"samples": MinProfileSamples,
		}
		if hot != nil {
			m["hot_functions"] = hot
		}
		e.src.files["live/"+id+"/meta.json"] = mustJSON(t, m)
	}
	ids := []string{"1796731180-0c09f38d-c8b7-4181-a171-d6c586e4bae8", "1796731181-0c09f38d-c8b7-4181-a171-d6c586e4bae9"}
	t.Run("union", func(t *testing.T) {
		e := newRecEnv(t)
		profile(e, ids[0], []string{"hot_inner", "hot_loop"})
		profile(e, ids[1], []string{"hot_inner", "main"})
		if err := e.run(recOpts(ids...)); err != nil {
			t.Fatal(err)
		}
		got := e.created(t)["expected"].(map[string]any)["hotFunctions"]
		if !reflect.DeepEqual(got, []any{"hot_inner", "hot_loop", "main"}) {
			t.Errorf("hotFunctions %v, want the union", got)
		}
	})
	t.Run("no list", func(t *testing.T) {
		e := newRecEnv(t)
		profile(e, ids[0], []string{"hot_inner"})
		profile(e, ids[1], nil)
		if err := e.run(recOpts(ids...)); err != nil {
			t.Fatal(err)
		}
		if _, ok := e.created(t)["expected"].(map[string]any)["hotFunctions"]; ok {
			t.Errorf("a source with no list still set hotFunctions")
		}
		if out := e.out.String(); !strings.Contains(out, ids[1]) || !strings.Contains(out, "hot function") {
			t.Errorf("no note that names %s:\n%s", ids[1], out)
		}
	})
	t.Run("too few samples", func(t *testing.T) {
		e := newRecEnv(t)
		profile(e, ids[0], []string{"hot_inner"})
		key := "live/" + ids[0] + "/meta.json"
		var m map[string]any
		if err := json.Unmarshal(e.src.files[key], &m); err != nil {
			t.Fatal(err)
		}
		m["samples"] = MinProfileSamples - 1
		e.src.files[key] = mustJSON(t, m)
		err := e.run(recOpts(ids[0]))
		want := fmt.Sprintf("is a profile with %d samples. A baseline needs a profile with at least %d samples", MinProfileSamples-1, MinProfileSamples)
		if err == nil || !strings.Contains(err.Error(), ids[0]) || !strings.Contains(err.Error(), want) {
			t.Errorf("error %v, want one that names %s and says %q", err, ids[0], want)
		}
	})
	// The schema allows 10 hot functions. The union of these two sources has 12.
	t.Run("cap", func(t *testing.T) {
		e := newRecEnv(t)
		profile(e, ids[0], []string{"n0", "n1", "n2", "n3", "n4", "n5", "n6", "n7", "n8", "n9"})
		profile(e, ids[1], []string{"x0", "n9", "x1", "n8"})
		if err := e.run(recOpts(ids...)); err != nil {
			t.Fatal(err)
		}
		// n9 and n8 are in both sources, so they come first, in the order seen.
		want := []any{"n8", "n9", "n0", "n1", "n2", "n3", "n4", "n5", "n6", "n7"}
		got := e.created(t)["expected"].(map[string]any)["hotFunctions"]
		if !reflect.DeepEqual(got, want) {
			t.Errorf("hotFunctions %v, want %v", got, want)
		}
		if note := "the union has 12 hot functions, so the baseline keeps 10"; !strings.Contains(e.out.String(), note) {
			t.Errorf("no note %q:\n%s", note, e.out.String())
		}
	})

	role := func(e *recEnv, id string, n int) {
		t.Helper()
		c := recCrash(id)
		raw := mustJSON(t, c)
		var m map[string]any
		json.Unmarshal(raw, &m)
		m["thread_roles"] = []any{map[string]any{"role": "running", "stack": "main → work", "count": n, "app": true}}
		e.src.files[id] = mustJSON(t, m)
	}
	t.Run("thread roles", func(t *testing.T) {
		e := newRecEnv(t)
		role(e, recIDs[0], 2)
		role(e, recIDs[1], 5)
		if err := e.run(recOpts(recIDs[0], recIDs[1])); err != nil {
			t.Fatal(err)
		}
		want := []any{map[string]any{"role": "running", "stack": "main → work", "count": map[string]any{"min": int64(2), "max": int64(5)}}}
		if got := e.created(t)["expected"].(map[string]any)["threadRoles"]; !reflect.DeepEqual(got, want) {
			t.Errorf("threadRoles %v, want %v", got, want)
		}
	})
}

// TestRecordRoleRules: the recorder leaves out a crashing stack, caps the union, and keeps
// a C++ name and a Go name. Those names do not use the environment-name pattern.
func TestRecordRoleRules(t *testing.T) {
	put := func(e *recEnv, id string, roles []any) {
		t.Helper()
		c := recCrash(id)
		raw := mustJSON(t, c)
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		m["thread_roles"] = roles
		e.src.files[id] = mustJSON(t, m)
	}
	t.Run("crashing left out", func(t *testing.T) {
		e := newRecEnv(t)
		put(e, recIDs[0], []any{
			map[string]any{"role": "running", "stack": "main → work", "count": 2, "app": true},
			map[string]any{"role": "crashing", "stack": "main → boom", "count": 1, "app": true},
		})
		put(e, recIDs[1], []any{
			map[string]any{"role": "running", "stack": "main → work", "count": 2, "app": true},
		})
		if err := e.run(recOpts(recIDs[0], recIDs[1])); err != nil {
			t.Fatal(err)
		}
		if out := e.out.String() + fmt.Sprint(e.created(t)); strings.Contains(out, "boom") {
			t.Errorf("the recorder kept the crashing stack:\n%s", e.out.String())
		}
	})
	t.Run("cap", func(t *testing.T) {
		e := newRecEnv(t)
		roles := make([]any, MaxThreadRoles+1)
		for i := range roles {
			roles[i] = map[string]any{"role": "running", "stack": fmt.Sprintf("main → work%d", i), "count": 1, "app": true}
		}
		put(e, recIDs[0], roles)
		if err := e.run(recOpts(recIDs[0])); err != nil {
			t.Fatal(err)
		}
		got, _ := e.created(t)["expected"].(map[string]any)["threadRoles"].([]any)
		if len(got) != MaxThreadRoles || !strings.Contains(e.out.String(), fmt.Sprint(MaxThreadRoles)) {
			t.Errorf("%d stacks, want %d, and the note must name the cap:\n%s", len(got), MaxThreadRoles, e.out.String())
		}
	})
	t.Run("c++ and go names", func(t *testing.T) {
		const id = "1796731183-0c09f38d-c8b7-4181-a171-d6c586e4bae8"
		e := newRecEnv(t)
		e.src.files["live/"+id+"/meta.json"] = mustJSON(t, map[string]any{
			"namespace": "shop", "kind": "profile", "container": "app",
			"owner":   map[string]any{"kind": "Deployment", "name": "web"},
			"imageID": "docker.io/library/web@" + digA, "build": map[string]any{"id": "go:aaaa"},
			"samples":       MinProfileSamples,
			"hot_functions": []string{"std::vector<int>::push_back", "main.Serve"},
		})
		if err := e.run(recOpts(id)); err != nil {
			t.Fatal(err)
		}
		got := fmt.Sprint(e.created(t)["expected"].(map[string]any)["hotFunctions"])
		for _, name := range []string{"std::vector<int>::push_back", "main.Serve"} {
			if !strings.Contains(got, name) {
				t.Errorf("the proposal dropped %s: %s", name, got)
			}
		}
	})
}

// TestRecordDropsBadName: a name from meta.json that fails the name pattern is not
// stored and not shown. The fixture name holds the fake secret.
func TestRecordDropsBadName(t *testing.T) {
	a := recCrash(recIDs[0])
	a.Names = &analyse.ProcNames{Env: []string{"PATH", "AKIAIOSFODNN7EXAMPLE="}, Args: []string{"--port"}}
	b := recCrash(recIDs[1])
	b.Names = &analyse.ProcNames{Env: []string{"PATH"}, Args: []string{"--port"}}
	e := newRecEnv(t, a, b)
	if err := e.run(recOpts(recIDs[0], recIDs[1])); err != nil {
		t.Fatal(err)
	}
	out := e.out.String() + fmt.Sprint(e.created(t))
	if strings.Contains(out, "AKIAIOSFODNN7EXAMPLE") {
		t.Errorf("the recorder stored or showed the fake secret:\n%s", out)
	}
}

// TestRecordNames: the proposal is the union of names. A name that is not in every
// source has a mark. A source with no names gives no list for that kind, and a note
// names the source.
func TestRecordNames(t *testing.T) {
	a := recCrash(recIDs[0])
	a.Names = &analyse.ProcNames{Env: []string{"PATH", "FEATURE_X"}, Args: []string{"--port"}}
	b := recCrash(recIDs[1])
	b.Names = &analyse.ProcNames{Env: []string{"PATH"}, Args: []string{"--port", "--db-url"}}
	e := newRecEnv(t, a, b)
	if err := e.run(recOpts(recIDs[0], recIDs[1])); err != nil {
		t.Fatal(err)
	}
	out := e.out.String()
	for _, want := range []string{"FEATURE_X", "in 1 of 2", "--db-url"} {
		if !strings.Contains(out, want) {
			t.Errorf("proposal has no %q:\n%s", want, out)
		}
	}
	if e.created(t)["expected"].(map[string]any)["names"] == nil {
		t.Fatalf("the object has no names:\n%s", out)
	}
	c := recCrash(recIDs[2])
	e = newRecEnv(t, a, c)
	if err := e.run(recOpts(recIDs[0], recIDs[2])); err != nil {
		t.Fatal(err)
	}
	out = e.out.String()
	if !strings.Contains(out, recIDs[2]) || !strings.Contains(out, "no env names") {
		t.Errorf("a source with no names: want a note that names %s:\n%s", recIDs[2], out)
	}
	if got := e.created(t)["expected"].(map[string]any)["names"]; got != nil {
		t.Errorf("names %v, want no list when a source has none", got)
	}
}
