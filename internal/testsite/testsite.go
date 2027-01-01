// Package testsite stands in for the sites nixtrack reads, for the tests of
// the other packages.
package testsite

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// QueueHTML is a queue page with kubexporter at position 5535 of 28400.
const QueueHTML = `<h3>this page is updated every 15 minutes, last updated: 2026-12-31 21:05:37 UTC</h3><h3>cycle time: 12.4 days</h3><table><tbody>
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

// LogHead is how every log of the bot starts.
const LogHead = "Running nixpkgs-update (https://example) with UPDATE_INFO: kubexporter 0 -> 1\nattrpath: kubexporter\n"

var logs = map[string]string{
	"2026-10-27": LogHead + "Update 0.9.1 -> 0.10.6 in package.nix\ngo: go.mod requires go >= 1.27.2 (running go 1.26.10; GOTOOLCHAIN=local)\nThe update script for kubexporter-0.9.1 failed with exit code 1\n",
	"2026-11-07": LogHead + "-  version = \"0.9.1\";\n+  version = \"0.10.8\";\nSuccessfully finished processing\nhttps://api.github.com/repos/NixOS/nixpkgs/pulls/584505\n",
	"2026-12-21": LogHead + "UPDATED kubexporter-0.10.8\nThe diff was empty after rewrites.\n",
}

// QueueAt is the time of QueueHTML.
var QueueAt = time.Date(2026, 12, 31, 21, 5, 37, 0, time.UTC)

// New serves the sample data: the queue and the logs of the bot, the GitHub
// API and Hydra, all under one URL. With ghDown the GitHub API answers 403.
// pre lets a test answer a request itself: it returns true when it did.
func New(t *testing.T, ghDown bool, pre func(http.ResponseWriter, *http.Request) bool) *httptest.Server {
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
			fmt.Fprint(w, QueueHTML)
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
	return srv
}
