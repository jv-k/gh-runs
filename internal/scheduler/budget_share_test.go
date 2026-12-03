package scheduler

import (
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jv-k/gh-runs/v2/internal/config"
	"github.com/jv-k/gh-runs/v2/internal/domain"
)

// shareRemaining is the primary allowance the share tests' wire reports. With the
// foreign burst below it sits between the two tiers' thresholds: greedy projects the burn
// past the reset and stays silent, background does not.
const shareRemaining = 2000

// foreignBurst is the primary spend already in the burn window when the scheduler starts,
// issued by "another consumer of the same token" (R13). 100 points over R8a's five-minute
// window is a third of a point a second.
const foreignBurst = 100

// budgetRT answers every GET with a 200 carrying completedRunsBody, a fixed remaining and
// a reset one hour past t0, so every exchange costs one primary point and the governor
// has a projection to make. It is the stubRT shape with the reset header added.
type budgetRT struct{}

func (budgetRT) RoundTrip(req *http.Request) (*http.Response, error) {
	h := http.Header{
		"Content-Type":          {"application/json"},
		"Etag":                  {`"` + req.URL.Path + `-v1"`},
		"X-Ratelimit-Remaining": {strconv.Itoa(shareRemaining)},
		"X-Ratelimit-Reset":     {strconv.FormatInt(t0.Add(time.Hour).Unix(), 10)},
	}
	return &http.Response{
		StatusCode:    http.StatusOK,
		Status:        "200 OK",
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        h,
		Body:          io.NopCloser(strings.NewReader(completedRunsBody)),
		ContentLength: int64(len(completedRunsBody)),
	}, nil
}

// spendForeign issues n GETs straight through the harness's governor, beneath the store,
// so the governor accounts them as primary burn the scheduler did not issue.
func spendForeign(t *testing.T, h *harness, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		req, err := http.NewRequest(http.MethodGet, "https://api.github.com/rate_limit", nil)
		if err != nil {
			t.Fatalf("build request: %v", err)
		}
		resp, err := h.gov.RoundTrip(req)
		if err != nil {
			t.Fatalf("round trip: %v", err)
		}
		_ = resp.Body.Close()
	}
}

// TestTheBudgetShareChangesTheObservedRate is polling-scheduler AC9, end to end over the
// injected clock: setting the intent-level Budget share changes the observed request rate,
// and nothing sets seconds.
//
// The share reaches the scheduler only as the Readout's pressure (ADR-0021, R13, R14), so
// the test wires a real governor rather than a fake Budget, sets only the tier, and counts
// what the scheduler puts on the wire. The same account state, the same poll set and the
// same minute of virtual time yield three polls under greedy and two under background,
// because background permits a quarter of what is left before the reset, the foreign burn
// already spends that, and the slow tier demotes from 30s to 60s at onset.
func TestTheBudgetShareChangesTheObservedRate(t *testing.T) {
	for _, tc := range []struct {
		tier    config.Tier
		settle  time.Duration
		perMins int // polls of A from the cold start through 60s of virtual time
	}{
		{config.TierGreedy, slowTarget, 3},
		{config.TierNormal, slowTarget, 3},
		{config.TierBackground, 2 * slowTarget, 2},
	} {
		t.Run(string(tc.tier), func(t *testing.T) {
			a := gh("acme", "a")
			h := newHarness(t, harnessConfig{base: budgetRT{}, pollSet: []domain.RepoID{a}})
			h.gov.SetBudget(tc.tier)
			spendForeign(t, h, foreignBurst)
			h.start(t)

			h.waitPolls(t, 1)
			h.waitSettle(t, tc.settle)

			// Two 30s steps: a 30s slow tier polls at each, a demoted 60s one at the second.
			for step := 0; step < 2; step++ {
				h.blockUntil(1)
				h.clk.Advance(slowTarget)
				if tc.settle == slowTarget || step == 1 {
					h.waitPolls(t, 1)
				}
			}
			if got := h.counting.countPath("/repos/acme/a/"); got != tc.perMins {
				t.Errorf("budget %q: A polled %d times over 60s of virtual time, want %d (polling-scheduler AC9)", tc.tier, got, tc.perMins)
			}
		})
	}
}

// TestABudgetChangeReachesARunningScheduler is AC9's live half: a tier narrowed while the
// engine runs, as the Settings view does (settings R17), reaches the next scheduling
// decision through the Readout alone. No scheduler method is called.
func TestABudgetChangeReachesARunningScheduler(t *testing.T) {
	a := gh("acme", "a")
	h := newHarness(t, harnessConfig{base: budgetRT{}, pollSet: []domain.RepoID{a}})
	h.gov.SetBudget(config.TierGreedy)
	spendForeign(t, h, foreignBurst)
	h.start(t)

	h.waitPolls(t, 1)
	h.waitSettle(t, slowTarget)

	// Narrow the share while the loop sleeps toward the 30s poll. The decision at 30s reads
	// the next Readout, meets pressure, and demotes the slow tier to 60s, so the poll that
	// greedy would have issued here is not issued and the loop waits out the remainder.
	h.gov.SetBudget(config.TierBackground)
	h.blockUntil(1)
	h.clk.Advance(slowTarget)
	h.waitSettle(t, slowTarget)
	if got := h.counting.countPath("/repos/acme/a/"); got != 1 {
		t.Errorf("A polled %d times by 30s after the Budget narrowed, want 1 (the slow tier demoted live, AC9)", got)
	}

	h.blockUntil(1)
	h.clk.Advance(slowTarget)
	h.waitPolls(t, 1)
	if got := h.counting.countPath("/repos/acme/a/"); got != 2 {
		t.Errorf("A polled %d times by 60s, want 2 (the demoted interval elapsed)", got)
	}
}
