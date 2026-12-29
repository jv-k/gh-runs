package feed

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/sebdah/goldie/v2"

	"github.com/jv-k/gh-runs/v2/internal/domain"
	"github.com/jv-k/gh-runs/v2/internal/filter"
	"github.com/jv-k/gh-runs/v2/internal/governor"
	"github.com/jv-k/gh-runs/v2/internal/ops"
)

// The goldens render the Feed's frame from held state alone, at R4a's 100 columns, with
// no terminal and no network (R36, AC19). lipgloss v2 renders truecolour regardless of
// the environment, so these bytes are stable on any machine (ADR-0013). Run with
// -update to regenerate: go test ./internal/tui/feed/ -run Golden -update.

// discovered feeds the capability gate a repository's permissions (R17, R18, R21).
func discovered(m Model, repos ...domain.Repo) Model {
	m, _ = m.Update(ReposDiscovered(repos))
	return m
}

func repo(owner, name string, push, archived bool) domain.Repo {
	return domain.Repo{
		ID:          repoID(owner, name),
		Permissions: domain.Permissions{Push: push},
		Archived:    archived,
	}
}

// TestGoldenRowRendering fixes R36's first case: Status and Conclusion in their own
// cells, an empty Conclusion below an in_progress row, and a Conclusion carried by a
// completed row (R4, R5, R6).
func TestGoldenRowRendering(t *testing.T) {
	m := newFeed(100, 4)
	id := repoID("home-assistant", "core")
	m = discovered(m, repo("home-assistant", "core", true, false))
	m = feedRuns(m, id,
		mkRun(29516338954, "home-assistant", "core", "CI", domain.StatusInProgress, "", t0),
		mkRun(29516338001, "home-assistant", "core", "Release", domain.StatusCompleted, domain.ConclusionSuccess, t0.Add(-time.Hour)),
	)
	goldie.New(t).Assert(t, "row_rendering", []byte(m.View()))
}

// TestGoldenRelativeTimestamps fixes [settings] R10's opt-in rendering: the two rows
// TestGoldenRowRendering paints, with the STARTED column carrying each Run's age instead of
// its instant. It is the golden that proves R4a's "narrower, never wider", because the
// column keeps its measured 20 and the ages sit inside it.
//
// The second Run starts three days before t0 rather than the hour before it that
// TestGoldenRowRendering uses, and that difference is the point of the case. The clock reads
// three hours after t0, so an hour before t0 renders "4h" and lands in the same bucket as the
// first row. Three days lands in the next one up, so the golden fixes two units rather than
// one, and a bucket boundary that moved would show here.
func TestGoldenRelativeTimestamps(t *testing.T) {
	m := relativeFeed(100, 4)
	id := repoID("home-assistant", "core")
	m = discovered(m, repo("home-assistant", "core", true, false))
	m = feedRuns(m, id,
		mkRun(29516338954, "home-assistant", "core", "CI", domain.StatusInProgress, "", t0),
		mkRun(29516338001, "home-assistant", "core", "Release", domain.StatusCompleted, domain.ConclusionSuccess, t0.Add(-3*24*time.Hour)),
	)
	goldie.New(t).Assert(t, "relative_timestamps", []byte(m.View()))
}

// TestGoldenCancellationRequested fixes run-lifecycle AC5's frame. A test over the model can
// assert that the mark is held; only a golden proves the row still says in_progress with an
// empty Conclusion beside the marker, which is the whole of what R4 permits a 202 to claim.
// The second Run is in the same repository and unmarked, so the gutter is shown to be a
// per-row state and not a mode the whole list enters.
func TestGoldenCancellationRequested(t *testing.T) {
	m := newFeed(100, 5)
	id := repoID("cli", "cli")
	m = discovered(m, repo("cli", "cli", true, false))
	running := mkRun(29516338954, "cli", "cli", "CI", domain.StatusInProgress, "", t0)
	m = feedRuns(m, id,
		running,
		mkRun(29516338001, "cli", "cli", "Release", domain.StatusInProgress, "", t0.Add(-time.Hour)),
	)
	m = m.Update2(ops.Progress{
		Op:   ops.OpCancel,
		Kind: ops.KindRun,
		Sum:  ops.Summary{Total: 1, Acted: 1, Succeeded: []ops.Item{ops.RunItem(running)}},
		Done: true,
	})
	goldie.New(t).Assert(t, "cancellation_requested", []byte(m.View()))
}

// TestGoldenCapLabel fixes R36's second case: R24's honest cap label, "1,000 of
// ~18,258", with no bare 18,258 anywhere (AC10).
func TestGoldenCapLabel(t *testing.T) {
	m := newFeed(100, 5)
	id := repoID("cli", "cli")
	m = discovered(m, repo("cli", "cli", true, false))
	m = feedRuns(m, id,
		mkRun(1, "cli", "cli", "CI", domain.StatusCompleted, domain.ConclusionSuccess, t0),
		mkRun(2, "cli", "cli", "CI", domain.StatusCompleted, domain.ConclusionFailure, t0.Add(-time.Hour)),
	)
	// One filtered repository, reachable 1,000 of a claimed 18,258 (R24, held state).
	m.totals[id.String()] = capTotal{reachable: 1000, claimed: 18258}
	goldie.New(t).Assert(t, "cap_label", []byte(m.View()))

	// The count names the capped repositories, not all repositories in the Feed.
	m.totals[repoID("cli", "other").String()] = capTotal{reachable: 2, claimed: 2}
	view := m.View()
	if !strings.Contains(view, "1 repo capped") {
		t.Fatalf("one capped repository should use the singular:\n%s", view)
	}
	goldie.New(t).Assert(t, "cap_label_one_capped", []byte(view))
}

// TestGoldenActionStates fixes R36's third case: the four action states the gate
// distinguishes, offered, read-only, not-yet-known and permanently read-only, each
// visibly different (R17, R18, R21).
func TestGoldenActionStates(t *testing.T) {
	m := newFeed(100, 6)
	offered := repoID("acme", "offered")
	readonly := repoID("acme", "readonly")
	unknown := repoID("acme", "unknown")
	archived := repoID("acme", "archived")
	// Enumeration has reached three of the four; the fourth stays not-yet-known (R18).
	m = discovered(m,
		repo("acme", "offered", true, false),
		repo("acme", "readonly", false, false),
		repo("acme", "archived", true, true),
	)
	m = feedRuns(m, offered, mkRun(1, "acme", "offered", "CI", domain.StatusCompleted, domain.ConclusionSuccess, t0))
	m = feedRuns(m, readonly, mkRun(2, "acme", "readonly", "CI", domain.StatusCompleted, domain.ConclusionSuccess, t0.Add(-time.Hour)))
	m = feedRuns(m, unknown, mkRun(3, "acme", "unknown", "CI", domain.StatusCompleted, domain.ConclusionSuccess, t0.Add(-2*time.Hour)))
	m = feedRuns(m, archived, mkRun(4, "acme", "archived", "CI", domain.StatusCompleted, domain.ConclusionSuccess, t0.Add(-3*time.Hour)))
	goldie.New(t).Assert(t, "action_states", []byte(m.View()))
}

// TestGoldenDeferredInsertion fixes R36's fourth case: the deferred-insertion affordance
// reads exactly "3 new runs" (R11, AC3).
func TestGoldenDeferredInsertion(t *testing.T) {
	m := newFeed(100, 5)
	id := repoID("acme", "api")
	m = discovered(m, repo("acme", "api", true, false))
	m = feedRuns(m, id,
		mkRun(100, "acme", "api", "CI", domain.StatusCompleted, domain.ConclusionSuccess, t0),
		mkRun(101, "acme", "api", "CI", domain.StatusCompleted, domain.ConclusionSuccess, t0.Add(-time.Hour)),
	)
	m = m.Update2(press("down")) // engage the list so an arrival defers (R10)
	m = feedRuns(m, id,
		mkRun(200, "acme", "api", "CI", domain.StatusQueued, "", t0.Add(3*time.Hour)),
		mkRun(201, "acme", "api", "CI", domain.StatusQueued, "", t0.Add(2*time.Hour)),
		mkRun(202, "acme", "api", "CI", domain.StatusQueued, "", t0.Add(time.Hour)),
		mkRun(100, "acme", "api", "CI", domain.StatusCompleted, domain.ConclusionSuccess, t0),
		mkRun(101, "acme", "api", "CI", domain.StatusCompleted, domain.ConclusionSuccess, t0.Add(-time.Hour)),
	)
	goldie.New(t).Assert(t, "deferred_insertion", []byte(m.View()))
}

// TestGoldenPausedBanner fixes R30's exhaustion banner: paused, when it resumes
// ("resumes 14:32"), and what it is showing and as of when (local-store R7).
func TestGoldenPausedBanner(t *testing.T) {
	m := newFeed(100, 5)
	id := repoID("acme", "api")
	m = discovered(m, repo("acme", "api", true, false))
	m = feedRuns(m, id,
		mkRun(1, "acme", "api", "CI", domain.StatusInProgress, "", t0),
		mkRun(2, "acme", "api", "CI", domain.StatusCompleted, domain.ConclusionSuccess, t0.Add(-time.Hour)),
	)
	m, _ = m.Update(governor.Readout{
		Exhausted: true,
		Reset:     time.Date(2026, 7, 19, 14, 32, 0, 0, time.UTC),
	})
	m, _ = m.Update(RevalidatedAt(time.Date(2026, 7, 19, 14, 1, 0, 0, time.UTC)))
	goldie.New(t).Assert(t, "paused_banner", []byte(m.View()))
}

// TestGoldenUnknownConclusion fixes AC21: an unrecognised 30-character Conclusion is
// truncated with a marker, never renamed to "unknown" nor blanked, and every other row's
// layout is unchanged (R6, R6a).
func TestGoldenUnknownConclusion(t *testing.T) {
	m := newFeed(100, 4)
	id := repoID("acme", "api")
	m = discovered(m, repo("acme", "api", true, false))
	m = feedRuns(m, id,
		mkRun(1, "acme", "api", "CI", domain.StatusCompleted, domain.Conclusion("a_brand_new_conclusion_the_api_invented"), t0),
		mkRun(2, "acme", "api", "CI", domain.StatusCompleted, domain.ConclusionSuccess, t0.Add(-time.Hour)),
	)
	goldie.New(t).Assert(t, "unknown_conclusion", []byte(m.View()))
}

// TestGoldenApprovalBadge fixes the approvals badge (approvals R8, R10): the count of Runs
// awaiting a decision atop the list, worded neutrally and naming the saved-filter key, over one
// fork-PR Run (completed, action_required) and one pending deployment (waiting). A healthy
// completed Run is present too and is not counted.
func TestGoldenApprovalBadge(t *testing.T) {
	m := newFeed(100, 7)
	id := repoID("o", "r")
	m = discovered(m, repo("o", "r", true, false))
	m = feedRuns(m, id,
		mkRun(29516338954, "o", "r", "CI", domain.StatusCompleted, domain.ConclusionActionRequired, t0),
		mkRun(29516338001, "o", "r", "Deploy", domain.StatusWaiting, "", t0.Add(-time.Hour)),
		mkRun(29516337000, "o", "r", "CI", domain.StatusCompleted, domain.ConclusionSuccess, t0.Add(-2*time.Hour)),
	)
	goldie.New(t).Assert(t, "approval_badge", []byte(m.View()))
}

// TestGoldenNarrowTerminal fixes AC20: below 100 columns the Feed paints no rows and
// states the width it needs.
func TestGoldenNarrowTerminal(t *testing.T) {
	m := newFeed(99, 20)
	m = feedRuns(m, repoID("acme", "api"), mkRun(1, "acme", "api", "CI", domain.StatusInProgress, "", t0))
	goldie.New(t).Assert(t, "narrow_terminal", []byte(m.View()))
}

// TestGoldenFailedPoll fixes the failed-poll indicator's frame. R36 names four goldens
// "at minimum", so this is a fifth, and it earns its place on R36's own rationale: the
// indicator is a property of the painted frame rather than of the model behind it, and
// it is the only Feed chrome line whose copy nothing else pins byte for byte. R11's
// "3 new runs" and R24's cap label each have one.
//
// The single-failure case is the one with the reason in it, which is the half a
// Contains assertion is weakest on.
func TestGoldenFailedPoll(t *testing.T) {
	m := newFeed(100, 5)
	live := repoID("home-assistant", "core")
	m = discovered(m, repo("home-assistant", "core", true, false), repo("cli", "cli", true, false))
	m = feedRuns(m, live,
		mkRun(29516338954, "home-assistant", "core", "CI", domain.StatusCompleted, domain.ConclusionSuccess, t0),
	)
	// One repository's poll failed while the other kept answering: its Runs stay on
	// screen and the indicator says how old they now are.
	m = feedFailure(m, repoID("cli", "cli"), errors.New("poll returned HTTP 502 Bad Gateway"))
	goldie.New(t).Assert(t, "failed_poll", []byte(m.View()))
}

// TestGoldenNavigatedToWorkflow fixes the frame the Workflows tab's navigation lands on
// (workflow-management R13, AC4): the Feed narrowed to one Workflow's Runs, stating the
// filter it is showing and the keys that edit and clear it. A narrowing nobody can see is
// the defect this frame exists to prevent, because an unstated filter and a broken tool
// paint the same thing.
func TestGoldenNavigatedToWorkflow(t *testing.T) {
	m := newFeed(100, 6)
	id := repoID("cli", "cli")
	m = discovered(m, repo("cli", "cli", true, false))
	orphan := mkRun(29516338001, "cli", "cli", "Old Deploy", domain.StatusCompleted, domain.ConclusionFailure, t0.Add(-72*time.Hour))
	orphan.WorkflowID = 9004
	live := mkRun(29516338954, "cli", "cli", "CI", domain.StatusCompleted, domain.ConclusionSuccess, t0)
	live.WorkflowID = 9001
	m = feedRuns(m, id, live, orphan)

	m = m.Update2(ShowRuns(filter.Filter{Workflow: "9004"}))

	goldie.New(t).Assert(t, "navigated_to_workflow", []byte(m.View()))
}

// TestGoldenNavigatedToWorkflowWithNoRuns fixes the same frame when the narrowing matches
// nothing the Feed holds, which is the state a blank area used to leave unexplained.
func TestGoldenNavigatedToWorkflowWithNoRuns(t *testing.T) {
	m := newFeed(100, 6)
	id := repoID("cli", "cli")
	m = discovered(m, repo("cli", "cli", true, false))
	live := mkRun(29516338954, "cli", "cli", "CI", domain.StatusCompleted, domain.ConclusionSuccess, t0)
	live.WorkflowID = 9001
	m = feedRuns(m, id, live)

	m = m.Update2(ShowRuns(filter.Filter{Workflow: "9004"}))

	goldie.New(t).Assert(t, "navigated_no_runs", []byte(m.View()))
}

// twoRepoFeed seeds Runs from two repositories, so a repository axis has something to exclude
// and a frame proves the narrowing rather than assuming it.
func twoRepoFeed(m Model) Model {
	m = discovered(m, repo("jv-k", "gh-runs", true, false), repo("cli", "cli", true, false))
	m = feedRuns(m, repoID("jv-k", "gh-runs"),
		mkRun(29516338954, "jv-k", "gh-runs", "CI", domain.StatusCompleted, domain.ConclusionSuccess, t0))
	m = feedRuns(m, repoID("cli", "cli"),
		mkRun(29516338001, "cli", "cli", "Release", domain.StatusCompleted, domain.ConclusionFailure, t0.Add(-time.Hour)))
	return m
}

// TestGoldenThisRepoPinInForce fixes the frame when repo:this-repo resolves: the Feed shows
// only the working directory's repository, and the filter line still reads the marker the
// operator stated rather than the name it resolved to. Holding the stated filter is the whole
// of ADR-0016's "resolution is the consumer's, and the stored value stays unresolved", and a
// frame is where that is visible.
func TestGoldenThisRepoPinInForce(t *testing.T) {
	m := twoRepoFeed(newFeedIn(100, 8, repoID("jv-k", "gh-runs"), true))

	m = m.Update2(ShowRuns(filter.Filter{ThisRepo: true}))

	goldie.New(t).Assert(t, "this_repo_pin_in_force", []byte(m.View()))
}

// TestGoldenThisRepoPinFallenBack fixes the frame when it resolves to nothing: every Run is
// shown, because an unresolved marker widens rather than narrowing to nothing, and the filter
// line states the fallback. settings R19 requires the fallback be said rather than answered
// with an empty view, and a pin that is not in force must not read the same as one that is.
func TestGoldenThisRepoPinFallenBack(t *testing.T) {
	m := twoRepoFeed(newFeedIn(100, 8, domain.RepoID{}, false))

	m = m.Update2(ShowRuns(filter.Filter{ThisRepo: true}))

	goldie.New(t).Assert(t, "this_repo_pin_fallen_back", []byte(m.View()))
}
