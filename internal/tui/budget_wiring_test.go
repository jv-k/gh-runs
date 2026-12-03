package tui

import (
	"testing"

	"github.com/jv-k/gh-runs/v2/internal/config"
	"github.com/jv-k/gh-runs/v2/internal/keys"
)

// TestBudgetChangeReachesTheGovernor pins settings R8 and R17 at the root, in the shape of
// the theme, timestamp and profile wiring tests: cycling the Budget row hands the new tier
// to Options.SetBudget from the keystroke that changed it, not at the next launch. Before
// this, the row cycled, the file was written, and nothing that prices polling ever heard,
// which is the do-nothing switch settings R11 refuses.
//
// The seam is a function rather than the governor, so this asserts the tier the root hands
// over. What the governor does with it is internal/governor's test, and that main.go binds
// this seam to the one governor on the transport chain is wiring_test.go's.
func TestBudgetChangeReachesTheGovernor(t *testing.T) {
	var got []config.Tier
	m := New(Options{
		Profile:   keys.Standard,
		Config:    wiringConfig(), // budget: normal
		SetBudget: func(t config.Tier) { got = append(got, t) },
	})

	m = step(t, m, press(",")) // open Settings
	if len(got) != 0 {
		t.Fatalf("opening Settings handed the governor %v; only a change should (R17)", got)
	}
	m = cursorTo(t, m, "budget")
	if len(got) != 0 {
		t.Fatalf("moving the cursor handed the governor %v; only a change should (R17)", got)
	}

	m = step(t, m, press("space")) // normal to greedy
	if len(got) != 1 || got[0] != config.TierGreedy {
		t.Fatalf("cycling the Budget row once handed the governor %v, want [greedy] (settings R8, R17)", got)
	}
	_ = step(t, m, press("space")) // greedy wraps to background
	if len(got) != 2 || got[1] != config.TierBackground {
		t.Errorf("cycling the Budget row twice handed the governor %v, want [greedy background] (settings R8, R17)", got)
	}
}

// TestBudgetWithNoGovernorIsInert pins the headless case: a root built without the seam, as
// every golden is, cycles the row without panicking.
func TestBudgetWithNoGovernorIsInert(t *testing.T) {
	m := New(Options{Profile: keys.Standard, Config: wiringConfig()})
	m = step(t, m, press(","))
	m = cursorTo(t, m, "budget")
	_ = step(t, m, press("space"))
}
