package track

import (
	"fmt"
	"regexp"
	"strings"
	"time"

	"nixtrack/internal/parse"
)

// derive turns the raw data into the five-stage view for the newest version.
func derive(s *Status) {
	s.Target = s.Master
	raise := func(v string) {
		if v != "" && (s.Target == "" || parse.CmpVer(v, s.Target) > 0) {
			s.Target = v
		}
	}
	if s.Release != nil {
		raise(s.Release.Version)
	}
	if s.Queue != nil {
		for _, e := range s.Queue.Entries {
			raise(e.New)
		}
	}
	if s.Target == "" {
		return
	}
	t := s.Target
	inMaster := s.Master != "" && parse.CmpVer(s.Master, t) >= 0
	for i := range s.Channels {
		c := &s.Channels[i]
		c.Reached = c.Version != "" && parse.CmpVer(c.Version, t) >= 0
	}

	// Newest PR and newest bot run for the target version.
	var pr *PR
	word := regexp.MustCompile(`(^|[\s>v])` + regexp.QuoteMeta(t) + `($|[\s,)])`)
	for i := range s.PRs {
		if p := &s.PRs[i]; word.MatchString(p.Title) && !strings.Contains(strings.ToLower(p.Title), "backport") {
			if pr == nil || (pr.State == "closed" && p.State != "closed") {
				pr = p
			}
		}
	}
	var run *parse.Run
	for i := range s.Runs {
		if s.Runs[i].New == t {
			run = &s.Runs[i]
		}
	}
	if pr == nil && run != nil && run.PR > 0 { // search failed or lagging: the log still has the number
		pr = &PR{Number: run.PR, State: "unknown", URL: fmt.Sprintf("https://github.com/NixOS/nixpkgs/pull/%d", run.PR)}
	}
	if n := len(s.Runs); n > 0 && s.Queue != nil && s.Queue.CycleDays > 0 {
		next := s.Runs[n-1].Time.Add(time.Duration(s.Queue.CycleDays * 24 * float64(time.Hour)))
		s.NextRun = &next
	}

	rel := Stage{ID: "release", Title: "Upstream release", State: "done", Text: "v" + t}
	if s.Release != nil {
		rel.URL = s.Release.URL
		if s.Release.Version == t {
			rel.Detail = "Published " + s.Release.Published.Format("2 Jan 2006")
		}
	}

	picked := inMaster || pr != nil || run != nil
	que := Stage{
		ID:    "queue",
		Title: "Update queue",
		State: "unknown",
		Text:  "Not available",
		URL:   "https://nixpkgs-update-logs.nixos.org/~supervisor/queue.html",
	}
	if s.Queue != nil {
		pos := 0
		for _, e := range s.Queue.Entries {
			pos = e.Position
		}
		switch {
		case picked:
			que.State, que.Text = "done", "Picked up"
			if pos > 0 && !inMaster {
				que.Detail = fmt.Sprintf("Next pass: position %d of %d", pos, s.Queue.Total)
			}
		case pos > 0:
			que.State, que.Text = "active", fmt.Sprintf("Position %d of %d", pos, s.Queue.Total)
			if s.NextRun != nil {
				if s.NextRun.After(s.Checked) {
					que.Detail = "Expected around " + s.NextRun.Format("2 Jan 2006")
				} else {
					que.Detail = "Expected any time now"
				}
			}
		default:
			que.State, que.Text = "pending", "Not in the queue"
		}
	} else if picked {
		que.State, que.Text = "done", "Picked up"
	}

	bot := Stage{ID: "run", Title: "Bot run", State: "pending", Text: "Not tried yet"}
	switch {
	case run != nil:
		bot.URL, bot.Detail = run.URL, run.Time.Format("2 Jan 2006")
		switch run.Outcome {
		case "pr":
			bot.State, bot.Text = "done", "Built, PR opened"
		case "waiting":
			bot.State, bot.Text = "done", "PR already existed"
		case "skipped":
			bot.State, bot.Text = "pending", "Skipped by the bot"
			if inMaster {
				bot.State, bot.Text = "done", "Skipped, updated another way"
			}
		case "running":
			bot.State, bot.Text = "active", "Running"
		default:
			bot.State, bot.Text, bot.Detail = "failed", "Failed "+bot.Detail, run.Reason
		}
		if inMaster && bot.State == "failed" {
			bot.State = "done"
			bot.Text = "Failed, updated another way"
		}
	case inMaster || pr != nil:
		bot.State, bot.Text = "done", "Not needed"
		bot.Detail = "Updated without a bot run"
	}
	if s.Errors["logs"] != "" && run == nil {
		bot.State, bot.Text, bot.Detail = "unknown", "Logs not available", s.Errors["logs"]
	}

	p := Stage{ID: "pr", Title: "Pull request", State: "pending", Text: "Not opened yet"}
	switch {
	case pr != nil:
		p.URL, p.Text = pr.URL, fmt.Sprintf("#%d %s", pr.Number, pr.State)
		switch pr.State {
		case "merged":
			p.State = "done"
			if pr.Merged != nil {
				p.Detail = "Merged " + pr.Merged.Format("2 Jan 2006")
			}
		case "open":
			p.State, p.Detail = "active", "Opened "+pr.Created.Format("2 Jan 2006")
			if pr.Base != "" {
				p.Detail += ", into " + pr.Base
			}
			switch pr.Mergeable {
			case "dirty":
				p.Detail += ", has conflicts"
			case "blocked":
				p.Detail += ", needs review or checks"
			}
		case "closed":
			p.State = "failed"
		default:
			p.State, p.Text = "unknown", fmt.Sprintf("#%d", pr.Number)
			p.Detail = "State not available"
		}
		if inMaster && p.State != "done" {
			p.State = "done"
			if pr.State != "merged" {
				p.Detail = "Version is in master"
			}
		}
	case inMaster:
		p.State, p.Text = "done", "In master"
	case s.Errors["prs"] != "":
		p.State, p.Text, p.Detail = "unknown", "Not available", s.Errors["prs"]
	}

	// Older stable releases normally stay behind, so only the rolling
	// channels decide whether the cycle is finished.
	ch := Stage{
		ID:    "channels",
		Title: "Channels",
		State: "pending",
		Text:  "Waiting for merge",
		URL:   "https://status.nixos.org/",
	}
	got, want := 0, 0
	for _, c := range s.Channels {
		if strings.HasSuffix(c.Name, "unstable") || strings.HasSuffix(c.Name, "-small") {
			want++
			if c.Reached {
				got++
			}
		}
	}
	if inMaster {
		ch.Text = fmt.Sprintf("%d of %d unstable channels", got, want)
		ch.State = "active"
		if got == want && want > 0 {
			ch.State, ch.Text = "done", "In all unstable channels"
		}
	} else if s.Master == "" {
		ch.State, ch.Text = "unknown", "Not available"
	}
	s.Stages = []Stage{rel, que, bot, p, ch}
}
