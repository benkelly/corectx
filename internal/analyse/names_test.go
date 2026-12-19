package analyse

import (
	"slices"
	"strings"
	"testing"
)

// TestArgNames: BL7 criterion 1, with the one-dash rule. A token with one dash keeps
// the dash and its first letter only. A token with two dashes keeps the part before "=".
func TestArgNames(t *testing.T) {
	argv := []string{
		"/usr/bin/app",
		"--",
		"after",
		"-",
		"-Xmx2g",
		"--port", "8080",
		"--db-url=postgres://user:secret@db/app",
		"-pMyPass=word",
		"-kQUJDREVGRw==",
		"-Dconfig.file=/etc/a",
	}
	// The cases are separate, so one wrong rule fails one line.
	cases := []struct {
		argv              []string
		names             []string
		positional, other int
	}{
		{[]string{"/bin/app", "--", "after"}, nil, 1, 0},
		{[]string{"/bin/app", "-"}, nil, 1, 0},
		{[]string{"/bin/app", "-Xmx2g"}, []string{"-X"}, 0, 0},
		{[]string{"/bin/app", "--port", "8080"}, []string{"--port"}, 1, 0},
		{[]string{"/bin/app", "--db-url=postgres://user:secret@db/app"}, []string{"--db-url"}, 0, 0},
		{[]string{"/bin/app", "-pMyPass=word"}, []string{"-p"}, 0, 0},
		{[]string{"/bin/app", "-kQUJDREVGRw=="}, []string{"-k"}, 0, 0},
		{[]string{"/bin/app", "-Dconfig.file=/etc/a"}, []string{"-D"}, 0, 0},
	}
	for _, tc := range cases {
		names, pos, other := ArgNames(tc.argv)
		if !slices.Equal(names, tc.names) || pos != tc.positional || other != tc.other {
			t.Errorf("%q: names %q positional %d other %d, want %q, %d, %d", tc.argv, names, pos, other, tc.names, tc.positional, tc.other)
		}
		for _, n := range names {
			if n == "8080" || n == "after" || strings.Contains(n, "MyPass") || strings.Contains(n, "postgres://") || strings.Contains(n, "config.file") {
				t.Errorf("%q: kept %q", tc.argv, n)
			}
		}
	}
	names, _, _ := ArgNames(argv)
	if slices.Contains(names, "8080") || slices.Contains(names, "after") {
		t.Errorf("positional arguments kept: %q", names)
	}
}

// TestNameRules: BL7 criterion 2, and an environ entry with no "=". A name that fails
// the pattern, or that holds a run of 32 token characters, is counted as other, not shown.
func TestNameRules(t *testing.T) {
	long := strings.Repeat("A", 32)
	names, other := EnvNames([]string{
		"AWS_ACCESS_KEY_ID=AKIAIOSFODNN7EXAMPLE",
		"ORPHAN",
		"1BAD=no",
		long + "=value",
	})
	if !slices.Equal(names, []string{"AWS_ACCESS_KEY_ID"}) || other != 3 {
		t.Errorf("env names %q other %d, want [AWS_ACCESS_KEY_ID] and 3 other", names, other)
	}
	if strings.Contains(strings.Join(names, "\n"), "AKIAIOSFODNN7EXAMPLE") {
		t.Errorf("env names hold a value: %q", names)
	}
	argNames, _, argOther := ArgNames([]string{"/bin/app", "--" + long})
	if len(argNames) != 0 || argOther != 1 {
		t.Errorf("a long token run: names %q other %d, want none and 1 other", argNames, argOther)
	}
}

// TestNamesCut: a read that stops at MaxProcText drops the last incomplete entry and
// says that the list is cut.
func TestNamesCut(t *testing.T) {
	body := "PATH=/bin\x00" + strings.Repeat("A", MaxProcText)
	data, cut, err := ReadProcText(strings.NewReader(body), MaxProcText)
	if err != nil {
		t.Fatal(err)
	}
	if !cut {
		t.Fatalf("cut is false, want true: the file is longer than %d bytes", MaxProcText)
	}
	if strings.Contains(string(data), strings.Repeat("A", 8)) {
		t.Errorf("the incomplete entry was kept: %q", data)
	}
	if !strings.Contains(string(data), "PATH=/bin") {
		t.Errorf("the complete entry was dropped: %q", data)
	}
	n := ParseNames(data, nil, true, false)
	if n.Cut == "" {
		t.Errorf("ProcNames.Cut is empty, want a reason that the list is cut")
	}
}
