package mcpserver

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
)

// fakeSecrets are the fake secrets of testdata/secrets. None may pass redaction.
var fakeSecrets = []string{"hunter2", "s3cr3t", "abc123def456", "eyJhbGci", "4111 1111 1111 1111", "AKIAIOSFODNN7EXAMPLE",
	"104,117,110,116,101,114,50"} // "hunter2" as dlv prints a []byte

func noSecret(t *testing.T, name, out string) {
	t.Helper()
	for _, s := range fakeSecrets {
		if strings.Contains(out, s) {
			t.Errorf("%s: %q passed redaction:\n%s", name, s, out)
		}
	}
}

func keeps(t *testing.T, name, out string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(out, w) {
			t.Errorf("%s: want %q kept:\n%s", name, w, out)
		}
	}
}

// TestRedactLeaks: the real gdb 16 and dlv 1.27.2 output of testdata/secrets.
func TestRedactLeaks(t *testing.T) {
	for _, f := range []string{"testdata/gdb-values.txt", "testdata/dlv-values.txt"} {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		out := redact(string(b))
		noSecret(t, f, out)
		keeps(t, f, out, `"bob"`, "postgres://bob:<redacted>@db:5432/app")
	}
	b, _ := os.ReadFile("testdata/dlv-values.txt")
	keeps(t, "dlv slices", redact(string(b)), "SecretKey: <redacted>,", "Tokens: <redacted>,", "Port: 5432,", "DSN: ")
}

// TestRedactDlvSlices: dlv prints the length and the capacity of a slice before its data,
// with commas.
func TestRedactDlvSlices(t *testing.T) {
	out := redact(`main.Login {Password: []uint8 len: 7, cap: 8, [104,117,110,116,101,114,50], Port: 5}`)
	noSecret(t, "[]byte", out)
	keeps(t, "[]byte", out, "Password: <redacted>, Port: 5}")
	out = redact("tokens = []string len: 2, cap: 2, [\n\t\"abc123def456\",\n\t\"hunter2\",\n]\nn = 1")
	noSecret(t, "[]string", out)
	keeps(t, "[]string", out, "tokens = <redacted>\nn = 1")
}

func TestRedactShapes(t *testing.T) {
	for _, tt := range []struct{ in, gone, kept string }{
		{`u = "postgres://bob:s3cr3t@db/app"`, "s3cr3t", "postgres://bob:<redacted>@db/app"},
		{`u = "https://db.example:5432/app"`, "", "https://db.example:5432/app"},
		{`u = 0x1 "redis://:hunter2@cache:6379/0"`, "hunter2", "redis://:<redacted>@cache:6379/0"},
		{`u = "postgres://bob:ss@w0rd@db/app"`, "w0rd", "postgres://bob:<redacted>@db/app"},
		{`h = "Bearer abc.def-1"`, "abc.def-1", "Bearer <redacted>"},
		{`j = "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxIn0.c2lnbmF0dXJl"`, "eyJhbGci", "<redacted>"},
		{`j = "eyJhbGci only"`, "", "eyJhbGci only"},
		{`k = "AKIAIOSFODNN7EXAMPLE"`, "AKIAIOSFODNN7EXAMPLE", "<redacted>"},
		{`k = "ASIAIOSFODNN7EXAMPL1"`, "ASIAIOSFODNN7EXAMPL1", "<redacted>"},
		{`k = "AKIA1234"`, "", "AKIA1234"},
		{`p = "-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEA\n"`, "MIIEowIBAAKCAQEA", "<redacted>"},
		{`n = "card 4111 1111 1111 1111"`, "4111 1111 1111 1111", "card <redacted>"},
		{`n = "card 4111-1111-1111-1111"`, "4111-1111-1111-1111", "card <redacted>"},
		{`n = "id 4111 1111 1111 1112"`, "", "4111 1111 1111 1112"}, // fails the Luhn check
		{`t = "` + strings.Repeat("a1", 16) + `"`, strings.Repeat("a1", 16), "<redacted>"},
	} {
		out := redact(tt.in)
		if (tt.gone != "" && strings.Contains(out, tt.gone)) || !strings.Contains(out, tt.kept) {
			t.Errorf("redact(%s) = %s; want %q gone and %q kept", tt.in, out, tt.gone, tt.kept)
		}
	}
}

func TestRedactStructFields(t *testing.T) {
	in := `c = {cred = {user = 0xaaaab4c40920 "bob", password = 0xaaaab4c40928 "hunter2", port = 5432}, dsn = 0x1 "x"}`
	out := redact(in)
	noSecret(t, "gdb struct", out)
	keeps(t, "gdb struct", out, `user = 0xaaaab4c40920 "bob"`, "password = <redacted>, port = 5432}", `dsn = 0x1 "x"}`)
	in = `main.Login {User: "bob", Password: "hunter2", Port: 5432}`
	out = redact(in)
	noSecret(t, "dlv struct", out)
	keeps(t, "dlv struct", out, `User: "bob"`, "Password: <redacted>, Port: 5432}")
}

func TestRedactWholeValue(t *testing.T) {
	out := redact(`secret = {a = 1, b = 0x1 "hunter2"}, other = 2`)
	keeps(t, "gdb", out, "secret = <redacted>, other = 2")
	noSecret(t, "gdb", out)
	in := "credentials = main.Conn {\n\tCred: main.Login {User: \"bob\", Password: \"hunter2\", Port: 5432},\n\tDSN: \"postgres://bob:s3cr3t@db:5432/app\",}\nnext = 1"
	out = redact(in)
	keeps(t, "dlv", out, "credentials = <redacted>\nnext = 1")
	noSecret(t, "dlv", out)
}

func TestRedactMoreForms(t *testing.T) {
	for _, tt := range []struct{ in, gone, kept string }{
		{`m = map[string]string ["password": "hunter2", "user": "bob"]`, "hunter2", `"user": "bob"`},
		{`env = 0x1 "DB_PASSWORD=hunter2"`, "hunter2", "DB_PASSWORD=<redacted>"},
		{`u = "https://x.example/cb?token=abc123def456&x=1"`, "abc123def456", "token=<redacted>&x=1"},
		{`h = "Cookie: sid=abc123def456"`, "abc123def456", "Cookie: <redacted>"},
		{`h = "Set-Cookie: sid=abc123def456; Path=/"`, "abc123def456", "Set-Cookie: <redacted>"},
		{`h = "X-Api-Key: abc123def456"`, "abc123def456", "X-Api-Key: <redacted>"},
		{`body = 0x1 "{\"user\":\"bob\",\"password\":\"hunter2\"}"`, "hunter2", `\"user\":\"bob\"`},
		{`body = "{\"api_key\": \"hunter2\", \"n\": 1}"`, "hunter2", `\"n\": 1`},
		{`dsn = 0x1 "host=db user=bob password='hunter2'"`, "hunter2", "user=bob password=<redacted>"},
		{`dsn = "password=\"hunter2 x\" port=5"`, "hunter2", "port=5"},
		{`pwd = 0x1 "hunter2"`, "hunter2", "pwd = <redacted>"},
		{`body = 0x1 "{\"user\":\"bob\",\"password\":\"hun\\\"ter2\"}"`, "ter2", `\"user\":\"bob\",\"password\":\"<redacted>\"`},
		{`body = "{\"token\":12345,\"port\":5432,\"user\":\"bob\"}"`, "12345", `\"port\":5432,\"user\":\"bob\"`},
		{`body = "{\"token\":true}"`, "true", `\"token\":<redacted>`},
		{`body = "{\"secret\":false}"`, "false", `\"secret\":<redacted>`},
		{`body = "{\"api_key\":null}"`, "null", `\"api_key\":<redacted>`},
	} {
		out := redact(tt.in)
		if strings.Contains(out, tt.gone) || !strings.Contains(out, tt.kept) {
			t.Errorf("redact(%s) = %s; want %q gone and %q kept", tt.in, out, tt.gone, tt.kept)
		}
	}
}

// jsonContainers: a JSON object or array under a name in a string (issue #90).
// bPxRfiCYEXAMPLEKEY is a part of the documented AWS example secret key.
var jsonContainers = []struct{ name, in, want, strict string }{
	{"nested object", `body = "{\"token\":{\"a\":{\"b\":1},\"c\":\"bPxRfiCYEXAMPLEKEY\"},\"user\":\"bob\"}"`,
		`body = "{\"token\":<redacted>,\"user\":\"bob\"}"`, `body = <string, 61 bytes>`},
	{"array", `body = "{\"token\":[1,2],\"n\":1}"`, `body = "{\"token\":<redacted>,\"n\":1}"`, `body = <string, 21 bytes>`},
	{"brace in a string", `body = "{\"secret\":{\"a\":\"x}]\\\"{\",\"b\":\"bPxRfiCYEXAMPLEKEY\"},\"n\":1}"`,
		`body = "{\"secret\":<redacted>,\"n\":1}"`, `body = <string, 56 bytes>`},
	{"bracket in a string", `body = "{\"token\":[\"]\",[\"bPxRfiCYEXAMPLEKEY\"]],\"n\":1}"`,
		`body = "{\"token\":<redacted>,\"n\":1}"`, `body = <string, 44 bytes>`},
	{"spaces", `body = "{\"token\": {\"a\":1}, \"password\": [2]}"`,
		`body = "{\"token\": <redacted>, \"password\": <redacted>}"`, `body = <string, 35 bytes>`},
	{"no secret name", `body = "{\"data\":{\"a\":\"bob\"},\"n\":1}"`, `body = "{\"data\":{\"a\":\"bob\"},\"n\":1}"`, `body = <string, 26 bytes>`},
	{"cut string", `body = "{\"token\":{\"a\":[\"bPxRfiCYEXAMPLEKEY\","...`, `body = "{\"token\":<redacted>"...`, `body = <string, more than 36 bytes>`},
	{"cut text", `body = "{\"api_key\":{\"a\":\"bPxRfiCYEXAMPLEKEY`, `body = "{\"api_key\":<redacted>`, `body = <value not shown>`},
}

func TestRedactJSONContainers(t *testing.T) {
	for _, tt := range jsonContainers {
		if out := redact(tt.in); out != tt.want {
			t.Errorf("%s: redact(%s) = %s; want %s", tt.name, tt.in, out, tt.want)
		}
		if out := strictOut(t, tt.in); out != tt.strict {
			t.Errorf("%s: Strict(%s) = %s; want %s", tt.name, tt.in, out, tt.strict)
		}
	}
}

// jsonStrings: a quoted value with an escaped backslash or quote (issue #103). A JSON \\ is
// \\\\ in a gdb string, and a JSON \" is \\\". The parts of the fake secret are from the
// documented AWS example secret key.
var jsonStrings = []struct{ name, in, want, gone, strict string }{
	{"probe of #103", `body = "{\"password\":\"abc\\\\\",\"user\":\"bob\"}"`,
		`body = "{\"password\":\"<redacted>\",\"user\":\"bob\"}"`, "abc", `body = <string, 33 bytes>`},
	{"backslash at the end", `body = "{\"token\":\"bPxRfiCYEXAMPLEKEY\\\\\",\"n\":1}"`,
		`body = "{\"token\":\"<redacted>\",\"n\":1}"`, "EXAMPLEKEY", `body = <string, 38 bytes>`},
	{"quote inside", `body = "{\"secret\":\"wJalr\\\"XUtnFEMI\",\"n\":1}"`,
		`body = "{\"secret\":\"<redacted>\",\"n\":1}"`, "XUtnFEMI", `body = <string, 34 bytes>`},
	{"backslash before a quote", `body = "{\"token\":\"wJalr\\\\\\\"XUtnFEMI\",\"n\":1}"`,
		`body = "{\"token\":\"<redacted>\",\"n\":1}"`, "XUtnFEMI", `body = <string, 35 bytes>`},
	{"gdb escape inside", `body = "{\"token\":\"wJalr\303\251XUtnFEMI\",\"n\":1}"`,
		`body = "{\"token\":\"<redacted>\",\"n\":1}"`, "XUtnFEMI", `body = <string, 33 bytes>`},
	{"name and value", `cmd = "run password=\"K7MDENG\\\\\" user=\"bob\""`,
		`cmd = "run password=<redacted> user=\"bob\""`, "K7MDENG", `cmd = <string, 35 bytes>`},
	// gdb cut the string inside the value (issue #111): it ends at the outer quote.
	{"cut value", `body = "{\"password\":\"wJalrXUtnFEMI"...`,
		`body = "{\"password\":\"<redacted>"...`, "wJalr", `body = <string, more than 26 bytes>`},
	{"cut after a backslash", `body = "{\"password\":\"wJalrXUtnFEMI\\"...`,
		`body = "{\"password\":\"<redacted>"...`, "wJalr", `body = <string, more than 27 bytes>`},
	{"cut after a quote", `body = "{\"password\":\"wJalrXUtnFEMI\\\""...`,
		`body = "{\"password\":\"<redacted>"...`, "wJalr", `body = <string, more than 28 bytes>`},
	{"whole value before a cut", `body = "{\"password\":\"wJalrXUtnFEMI\",\"user\":\"bob"...`,
		`body = "{\"password\":\"<redacted>\",\"user\":\"bob"...`, "wJalr", `body = <string, more than 39 bytes>`},
	{"cut text", `body = "{\"password\":\"wJalrXUtnFEMI\\`,
		`body = "{\"password\":\"<redacted>`, "wJalr", `body = <value not shown>`},
	{"cut name and value", `cmd = "run password=\"K7MDENG"...`,
		`cmd = "run password=<redacted>"...`, "K7MDENG", `cmd = <string, more than 21 bytes>`},
	{"cut name and value after a backslash", `cmd = "run password=\"K7MDENG\\"...`,
		`cmd = "run password=<redacted>"...`, "K7MDENG", `cmd = <string, more than 22 bytes>`},
	{"cut name and value after a quote", `cmd = "run password=\"K7MDENG\\\""...`,
		`cmd = "run password=<redacted>"...`, "K7MDENG", `cmd = <string, more than 23 bytes>`},
}

func TestRedactJSONStrings(t *testing.T) {
	for _, tt := range jsonStrings {
		out := redact(tt.in)
		if out != tt.want {
			t.Errorf("%s: redact(%s) = %s; want %s", tt.name, tt.in, out, tt.want)
		}
		if strings.Contains(out, tt.gone) {
			t.Errorf("%s: %q passed redaction: %s", tt.name, tt.gone, out)
		}
		if out := strictOut(t, tt.in); out != tt.strict {
			t.Errorf("%s: Strict(%s) = %s; want %s", tt.name, tt.in, out, tt.strict)
		}
	}
}

func TestRedactEscapes(t *testing.T) {
	in := `note = 0x1 "a\", password = \"x {", password = 0x2 "hunter2", port = 5432`
	out := redact(in)
	noSecret(t, "escapes", out)
	keeps(t, "escapes", out, `note = 0x1 "a\", password = \"x {"`, "port = 5432")
	in = `password = 0x1 "hun,ter}2", port = 5432`
	out = redact(in)
	if strings.Contains(out, "ter") {
		t.Errorf("a comma and a brace inside a secret string cut its value short: %s", out)
	}
	keeps(t, "comma in a secret", out, "password = <redacted>, port = 5432")
	in = `title = "}", key = 0x3 "hunter2", n = 1`
	out = redact(in)
	noSecret(t, "brace in a string", out)
	keeps(t, "brace in a string", out, `title = "}"`, "n = 1")
}

func TestRedactConfig(t *testing.T) {
	r, err := NewRedactor(`["pin"]`, `["ACME-[0-9]+"]`)
	if err != nil {
		t.Fatal(err)
	}
	out := r.Redact("pin = 1234\nid = 0x1 \"ACME-42 rest\"\nport = 5432")
	keeps(t, "config", out, "pin = <redacted>", `"<redacted> rest"`, "port = 5432")
	// Operator names work in strings too: NAME=value and JSON.
	out = r.Redact(`e = "PIN=4321 x" b = "{\"pin\":\"4321\"}"`)
	if strings.Contains(out, "4321") {
		t.Errorf("an operator name in a string passed: %s", out)
	}
	// The built-in rules stay.
	noSecret(t, "config", r.Redact(`password = "hunter2"`))
	for _, bad := range []struct{ names, patterns, want string }{
		{``, `["("]`, `"("`},
		{``, `["a*"]`, "matches the empty text"},
		{`not json`, ``, "CORECTX_REDACT_NAMES"},
		{``, `[1]`, "CORECTX_REDACT_PATTERNS"},
	} {
		if _, err := NewRedactor(bad.names, bad.patterns); err == nil || !strings.Contains(err.Error(), bad.want) {
			t.Errorf("NewRedactor(%q, %q): %v; want an error with %q", bad.names, bad.patterns, err, bad.want)
		}
	}
}

func TestRedactConfigLimits(t *testing.T) {
	many := "[" + strings.TrimSuffix(strings.Repeat(`"a",`, 101), ",") + "]"
	long := `["` + strings.Repeat("a", 501) + `"]`
	for _, j := range []string{many, long} {
		if _, err := NewRedactor(j, ""); err == nil {
			t.Errorf("names %d bytes: want an error", len(j))
		}
		if _, err := NewRedactor("", j); err == nil {
			t.Errorf("patterns %d bytes: want an error", len(j))
		}
	}
	r, err := NewRedactor("", `["a,b\"c"]`)
	if err != nil {
		t.Fatal(err)
	}
	if out := r.Redact(`x = "a,b"c"`); strings.Contains(out, `a,b"c`) {
		t.Errorf("a pattern with a comma and a quote did not apply: %s", out)
	}
}

// errStore fails the download with a message that holds a value, as a debugger can.
type errStore struct{ dirStore }

func (errStore) Fetch(context.Context, string, string) error {
	return errors.New(`gdb: exit status 1: c = {password = 0x1 "hunter2"}`)
}

func TestRedactErrors(t *testing.T) {
	root := t.TempDir()
	writeCrash(t, root, "1796653023-10255", "demo", uafCrash("apply_fill"))
	cs := connect(t, NewServer(errStore{dirStore(root)}, t.TempDir(), Options{}))
	for _, tool := range []string{"get_frame", "get_locals"} {
		got, isErr := call(t, cs, tool, map[string]any{"id": "1796653023-10255", "thread": "1", "frame": 0})
		if !isErr || strings.Contains(got, "hunter2") || !strings.Contains(got, "<redacted>") {
			t.Errorf("%s: isError %t, %q; want a redacted error", tool, isErr, got)
		}
	}
}

// TestRedactPaths: in normal mode, a run that starts with / stays when every part between
// slashes is under 32 characters. Any other long run is redacted.
func TestRedactPaths(t *testing.T) {
	for _, tt := range []struct{ in, want string }{
		{`path = 0x1 "/var/lib/myapp/data/cache/segments/000123"`, `path = 0x1 "/var/lib/myapp/data/cache/segments/000123"`},
		{`p = "/x/` + strings.Repeat("a", 31) + `"`, `p = "/x/` + strings.Repeat("a", 31) + `"`},
		{`p = "/var/lib/` + strings.Repeat("a1", 16) + `"`, `p = "<redacted>"`},
		{`k = "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"`, `k = "<redacted>"`},
		{`k = "` + strings.Repeat("EXAMPLE+/", 4) + `EXAMPLE="`, `k = "<redacted>"`},
	} {
		if out := redact(tt.in); out != tt.want {
			t.Errorf("redact(%s) = %s; want %s", tt.in, out, tt.want)
		}
	}
}
