package main

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

const queueHTML = `<h3>this page is updated every 15 minutes, last updated: 2026-12-31 21:05:37 UTC</h3><h3>cycle time: 12.4 days</h3><table><tbody>
<tr>
 <td>5535</td>
 <td>kubexporter</td>
 <td>0.10.8 0.11.1 https://github.com/bakito/kubexporter/releases</td>
</tr>
<tr>
 <td>5535</td>
 <td>kubexporter</td>
 <td>0 1</td>
</tr>
<tr>
 <td>28400</td>
 <td>zzz</td>
 <td>0 1</td>
</tr></tbody></table>`

const head = "Running nixpkgs-update (https://example) with UPDATE_INFO: kubexporter 0 -> 1\nattrpath: kubexporter\n"

var logs = map[string]string{
	"2026-10-27": head + "Update 0.9.1 -> 0.10.6 in package.nix\ngo: go.mod requires go >= 1.27.2 (running go 1.26.10; GOTOOLCHAIN=local)\nThe update script for kubexporter-0.9.1 failed with exit code 1\n",
	"2026-11-07": head + "-  version = \"0.9.1\";\n+  version = \"0.10.8\";\nSuccessfully finished processing\nhttps://api.github.com/repos/NixOS/nixpkgs/pulls/584505\n",
	"2026-12-21": head + "UPDATED kubexporter-0.10.8\nThe diff was empty after rewrites.\n",
}

func fake(t *testing.T, ghDown bool) *App {
	t.Helper()
	return fakeWith(t, ghDown, nil)
}

// fakeWith lets a test answer a request itself: pre returns true when it did.
func fakeWith(t *testing.T, ghDown bool, pre func(http.ResponseWriter, *http.Request) bool) *App {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if pre != nil && pre(w, r) {
			return
		}
		if ghDown && (strings.HasPrefix(p, "/repos") || strings.HasPrefix(p, "/search")) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		switch {
		case p == "/~supervisor/queue.html":
			fmt.Fprint(w, queueHTML)
		case p == "/kubexporter/":
			fmt.Fprint(w, `<pre><a href="../">../</a>
<a href="2026-10-27.log">2026-10-27.log</a>      27-Oct-2026 01:57     3619
<a href="2026-11-07.log">2026-11-07.log</a>      07-Nov-2026 14:12     5768
<a href="2026-12-21.log">2026-12-21.log</a>      21-Dec-2026 22:18      986</pre>`)
		case strings.HasSuffix(p, ".log"):
			fmt.Fprint(w, logs[strings.TrimSuffix(strings.TrimPrefix(p, "/kubexporter/"), ".log")])
		case strings.Contains(p, "matching-refs"):
			fmt.Fprint(
				w,
				`[{"ref":"refs/heads/nixos-25.11"},{"ref":"refs/heads/nixos-26.05"},{"ref":"refs/heads/nixos-26.11"},{"ref":"refs/heads/nixos-26.11-small"},{"ref":"refs/heads/nixos-unstable"}]`,
			)
		case strings.HasSuffix(p, "/pkgs/by-name/ku/kubexporter/package.nix"):
			v := "0.10.8"
			if r.URL.Query().Get("ref") == "nixos-26.05" {
				v = "0.8.4"
			}
			nix := fmt.Sprintf("version = %q; owner = \"bakito\"; repo = \"kubexporter\";", v)
			fmt.Fprintf(w, `{"type":"file","encoding":"base64","content":%q}`, base64.StdEncoding.EncodeToString([]byte(nix)))
		case strings.HasSuffix(p, "/releases/latest"):
			fmt.Fprint(
				w,
				`{"tag_name":"v0.11.1","published_at":"2026-12-24T10:00:00Z","html_url":"https://github.com/bakito/kubexporter/releases/tag/v0.11.1"}`,
			)
		case p == "/search/issues":
			fmt.Fprint(
				w,
				`{"items":[{"number":584505,"title":"kubexporter: 0.9.1 -> 0.10.8","state":"closed","html_url":"https://github.com/NixOS/nixpkgs/pull/584505","created_at":"2026-11-07T14:12:00Z","user":{"login":"r-ryantm"},"pull_request":{"merged_at":"2026-11-09T09:00:00Z"}}]}`,
			)
		case p == "/api/latestbuilds":
			fmt.Fprint(w, `[{"id":1,"nixname":"kubexporter-0.10.8","buildstatus":0,"timestamp":1798000000}]`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	a, err := newApp("", srv.URL+"/")
	if err != nil {
		t.Fatal(err)
	}
	a.logs, a.hydra = srv.URL, srv.URL
	return a
}

func states(s *Status) string {
	var o []string
	for _, x := range s.Stages {
		o = append(o, x.State)
	}
	return strings.Join(o, ",") // no spaces: dupword would flag repeated states
}

func TestQueuedUpdate(t *testing.T) {
	s := fake(t, false).status(context.Background(), "kubexporter")
	if got := states(s); got != "done,active,pending,pending,pending" {
		t.Fatalf("stages %q", got)
	}
	if s.Target != "0.11.1" || s.Master != "0.10.8" || s.Stages[1].Text != "Position 5535 of 28400" {
		t.Fatalf("%+v", s.Stages)
	}
	want := []string{"failed", "pr", "current"}
	for i, r := range s.Runs {
		if r.Outcome != want[i] {
			t.Errorf("run %s: %s, want %s", r.Date, r.Outcome, want[i])
		}
	}
	if s.Runs[1].PR != 584505 || s.Runs[0].New != "0.10.6" || !strings.Contains(s.Runs[0].Reason, "1.27.2") {
		t.Errorf("runs %+v", s.Runs)
	}
	if n := len(s.Channels); n != 6 || s.Channels[4].Name != "nixos-26.11" || s.Channels[5].Version != "0.8.4" {
		t.Errorf("channels %+v", s.Channels)
	}
	if s.NextRun.Format("2006-01-02") != "2027-01-03" {
		t.Errorf("next %v", s.NextRun)
	}
	if len(s.Errors) != 0 {
		t.Errorf("errors %v", s.Errors)
	}
}

func TestGitHubDown(t *testing.T) {
	s := fake(t, true).status(context.Background(), "kubexporter")
	if s.Target != "0.11.1" || s.Errors["prs"] == "" || s.Stages[3].State != "unknown" || s.Stages[4].State != "unknown" {
		t.Fatalf("%q %v %+v", s.Target, s.Errors, s.Stages)
	}
}

func TestLaterStages(t *testing.T) {
	m := time.Now()
	mk := func(master, unstable, state string) *Status {
		pr := PR{Number: 1, Title: "kubexporter: 0.10.8 -> 0.11.1", State: state}
		if state == "merged" {
			pr.Merged = &m
		}
		s := &Status{
			Master:  master,
			Checked: m,
			Release: &Release{Version: "0.11.1"},
			Errors:  map[string]string{},
			PRs:     []PR{pr},
			Runs:    []Run{{New: "0.11.1", Outcome: "pr", PR: 1, Time: m}},
			Channels: []Channel{
				{Name: "master", Version: master},
				{Name: "nixos-unstable", Version: unstable},
				{Name: "nixos-26.05", Version: "0.8.4"},
			},
		}
		derive(s)
		return s
	}
	for _, c := range [][4]string{
		{"0.10.8", "0.10.8", "open", "done,done,done,active,pending"},
		{"0.10.8", "0.10.8", "closed", "done,done,done,failed,pending"},
		{"0.11.1", "0.10.8", "merged", "done,done,done,done,active"},
		{"0.11.1", "0.11.1", "merged", "done,done,done,done,done"},
	} {
		if got := states(mk(c[0], c[1], c[2])); got != c[3] {
			t.Errorf("%v: got %q", c, got)
		}
	}
}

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
		if g := cmpVer(c.a, c.b); g != c.w {
			t.Errorf("%s %s = %d", c.a, c.b, g)
		}
	}
}

func TestBadName(t *testing.T) {
	w := httptest.NewRecorder()
	fake(
		t,
		false,
	).routes("kubexporter").
		ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/status?pkg=../x", nil))
	if w.Code != 400 {
		t.Fatal(w.Code)
	}
}

func TestStatic(t *testing.T) {
	for _, f := range []string{"/static/wordmark.png", "/static/icon.png", "/favicon.ico"} {
		w := httptest.NewRecorder()
		fake(t, false).routes("").ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, f, nil))
		if w.Code != http.StatusOK || !strings.HasPrefix(w.Header().Get("Content-Type"), "image/") {
			t.Errorf("%s: %d %s", f, w.Code, w.Header().Get("Content-Type"))
		}
	}
}

func TestNoDefault(t *testing.T) {
	w := httptest.NewRecorder()
	fake(t, false).routes("").ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/status", nil))
	if w.Code != http.StatusNoContent || w.Body.Len() != 0 {
		t.Fatalf("got %d %q, want 204 and no body", w.Code, w.Body.String())
	}
}

// PREVIEW=1 go test -run Preview serves the page with the sample data above.
func TestPreview(t *testing.T) {
	if os.Getenv("PREVIEW") == "" {
		t.Skip()
	}
	t.Fatal(http.ListenAndServe("127.0.0.1:8099", fake(t, false).routes("kubexporter")))
}
