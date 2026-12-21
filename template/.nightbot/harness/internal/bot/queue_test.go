package bot

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"nightbot/internal/github"
)

var queueNow = time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)

// queueEnv is a repository with a merge queue whose default branch is at commit e0, and a clock.
func queueEnv(t *testing.T) *env {
	t.Helper()
	e := newEnv(t, func(cfg map[string]any) { cfg["merge_queue"] = true })
	e.gh.MergeQueue = true
	e.gh.Required = []string{"test", "lint"}
	e.gh.BranchSHAs["main"] = "e0"
	e.bot.Now = func() time.Time { return queueNow }
	return e
}

// botPR opens one of the bot's pull requests at head and puts it in the queue.
func (e *env) queuedBotPR(branch, head string) *github.PR {
	e.t.Helper()
	pr, _ := e.gh.CreatePR(branch, "main", "a change", "body", false)
	e.gh.AddLabels(pr.Number, "bot:pr")
	e.gh.SetHead(pr.Number, head)
	pr, _ = e.gh.GetPR(pr.Number)
	if err := e.gh.EnableAutoMerge(pr, "", head); err != nil {
		e.t.Fatal(err)
	}
	return pr
}

// build adds a merge-queue CI run of pull request number standing on base, making head.
func (e *env) build(id int64, number int, base, head, status, conclusion string, updated time.Time, jobs ...*github.Job) *github.Run {
	run := &github.Run{ID: id, Name: "CI", Event: "merge_group", Status: status, Conclusion: conclusion,
		HeadBranch: fmt.Sprintf("gh-readonly-queue/main/pr-%d-%s", number, base), HeadSHA: head,
		HTMLURL: fmt.Sprintf("https://ci/%d", id), UpdatedAt: updated,
		HeadRepo: &struct {
			FullName string `json:"full_name"`
		}{FullName: "o/r"}}
	e.gh.Runs[id] = run
	e.gh.Jobs[id] = jobs
	return run
}

func qjob(name, status, conclusion string) *github.Job {
	return &github.Job{Name: name, Status: status, Conclusion: conclusion}
}

func (e *env) setQueueHeads(heads map[int]string, built time.Time) {
	for i, entry := range e.gh.Queue {
		if head, ok := heads[entry.Number]; ok {
			e.gh.Queue[i].Head, e.gh.Queue[i].Built = head, built
		}
	}
}

func TestQueue_ARedRequiredJobOfItsOwnTakesItOutAtOnce(t *testing.T) {
	e := queueEnv(t)
	first := e.queuedBotPR("nightbot/1-a", "a1")
	second := e.queuedBotPR("nightbot/2-b", "b1")
	e.setQueueHeads(map[int]string{first.Number: "c1", second.Number: "c2"}, queueNow.Add(-2*time.Minute))
	e.build(501, first.Number, "e0", "c1", "in_progress", "", queueNow,
		qjob("test", "completed", "failure"), qjob("lint", "in_progress", ""))
	e.build(502, second.Number, "c1", "c2", "in_progress", "", queueNow, qjob("test", "in_progress", ""))

	notes := e.bot.LookAtQueue()
	if len(notes) != 1 || !strings.Contains(notes[0], "took it out of the merge queue and stopped the rest of the build; queued its fix") {
		t.Fatalf("notes: %q", notes)
	}
	if !slices.Equal(e.gh.Dequeued, []int{first.Number}) || !slices.Equal(e.gh.Cancelled, []int64{501}) {
		t.Fatalf("dequeued %v cancelled %v", e.gh.Dequeued, e.gh.Cancelled)
	}
	mem := e.state().Peek(first.Number)
	if mem == nil || mem.CIRun != 501 || !mem.MergeMain || !slices.Contains(e.gh.LabelsOf(first.Number), "bot:revise") {
		t.Fatalf("its fix should be queued: %+v %v", mem, e.gh.LabelsOf(first.Number))
	}
	// The cancelled build's completed event, and the next sweep, change nothing more.
	if err := e.bot.onCI(&Event{WorkflowRun: e.gh.Runs[501]}); err != nil {
		t.Fatal(err)
	}
	if e.state().Peek(first.Number).CIFixes != 1 {
		t.Errorf("one fix for one build: %+v", e.state().Peek(first.Number))
	}
}

func TestQueue_AFailureAJobAheadAlsoHasWaitsForTheBuildAhead(t *testing.T) {
	e := queueEnv(t)
	first := e.queuedBotPR("nightbot/1-a", "a1")
	second := e.queuedBotPR("nightbot/2-b", "b1")
	e.setQueueHeads(map[int]string{first.Number: "c1", second.Number: "c2"}, queueNow.Add(-2*time.Minute))
	e.build(501, first.Number, "e0", "c1", "in_progress", "", queueNow, qjob("test", "in_progress", ""))
	e.build(502, second.Number, "c1", "c2", "in_progress", "", queueNow, qjob("test", "completed", "failure"))

	notes := e.bot.LookAtQueue()
	if len(notes) != 1 || !strings.Contains(notes[0], "waiting for the builds ahead of it") {
		t.Fatalf("notes: %q", notes)
	}
	if len(e.gh.Dequeued) != 0 || len(e.gh.Cancelled) != 0 {
		t.Fatalf("nothing should leave yet: dequeued %v cancelled %v", e.gh.Dequeued, e.gh.Cancelled)
	}
	// Once the build ahead passes the same job, the failure is the second's own.
	e.gh.Jobs[501] = []*github.Job{qjob("test", "completed", "success")}
	e.bot.LookAtQueue()
	if !slices.Equal(e.gh.Dequeued, []int{second.Number}) {
		t.Fatalf("dequeued %v", e.gh.Dequeued)
	}
}

func TestQueue_ABuildThatEndedWithACheckThatNeverReportedGoesBackInOnce(t *testing.T) {
	e := queueEnv(t)
	pr := e.queuedBotPR("nightbot/1-a", "a1")
	e.setQueueHeads(map[int]string{pr.Number: "c1"}, queueNow.Add(-20*time.Minute))
	e.build(501, pr.Number, "e0", "c1", "completed", "cancelled", queueNow.Add(-10*time.Minute),
		qjob("test", "completed", "success"), qjob("lint", "completed", "cancelled"))

	notes := e.bot.LookAtQueue()
	if len(notes) != 1 || !strings.Contains(notes[0], "put it back at the back of it") {
		t.Fatalf("notes: %q", notes)
	}
	if !slices.Equal(e.gh.Dequeued, []int{pr.Number}) || len(e.gh.Queue) != 1 || e.gh.AutoMerge[pr.Number] != "@a1" {
		t.Fatalf("out and back in: dequeued %v queue %v auto-merge %q", e.gh.Dequeued, e.gh.Queue, e.gh.AutoMerge[pr.Number])
	}
	// It sticks again at the same commit of main: out it stays, and a person is asked.
	e.setQueueHeads(map[int]string{pr.Number: "c1"}, queueNow.Add(-20*time.Minute))
	notes = e.bot.LookAtQueue()
	if len(notes) != 1 || !strings.Contains(notes[0], "went back once already") || len(e.gh.Queue) != 0 {
		t.Fatalf("notes %q queue %v", notes, e.gh.Queue)
	}
	if !e.gh.HasComment(pr.Number, "@boss") || !e.gh.HasComment(pr.Number, "queue it again once you have looked") {
		t.Errorf("comments: %q", e.gh.CommentsOn(pr.Number))
	}
	// A new commit of main gives it another go.
	e.gh.BranchSHAs["main"] = "e1"
	e.gh.EnableAutoMerge(pr, "", "a1")
	e.setQueueHeads(map[int]string{pr.Number: "c2"}, queueNow.Add(-20*time.Minute))
	e.build(502, pr.Number, "e1", "c2", "completed", "cancelled", queueNow.Add(-10*time.Minute), qjob("lint", "completed", "cancelled"))
	if notes = e.bot.LookAtQueue(); len(notes) != 1 || !strings.Contains(notes[0], "put it back") {
		t.Fatalf("at a new commit of main: %q", notes)
	}
}

func TestQueue_ABuildThatEndedWithItsOwnRedJobGoesOutAsARedBuild(t *testing.T) {
	e := queueEnv(t)
	pr := e.queuedBotPR("nightbot/1-a", "a1")
	e.setQueueHeads(map[int]string{pr.Number: "c1"}, queueNow.Add(-20*time.Minute))
	e.build(501, pr.Number, "e0", "c1", "completed", "failure", queueNow.Add(-5*time.Minute), qjob("test", "completed", "failure"))

	notes := e.bot.LookAtQueue()
	if len(notes) != 1 || !strings.Contains(notes[0], "waiting on a required check that never reported; queued its fix") {
		t.Fatalf("notes: %q", notes)
	}
	if len(e.gh.Cancelled) != 0 || e.state().Peek(pr.Number).CIRun != 501 {
		t.Fatalf("an ended build is not cancelled, and its fix is queued: %v %+v", e.gh.Cancelled, e.state().Peek(pr.Number))
	}
}

func TestQueue_AnEntryGitHubNeverBuiltGoesOutAndBackIn(t *testing.T) {
	e := queueEnv(t)
	pr := e.queuedBotPR("nightbot/1-a", "a1")
	e.setQueueHeads(map[int]string{pr.Number: "c1"}, queueNow.Add(-2*time.Minute))
	if notes := e.bot.LookAtQueue(); notes != nil || len(e.gh.Dequeued) != 0 {
		t.Fatalf("a ref two minutes old may still get its run: %q", notes)
	}
	e.setQueueHeads(map[int]string{pr.Number: "c1"}, queueNow.Add(-6*time.Minute))
	notes := e.bot.LookAtQueue()
	if len(notes) != 1 || !strings.Contains(notes[0], "never started") || !strings.Contains(notes[0], "put it back") {
		t.Fatalf("notes: %q", notes)
	}
	if !slices.Equal(e.gh.Dequeued, []int{pr.Number}) || e.gh.AutoMerge[pr.Number] != "@a1" {
		t.Fatalf("dequeued %v auto-merge %q", e.gh.Dequeued, e.gh.AutoMerge[pr.Number])
	}
}

func TestQueue_APersonsPullRequestIsToldAndNoFixIsQueued(t *testing.T) {
	e := queueEnv(t)
	n := e.gh.AddIssue("their change", "", "alice")
	e.gh.PRs[n] = &github.PR{Number: n, NodeID: "PR_x", State: "open", User: github.User{Login: "alice"}}
	e.gh.PRs[n].Head.Ref, e.gh.PRs[n].Head.SHA = "feature", "f1"
	e.gh.EnableAutoMerge(e.gh.PRs[n], "", "f1")
	e.setQueueHeads(map[int]string{n: "c1"}, queueNow.Add(-2*time.Minute))
	e.build(501, n, "e0", "c1", "in_progress", "", queueNow, qjob("lint", "completed", "timed_out"))

	notes := e.bot.LookAtQueue()
	if len(notes) != 1 || !strings.HasSuffix(notes[0], "told its author") {
		t.Fatalf("notes: %q", notes)
	}
	if !e.gh.HasComment(n, "Fix it and queue it again") || e.state().Peek(n) != nil {
		t.Fatalf("comments %q state %+v", e.gh.CommentsOn(n), e.state().Peek(n))
	}
}

func TestQueue_AHealthyQueueIsLeftAlone(t *testing.T) {
	e := queueEnv(t)
	pr := e.queuedBotPR("nightbot/1-a", "a1")
	e.setQueueHeads(map[int]string{pr.Number: "c1"}, queueNow.Add(-30*time.Minute))
	e.build(501, pr.Number, "e0", "c1", "in_progress", "", queueNow, qjob("test", "in_progress", ""))
	if notes := e.bot.LookAtQueue(); notes != nil || len(e.gh.Dequeued) != 0 {
		t.Fatalf("notes %q dequeued %v", notes, e.gh.Dequeued)
	}
	e.cfg.MergeQueue = false
	e.gh.Jobs[501] = []*github.Job{qjob("test", "completed", "failure")}
	if notes := e.bot.LookAtQueue(); notes != nil {
		t.Fatalf("without merge_queue the look does nothing: %q", notes)
	}
}
