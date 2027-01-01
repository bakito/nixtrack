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

func TestFailReason(t *testing.T) {
	for _, c := range []struct {
		body, want string
	}{
		{"build command exited with status 1\n}\n})\n", "build command exited with status 1"},
		{"Build failed: unavailable dependency\n})\n", "Build failed: unavailable dependency"},
		{"}\n})\n", "No error message found"},
	} {
		if got := failReason(c.body); got != c.want {
			t.Errorf("failReason(%q) = %q, want %q", c.body, got, c.want)
		}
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

// The bot lists what a search by name finds: for go, PRs of other packages.
func TestOpenPR(t *testing.T) {
	const head = "Running nixpkgs-update (https://example) with UPDATE_INFO: go 1.27.4 -> 1.27.5 https://repology.org/project/go/versions\n" +
		"attrpath: go\nNo auto update branch exists\nThere might already be an open PR for this update:\n"
	entry := func(title string, n string) string {
		return "- " + title + "\n  URL \"https://api.github.com/repos/NixOS/nixpkgs/issues/" + n + "\"\n"
	}
	for name, c := range map[string]struct {
		list string
		want int
	}{
		"others only":   {entry("wscreensavers: init at 1.2.3", "604684") + entry("lnd: 0.21.8-beta -> 0.22.0-beta", "604385"), 0},
		"versioned":     {entry("zaparoo: 2.5.1 -> 2.23.0", "591525") + entry("go_1_27: 1.27.4 -> 1.27.5", "586269"), 586269},
		"other version": {entry("go_1_26: 1.26.9 -> 1.26.10", "1"), 0},
		"other package": {entry("gopls: 1.27.4 -> 1.27.5", "2") + entry("go-task: 1.27.4 -> 1.27.5", "3"), 0},
		"exact":         {entry("gopls: 0.1 -> 0.2", "2") + entry("go: 1.27.3 -> 1.27.4", "4"), 4},
		"several names": {entry("go_1_26, go_1_27: 1.27.4 -> 1.27.5", "5"), 5},
		"backport":      {entry("[Backport release-26.05] go_1_27: 1.27.4 -> 1.27.5", "576376"), 576376},
		"backport last": {entry("[Backport release-26.05] go_1_27: 1.27.4 -> 1.27.5", "6") + entry("go_1_27: 1.27.4 -> 1.27.5", "7"), 7},
	} {
		r := Run{}
		Log(&r, head+c.list)
		if r.PR != c.want || (r.PR == 0) != (r.Outcome == "skipped") || (r.PR != 0) != (r.Outcome == "waiting") {
			t.Errorf("%s: %+v, want PR %d", name, r, c.want)
		}
	}
}
