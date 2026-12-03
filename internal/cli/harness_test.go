package cli_test

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jonboulle/clockwork"
	"gopkg.in/dnaeon/go-vcr.v4/pkg/cassette"
	"gopkg.in/dnaeon/go-vcr.v4/pkg/recorder"

	"github.com/jv-k/gh-runs/v2/internal/cli"
	"github.com/jv-k/gh-runs/v2/internal/domain"
	"github.com/jv-k/gh-runs/v2/internal/ghclient"
	"github.com/jv-k/gh-runs/v2/internal/governor"
	"github.com/jv-k/gh-runs/v2/internal/limiter"
	"github.com/jv-k/gh-runs/v2/internal/ops"
	"github.com/jv-k/gh-runs/v2/internal/store"
)

// testToken is a FIXED dummy token, never a real one. The store hashes the
// Authorization header into its cache key (local-store R20), so it must be
// stable across a test, and go-gh must not reach the keyring for a real one.
const testToken = "dummy-fixed-token"

// cliMatcher matches a live request against a taped interaction on method, full
// URL (query string included, because the list command pushes the filter's
// server-side half as query parameters) and the If-None-Match header. The header
// is the load-bearing comparison the canon pins go-vcr v4 for: a conditional
// re-list carries If-None-Match and a first list does not, so a matcher blind to
// it would let a revalidation pass vacuously (CLAUDE.md, ADR-0013). It is
// narrower than v4's default, which also compares every other header go-gh
// injects per machine, matching the exact outbound shape rather than the one
// property under test.
func cliMatcher(r *http.Request, i cassette.Request) bool {
	if r.Method != i.Method {
		return false
	}
	if r.URL.String() != i.URL {
		return false
	}
	return r.Header.Get("If-None-Match") == i.Headers.Get("If-None-Match")
}

// countingRT counts the requests that reach the wire and records their URLs. It
// sits directly above the cassette, below the governor and the store, so it
// counts real network exchanges and only those. It is how the zero-request
// acceptance criteria (a typo rejected client-side, an unsupported host rejected
// offline) are checked against what actually left the process, rather than
// against a message a test watched for (cli-surface R19, AC5, AC7).
type countingRT struct {
	base http.RoundTripper
	mu   sync.Mutex
	n    int
	del  int
	urls []string
}

func (c *countingRT) RoundTrip(req *http.Request) (*http.Response, error) {
	c.mu.Lock()
	c.n++
	if req.Method == http.MethodDelete {
		c.del++
	}
	c.urls = append(c.urls, req.URL.String())
	c.mu.Unlock()
	return c.base.RoundTrip(req)
}

func (c *countingRT) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n
}

// deletes counts the DELETE requests that reached the wire, so a delete test proves
// exactly how many Runs were attempted, and that a guard or a dry-run issued none
// (cli-surface R10, R11, AC9, AC20).
func (c *countingRT) deletes() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.del
}

// countMatching counts wire requests whose URL contains substr, so a fan-out
// test can prove one listing request went to each repository (cli-surface AC15).
func (c *countingRT) countMatching(substr string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, u := range c.urls {
		if strings.Contains(u, substr) {
			n++
		}
	}
	return n
}

// postedTo reports whether any wire request's URL ended with path, so a lifecycle test
// proves which endpoint a verb resolved to. It anchors at the end rather than matching
// anywhere, because /rerun is a suffix of nothing but is a prefix of /rerun-failed-jobs:
// a contains check would report a plain re-run for every re-run of failed Jobs.
func (h *harness) postedTo(path string) bool {
	h.counting.mu.Lock()
	defer h.counting.mu.Unlock()
	for _, u := range h.counting.urls {
		if strings.HasSuffix(u, path) {
			return true
		}
	}
	return false
}

// errRT is a base transport that fails any request. A zero-request test wraps it
// so that if the command ever reaches the wire the test fails loudly rather than
// silently succeeding against a cassette (cli-surface R19).
type errRT struct{ t *testing.T }

func (e *errRT) RoundTrip(req *http.Request) (*http.Response, error) {
	e.t.Helper()
	e.t.Fatalf("a request reached the wire that should have been rejected offline: %s", req.URL)
	return nil, nil
}

// harness is the whole floor a cli test runs on: a base (a cassette, or the
// failing transport for offline-rejection tests), wrapped by the counter, nested
// under the limiter, the governor and the store exactly as main.go nests them
// (ADR-0012, ADR-0018), with a ghclient over the top. Every request the command
// issues travels the real transport chain, so the seam the command is tested at
// is the same one it runs on in production.
type harness struct {
	deps     cli.Deps
	counting *countingRT
	clk      *clockwork.FakeClock
	stdout   *bytes.Buffer
	stderr   *bytes.Buffer
	env      map[string]string
	logDir   string
	snapshot map[domain.RepoID]domain.Repo
}

// newHarness assembles the chain over the named cassette in testdata. A cold
// temp dir gives the store a fresh cache, so the first list of each URL is a wire
// miss matched by the empty If-None-Match branch of cliMatcher.
func newHarness(t *testing.T, cassetteName string) *harness {
	t.Helper()
	rec, err := recorder.New("testdata/"+cassetteName,
		recorder.WithMode(recorder.ModeReplayOnly),
		recorder.WithMatcher(cliMatcher),
		recorder.WithReplayableInteractions(true),
	)
	if err != nil {
		t.Fatalf("open cassette %s: %v", cassetteName, err)
	}
	t.Cleanup(func() {
		if err := rec.Stop(); err != nil {
			t.Errorf("stop recorder %s: %v", cassetteName, err)
		}
	})
	return newHarnessOverBase(t, rec)
}

// newHarnessOffline assembles the chain over a transport that fails on any wire
// request, for the client-side-rejection paths that must issue zero requests.
func newHarnessOffline(t *testing.T) *harness {
	t.Helper()
	return newHarnessOverBase(t, &errRT{t: t})
}

func newHarnessOverBase(t *testing.T, base http.RoundTripper) *harness {
	t.Helper()
	clk := clockwork.NewFakeClockAt(time.Date(2026, 7, 22, 12, 0, 0, 0, time.UTC))
	counting := &countingRT{base: base}
	// The limiter is innermost, directly above the counted wire, exactly as main.go
	// nests it: store over governor over limiter over the base (ADR-0018).
	gov := governor.New(limiter.New(counting, limiter.Bound), clk)
	transport := store.NewTransport(gov, t.TempDir(), clk)
	client, err := ghclient.New(ghclient.Options{AuthToken: testToken, Transport: transport})
	if err != nil {
		t.Fatalf("build client: %v", err)
	}
	stdout := &bytes.Buffer{}
	stderr := &bytes.Buffer{}
	env := map[string]string{}
	// The write half's ops engine over the same chain, with a deletion log in a temp
	// dir a test can inspect (purge R28, R29). The snapshot defaults to o/r writable,
	// the repository the delete cassettes use; withWritable and withEmptySnapshot override it.
	logDir := t.TempDir()
	purge := ops.New(ops.Options{
		Client:           client,
		Clock:            clk,
		LogPath:          logDir + "/gh-runs/deletions.log",
		ConfirmThreshold: 50,
		BreakerFailures:  50,
	})
	snapshot := map[domain.RepoID]domain.Repo{
		gh("o", "r"): {ID: gh("o", "r"), Permissions: domain.Permissions{Push: true}},
	}
	h := &harness{
		counting: counting,
		clk:      clk,
		stdout:   stdout,
		stderr:   stderr,
		env:      env,
		logDir:   logDir,
		snapshot: snapshot,
	}
	h.deps = cli.Deps{
		Client:  client,
		Getenv:  func(k string) (string, bool) { v, ok := env[k]; return v, ok },
		Stdout:  stdout,
		Stderr:  stderr,
		Clock:   clk,
		Purge:   purge,
		Current: func() (domain.RepoID, error) { return domain.RepoID{}, errNoCurrentRepo },
		Discovered: func() ([]domain.RepoID, error) {
			return nil, errNoDiscoverySet
		},
		RepoSnapshot: func() (map[domain.RepoID]domain.Repo, error) { return h.snapshot, nil },
	}
	return h
}

// withCurrent sets the working-directory repository resolver (cli-surface R8: no
// -R inside a repository means that repository).
func (h *harness) withCurrent(id domain.RepoID) *harness {
	h.deps.Current = func() (domain.RepoID, error) { return id, nil }
	return h
}

// withDiscovered sets the fan-out repository set (cli-surface R22: outside a
// repository, list fans out across the discovered set).
func (h *harness) withDiscovered(ids ...domain.RepoID) *harness {
	h.deps.Discovered = func() ([]domain.RepoID, error) { return ids, nil }
	return h
}

// withWritable puts the named repositories in the eligibility snapshot, writable and not
// archived, so a fan-out test's Plan gate reads the same data main.go's discovery would
// hand it (purge R10).
func (h *harness) withWritable(ids ...domain.RepoID) *harness {
	for _, id := range ids {
		h.snapshot[id] = domain.Repo{ID: id, Permissions: domain.Permissions{Push: true}}
	}
	return h
}

// withExclude sets settings R7's exclude list, which main.go fills from the loaded
// config.
func (h *harness) withExclude(ids ...domain.RepoID) *harness {
	h.deps.Exclude = ids
	return h
}

// withEmptySnapshot empties the eligibility snapshot, the state main.go produces for a
// repository discovery never recorded (purge R10: Plan fails closed rather than
// guessing). An excluded repository is exactly that state.
func (h *harness) withEmptySnapshot() *harness {
	h.snapshot = map[domain.RepoID]domain.Repo{}
	return h
}

// run executes the command with args and returns its process exit code
// (cli-surface R17). Output is captured in the harness buffers.
func (h *harness) run(args ...string) int {
	return cli.Execute(h.deps, args)
}

// runDriven executes a write command while driving the fake clock, so the governor's
// paced DELETEs release without a real sleep (purge R27). It runs Execute in a
// goroutine and advances virtual time whenever a paced write parks, stopping when the
// command returns. A read-only command finishes without parking and returns at once.
func (h *harness) runDriven(args ...string) int {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	go func() {
		code := cli.Execute(h.deps, args)
		cancel()
		done <- code
	}()
	for {
		if err := h.clk.BlockUntilContext(ctx, 1); err != nil {
			break
		}
		h.clk.Advance(200 * time.Millisecond)
	}
	return <-done
}

// logExists reports whether the deletion log was written, so a test proves --dry-run
// writes none (cli-surface R10, AC9).
func (h *harness) logExists() bool {
	_, err := os.Stat(h.logDir + "/gh-runs/deletions.log")
	return err == nil
}

// gh builds a github.com-qualified repository identity.
func gh(owner, name string) domain.RepoID {
	return domain.RepoID{Host: "github.com", Owner: owner, Name: name}
}

// errNoCurrentRepo and errNoDiscoverySet are the default seam errors: a test that
// does not wire a resolver behaves as if it is outside a repository with an empty
// discovered set, so a path that reaches either without being configured fails
// visibly rather than silently.
var (
	errNoCurrentRepo  = &harnessError{"no current repository configured in this test"}
	errNoDiscoverySet = &harnessError{"no discovered set configured in this test"}
)

type harnessError struct{ msg string }

func (e *harnessError) Error() string { return e.msg }

// withCurrentErr sets a failing working-directory resolver, so a test can distinguish the
// resolution failures that deserve a word to the operator from the ones that do not.
func (h *harness) withCurrentErr(err error) *harness {
	h.deps.Current = func() (domain.RepoID, error) { return domain.RepoID{}, err }
	return h
}
