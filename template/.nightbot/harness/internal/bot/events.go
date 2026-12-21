package bot

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"

	"nightbot/internal/github"
	"nightbot/internal/state"
)

// Event is the part of a GitHub webhook payload the handlers read.
type Event struct {
	Action      string          `json:"action"`
	Issue       *github.Issue   `json:"issue"`
	Comment     *github.Comment `json:"comment"`
	Review      *github.Review  `json:"review"`
	PullRequest *struct {
		Number int            `json:"number"`
		Title  string         `json:"title"`
		Merged bool           `json:"merged"`
		Labels []github.Label `json:"labels"`
		User   github.User    `json:"user"`
		Head   struct {
			Ref string `json:"ref"`
		} `json:"head"`
	} `json:"pull_request"`
	Label       *github.Label `json:"label"`
	Assignee    *github.User  `json:"assignee"`
	Sender      github.User   `json:"sender"`
	WorkflowRun *github.Run   `json:"workflow_run"`
}

// ReadEvent reads the payload GitHub Actions left at GITHUB_EVENT_PATH.
func ReadEvent(path string) (*Event, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	ev := &Event{}
	return ev, json.Unmarshal(data, ev)
}

// Handle answers one event.
func (b *Bot) Handle(name string, ev *Event) error {
	switch name {
	case "issue_comment", "pull_request_review_comment":
		if ev.Comment == nil || (ev.Action != "created" && ev.Action != "edited") {
			return nil
		}
		number, isPR := 0, false
		if ev.Issue != nil {
			number, isPR = ev.Issue.Number, ev.Issue.IsPR()
		} else if ev.PullRequest != nil {
			number, isPR = ev.PullRequest.Number, true
		}
		return b.onComment(number, isPR, ev.Comment.ID, name == "pull_request_review_comment",
			ev.Comment.User.Login, ev.Comment.AuthorAssociation, ev.Comment.Body)
	case "pull_request_review":
		if ev.Review == nil || ev.PullRequest == nil {
			return nil
		}
		return b.onReview(ev)
	case "issues", "pull_request":
		return b.onIssueEvent(ev)
	case "workflow_run":
		return b.onCI(ev)
	}
	b.logf("%s: nothing to do", name)
	return nil
}

// Command is one instruction in a comment.
type Command struct {
	Verb  string
	Args  []string
	Text  string // the rest of the line (or of the comment, for a mention)
	Force bool
}

var fenceLine = regexp.MustCompile("^\\s*(```|~~~)")

// ParseCommands reads the commands in a comment: lines that start with the prefix
// (`/nightbot build --force`), or, with none, a mention of the bot, which is one "mention"
// command holding the comment's text. Quoted lines and code blocks are skipped.
func ParseCommands(body, prefix, botLogin string) []Command {
	var commands []Command
	var plain []string
	inFence := false
	for _, line := range strings.Split(body, "\n") {
		if fenceLine.MatchString(line) {
			inFence = !inFence
			continue
		}
		trimmed := strings.TrimSpace(line)
		if inFence || strings.HasPrefix(trimmed, ">") {
			continue
		}
		plain = append(plain, line)
		fields := strings.Fields(trimmed)
		if len(fields) == 0 || !strings.EqualFold(fields[0], prefix) {
			continue
		}
		c := Command{Verb: "help"}
		if len(fields) > 1 {
			c.Verb = strings.ToLower(fields[1])
			for _, f := range fields[2:] {
				if f == "--force" {
					c.Force = true
				} else {
					c.Args = append(c.Args, f)
				}
			}
			rest := strings.TrimSpace(trimmed[len(fields[0]):])
			c.Text = strings.TrimSpace(rest[len(fields[1]):])
		}
		commands = append(commands, c)
	}
	if len(commands) > 0 {
		return commands
	}
	login := strings.TrimSuffix(botLogin, "[bot]")
	mention := regexp.MustCompile(`(?i)(^|[^\w@/-])@` + regexp.QuoteMeta(login) + `\b`)
	text := strings.Join(plain, "\n")
	if login != "" && mention.MatchString(text) {
		rest := strings.TrimSpace(mention.ReplaceAllString(text, "$1"))
		return []Command{{Verb: "mention", Text: rest}}
	}
	return nil
}

// onComment answers the commands in a comment or a review's body.
func (b *Bot) onComment(number int, isPR bool, id int64, reviewComment bool, author, association, body string) error {
	if b.isBot(author) || strings.Contains(body, Marker) {
		return nil
	}
	commands := ParseCommands(body, b.Cfg.CommandPrefix, b.Cfg.BotLogin)
	if len(commands) == 0 {
		return nil
	}
	if !b.Trusted(author, association) {
		b.logf("ignored @%s's command on #%d: not on the trust list", author, number)
		return nil
	}
	handled := false
	if _, err := b.Store.Update(fmt.Sprintf("comment %d", id), func(s *state.State) error {
		handled = s.WasHandled(id)
		s.MarkHandled(id)
		return nil
	}); err != nil {
		return err
	}
	if handled {
		return nil
	}
	if id > 0 {
		b.GH.AddReaction(id, "eyes", reviewComment)
	}
	var replies []string
	kick := false
	for _, c := range commands {
		reply, start := b.run(c, number, isPR, id, author)
		if reply != "" {
			replies = append(replies, reply)
		}
		kick = kick || start
	}
	if len(replies) > 0 {
		b.say(number, b.mention(author)+strings.Join(replies, "\n\n"))
	}
	if kick {
		b.Kick()
	}
	return nil
}

// run carries out one command; it returns the reply and whether a run may need starting.
func (b *Bot) run(c Command, number int, isPR bool, commentID int64, author string) (string, bool) {
	p := b.Cfg.CommandPrefix
	switch c.Verb {
	case "help":
		return b.help(), false
	case "status":
		snap, err := b.Snapshot(false)
		if err != nil {
			return "I could not read my state: " + err.Error(), false
		}
		return b.StatusMarkdown(snap, false), false
	case "ask":
		return b.queueQuestion(number, isPR, commentID, author, c.Text)
	case "mention":
		if isPR && b.isBotPR(number) {
			return b.queueRevision(number, author, c.Text)
		}
		return b.queueQuestion(number, isPR, commentID, author, c.Text)
	case "revise":
		if !isPR || !b.isBotPR(number) {
			return "`revise` works on my own pull requests; on an issue, use `" + p + " build`.", false
		}
		return b.queueRevision(number, author, c.Text)
	case "build":
		if isPR {
			if !b.isBotPR(number) {
				return "I only build issues and revise my own pull requests; `" + p + " review` reviews this one.", false
			}
			return b.queueRevision(number, author, firstNonEmpty(c.Text, "Build this again: see the thread."))
		}
		return b.queueBuild(number, c.Force)
	case "review":
		if !isPR {
			return "`review` works on pull requests.", false
		}
		if err := b.GH.AddLabels(number, b.Cfg.Label("review")); err != nil {
			return "I could not queue the review: " + err.Error(), false
		}
		if c.Force {
			b.Force(number, "review")
			return "Reviewing now.", false
		}
		return "Queued a review run.", true
	case "stop":
		return b.stop(number), false
	case "rebuild":
		return b.rebuild(number, isPR)
	case "forget":
		b.Store.Update(fmt.Sprintf("forget #%d", number), func(s *state.State) error {
			if mem := s.Peek(number); mem != nil {
				mem.Failures, mem.CIFixes, mem.Audits = 0, 0, 0
			}
			return nil
		})
		return "Forgot this item's failures.", false
	case "halt", "start":
		halt := c.Verb == "halt"
		b.Store.Update(c.Verb, func(s *state.State) error {
			s.Halted, s.HaltedBy = halt, ""
			if halt {
				s.HaltedBy = "@" + author
			}
			return nil
		})
		if halt {
			return "Halted: no new run starts until `" + p + " start`. Runs going now finish.", false
		}
		return "Started again.", true
	case "suspend", "resume":
		if len(c.Args) == 0 {
			return fmt.Sprintf("Which provider? `%s %s <provider>`", p, c.Verb), false
		}
		id := c.Args[0]
		if _, ok := b.Cfg.Providers.Providers[id]; !ok {
			return fmt.Sprintf("There is no provider %q; `%s status` lists them.", id, p), false
		}
		reason := firstNonEmpty(strings.TrimSpace(strings.TrimPrefix(c.Text, id)), "by @"+author)
		b.Store.Update(c.Verb+" "+id, func(s *state.State) error {
			if s.Suspended == nil {
				s.Suspended = map[string]string{}
			}
			if c.Verb == "suspend" {
				s.Suspended[id] = reason
			} else {
				delete(s.Suspended, id)
			}
			return nil
		})
		if c.Verb == "suspend" {
			return fmt.Sprintf("Suspended %s: it starts no new run until `%s resume %s`.", id, p, id), false
		}
		return fmt.Sprintf("Resumed %s.", id), true
	}
	return fmt.Sprintf("I do not know `%s`.\n\n%s", c.Verb, b.help()), false
}

func (b *Bot) help() string {
	p := b.Cfg.CommandPrefix
	return strings.Join([]string{
		"| Command | What it does |", "|---|---|",
		"| `" + p + " build [--force]` | queue this issue (`--force`: start now, outside the providers' hours) |",
		"| `" + p + " ask <question>`, or `@" + strings.TrimSuffix(b.Cfg.BotLogin, "[bot]") + " <question>` | a question, answered by the cheapest model free (a weak one first) |",
		"| `" + p + " revise <change>`, or a mention on my pull request | change my pull request |",
		"| `" + p + " review [--force]` | an adversarial review of a pull request |",
		"| `" + p + " stop` | stop work on this item |",
		"| `" + p + " rebuild` | start this item over from the default branch |",
		"| `" + p + " forget` | forget this item's failures |",
		"| `" + p + " status` | what runs, the providers and the queue |",
		"| `" + p + " halt` / `start` | stop or restart every new run |",
		"| `" + p + " suspend <provider> [why]` / `resume <provider>` | stop or restart one provider |",
	}, "\n")
}

// isBotPR says whether a pull request is the bot's own: its label, and a branch of its own here.
func (b *Bot) isBotPR(number int) bool {
	pr, err := b.GH.GetPR(number)
	return err == nil && hasLabel(pr.Labels, b.Cfg.Label("pr")) && b.notOurs(pr) == ""
}

func (b *Bot) queueQuestion(number int, isPR bool, commentID int64, author, text string) (string, bool) {
	if strings.TrimSpace(text) == "" {
		return "What is the question? `" + b.Cfg.CommandPrefix + " ask <question>`", false
	}
	_, err := b.Store.Update(fmt.Sprintf("question on #%d", number), func(s *state.State) error {
		for _, q := range s.Queries {
			if q.CommentID == commentID {
				return nil
			}
		}
		s.Queries = append(s.Queries, &state.Query{ID: fmt.Sprint(commentID), Number: number, IsPR: isPR,
			CommentID: commentID, Author: author, Text: text, Created: b.now()})
		return nil
	})
	if err != nil {
		return "I could not queue the question: " + err.Error(), false
	}
	return "", true // the 👀 says it is queued; the answer is the reply
}

func (b *Bot) queueRevision(number int, author, text string) (string, bool) {
	_, err := b.Store.Update(fmt.Sprintf("revision of #%d", number), func(s *state.State) error {
		mem := s.Item(number)
		mem.Notes = append(mem.Notes, "@"+author+" asked: "+text)
		return nil
	})
	if err == nil {
		err = b.GH.AddLabels(number, b.Cfg.Label("revise"))
	}
	if err != nil {
		return "I could not queue the revision: " + err.Error(), false
	}
	return "Queued a revision.", true
}

func (b *Bot) queueBuild(number int, force bool) (string, bool) {
	issue, err := b.GH.GetIssue(number)
	if err != nil {
		return "I could not read this issue: " + err.Error(), false
	}
	if issue.HasLabel("human") {
		return "This carries `human`, which keeps me off it; take the label off first.", false
	}
	if err := b.GH.AddLabels(number, b.Cfg.Label("build")); err != nil {
		return "I could not queue it: " + err.Error(), false
	}
	if force {
		if err := b.Force(number, "auto"); err != nil {
			return "Queued, but I could not start a run now: " + err.Error(), false
		}
		return "Starting a run for this now.", false
	}
	return "Queued. " + b.position(number), true
}

// position says where an item stands in the queue and who takes it.
func (b *Bot) position(number int) string {
	snap, err := b.Snapshot(false)
	if err != nil {
		return ""
	}
	for i, as := range snap.Assignments {
		if as.Item.Number == number && as.Item.Query == nil {
			if as.Provider != nil {
				return fmt.Sprintf("%s (%s) takes it at the next run.", as.Provider.ID, as.Seat.Model)
			}
			return fmt.Sprintf("It is number %d in the queue; it waits on: %s.", i+1, as.Waits)
		}
	}
	return ""
}

// stop takes an item out of the queue and cancels the run that holds it.
func (b *Bot) stop(number int) string {
	for _, name := range []string{"build", "revise", "review", "building"} {
		b.GH.RemoveLabel(number, b.Cfg.Label(name))
	}
	var cancel []int64
	b.Store.Update(fmt.Sprintf("stop #%d", number), func(s *state.State) error {
		cancel = nil
		for key, claim := range s.Running {
			if claim.Number == number {
				if claim.RunID != 0 {
					cancel = append(cancel, claim.RunID)
				}
				delete(s.Running, key)
			}
		}
		kept := s.Queries[:0]
		for _, q := range s.Queries {
			if q.Number != number {
				kept = append(kept, q)
			}
		}
		s.Queries = kept
		return nil
	})
	for _, id := range cancel {
		if err := b.Actions.CancelRun(id); err != nil {
			b.logf("cancel run %d: %v", id, err)
		}
	}
	if len(cancel) > 0 {
		return "Stopped, and cancelled the run that held it."
	}
	return "Stopped: it is out of the queue."
}

// rebuild starts an item over: its branch deleted (which closes its pull request), its memory
// cleared, the issue queued again.
func (b *Bot) rebuild(number int, isPR bool) (string, bool) {
	issue := number
	st, _, err := b.Store.Load()
	if err != nil {
		return "I could not read my state: " + err.Error(), false
	}
	if mem := st.Peek(number); isPR {
		if mem == nil || mem.Issue == 0 {
			return "I do not know which issue this pull request builds; use `rebuild` on the issue.", false
		}
		issue = mem.Issue
	}
	b.stop(issue)
	var branches []string
	for _, n := range []int{number, issue} {
		if mem := st.Peek(n); mem != nil && mem.Branch != "" {
			branches = append(branches, mem.Branch)
		}
		if mem := st.Peek(n); mem != nil && mem.PR != 0 {
			b.stop(mem.PR)
		}
	}
	for _, branch := range branches {
		if err := b.GH.DeleteBranch(branch); err != nil {
			b.logf("delete %s: %v", branch, err)
		}
	}
	b.Store.Update(fmt.Sprintf("rebuild #%d", issue), func(s *state.State) error {
		if mem := s.Peek(issue); mem != nil && mem.PR != 0 {
			delete(s.Items, state.Key(mem.PR))
		}
		delete(s.Items, state.Key(issue))
		return nil
	})
	if issue != number {
		b.say(number, fmt.Sprintf("Starting #%d over from %s; this pull request closes with its branch.", issue, b.Cfg.DefaultBranch))
	}
	b.GH.AddLabels(issue, b.Cfg.Label("build"))
	return fmt.Sprintf("Starting #%d over from %s.", issue, b.Cfg.DefaultBranch), true
}

// onReview queues a revision when a trusted person requests changes on the bot's pull request,
// and answers commands in a review's body.
func (b *Bot) onReview(ev *Event) error {
	r, pr := ev.Review, ev.PullRequest
	if ev.Action != "submitted" || b.isBot(r.User.Login) {
		return nil
	}
	if !strings.EqualFold(r.State, "changes_requested") || !hasLabel(pr.Labels, b.Cfg.Label("pr")) {
		return b.onComment(pr.Number, true, -r.ID, false, r.User.Login, r.AuthorAssociation, r.Body)
	}
	if !b.Trusted(r.User.Login, r.AuthorAssociation) {
		return nil
	}
	text := firstNonEmpty(r.Body, "(no summary)") + "\n\n(Read this review's inline comments on the pull request too.)"
	reply, start := b.queueRevision(pr.Number, r.User.Login, "changes requested in a review: "+text)
	b.say(pr.Number, reply)
	if start {
		b.Kick()
	}
	return nil
}

func (b *Bot) onIssueEvent(ev *Event) error {
	switch {
	case ev.Action == "labeled" && ev.Label != nil && ev.Issue != nil && ev.Label.Name == b.Cfg.Label("build"):
		if b.isBot(ev.Sender.Login) || ev.Issue.IsPR() {
			return nil
		}
		if ev.Issue.HasLabel("human") {
			b.say(ev.Issue.Number, "This carries `human` too, which keeps me off it; take that off and I will build it.")
			return nil
		}
		b.say(ev.Issue.Number, "Queued. "+b.position(ev.Issue.Number))
		b.Kick()
	case ev.Action == "labeled" && ev.Label != nil && !b.isBot(ev.Sender.Login) &&
		(ev.Label.Name == b.Cfg.Label("revise") || ev.Label.Name == b.Cfg.Label("review")):
		b.Kick()
	case ev.Action == "assigned" && ev.Assignee != nil && b.isBot(ev.Assignee.Login) && ev.Issue != nil && !ev.Issue.IsPR():
		// The label's own event is the bot's, which it ignores, so the reply and the run start here.
		reply, start := b.queueBuild(ev.Issue.Number, false)
		b.say(ev.Issue.Number, reply)
		if start {
			b.Kick()
		}
	case ev.Action == "closed" && ev.PullRequest != nil && hasLabel(ev.PullRequest.Labels, b.Cfg.Label("pr")):
		number := ev.PullRequest.Number
		_, err := b.Store.Update(fmt.Sprintf("closed #%d", number), func(s *state.State) error {
			if mem := s.Peek(number); mem != nil && mem.Issue != 0 {
				if parent := s.Peek(mem.Issue); parent != nil {
					parent.PR = 0
					if ev.PullRequest.Merged {
						delete(s.Items, state.Key(mem.Issue))
					}
				}
			}
			delete(s.Items, state.Key(number))
			outcome := "closed"
			if ev.PullRequest.Merged {
				outcome = "merged"
			}
			s.Record(&state.Entry{At: b.now(), Number: number, Action: "merge", Outcome: outcome, PR: number})
			return nil
		})
		return err
	}
	return nil
}

// queueBranch is the temporary branch a merge queue tests a pull request on:
// gh-readonly-queue/<base>/pr-<number>-<sha>, where <sha> is the commit the build stands on (the
// head of the build ahead of it, or the base branch's own for the first), not the pull request's.
var queueBranch = regexp.MustCompile(`^gh-readonly-queue/(.+)/pr-(\d+)-([0-9a-f]{7,40})$`)

// onCI queues a CI fix when a required workflow fails on the bot's pull request, or on its entry
// in the merge queue, which tests it on top of the newest default branch and the pull requests
// queued ahead of it: that fix merges the default branch in first.
func (b *Bot) onCI(ev *Event) error {
	run := ev.WorkflowRun
	if run == nil || run.Name != b.Cfg.CIWorkflow || run.HeadRepo == nil || !strings.EqualFold(run.HeadRepo.FullName, b.Cfg.Repo) {
		return nil // not CI of a branch here (a fork's branch of the same name is not)
	}
	switch run.Conclusion {
	case "failure", "timed_out":
	default:
		return nil
	}
	var pr *github.PR
	var err error
	queued := queueBranch.FindStringSubmatch(run.HeadBranch)
	switch {
	case queued != nil:
		number, _ := strconv.Atoi(queued[2])
		if pr, err = b.GH.GetPR(number); err != nil {
			return err
		}
		if pr.State != "open" {
			return nil
		}
		// A build fails for a pull request ahead of this one too, whose changes it holds: the
		// queue then takes that one out and builds this one again without it. Only a pull request
		// the queue took out failed for itself.
		in, err := b.GH.InMergeQueue(pr)
		if err != nil {
			return fmt.Errorf("whether #%d is still in the merge queue: %w", number, err)
		}
		if in {
			b.logf("#%d: still in the merge queue, built again without what failed ahead of it", number)
			return nil
		}
		return b.queueCIFix(pr, run, queued[1], "")
	case strings.HasPrefix(run.HeadBranch, b.Cfg.BranchPrefix):
		if pr, err = b.GH.FindPR(run.HeadBranch); err != nil || pr == nil {
			return err
		}
		if pr.Head.SHA != "" && run.HeadSHA != "" && pr.Head.SHA != run.HeadSHA {
			return nil // CI of an older head
		}
		return b.queueCIFix(pr, run, "", "")
	}
	return nil
}

// queueCIFix queues the CI fix of the bot's pull request for its red run: on the pull request's
// own head, or (queueBase set) on its merge-queue build on top of that branch. failed, when set,
// says how the queue build failed instead of the usual note. One fix per run; past max_ci_fixes
// the pull request goes to a person.
func (b *Bot) queueCIFix(pr *github.PR, run *github.Run, queueBase, failed string) error {
	if !hasLabel(pr.Labels, b.Cfg.Label("pr")) || hasLabel(pr.Labels, "human") || b.notOurs(pr) != "" {
		return nil
	}
	note := fmt.Sprintf("CI failed on %.12s: %s. Its failing jobs' logs follow.", run.HeadSHA, run.HTMLURL)
	if queueBase != "" {
		if failed == "" {
			failed = fmt.Sprintf("CI failed in the merge queue (%s)", run.HTMLURL)
		}
		note = fmt.Sprintf("%s: the change does not hold on top of the newest %s "+
			"and the pull requests queued ahead of it. The harness merged %s in first; fix what fails now. "+
			"Its failing jobs' logs follow.", failed, queueBase, queueBase)
	}
	fixes := 0
	_, err := b.Store.Update(fmt.Sprintf("CI failed on #%d", pr.Number), func(s *state.State) error {
		mem := s.Item(pr.Number)
		if mem.CIRun == run.ID {
			fixes = -1
			return nil
		}
		mem.CIFixes++
		fixes = mem.CIFixes
		if fixes <= b.Cfg.MaxCIFixes {
			mem.CIRun = run.ID
			mem.Notes = append(mem.Notes, note)
			mem.MergeMain = mem.MergeMain || queueBase != ""
		}
		return nil
	})
	if err != nil || fixes < 0 {
		return err
	}
	if fixes > b.Cfg.MaxCIFixes {
		b.GH.AddLabels(pr.Number, "human")
		b.say(pr.Number, fmt.Sprintf("%sCI failed again after %d fixes ([run](%s)), so this is yours now (`human`).",
			b.operator(), b.Cfg.MaxCIFixes, run.HTMLURL))
		return nil
	}
	b.GH.AddLabels(pr.Number, b.Cfg.Label("revise"))
	where := "CI failed"
	if queueBase != "" {
		where = "CI failed in the merge queue"
	}
	b.say(pr.Number, fmt.Sprintf("%s ([run](%s)); queued a fix (%d of %d).", where, run.HTMLURL, fixes, b.Cfg.MaxCIFixes))
	b.Kick()
	return nil
}
