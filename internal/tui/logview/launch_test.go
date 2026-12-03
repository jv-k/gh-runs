package logview

import (
	"context"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/jonboulle/clockwork"
	"gopkg.in/dnaeon/go-vcr.v4/pkg/cassette"
	"gopkg.in/dnaeon/go-vcr.v4/pkg/recorder"

	"github.com/jv-k/gh-runs/v2/internal/domain"
	"github.com/jv-k/gh-runs/v2/internal/ghclient"
	"github.com/jv-k/gh-runs/v2/internal/governor"
	"github.com/jv-k/gh-runs/v2/internal/keys"
	"github.com/jv-k/gh-runs/v2/internal/limiter"
	"github.com/jv-k/gh-runs/v2/internal/ops"
	"github.com/jv-k/gh-runs/v2/internal/store"
)

// launchSpy is a planner that records what it was asked to confirm and start, standing in
// for the ops engine exactly as the Storage tab's launch tests do. Plan is delegated to a
// real Ops, because a Plan cannot be forged and the friction it prices is what the modal
// enforces (ADR-0019).
type launchSpy struct {
	real      *ops.Ops
	confirmed int
	started   int
	startErr  error
}

func newLaunchSpy() *launchSpy {
	return &launchSpy{real: ops.New(ops.Options{ConfirmThreshold: 50, BreakerFailures: 50})}
}

func (s *launchSpy) Plan(op ops.Operation, sel []ops.Item, repos map[domain.RepoID]domain.Repo, unmatched ...ops.Unmatched) (ops.Plan, error) {
	return s.real.Plan(op, sel, repos, unmatched...)
}

func (s *launchSpy) Confirm(p ops.Plan, in ops.Input) (ops.Confirmed, error) {
	s.confirmed++
	return s.real.Confirm(p, in)
}

func (s *launchSpy) Start(_ context.Context, c ops.Confirmed) (ops.Started, error) {
	s.started++
	if s.startErr != nil {
		return ops.Started{}, s.startErr
	}
	_ = c // opaque: the pane cannot inspect or rebuild it, only hand exactly one here
	return ops.Started{Op: ops.OpDelete, Kind: ops.KindLog, Total: 1, Cancel: func() {}}, nil
}

// paneOver builds a pane over planner, opened on the test Run in a writable repository with
// its log fetched, so the delete key reaches the confirmation.
func paneOver(t *testing.T, planner Planner) Model {
	t.Helper()
	m := New(Options{Profile: keys.Standard, Planner: planner})
	m, _ = m.Update(tea.WindowSizeMsg{Width: 100, Height: 40})
	m, _ = m.Open(testRun(), testJob(), writableRepo(), true)
	return m.onFetched(logFetchedMsg{jobID: testJob().ID, data: trivialLog()})
}

// TestConfirmedLogDeletionLaunchesTheOperation is the defect #179 exists to fix: a confirmed
// log deletion closed the modal, set a status line and issued no DELETE. It now returns a
// command that confirms the Plan and starts the walk, and the command's message is the
// Started handle the root adapts onto the shared running surface, exactly as the Feed's
// Purge and the Storage tab's Reclamation do (log-viewer R17, ADR-0015).
func TestConfirmedLogDeletionLaunchesTheOperation(t *testing.T) {
	spy := newLaunchSpy()
	m := paneOver(t, spy).key("D")
	if !m.confirmOpen {
		t.Fatalf("the delete key did not open the confirmation (R17)")
	}
	m, cmd, _ := m.HandleKey(press("y"))

	if m.CapturesInput() {
		t.Errorf("the modal stayed open after a confirmation")
	}
	if cmd == nil {
		t.Fatalf("a confirmed log deletion issued no command, so no DELETE would be issued (#179)")
	}
	msg := cmd()
	if spy.confirmed != 1 || spy.started != 1 {
		t.Fatalf("confirmed %d times and started %d, want exactly one of each (ADR-0019)", spy.confirmed, spy.started)
	}
	if _, ok := msg.(ops.Started); !ok {
		t.Fatalf("the launch command returned %T, want an ops.Started carrying the progress stream (ADR-0015)", msg)
	}
}

// TestAbortedLogDeletionLaunchesNothing pins purge AC6 on this pane: aborting the modal issues
// zero requests, and the launch path is not reached at all (log-viewer R17, AC6).
func TestAbortedLogDeletionLaunchesNothing(t *testing.T) {
	spy := newLaunchSpy()
	m := paneOver(t, spy).key("D")
	_, cmd, _ := m.HandleKey(press("n")) // abort
	if cmd != nil {
		if msg := cmd(); msg != nil {
			t.Errorf("aborting produced %T; an abort issues nothing (purge AC6)", msg)
		}
	}
	if spy.confirmed != 0 || spy.started != 0 {
		t.Errorf("an abort reached Confirm %d times and Start %d times, want zero of each (purge AC6)", spy.confirmed, spy.started)
	}
}

// TestLogDeletionLaunchFailureIsReportedRatherThanDropped pins that a refused launch surfaces
// as the LaunchFailed the root's running surface reports. A keystroke that silently does
// nothing is the whole shape of #179, and the refusal most likely here is ErrBusy, because a
// Purge or a Reclamation may already be walking.
func TestLogDeletionLaunchFailureIsReportedRatherThanDropped(t *testing.T) {
	spy := newLaunchSpy()
	spy.startErr = ops.ErrBusy
	m := paneOver(t, spy).key("D")
	_, cmd, _ := m.HandleKey(press("y"))
	if cmd == nil {
		t.Fatalf("a confirmed log deletion issued no command")
	}
	if _, ok := cmd().(ops.LaunchFailed); !ok {
		t.Errorf("a refused launch produced no LaunchFailed message; the operator would see nothing happen")
	}
}

// launchMatcher matches a live request against a taped one on method, full URL and the empty
// If-None-Match header, the header-matched shape the tree pins go-vcr v4 for (CLAUDE.md).
func launchMatcher(r *http.Request, i cassette.Request) bool {
	if r.Method != i.Method || r.URL.String() != i.URL {
		return false
	}
	return r.Header.Get("If-None-Match") == i.Headers.Get("If-None-Match")
}

// wireLog records every request that reaches the cassette, so the test reads which DELETEs
// left rather than what the code believes it sent. It sits directly above the cassette,
// below the governor and the store, so it counts real network exchanges and only those.
type wireLog struct {
	base http.RoundTripper
	mu   sync.Mutex
	reqs []string
}

func (w *wireLog) RoundTrip(req *http.Request) (*http.Response, error) {
	w.mu.Lock()
	w.reqs = append(w.reqs, req.Method+" "+req.URL.String())
	w.mu.Unlock()
	return w.base.RoundTrip(req)
}

func (w *wireLog) deletes() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []string
	for _, r := range w.reqs {
		if strings.HasPrefix(r, http.MethodDelete+" ") {
			out = append(out, r)
		}
	}
	return out
}

// TestConfirmedLogDeletionDeletesTheLogsAgainstACassette drives the pane's whole chain over
// the real engine: the delete key, the confirmation, the launch command, and the walk it
// starts, over the store-governor-limiter chain main.go assembles and a replay-only cassette,
// never a live account (purge R28). Before the confirmation nothing reaches the wire, so no
// path from a selection reaches a DELETE unconfirmed (log-viewer R17). After it, exactly one
// DELETE leaves, against the Run's logs endpoint and never the Run's own, and the stream's
// terminal frame carries the Summary the running surface reports.
func TestConfirmedLogDeletionDeletesTheLogsAgainstACassette(t *testing.T) {
	rec, err := recorder.New("testdata/delete_logs",
		recorder.WithMode(recorder.ModeReplayOnly),
		recorder.WithMatcher(launchMatcher),
	)
	if err != nil {
		t.Fatalf("open cassette: %v", err)
	}
	t.Cleanup(func() {
		if err := rec.Stop(); err != nil {
			t.Errorf("stop recorder: %v", err)
		}
	})
	wire := &wireLog{base: rec}
	clk := clockwork.NewFakeClockAt(time.Date(2026, 7, 22, 12, 0, 0, 0, time.UTC))
	gov := governor.New(limiter.New(wire, limiter.Bound), clk)
	client, err := ghclient.New(ghclient.Options{
		AuthToken: "dummy-fixed-token",
		Transport: store.NewTransport(gov, t.TempDir(), clk),
	})
	if err != nil {
		t.Fatalf("build client: %v", err)
	}
	engine := ops.New(ops.Options{
		Client:           client,
		Clock:            clk,
		LogPath:          filepath.Join(t.TempDir(), "gh-runs", "deletions.log"),
		ConfirmThreshold: 50,
		BreakerFailures:  50,
	})

	m := paneOver(t, engine)
	m, openCmd, _ := m.HandleKey(press("D"))
	if openCmd != nil {
		if msg := openCmd(); msg != nil {
			t.Fatalf("opening the confirmation produced %T; it must issue nothing (R17)", msg)
		}
	}
	if got := wire.deletes(); len(got) != 0 {
		t.Fatalf("a DELETE left before the confirmation: %v (R17)", got)
	}

	_, cmd, _ := m.HandleKey(press("y"))
	if cmd == nil {
		t.Fatalf("a confirmed log deletion issued no command (#179)")
	}
	st, ok := cmd().(ops.Started)
	if !ok {
		t.Fatalf("the launch command did not start the walk")
	}
	if st.Op != ops.OpDelete || st.Kind != ops.KindLog || st.Total != 1 {
		t.Errorf("Started = op %q kind %q total %d, want delete over one log; the running surface names it from these", st.Op, st.Kind, st.Total)
	}

	final := drainStarted(t, clk, st)
	if !final.Done || final.Sum.Deleted != 1 || final.Sum.FailedCount() != 0 {
		t.Errorf("terminal frame = done %v, deleted %d, failed %d; want a finished pass that deleted the logs",
			final.Done, final.Sum.Deleted, final.Sum.FailedCount())
	}
	got := wire.deletes()
	if len(got) != 1 || !strings.HasSuffix(got[0], "/repos/cli/cli/actions/runs/4675883901/logs") {
		t.Fatalf("DELETEs = %v, want exactly one against runs/4675883901/logs (R17, AC6)", got)
	}
}

// drainStarted drains a started walk's progress stream while driving the fake clock, so a
// paced write releases without a real sleep (purge R27), and returns the last frame.
func drainStarted(t *testing.T, clk *clockwork.FakeClock, st ops.Started) ops.Progress {
	t.Helper()
	runCtx, cancel := context.WithCancel(context.Background())
	var last ops.Progress
	done := make(chan struct{})
	go func() {
		defer close(done)
		for p := range st.Progress {
			last = p
		}
		cancel()
	}()
	for {
		if err := clk.BlockUntilContext(runCtx, 1); err != nil {
			break
		}
		clk.Advance(200 * time.Millisecond)
	}
	<-done
	return last
}
