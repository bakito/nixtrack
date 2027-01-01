// Package parse reads what has no API: the generated table of the update
// queue, the nginx directory index of the bot logs, the plain-text logs and
// the package.nix of a package. It also compares versions.
package parse

import (
	"cmp"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"
)

type QueueEntry struct {
	Position int    `json:"position"`
	Old      string `json:"old,omitempty"`
	New      string `json:"new,omitempty"`
	Source   string `json:"source,omitempty"`
}

type Queue struct {
	Total     int          `json:"total"`
	Updated   string       `json:"updated"`
	CycleDays float64      `json:"cycleDays"`
	Entries   []QueueEntry `json:"entries"`
}

type Run struct {
	Date    string    `json:"date"`
	Time    time.Time `json:"time"`
	URL     string    `json:"url"`
	Outcome string    `json:"outcome"` // pr, current, waiting, skipped, failed, running, unknown
	Old     string    `json:"old,omitempty"`
	New     string    `json:"new,omitempty"`
	PR      int       `json:"pr,omitempty"`
	Reason  string    `json:"reason,omitempty"`
}

var (
	updatedRe = regexp.MustCompile(`last updated:\s*([0-9-]+ [0-9:]+ UTC)`)
	cycleRe   = regexp.MustCompile(`cycle time:\s*([0-9.]+) days`)

	prRe = regexp.MustCompile(
		`(?m)^(?:\S+ )?https://(?:api\.github\.com/repos|github\.com)/NixOS/nixpkgs/pulls?/(\d+)\s*$`,
	)
	// One entry of the list under "There might already be an open PR".
	openPRRe = regexp.MustCompile(
		`(?m)^- (.*)\n\s*URL "?https://(?:api\.github\.com/repos|github\.com)/NixOS/nixpkgs/(?:pull|pulls|issues)/(\d+)`,
	)
	attrRe    = regexp.MustCompile(`(?m)^attrpath: (\S+)`)
	tagRe     = regexp.MustCompile(`^(?:\[[^\]]*\]\s*)+`)
	diffOldRe = regexp.MustCompile(`(?m)^-\s*version = "([^"]+)"`)
	diffNewRe = regexp.MustCompile(`(?m)^\+\s*version = "([^"]+)"`)
	arrowRe   = regexp.MustCompile(`(?:^|[\s"'(])v?(\d+\.[\w.+-]*\w)["']? (?:->|→) ["']?v?(\d+\.[\w.+-]*\w)`)
	pkgVerRe  = regexp.MustCompile(`version\s*=\s*"([^"]+)"`)
	ownerRe   = regexp.MustCompile(`owner\s*=\s*"([^"]+)"`)
	repoRe    = regexp.MustCompile(`repo\s*=\s*"([^"]+)"`)
	numRe     = regexp.MustCompile(`\d+|[a-zA-Z]+`)
)

// queueHead reads the two values above the queue table.
func queueHead(body string) (updated string, cycleDays float64) {
	if m := updatedRe.FindStringSubmatch(body); m != nil {
		updated = m[1]
	}
	if m := cycleRe.FindStringSubmatch(body); m != nil {
		cycleDays, _ = strconv.ParseFloat(m[1], 64)
	}
	return updated, cycleDays
}

// queueRows calls row for every entry of the queue table, in page order, with
// its position, the package and the fields of the payload.
func queueRows(body string, row func(n int, pkg string, payload []string)) {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(body))
	if err != nil {
		return
	}
	doc.Find("tr").Each(func(_ int, tr *goquery.Selection) {
		td := tr.Find("td")
		n, err := strconv.Atoi(strings.TrimSpace(td.Eq(0).Text()))
		if err != nil || td.Length() < 3 {
			return
		}
		row(n, strings.TrimSpace(td.Eq(1).Text()), strings.Fields(td.Eq(2).Text()))
	})
}

func QueuePage(body, pkg string) Queue {
	q := Queue{Entries: []QueueEntry{}}
	q.Updated, q.CycleDays = queueHead(body)
	queueRows(body, func(n int, name string, f []string) {
		q.Total = max(q.Total, n)
		if name != pkg {
			return
		}
		e := QueueEntry{Position: n}
		// "0 1" is the placeholder used by packages with an updateScript.
		if len(f) >= 2 && (f[0] != "0" || f[1] != "1") {
			e.Old, e.New = f[0], f[1]
		}
		if len(f) >= 3 && strings.HasPrefix(f[2], "https://") {
			e.Source = f[2]
		}
		q.Entries = append(q.Entries, e)
	})
	return q
}

// QueueTime parses the "last updated" value of the queue page. The zero time
// means it could not be read.
func QueueTime(updated string) time.Time {
	t, err := time.Parse("2006-01-02 15:04:05 MST", updated)
	if err != nil {
		return time.Time{}
	}
	return t.UTC()
}

// QueuePositions reads the position of every package in one pass, for the
// history. A package with several rows gets the last one, as on the page.
func QueuePositions(body string) (updated time.Time, total int, pos map[string]int) {
	u, _ := queueHead(body)
	pos = map[string]int{}
	queueRows(body, func(n int, name string, _ []string) {
		total = max(total, n)
		pos[name] = n
	})
	return QueueTime(u), total, pos
}

// Index reads the nginx directory listing and returns runs oldest first.
func Index(body, base string) []Run {
	runs := []Run{}
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(body))
	if err != nil {
		return runs
	}
	doc.Find(`a[href$=".log"]`).Each(func(_ int, a *goquery.Selection) {
		date := strings.TrimSuffix(a.AttrOr("href", ""), ".log")
		next := a.Nodes[0].NextSibling // the modification time follows the link as text
		if _, err := time.Parse("2006-01-02", date); err != nil || next == nil {
			return
		}
		f := strings.Fields(next.Data)
		if len(f) < 2 {
			return
		}
		t, err := time.Parse("02-Jan-2006 15:04", f[0]+" "+f[1])
		if err != nil {
			return
		}
		runs = append(runs, Run{Date: date, Time: t, URL: base + date + ".log", Outcome: "unknown"})
	})
	return runs
}

func atoi(s string) int { n, _ := strconv.Atoi(s); return n }

// Log classifies one bot log, using the messages in nixpkgs-update's Update.hs.
// A log that fits no message is "failed"; the caller knows whether it is
// still being written.
func Log(r *Run, body string) {
	if o, n := diffOldRe.FindStringSubmatch(body), diffNewRe.FindStringSubmatch(body); o != nil && n != nil {
		r.Old, r.New = o[1], n[1]
	} else if m := arrowRe.FindStringSubmatch(body); m != nil {
		r.Old, r.New = m[1], m[2]
	}
	has := func(s string) bool { return strings.Contains(body, s) }
	switch {
	case has("There might already be an open PR"), has("An auto update branch exists with an equal or greater version"):
		r.Outcome, r.Reason = "waiting", "An update PR or branch already exists"
		if i := strings.Index(body, "There might already be an open PR"); i >= 0 {
			if r.PR = openPR(body[i:], first(attrRe, body), r.New); r.PR == 0 {
				// Not waiting for anything: the bot took other PRs for this one.
				r.Outcome, r.Reason = "skipped", "The bot found only PRs of other packages"
			}
		}
	case has("Successfully finished processing") && prRe.MatchString(body):
		all := prRe.FindAllStringSubmatch(body, -1)
		r.Outcome, r.PR = "pr", atoi(all[len(all)-1][1])
	case has("The diff was empty after rewrites"), has("Package version did not change"):
		r.Outcome, r.Reason = "current", "No newer version found"
	default:
		r.Outcome, r.Reason = "failed", failReason(body)
	}
}

// openPR picks the PR of the package from the list the bot prints when it
// skips an update. The list is a search by name, so for a short name such as
// go it is mostly, or only, PRs of other packages. A PR counts when its title
// names the package, or a versioned attribute of it (go_1_27) together with
// the new version. A backport is taken only when there is nothing else.
// 0 means that none of the PRs is for the package.
func openPR(list, attr, version string) int {
	if attr == "" {
		return 0
	}
	hasVer, err := regexp.Compile(`(?:^|[^\w.])v?` + regexp.QuoteMeta(version) + `(?:$|[^\w.])`)
	if err != nil {
		return 0
	}
	pr, backport := 0, 0
	for _, m := range openPRRe.FindAllStringSubmatch(list, -1) {
		title := tagRe.ReplaceAllString(m[1], "")
		names, rest, ok := strings.Cut(title, ":")
		if !ok {
			continue
		}
		for n := range strings.SplitSeq(names, ",") {
			n = strings.TrimSpace(n)
			versioned := false
			if suffix, found := strings.CutPrefix(n, attr); found && suffix != "" {
				versioned = (suffix[0] == '_' || suffix[0] >= '0' && suffix[0] <= '9') &&
					version != "" && hasVer.MatchString(rest)
			}
			if n != attr && !versioned {
				continue
			}
			switch {
			case strings.Contains(strings.ToLower(m[1]), "backport"):
				if backport == 0 {
					backport = atoi(m[2])
				}
			case pr == 0:
				pr = atoi(m[2])
			}
		}
	}
	if pr == 0 {
		return backport
	}
	return pr
}

func failReason(body string) string {
	lines := strings.Split(strings.TrimSpace(body), "\n")
	for _, want := range []string{"requires go >=", "hash mismatch", "error", "failed", "exception", "panic"} {
		for _, l := range lines {
			if strings.Contains(strings.ToLower(l), want) {
				return clip(l)
			}
		}
	}
	for _, line := range slices.Backward(lines) {
		l := strings.TrimSpace(line)
		if strings.Trim(l, "{}()[],:;") != "" {
			return clip(l)
		}
	}
	return "No error message found"
}

func clip(s string) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) > 220 {
		return string(r[:220]) + "…"
	}
	return string(r)
}

// Version reads the literal version of a package.nix. It is empty when there
// is none.
func Version(nix string) string { return first(pkgVerRe, nix) }

// Source reads the GitHub owner and repository of a package.nix. Either is
// empty when it is not there as a literal.
func Source(nix string) (owner, repo string) { return first(ownerRe, nix), first(repoRe, nix) }

// ByName is where a package is under pkgs/by-name.
func ByName(attr string) string {
	return "pkgs/by-name/" + strings.ToLower(attr[:min(2, len(attr))]) + "/" + attr + "/package.nix"
}

// Locate finds the file of a package in all-packages.nix, for the packages
// that are not under pkgs/by-name. It follows aliases such as go = go_1_27 to
// the callPackage with the path. Where that ends at a name with no
// callPackage, the path is the one under pkgs/by-name, which may not exist.
// An attribute that all-packages.nix does not define gives "".
func Locate(top, attr string) string {
	const path = `callPackage\s+\.\./([A-Za-z0-9_.+/-]+)`
	for i := range 5 { // aliases in a row; more is a loop
		name := regexp.QuoteMeta(attr)
		// At the top level first: the same name is also an argument of other packages.
		m := match(`(?m)^  `+name+`\s*=\s*(?:([A-Za-z0-9_+-]+);|[^;\n]*?\b`+path+`)`, top)
		if m == nil {
			// Not at the start of a line: inherit ({ go_1_27 = callPackage ...; }) go_1_27;
			if m = match(`[\s{(]`+name+`\s*=\s*()`+path, top); m == nil {
				if i > 0 {
					return ByName(attr)
				}
				return ""
			}
		}
		switch {
		case m[1] != "":
			attr = m[1]
		case strings.Contains(m[2], ".."):
			return ""
		case strings.HasSuffix(m[2], ".nix"):
			return "pkgs/" + m[2]
		default:
			return "pkgs/" + strings.TrimSuffix(m[2], "/") + "/default.nix"
		}
	}
	return ""
}

func match(re, s string) []string {
	r, err := regexp.Compile(re)
	if err != nil {
		return nil
	}
	return r.FindStringSubmatch(s)
}

func first(re *regexp.Regexp, s string) string {
	if m := re.FindStringSubmatch(s); m != nil {
		return m[1]
	}
	return ""
}

// CmpVer compares versions numerically, so 0.10.8 is newer than 0.9.1.
// A letter suffix (1.0.0-rc1) sorts before the plain release.
func CmpVer(a, b string) int {
	x, y := numRe.FindAllString(a, -1), numRe.FindAllString(b, -1)
	for i := range max(len(x), len(y)) {
		p, q := "0", "0"
		if i < len(x) {
			p = x[i]
		}
		if i < len(y) {
			q = y[i]
		}
		pn, pe := strconv.Atoi(p)
		qn, qe := strconv.Atoi(q)
		switch {
		case pe == nil && qe == nil:
			if c := cmp.Compare(pn, qn); c != 0 {
				return c
			}
		case pe != nil && qe != nil:
			if c := cmp.Compare(p, q); c != 0 {
				return c
			}
		case pe != nil:
			return -1
		default:
			return 1
		}
	}
	return 0
}
