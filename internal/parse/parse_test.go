package parse

import (
	"testing"
	"time"

	"nixtrack/internal/testsite"
)

func TestCmpVer(t *testing.T) {
	for _, c := range []struct {
		a, b string
		w    int
	}{
		{"0.10.8", "0.9.1", 1},
		{"0.11.1", "0.11.1", 0},
		{"1.0.0-rc1", "1.0.0", -1},
		{"1.0", "1.0.1", -1},
		{"0-unstable-2026-02-01", "0-unstable-2026-01-15", 1},
		{"unstable-2026-02-01", "unstable-2026-01-15", 1},
		{"unstable-2026-01-15", "1.0", -1},
	} {
		if g := CmpVer(c.a, c.b); g != c.w {
			t.Errorf("%s %s = %d", c.a, c.b, g)
		}
	}
}

func TestRunningLog(t *testing.T) {
	r := Run{Time: time.Now()}
	Log(&r, testsite.LogHead+"still building\n")
	if r.Outcome != "failed" {
		t.Fatalf("outcome %q", r.Outcome)
	}
}

func TestParseQueuePositions(t *testing.T) {
	at, total, pos := QueuePositions(testsite.QueueHTML)
	if !at.Equal(testsite.QueueAt) || total != 28400 || len(pos) != 2 {
		t.Fatalf("%v %d %v", at, total, pos)
	}
	for _, pkg := range []string{"kubexporter", "zzz", "absent"} {
		q, want := QueuePage(testsite.QueueHTML, pkg), 0
		for _, e := range q.Entries {
			want = e.Position
		}
		if pos[pkg] != want || q.Total != total || !QueueTime(q.Updated).Equal(at) {
			t.Errorf("%s: %d, want %d", pkg, pos[pkg], want)
		}
	}
	if !QueueTime("yesterday").IsZero() {
		t.Error("a time from nonsense")
	}
}

func TestLocate(t *testing.T) {
	for attr, want := range map[string]string{
		"go":                "pkgs/development/compilers/go/1.27.nix",
		"go_latest":         "pkgs/development/compilers/go/1.27.nix",
		"go_1_27":           "pkgs/development/compilers/go/1.27.nix",
		"go_1_26":           "pkgs/development/compilers/go/1.26.nix",
		"gcc":               "pkgs/development/compilers/gcc/default.nix",
		"wrapped":           "pkgs/tools/wrapped/default.nix",
		"kubexporter-alias": "pkgs/by-name/ku/kubexporter/package.nix",
		"python3":           "pkgs/by-name/py/python313/package.nix",
		"kubexporter":       "", // not in all-packages.nix
		"loop":              "",
		"up":                "", // a path out of pkgs
		"g.":                "", // the name is not a pattern
	} {
		if got := Locate(testsite.AllPackages, attr); got != want {
			t.Errorf("%s: %q, want %q", attr, got, want)
		}
	}
}
