package bot

// The look at the merge queue, ported from the night bot this one generalizes, where a stuck
// queue once held every pull request behind it for hours. At each sweep, with merge_queue on, the
// bot reads the queue's builds of the default branch and does one of three things:
//
//   - A build with a required job failed, the failure its own: it takes the pull request out of
//     the queue at once and cancels the rest of the build, rather than wait for the slowest job
//     before the queue's required check reports red and lets the pull requests behind it move.
//     The bot's own pull request gets its CI fix queued in the same step; anyone else's is told.
//   - A build that ended without passing while the queue still holds its pull request (a
//     required check that never reported, as when GitHub drops the jobs it gathers) would hold
//     the queue for its whole check timeout: out it goes, as a red build's does when a required
//     job of its own failed, otherwise out and straight back in at the back of the queue.
//   - An entry whose build GitHub never started (it dropped the merge_group event, so its
//     gh-readonly-queue ref stands with no CI run) goes out and back in the same way.
//
// Which build is current, and whose failure it is. The queue builds each pull request on top of
// every one ahead of it, on gh-readonly-queue/<base>/pr-<n>-<sha>, <sha> being the commit the build
// stands on: the head of the build ahead of it, or the base branch's own for the first. So the
// current build of each pull request is its newest on that commit. A job that failed in the k-th
// build may have failed for a pull request ahead of it, whose changes that build holds too, so a
// failure is the k-th's own only when every build ahead of it has already passed that job. The
// walk goes down the queue in order and stops at the first build it cannot read past.
//
// A pull request goes back in once for each commit of the default branch: one that sticks again
// at the same commit stays out, and a person is asked to look.

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"nightbot/internal/github"
	"nightbot/internal/state"
)

const (
	// QueueCheckTimeoutMinutes is how long the queue waits for a required check before it gives
	// up on a build (the ruleset's check_response_timeout_minutes); the look reads a build that
	// ended no longer ago than that.
	QueueCheckTimeoutMinutes = 60
	// queueEndedAfter is how long a build that ended without passing is left to the queue, which
	// takes its pull request out within seconds of a required check reporting red.
	queueEndedAfter = time.Minute
	// queueUnbuiltAfter is how long an entry's gh-readonly-queue ref may stand with no CI run of it
	// before the look takes its build for one GitHub never started; a run appears within seconds.
	queueUnbuiltAfter = 5 * time.Minute
)

var jobRed = []string{"failure", "timed_out", "startup_failure"}
var jobPassed = []string{"success", "skipped", "neutral"}

// queueBuild is a merge-queue build of pull request number, standing on commit base, with its
// jobs (read only while it runs) and the required ones red among them.
type queueBuild struct {
	run    *github.Run
	number int
	base   string
	jobs   []*github.Job
	red    []string
}

func (q *queueBuild) going() bool { return q.run.Status != "completed" }

// stuck says whether the build ended without passing between queueEndedAfter and the check
// timeout before now, while the queue still holds it: it waits on a check that never reported.
func (q *queueBuild) stuck(now time.Time) bool {
	if q.going() || q.run.Conclusion == "success" || q.run.UpdatedAt.IsZero() {
		return false
	}
	ended := now.Sub(q.run.UpdatedAt)
	return ended >= queueEndedAfter && ended < QueueCheckTimeoutMinutes*time.Minute
}

// passed says whether the build passed the job of that name (or passed whole).
func (q *queueBuild) passed(name string) bool {
	if !q.going() {
		return q.run.Conclusion == "success"
	}
	for _, job := range q.jobs {
		if job.Name == name && job.Status == "completed" && slices.Contains(jobPassed, job.Conclusion) {
			return true
		}
	}
	return false
}

// LookAtQueue is the sweep's look at the merge queue: notes of what it did or waits for, nil when
// nothing in the queue is red, stuck or unbuilt.
func (b *Bot) LookAtQueue() []string {
	if !b.Cfg.MergeQueue {
		return nil
	}
	branch := b.Cfg.DefaultBranch
	pattern := regexp.MustCompile("^gh-readonly-queue/" + regexp.QuoteMeta(branch) + `/pr-(\d+)-([0-9a-f]+)$`)
	runs, err := b.GH.QueueRuns()
	if err != nil {
		return []string{"could not list the merge queue's builds: " + err.Error()}
	}
	required := b.requiredChecks()
	now := b.now()
	var builds []*queueBuild
	look := false
	for _, run := range runs {
		found := pattern.FindStringSubmatch(run.HeadBranch)
		if found == nil || run.Name != b.Cfg.CIWorkflow || run.Event != "merge_group" {
			continue
		}
		number, _ := strconv.Atoi(found[1])
		q := &queueBuild{run: run, number: number, base: found[2]}
		if run.Status == "in_progress" {
			q.jobs, _ = b.GH.RunJobs(run.ID)
			q.red = redRequired(q.jobs, required)
		}
		look = look || len(q.red) > 0 || q.stuck(now)
		builds = append(builds, q)
	}
	// A build GitHub never started has no run to make look true, and the builds behind it pass.
	// With nothing red or stuck, the queue's order (a GraphQL query) is read only when a queue ref
	// has no run among the builds, and the walk goes on only for a ref old enough to be one.
	if !look {
		refs, err := b.GH.QueueRefs(branch)
		if err != nil || !slices.ContainsFunc(refs, func(head string) bool {
			return !slices.ContainsFunc(builds, func(q *queueBuild) bool { return q.run.HeadSHA == head })
		}) {
			return nil
		}
	}
	entries, err := b.GH.QueueOrder(branch)
	if err != nil {
		return []string{"could not read the merge queue: " + err.Error()}
	}
	if !look && !slices.ContainsFunc(entries, func(e github.QueueEntry) bool { return unbuiltAfter(e, now) }) {
		return nil
	}
	base, err := b.GH.BranchSHA(branch)
	if err != nil || base == "" {
		return []string{fmt.Sprintf("could not read %s's commit: %v", branch, err)}
	}
	var ahead []*queueBuild
	for _, entry := range entries {
		q := currentBuild(builds, entry.Number, base)
		if q == nil {
			if unbuiltAfter(entry, now) && !b.ranOn(entry.Head) {
				return b.unbuilt(entry.Number, base)
			}
			return nil // not built yet on what is ahead of it: nothing from here on can be read
		}
		if len(q.red) > 0 {
			return b.evacuate(q, ahead)
		}
		if !q.going() && q.run.Conclusion != "success" {
			if q.stuck(now) {
				return b.unstick(q, ahead)
			}
			return nil // it ended red just now: the queue takes it out itself
		}
		ahead = append(ahead, q)
		base = q.run.HeadSHA
	}
	return nil
}

// requiredChecks are the checks the default branch requires: config.json's and GitHub's.
func (b *Bot) requiredChecks() []string {
	required := append([]string(nil), b.Cfg.RequiredChecks...)
	if protection, err := b.GH.Protection(b.Cfg.DefaultBranch); err == nil {
		for _, name := range protection.Checks {
			if !slices.Contains(required, name) {
				required = append(required, name)
			}
		}
	}
	return required
}

func redRequired(jobs []*github.Job, required []string) []string {
	var red []string
	for _, job := range jobs {
		if job.Status == "completed" && slices.Contains(jobRed, job.Conclusion) && slices.Contains(required, job.Name) {
			red = append(red, job.Name)
		}
	}
	return red
}

// unbuiltAfter says whether queue entry e's ref has stood queueUnbuiltAfter by now.
func unbuiltAfter(e github.QueueEntry, now time.Time) bool {
	return e.Head != "" && !e.Built.IsZero() && now.Sub(e.Built) >= queueUnbuiltAfter
}

// ranOn says whether any merge_group run of commit head exists: asked of the commit itself, as a
// build still going may have left the newest runs on a busy day.
func (b *Bot) ranOn(head string) bool {
	runs, err := b.GH.RunsOn(head)
	if err != nil {
		return true // unknown: leave it to the queue
	}
	return slices.ContainsFunc(runs, func(run *github.Run) bool { return run.Event == "merge_group" })
}

// currentBuild is pull request number's newest build on base.
func currentBuild(builds []*queueBuild, number int, base string) *queueBuild {
	var found *queueBuild
	for _, q := range builds {
		if q.number == number && q.base != "" && strings.HasPrefix(base, q.base) && (found == nil || q.run.ID > found.run.ID) {
			found = q
		}
	}
	return found
}

func ticks(names []string) string {
	quoted := make([]string, len(names))
	for i, name := range names {
		quoted[i] = "`" + name + "`"
	}
	return strings.Join(quoted, ", ")
}

// evacuate takes build q's pull request out of the queue when its red required jobs failed for it
// (every build ahead passed them), cancels the rest of a build still going, then queues the bot's
// own pull request's CI fix or tells the author of anyone else's.
func (b *Bot) evacuate(q *queueBuild, ahead []*queueBuild) []string {
	var own []string
	for _, name := range q.red {
		cleared := true
		for _, a := range ahead {
			cleared = cleared && a.passed(name)
		}
		if cleared {
			own = append(own, name)
		}
	}
	if len(own) == 0 {
		return []string{fmt.Sprintf("#%d: %s red in its queue build (run %d); waiting for the builds ahead of it "+
			"to pass the same, since it holds their changes too", q.number, ticks(q.red), q.run.ID)}
	}
	pr, err := b.GH.GetPR(q.number)
	if err != nil || pr.State != "open" || pr.NodeID == "" {
		return nil
	}
	if note := b.dequeue(pr); note != "" {
		return []string{fmt.Sprintf("#%d: %s red in its queue build (run %d), %s, so its check takes it out",
			q.number, ticks(own), q.run.ID, note)}
	}
	did, told := " and stopped the rest of the build", "so I took this out of the queue at once and stopped the rest of that build"
	if !q.going() {
		did = ", which kept it after the build ended, waiting on a required check that never reported"
		told = "and the queue kept this after the build ended, waiting on a required check that never reported, so I took it out"
	} else if err := b.Actions.CancelRun(q.run.ID); err != nil {
		did = fmt.Sprintf(" and could not stop the rest of the build (%v)", err)
	}
	note := fmt.Sprintf("#%d: %s red in its queue build (run %d); took it out of the merge queue%s",
		q.number, ticks(own), q.run.ID, did)
	failed := fmt.Sprintf("The merge queue's build of `%s` with this on top failed %s ([run](%s)), %s",
		b.Cfg.DefaultBranch, ticks(own), q.run.HTMLURL, told)
	if hasLabel(pr.Labels, b.Cfg.Label("pr")) && b.notOurs(pr) == "" {
		if err := b.queueCIFix(pr, q.run, b.Cfg.DefaultBranch, failed); err != nil {
			return []string{note + "; queueing its fix failed: " + err.Error()}
		}
		return []string{note + "; queued its fix"}
	}
	b.say(pr.Number, failed+"; the pull requests behind it go on without it. Fix it and queue it again.")
	return []string{note + "; told its author"}
}

// unstick is the look at build q, which ended without passing while the queue still holds its
// pull request. With a required job of its own red it goes out as a red build's does; with none,
// out and straight back in.
func (b *Bot) unstick(q *queueBuild, ahead []*queueBuild) []string {
	q.jobs, _ = b.GH.RunJobs(q.run.ID)
	if q.red = redRequired(q.jobs, b.requiredChecks()); len(q.red) > 0 {
		return b.evacuate(q, ahead)
	}
	pr, err := b.GH.GetPR(q.number)
	if err != nil || pr.State != "open" || pr.NodeID == "" {
		return nil
	}
	conclusion := q.run.Conclusion
	if conclusion == "" {
		conclusion = "unfinished"
	}
	why := fmt.Sprintf("its queue build (run %d) ended %s with no required job red, the queue waiting on a required "+
		"check that never reported", q.run.ID, conclusion)
	return b.requeue(pr, why, fmt.Sprintf("ended ([run](%s)) without a required check reporting", q.run.HTMLURL))
}

// unbuilt is the look at pull request number, whose queue ref has stood queueUnbuiltAfter with no
// CI run on base: GitHub never started its build, so no check will ever report and the queue
// would hold it, and every pull request behind it, for its whole check timeout.
func (b *Bot) unbuilt(number int, base string) []string {
	pr, err := b.GH.GetPR(number)
	if err != nil || pr.State != "open" || pr.NodeID == "" {
		return nil
	}
	why := fmt.Sprintf("its queue build on %.8s never started: no CI run of it %s after its ref was made", base, queueUnbuiltAfter)
	return b.requeue(pr, why, "never started (GitHub ran no CI for it)")
}

// dequeue takes the pull request out of the queue, and says why not ("" once it is out).
func (b *Bot) dequeue(pr *github.PR) string {
	b.GH.Dequeue(pr) // an error here is most often that it is out already
	in, err := b.GH.InMergeQueue(pr)
	switch {
	case err != nil:
		return "and whether it left the merge queue could not be read (" + err.Error() + ")"
	case in:
		return "and the merge queue kept it"
	}
	return ""
}

// requeue takes pull request pr, stuck in the queue for why, out and straight back in at the back
// of it, once for each commit of the default branch: one that sticks again at the same commit
// stays out, and its author (the operator, for the bot's own) is told its build what.
func (b *Bot) requeue(pr *github.PR, why, what string) []string {
	if note := b.dequeue(pr); note != "" {
		return []string{fmt.Sprintf("#%d: %s, %s", pr.Number, why, note)}
	}
	note := fmt.Sprintf("#%d: %s; took it out of the merge queue", pr.Number, why)
	main, _ := b.GH.BranchSHA(b.Cfg.DefaultBranch)
	st, _, err := b.Store.Load()
	tried := ""
	if err == nil {
		if mem := st.Peek(pr.Number); mem != nil {
			tried = mem.Requeued[pr.Head.SHA]
		}
	}
	if pr.Head.SHA == "" || main == "" || tried == main {
		who := b.mention(pr.User.Login)
		if hasLabel(pr.Labels, b.Cfg.Label("pr")) {
			who = b.operator()
		}
		b.say(pr.Number, fmt.Sprintf("%sThe merge queue's build of `%s` with this on top %s, which would have held "+
			"the queue and every pull request behind it until its check timed out, so I took this out. It went back "+
			"in once already at this commit of `%s` and stuck the same way, so queue it again once you have looked.",
			who, b.Cfg.DefaultBranch, what, b.Cfg.DefaultBranch))
		return []string{note + ", and it went back once already at this commit; asked a person to look"}
	}
	if err := b.GH.EnableAutoMerge(pr, "", pr.Head.SHA); err != nil {
		return []string{fmt.Sprintf("%s, and could not put it back (%v)", note, err)}
	}
	b.Store.Update(fmt.Sprintf("requeue stuck #%d", pr.Number), func(s *state.State) error {
		s.Item(pr.Number).Requeued = map[string]string{pr.Head.SHA: main}
		return nil
	})
	return []string{note + " and put it back at the back of it"}
}
