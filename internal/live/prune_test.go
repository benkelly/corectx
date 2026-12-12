package live

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// fakeLive is a live bucket in memory.
type fakeLive struct {
	results  []string // result IDs, as in live/<id>/
	uploads  []LiveUpload
	deleted  []string
	aborted  []string
	failList bool
}

func (f *fakeLive) Results(context.Context) ([]string, error) {
	if f.failList {
		return nil, errors.New("list failed")
	}
	return f.results, nil
}

func (f *fakeLive) DeleteResult(_ context.Context, id string) error {
	f.deleted = append(f.deleted, id)
	return nil
}

func (f *fakeLive) Uploads(context.Context) ([]LiveUpload, error) { return f.uploads, nil }

func (f *fakeLive) Abort(_ context.Context, u LiveUpload) error {
	f.aborted = append(f.aborted, u.Key)
	return nil
}

// TestPruneLive: after live.keepCores (L3 decision 2), the controller deletes a result,
// and stops an unfinished upload under live/ (criteria 13 and 16).
func TestPruneLive(t *testing.T) {
	now := time.Unix(1796731140, 0) // 2026-12-08 11:59:00 UTC
	uid := "-0c09f38d-c8b7-4181-a171-d6c586e4bae8"
	f := &fakeLive{
		results: []string{
			"1796644740" + uid, // 24 h old: delete
			"1796644800" + uid, // 23 h 59 min old: keep
			"1796731100" + uid, // new: keep
			"notes",            // not a live ID: keep
		},
		uploads: []LiveUpload{
			{Key: "live/1796644740" + uid + "/core", ID: "u1", Started: now.Add(-25 * time.Hour)},
			{Key: "live/1796731100" + uid + "/core", ID: "u2", Started: now.Add(-time.Minute)},
			{Key: "notes/x", ID: "u3", Started: now.Add(-48 * time.Hour)},
		},
	}
	c := &Controller{KeepCores: 24 * time.Hour, Live: f, Now: func() time.Time { return now }}
	if err := c.PruneLive(t.Context()); err != nil {
		t.Fatal(err)
	}
	if want := []string{"1796644740" + uid}; !slices.Equal(f.deleted, want) {
		t.Errorf("deleted %v, want %v", f.deleted, want)
	}
	if want := []string{"live/1796644740" + uid + "/core"}; !slices.Equal(f.aborted, want) {
		t.Errorf("aborted %v, want %v", f.aborted, want)
	}

	f = &fakeLive{failList: true, uploads: []LiveUpload{{Key: "live/x/core", ID: "u1", Started: now.Add(-25 * time.Hour)}}}
	c.Live = f
	if err := c.PruneLive(t.Context()); err == nil || len(f.aborted) != 1 {
		t.Errorf("a failed list: error %v, aborted %v; want the error, and the uploads still stopped", err, f.aborted)
	}
}

// TestCheckKeepCores: live.keepCores below the longest Job deadline plus the shortest
// prune gap is refused. The chart and the lint lines use that same computed limit.
func TestCheckKeepCores(t *testing.T) {
	floor := minKeepCores()
	if err := CheckKeepCores(floor); err != nil {
		t.Errorf("%s: %v, want accept", floor, err)
	}
	for _, d := range []time.Duration{time.Minute, floor - time.Second} {
		err := CheckKeepCores(d)
		if err == nil || !strings.Contains(err.Error(), "live.keepCores") || !strings.Contains(err.Error(), floor.String()) {
			t.Errorf("%s: %v; want an error that names live.keepCores and %s", d, err, floor)
		}
	}
	f := &fakeLive{results: []string{"1796644740-0c09f38d-c8b7-4181-a171-d6c586e4bae8"}}
	c := &Controller{KeepCores: floor - time.Second, Live: f, Now: func() time.Time { return time.Unix(1796731140, 0) }}
	if err := c.PruneLive(t.Context()); err == nil || len(f.deleted) != 0 || !strings.Contains(err.Error(), "live.keepCores") {
		t.Errorf("prune: deleted %v, err %v; want no delete, and live.keepCores", f.deleted, err)
	}

	root := filepath.Join("..", "..")
	chart, err := os.ReadFile(filepath.Join(root, "deploy/helm/corectx/templates/_helpers.tpl"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(chart), "keepCoresFloor") {
		t.Fatal("the floor is in a comment, not in the $floor line")
	}
	m := regexp.MustCompile(`\$floor := (\d+)`).FindSubmatch(chart)
	if m == nil {
		t.Fatal("the chart has no $floor line")
	}
	secs, _ := strconv.ParseInt(string(m[1]), 10, 64)
	if time.Duration(secs)*time.Second != floor {
		t.Errorf("chart floor %ds, computed %s", secs, floor)
	}
	lint, err := os.ReadFile(filepath.Join(root, "Makefile"))
	if err != nil {
		t.Fatal(err)
	}
	below, at := floor-time.Second, floor
	var sawBelow, sawAt bool
	for _, s := range regexp.MustCompile(`live\.keepCores=([0-9hms]+)`).FindAllStringSubmatch(string(lint), -1) {
		d, err := time.ParseDuration(s[1])
		if err != nil {
			continue
		}
		sawBelow = sawBelow || d == below
		sawAt = sawAt || d == at
	}
	if !sawBelow || !sawAt {
		t.Errorf("lint lines: below %s %v, at %s %v", below, sawBelow, at, sawAt)
	}
}

func TestPruneEvery(t *testing.T) {
	for keep, want := range map[time.Duration]time.Duration{
		24 * time.Hour:   time.Hour,
		time.Hour:        30 * time.Minute,
		10 * time.Minute: 5 * time.Minute,
		90 * time.Second: time.Minute, // a lower bound, so a short keepCores makes no tight loop
		time.Second:      time.Minute,
	} {
		if got := PruneEvery(keep); got != want {
			t.Errorf("PruneEvery(%s) = %s, want %s", keep, got, want)
		}
	}
}
