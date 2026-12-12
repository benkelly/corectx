package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"strings"
	"testing"
)

func strictOut(t *testing.T, in string) string {
	t.Helper()
	return defaultRedactor.Strict(in)
}

func TestRedactStrict(t *testing.T) {
	for _, f := range []string{"testdata/gdb-values.txt", "testdata/dlv-values.txt"} {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		out := strictOut(t, string(b))
		for _, s := range append(fakeSecrets, `"bob"`, "postgres") {
			if strings.Contains(out, s) {
				t.Errorf("%s: strict mode shows %q:\n%s", f, s, out)
			}
		}
		t.Logf("%s:\n%s", f, out)
	}
	for _, tt := range []struct{ in, want string }{
		{`port = 5432`, `port = 5432`},
		{`ok = true`, `ok = true`},
		{`ratio = -1.5`, `ratio = -1.5`},
		{`c = 0xffffd182c540`, `c = 0xffffd182c540`},
		{`f = 0xaaaabb7900a0 <the_fill>`, `f = 0xaaaabb7900a0 <the_fill>`},
		{`p = *int nil`, `p = *int nil`},
		{`c = (*main.Conn)(0x634db2ddada0)`, `c = (*main.Conn)(0x634db2ddada0)`},
		{`user = 0xaaaab4c40920 "bob"`, `user = 0xaaaab4c40920 <string, 3 bytes>`},
		{`name = "bob"`, `name = <string, 3 bytes>`},
		{`s = "abc"...`, `s = <string, more than 3 bytes>`},
		{`s = "abc"...+100 more`, `s = <string, 103 bytes>`},
		{`password = "hunter2"...`, `password = <string, more than 7 bytes>`},
		{`password = "hunter2"...+3 more`, `password = <string, 10 bytes>`},
		{`c = {user = 0x1 "bob", port = 5432}`, `c = {user = 0x1 <string, 3 bytes>, port = 5432}`},
		{`ret = <optimized out>`, `ret = <optimized out>`},
		{`No locals.`, `No locals.`},
	} {
		if out := strictOut(t, tt.in); out != tt.want {
			t.Errorf("Strict(%s) = %s; want %s", tt.in, out, tt.want)
		}
	}
}

func TestRedactStrictArrays(t *testing.T) {
	for _, tt := range []struct{ in, want string }{
		{`key = []uint8 len: 7, cap: 7, [104,117,110,116,101,114,50]`, `key = []uint8 <array, 7 items>`},
		{`buf = "Authorization: Bearer abc123def456", '\000' <repeats 29 times>`, `buf = <string, 63 bytes>`},
		{`a = {1, 2, 3}`, `a = <array, 3 items>`},
		{"t = []string len: 2, cap: 2, [\n\t\"abc123def456\",\n\t\"hunter2\",\n]", `t = []string <array, 2 items>`},
		{`m = map[string]string ["password": "hunter2", "user": "bob"]`, `m = <map, 2 items>`},
	} {
		if out := strictOut(t, tt.in); out != tt.want {
			t.Errorf("Strict(%s) = %s; want %s", tt.in, out, tt.want)
		}
	}
}

// TestRedactStrictUnknown: strict mode fails closed on a form it has never seen.
func TestRedactStrictUnknown(t *testing.T) {
	for _, in := range []string{
		`x = @0x1: some new form "hunter2"`,
		`hunter2`,
		`weird: "hunter2"`,
		`v = 0x1 (( "hunter2"`,
		`s = "hunter2"...+100`,
		`s = "hunter2" ...`,
		`s = "hunter2"... junk`,
	} {
		if out := strictOut(t, in); strings.Contains(out, "hunter2") || !strings.Contains(out, "<value not shown>") {
			t.Errorf("Strict(%s) = %s; want <value not shown>", in, out)
		}
	}
}

// TestLiveValuesStrict: a live result always uses strict mode.
func TestLiveValuesStrict(t *testing.T) {
	h := &handlers{strict: false}
	if !h.strictFor(liveID) || h.strictFor("1796653023-10255") {
		t.Errorf("strictFor: want true for a live ID, false for a crash ID")
	}
	h.strict = true
	if !h.strictFor("1796653023-10255") {
		t.Error("strictFor: want true for a crash ID with redaction.strict")
	}
}

// okStore downloads nothing: the tests replace the debugger.
type okStore struct{ dirStore }

func (okStore) Fetch(_ context.Context, _, dir string) error {
	return os.WriteFile(dir+"/core", nil, 0o644)
}

func valuesServer(t *testing.T, strict bool, logs *bytes.Buffer) func(tool string) string {
	root := t.TempDir()
	writeCrash(t, root, "1796653023-10255", "demo", uafCrash("apply_fill"))
	gdb, _ := os.ReadFile("testdata/gdb-values.txt")
	o := Options{Strict: strict, Events: slog.New(slog.NewJSONHandler(logs, nil)),
		frameVars: func(context.Context, string, string, string, string, int, string) (string, error) {
			return string(gdb), nil
		}}
	cs := connect(t, NewServer(okStore{dirStore(root)}, t.TempDir(), o))
	return func(tool string) string {
		got, _ := call(t, cs, tool, map[string]any{"id": "1796653023-10255", "thread": "1", "frame": 0})
		return got
	}
}

func TestServerStrict(t *testing.T) {
	var logs bytes.Buffer
	got := valuesServer(t, true, &logs)("get_locals")
	if strings.Contains(got, `"bob"`) || !strings.Contains(got, "<string,") {
		t.Errorf("get_locals with Options.Strict:\n%s", got)
	}
}

func TestValuesReadEvent(t *testing.T) {
	var logs bytes.Buffer
	valuesServer(t, false, &logs)("get_locals")
	var ev map[string]any
	for line := range strings.Lines(logs.String()) {
		var m map[string]any
		if json.Unmarshal([]byte(line), &m) == nil && m["msg"] == "values read" {
			ev = m
		}
	}
	if ev == nil {
		t.Fatalf("no values read event:\n%s", logs.String())
	}
	for k, v := range map[string]any{"id": "1796653023-10255", "thread": "1", "frame": float64(0), "what": "locals", "values": float64(6)} {
		if ev[k] != v {
			t.Errorf("event %s = %v, want %v", k, ev[k], v)
		}
	}
	red, _ := ev["redactions"].(map[string]any)
	if red["name"] == nil || red["url"] == nil || red["jwt"] == nil || red["card"] == nil {
		t.Errorf("redactions %v; want counts for name, url, jwt, and card", ev["redactions"])
	}
	for _, s := range append(fakeSecrets, "bob") {
		if strings.Contains(logs.String(), s) {
			t.Errorf("the event holds %q:\n%s", s, logs.String())
		}
	}
}

// TestStrictNeverShowsMore: strict mode never shows a value that normal mode hides.
func TestStrictNeverShowsMore(t *testing.T) {
	r, err := NewRedactor(`["employee_ref"]`, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct{ in, want string }{
		{`otp_secret = 918273`, `otp_secret = <redacted>`},
		{`main.Login {Token: 99887766, Port: 5432}`, `main.Login {Token: <redacted>, Port: 5432}`},
		{`seed_key = 0xdeadbeefcafe`, `seed_key = <redacted>`},
		{`card = 4111111111111111`, `card = <redacted>`},
		{`n = 4111111111111112`, `n = 4111111111111112`}, // fails the Luhn check
		{`employee_ref = 42`, `employee_ref = <redacted>`},
		{`password = 0x1 "hunter2"`, `password = <string, 7 bytes>`},
		{`c = {pass = 0xaaaa <x>, port = 5432}`, `c = {pass = <redacted>, port = 5432}`},
		{`secret = {a = 1, b = 2}`, `secret = <redacted>`},
		{`main.X {Secret: main.Pair {Hi: 12345, Lo: 67890}, Port: 1}`, `main.X {Secret: <redacted>, Port: 1}`},
	} {
		if out := r.Strict(tt.in); out != tt.want {
			t.Errorf("Strict(%s) = %s; want %s", tt.in, out, tt.want)
		}
	}
}

// TestValuesReadEventOnError: a failed read ran the debugger too, so it is recorded,
// with no text.
func TestValuesReadEventOnError(t *testing.T) {
	root := t.TempDir()
	writeCrash(t, root, "1796653023-10255", "demo", uafCrash("apply_fill"))
	var logs bytes.Buffer
	cs := connect(t, NewServer(errStore{dirStore(root)}, t.TempDir(), Options{Events: slog.New(slog.NewJSONHandler(&logs, nil))}))
	call(t, cs, "get_locals", map[string]any{"id": "1796653023-10255", "thread": "1", "frame": 0})
	if !strings.Contains(logs.String(), `"msg":"values read"`) || !strings.Contains(logs.String(), `"error":true`) || strings.Contains(logs.String(), "hunter2") {
		t.Errorf("want one values read event with error true and no value:\n%s", logs.String())
	}
}

// TestStrictPaths: strict mode keeps the old rule for long runs. Its output shows only the
// size of a path, and its errors redact the path, as before.
func TestStrictPaths(t *testing.T) {
	const path = "/var/lib/myapp/data/cache/segments/000123"
	if out := strictOut(t, `path = 0x1 "`+path+`"`); out != `path = 0x1 <string, 41 bytes>` {
		t.Errorf("Strict: %s", out)
	}
	for _, strict := range []bool{false, true} {
		root := t.TempDir()
		writeCrash(t, root, "1796653023-10255", "demo", uafCrash("apply_fill"))
		o := Options{Strict: strict, frameVars: func(context.Context, string, string, string, string, int, string) (string, error) {
			return "", errors.New(`gdb: exit status 1: path = 0x1 "` + path + `"`)
		}}
		cs := connect(t, NewServer(okStore{dirStore(root)}, t.TempDir(), o))
		got, isErr := call(t, cs, "get_locals", map[string]any{"id": "1796653023-10255", "thread": "1", "frame": 0})
		if !isErr || strings.Contains(got, path) != !strict {
			t.Errorf("strict %t: isError %t, %q; want the path shown only in normal mode", strict, isErr, got)
		}
	}
}
