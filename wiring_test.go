package main

import (
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jonboulle/clockwork"
	"gopkg.in/dnaeon/go-vcr.v4/pkg/cassette"
	"gopkg.in/dnaeon/go-vcr.v4/pkg/recorder"

	"github.com/jv-k/gh-runs/v2/internal/config"
	"github.com/jv-k/gh-runs/v2/internal/domain"
	"github.com/jv-k/gh-runs/v2/internal/governor"
	"github.com/jv-k/gh-runs/v2/internal/keys"
	"github.com/jv-k/gh-runs/v2/internal/limiter"
	"github.com/jv-k/gh-runs/v2/internal/scheduler"
	"github.com/jv-k/gh-runs/v2/internal/store"
	"github.com/jv-k/gh-runs/v2/internal/tui"
	"github.com/jv-k/gh-runs/v2/internal/tui/logview"
	storagetab "github.com/jv-k/gh-runs/v2/internal/tui/storage"
	"github.com/jv-k/gh-runs/v2/internal/tui/workflows"
)

// blobMatcher matches a live request against a taped one on method and full URL. The full URL
// matters because a download spans two hosts, the API and the signed blob it redirects to. It
// deliberately does not match on If-None-Match: the store adds that header once it holds an
// ETag, and this test needs the request to replay either way so it can observe what the store
// did rather than fail on what it sent.
func blobMatcher(r *http.Request, i cassette.Request) bool {
	iu, err := url.Parse(i.URL)
	if err != nil {
		return false
	}
	return r.Method == i.Method && r.URL.String() == iu.String()
}

// wiringCassette opens the wiring cassette fresh, so two chains in one test each replay it
// from the start.
func wiringCassette(t *testing.T) http.RoundTripper {
	t.Helper()
	rec, err := recorder.New("testdata/wiring",
		recorder.WithMode(recorder.ModeReplayOnly),
		recorder.WithMatcher(blobMatcher),
	)
	if err != nil {
		t.Fatalf("open cassette: %v", err)
	}
	t.Cleanup(func() {
		if err := rec.Stop(); err != nil {
			t.Errorf("stop recorder: %v", err)
		}
	})
	return rec
}

// storeEntries counts the entries the local-store persisted into dir. The store writes one
// .json per cached resource beside its lock file, so the glob is the whole population.
func storeEntries(t *testing.T, dir string) int {
	t.Helper()
	entries, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		t.Fatalf("glob store entries: %v", err)
	}
	return len(entries)
}

// artifact is the live Artifact the cassette serves.
func artifact() domain.Artifact {
	return domain.Artifact{
		ID:          12345,
		Name:        "build-logs",
		SizeInBytes: 145212,
		Repo:        domain.RepoID{Host: domain.HostGitHub, Owner: "o", Name: "r"},
	}
}

// TestArtifactDownloadDoesNotFeedTheLocalStore pins the wiring an Artifact download depends
// on (storage-reclamation R13). The chain is assembled exactly as run() assembles it, store
// over governor over limiter over the base, and the two clients newClients returns are the
// ones the tool uses.
//
// The local-store persists any 200 GET carrying an ETag: it reads the whole body into memory
// and writes it base64-in-JSON to disk (local-store R19). That is right for an API resource,
// which is small, revalidatable and worth not fetching twice, and wrong for an Artifact
// archive, which is an arbitrarily large one-shot binary behind a signed single-use URL that
// no future request can ever revalidate. Routing a download through the store would spend
// memory and disk proportional to the download in order to cache something unusable, in a
// tool whose subject is reclaiming storage.
//
// So the download dials the blob client, which shares the governor and the limiter (a
// download costs rate-limit points and must be paced and bounded like anything else) and
// stops short of the store. The control half asserts the shared client does persist, which is
// what stops the first assertion passing vacuously.
func TestArtifactDownloadDoesNotFeedTheLocalStore(t *testing.T) {
	t.Run("the seam the root receives leaves the store empty", func(t *testing.T) {
		dir := t.TempDir()

		// The assertion is over the value the root is handed, not over the function that
		// produces it. Pinning the producer alone left the deciding line uncovered: the
		// pre-fix expression could be pasted back into the options literal and the whole
		// suite stayed green. Reading opts.StorageDownload is what closes that.
		opts := wiredOptions(t, dir)

		path, err := opts.StorageDownload(artifact())
		if err != nil {
			t.Fatalf("download: %v", err)
		}
		if path == "" {
			t.Fatal("the download wrote no file")
		}
		if n := storeEntries(t, dir); n != 0 {
			t.Errorf("an Artifact download left %d local-store entries, want none: an archive is a one-shot binary behind a signed URL and is not a cacheable resource", n)
		}
	})

	t.Run("the shared client would persist it", func(t *testing.T) {
		dir := t.TempDir()
		cl, _ := wiredClients(t, dir)

		if _, err := storagetab.ClientDownload(cl.shared, t.TempDir())(artifact()); err != nil {
			t.Fatalf("download: %v", err)
		}
		if n := storeEntries(t, dir); n == 0 {
			t.Fatal("the shared client persisted nothing, so the assertion above proves nothing; the control has stopped controlling")
		}
	})
}

// exportedRun is the Run whose log archive the cassette serves.
func exportedRun() (domain.RepoID, int64) {
	return domain.RepoID{Host: domain.HostGitHub, Owner: "o", Name: "r"}, 98765
}

// TestLogExportDoesNotFeedTheLocalStore pins the wiring the whole-Run log export depends on
// (log-viewer R11). It is the Artifact download's pair: the same defect, one endpoint over.
//
// The archive is an arbitrarily large one-shot zip served from a signed URL that lives about
// a minute (log-viewer R13). Routed through the store, persist buffers the body before
// ClientExport streams a byte of it and then writes it base64-in-JSON to disk, so a caller
// asking for an archive pays for it twice over. Since local-store R25 that buffer is bounded
// at 8 MiB, which caps the cost of the mistake without changing that it is one. The entry buys
// nothing back: the signed URL is single-use, and it carries no /repos/ path, so repoOf yields
// "" and no repository invalidation can ever reclaim it. It sits there until LRU evicts
// something useful to make room.
//
// So the export dials the blob client, which shares the governor and the limiter (an export
// costs rate-limit points and must be paced and bounded like anything else) and stops short
// of the store. The control half asserts the shared client does persist, which is what stops
// the first assertion passing vacuously.
func TestLogExportDoesNotFeedTheLocalStore(t *testing.T) {
	t.Run("the seam the root receives leaves the store empty", func(t *testing.T) {
		dir := t.TempDir()

		// The assertion is over the value the root is handed, not over the function that
		// produces it, for the reason the Artifact case records: pinning a producer leaves
		// the options literal free to name the wrong client and the suite stays green.
		opts := wiredOptions(t, dir)

		repo, runID := exportedRun()
		path, err := opts.LogExport(repo, runID)
		if err != nil {
			t.Fatalf("export: %v", err)
		}
		if path == "" {
			t.Fatal("the export wrote no file")
		}
		if n := storeEntries(t, dir); n != 0 {
			t.Errorf("a whole-Run log export left %d local-store entries, want none: an archive is a one-shot binary behind a signed URL and is not a cacheable resource", n)
		}
	})

	t.Run("the shared client would persist it", func(t *testing.T) {
		dir := t.TempDir()
		cl, _ := wiredClients(t, dir)

		repo, runID := exportedRun()
		if _, err := logview.ClientExport(cl.shared, t.TempDir())(repo, runID); err != nil {
			t.Fatalf("export: %v", err)
		}
		if n := storeEntries(t, dir); n == 0 {
			t.Fatal("the shared client persisted nothing, so the assertion above proves nothing; the control has stopped controlling")
		}
	})
}

// fetchedJob is the Job whose plain-text log the cassette serves.
func fetchedJob() (domain.RepoID, int64) {
	return domain.RepoID{Host: domain.HostGitHub, Owner: "o", Name: "r"}, 123456789
}

// TestJobLogFetchDoesNotFeedTheLocalStore pins the wiring the per-Job log fetch depends on
// (log-viewer R13). It is the third of the same defect, after the Artifact download and the
// whole-Run export, and it is the one that survived both fixes because it does not look like
// the other two: a Job log is plain text, not a zip, and main.go's comment called it "one
// small text resource" that the store would revalidate.
//
// Neither half of that was true. The endpoint answers a 302 to a signed blob URL, and
// http.Client follows a redirect through the same Transport, so the blob GET reaches the
// store like any other request. persist runs only on a 200, so it never sees the 302 and
// always sees the blob, and store.key hashes the request URL, so the entry it writes is
// addressed by a single-use URL no future request will ever carry. repoOf returns "" for that
// path, so no repository invalidation can reclaim it either. It sits until LRU evicts
// something useful to make room for it.
//
// The size claim fails the same way. maxLogBytes is applied by the consumer, downstream of the
// store, so it bounds what the pane renders rather than what the store keeps. The store's own
// 8 MiB ceiling (local-store R25) bounds the cost and not the fact: a log under it still writes
// an entry nothing can reach. A Job log has no upper bound (R21).
//
// So the fetch dials the blob client, which shares the governor and the limiter (a fetch
// costs rate-limit points and must be paced and bounded like anything else) and stops short
// of the store. The control half asserts the shared client does persist, which is what stops
// the first assertion passing vacuously.
func TestJobLogFetchDoesNotFeedTheLocalStore(t *testing.T) {
	t.Run("the seam the root receives leaves the store empty", func(t *testing.T) {
		dir := t.TempDir()

		// The assertion is over the value the root is handed, not over the function that
		// produces it, for the reason the Artifact case records: pinning a producer leaves
		// the options literal free to name the wrong client and the suite stays green.
		opts := wiredOptions(t, dir)

		repo, jobID := fetchedJob()
		body, err := opts.LogFetch(repo, jobID)
		if err != nil {
			t.Fatalf("fetch: %v", err)
		}
		if len(body) == 0 {
			t.Fatal("the fetch returned no log, so the assertion below would hold for the wrong reason")
		}
		if n := storeEntries(t, dir); n != 0 {
			t.Errorf("a per-Job log fetch left %d local-store entries, want none: the body arrives from a single-use signed URL the store can never revalidate or address again (R13)", n)
		}
	})

	t.Run("the shared client would persist it", func(t *testing.T) {
		dir := t.TempDir()
		cl, _ := wiredClients(t, dir)

		repo, jobID := fetchedJob()
		if _, err := logview.ClientFetch(cl.shared)(repo, jobID); err != nil {
			t.Fatalf("fetch: %v", err)
		}
		if n := storeEntries(t, dir); n == 0 {
			t.Fatal("the shared client persisted nothing, so the assertion above proves nothing; the control has stopped controlling")
		}
	})
}

// wiredOptions builds the dependency set the root is actually handed, over a chain rooted at
// dir. Each of the three transfer tests asserts against a field of this value rather than
// against the function that produces it: pinning a producer alone left the options literal
// free to name the wrong client, which is how the same defect reached main three times.
func wiredOptions(t *testing.T, dir string) tui.Options {
	t.Helper()
	cl, gov := wiredClients(t, dir)
	return cl.tuiOptions(tuiDeps{
		Config:    config.Config{},
		Profile:   keys.Standard,
		Clock:     clockwork.NewFakeClock(),
		Scheduler: scheduler.New(scheduler.Options{}),
		Governor:  gov,
		Downloads: t.TempDir(),
	})
}

// wiredClients assembles the chain exactly as run() assembles it, store over governor over
// limiter over the base, with a cassette at the foot and the store rooted at dir. It returns
// the governor too, because tuiOptions takes it for the Budget readout.
func wiredClients(t *testing.T, dir string) (clients, *governor.Governor) {
	t.Helper()
	clk := clockwork.NewFakeClock()
	gov := governor.New(limiter.New(wiringCassette(t), limiter.Bound), clk)
	cl, err := newClients(store.NewTransport(gov, dir, clk), gov, "dummy-fixed-token")
	if err != nil {
		t.Fatalf("build clients: %v", err)
	}
	return cl, gov
}

// TestTheConfiguredScopesReachTheTabs pins [settings] R19 at the composition root, which is
// the one place the loaded scopes and the tabs that read them meet. Both tabs carry both code
// paths and both resolvers are wired, so the setting was decoded, validated, rendered as a
// Settings row and then read by nobody: a config file stating this-repo was accepted and
// silently ignored, which is worse than an unrecognised key.
//
// The assertion is over the value the root is handed rather than over the tabs, because the
// tabs already have tests for what each scope fans out over. What was missing is the wire.
//
// The four combinations pin R19's independence directly: the two scopes are separate
// settings, so scoping one tab must leave the other alone, and a single field feeding both
// would pass any one row of this table.
func TestTheConfiguredScopesReachTheTabs(t *testing.T) {
	all, this := config.ScopeAllRepos, config.ScopeThisRepo
	for _, tc := range []struct {
		name          string
		workflows     config.Scope
		storage       config.Scope
		wantWorkflows workflows.Scope
		wantStorage   storagetab.Scope
	}{
		{"both default", all, all, workflows.ScopeAllRepos, storagetab.ScopeAllRepos},
		{"both this-repo", this, this, workflows.ScopeThisRepo, storagetab.ScopeThisRepo},
		{"workflows alone", this, all, workflows.ScopeThisRepo, storagetab.ScopeAllRepos},
		{"storage alone", all, this, workflows.ScopeAllRepos, storagetab.ScopeThisRepo},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cl, gov := wiredClients(t, t.TempDir())
			opts := cl.tuiOptions(tuiDeps{
				Config:    config.Config{WorkflowsScope: tc.workflows, StorageScope: tc.storage},
				Profile:   keys.Standard,
				Clock:     clockwork.NewFakeClock(),
				Scheduler: scheduler.New(scheduler.Options{}),
				Governor:  gov,
				Downloads: t.TempDir(),
			})

			if opts.WorkflowScope != tc.wantWorkflows {
				t.Errorf("workflows_scope %q reached the tab as %q, want %q (R19)", tc.workflows, opts.WorkflowScope, tc.wantWorkflows)
			}
			if opts.StorageScope != tc.wantStorage {
				t.Errorf("storage_scope %q reached the tab as %q, want %q (R19)", tc.storage, opts.StorageScope, tc.wantStorage)
			}
			// this-repo means the repository of the working directory, so a stated scope with no
			// resolver behind it would fall back to all-repos and the setting would still not work.
			if opts.WorkflowCurrentRepo == nil || opts.StorageCurrentRepo == nil {
				t.Error("a tab was handed a scope with no working-directory resolver; this-repo would fall back to all-repos (R19)")
			}
		})
	}
}

// burnBase answers every request with a 200 that costs one primary point, a healthy-looking
// remaining and a reset 45 minutes past now, which is the reference cold start's account
// state in internal/governor's pressure tests. It stands in for the network beneath the
// governor, so the root can observe what the governor makes of a tier without a cassette.
type burnBase struct{ clk clockwork.Clock }

func (b burnBase) RoundTrip(*http.Request) (*http.Response, error) {
	h := http.Header{}
	h.Set("X-RateLimit-Remaining", "4811")
	h.Set("X-RateLimit-Reset", strconv.FormatInt(b.clk.Now().Add(45*time.Minute).Unix(), 10))
	return &http.Response{StatusCode: http.StatusOK, Header: h, Body: io.NopCloser(strings.NewReader("{}"))}, nil
}

// spendColdStart puts the reference cold start's ~189 primary requests through gov.
func spendColdStart(t *testing.T, gov *governor.Governor) {
	t.Helper()
	for i := 0; i < 189; i++ {
		req, err := http.NewRequest(http.MethodGet, "https://api.github.com/repos/o/r/actions/runs", nil)
		if err != nil {
			t.Fatalf("build request: %v", err)
		}
		resp, err := gov.RoundTrip(req)
		if err != nil {
			t.Fatalf("round trip: %v", err)
		}
		_ = resp.Body.Close()
	}
}

// TestTheConfiguredBudgetReachesTheGovernor pins settings R8 at the composition root, the one
// place the loaded tier and the component that prices polling meet. The Budget was decoded,
// clamped, rendered as a Settings row and persisted, and nothing read it, so every tier polled
// alike (issue #176).
//
// Both halves of the wire are asserted, the way TestTheConfiguredScopesReachTheTabs asserts
// the scopes. The launch half builds the governor exactly as run() does and checks that the
// loaded tier is the one it projects against: the same burst reads as pressure under
// background and not under greedy, so a governor built without the tier would fail the
// background row. The live half takes the root's SetBudget seam from tuiOptions and checks
// that it moves that same governor, so a Settings change reaches it without a relaunch
// (settings R17). The scheduler is not in either half, because the share reaches it only as
// the Readout's pressure (ADR-0021), which internal/scheduler's AC9 test proves end to end.
func TestTheConfiguredBudgetReachesTheGovernor(t *testing.T) {
	for _, tc := range []struct {
		tier config.Tier
		want bool
	}{
		{config.TierGreedy, false},
		{config.TierNormal, false},
		{config.TierBackground, true},
	} {
		t.Run("launch/"+string(tc.tier), func(t *testing.T) {
			clk := clockwork.NewFakeClock()
			gov := newGovernor(burnBase{clk}, clk, tc.tier)
			spendColdStart(t, gov)
			if got := gov.Readout().Pressure; got != tc.want {
				t.Errorf("budget %q at launch: pressure = %v, want %v (settings R8)", tc.tier, got, tc.want)
			}
		})
	}

	t.Run("live", func(t *testing.T) {
		clk := clockwork.NewFakeClock()
		gov := newGovernor(burnBase{clk}, clk, config.TierGreedy)
		cl, err := newClients(store.NewTransport(gov, t.TempDir(), clk), gov, "dummy-fixed-token")
		if err != nil {
			t.Fatalf("build clients: %v", err)
		}
		opts := cl.tuiOptions(tuiDeps{
			Config:    config.Config{Budget: config.TierGreedy},
			Profile:   keys.Standard,
			Clock:     clk,
			Scheduler: scheduler.New(scheduler.Options{}),
			Governor:  gov,
			Downloads: t.TempDir(),
		})
		if opts.SetBudget == nil {
			t.Fatal("the root was handed no SetBudget; a Settings change to the Budget reaches nothing (settings R8, R17)")
		}
		spendColdStart(t, gov)
		if gov.Readout().Pressure {
			t.Fatal("the reference cold start reported pressure under greedy (R8a)")
		}
		opts.SetBudget(config.TierBackground)
		if !gov.Readout().Pressure {
			t.Error("the root's SetBudget did not reach the governor on the transport chain (settings R17)")
		}
	})
}
