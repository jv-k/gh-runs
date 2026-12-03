package governor_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/jv-k/gh-runs/v2/internal/config"
	"github.com/jv-k/gh-runs/v2/internal/governor"
)

// The reference cold start of TestPressureIsAProjection: ~189 primary requests in one
// burst against a healthy remaining, with the reset 45 minutes out. Under the bare R8a
// projection it reads as ~38/min and projects exhaustion ~127 minutes away, so it is
// silent. The Budget share is the only input these tests vary.
const (
	shareBurst     = 189
	shareRemaining = 4811
	shareResetOut  = baseUnix + 2700
)

// burstAt returns a governor that has observed the reference cold start under tier.
func burstAt(t *testing.T, tier config.Tier) *governor.Governor {
	t.Helper()
	g := governor.New(respondWith(http.StatusOK, shareRemaining, shareResetOut, "{}"), baseClock())
	g.SetBudget(tier)
	getN(t, g, shareBurst)
	return g
}

// TestTheBudgetShareMovesPressure pins rate-governor R19 and AC13 at the governor: the
// intent-level Budget share is honoured over reads, and the only route it has to the
// observed request rate is the Readout's pressure, which is what the polling scheduler
// demotes on (polling-scheduler R13 to R15, ADR-0021's "only through the Readout").
//
// One burst, three tiers. Greedy is the bare R8a projection and stays silent. Normal
// keeps the documented silence of the reference cold start. Background permits the tool
// a quarter of what is left before the reset, and the same burst spends that inside 45
// minutes, so it reports pressure. If the share were not wired into the projection every
// tier would read alike and the background row would fail.
func TestTheBudgetShareMovesPressure(t *testing.T) {
	for _, tc := range []struct {
		tier config.Tier
		want bool
	}{
		{config.TierGreedy, false},
		{config.TierNormal, false},
		{config.TierBackground, true},
	} {
		t.Run(string(tc.tier), func(t *testing.T) {
			if got := burstAt(t, tc.tier).Readout().Pressure; got != tc.want {
				t.Errorf("budget %q: Readout().Pressure = %v, want %v (rate-governor R19, AC13)", tc.tier, got, tc.want)
			}
		})
	}
}

// TestTheBudgetShareChangesLive pins the running half of settings R17 at the governor: a
// tier changed in the Settings view takes effect at the next Readout, with no restart and
// no new request. The same observed burn reads as pressure the moment the share narrows
// and stops reading as pressure the moment it widens.
func TestTheBudgetShareChangesLive(t *testing.T) {
	g := burstAt(t, config.TierGreedy)
	if g.Readout().Pressure {
		t.Fatal("the reference cold start reported pressure under greedy (R8a)")
	}
	g.SetBudget(config.TierBackground)
	if !g.Readout().Pressure {
		t.Error("narrowing the Budget to background did not move the next Readout (settings R17, rate-governor R19)")
	}
	g.SetBudget(config.TierGreedy)
	if g.Readout().Pressure {
		t.Error("widening the Budget back to greedy left the Readout under pressure (settings R17)")
	}
}

// TestAnUnknownTierIsNormal pins the fallback. config clamps an unrecognised tier to
// normal with a diagnostic before it gets here, so this is a guard rather than a path:
// a value the governor does not know must not read as a wider share than the default.
func TestAnUnknownTierIsNormal(t *testing.T) {
	if burstAt(t, config.Tier("lavish")).Readout().Pressure != burstAt(t, config.TierNormal).Readout().Pressure {
		t.Error("an unrecognised tier did not read as normal")
	}
	g := burstAt(t, config.TierBackground)
	g.SetBudget(config.Tier("lavish"))
	if g.Readout().Pressure != burstAt(t, config.TierNormal).Readout().Pressure {
		t.Error("an unrecognised tier set live did not read as normal")
	}
}

// TestTheBudgetNeverPacesAWrite pins rate-governor R19, AC14 and ADR-0007: the Budget is a
// share of the primary limit, and a Purge is bound by the secondary one, so the share has
// nothing to say about a write. Two governors observe the same reads, one at the widest
// tier and one at the narrowest, and the narrow one is under pressure. Both must report
// the same write rate and the same ceiling, and both must release a second DELETE after
// exactly the same interval on the injected clock.
func TestTheBudgetNeverPacesAWrite(t *testing.T) {
	wide := burstAt(t, config.TierGreedy)
	narrow := burstAt(t, config.TierBackground)
	if !narrow.Readout().Pressure || wide.Readout().Pressure {
		t.Fatal("the precondition failed: background must be under pressure and greedy not")
	}

	if w, n := wide.WriteRate(), narrow.WriteRate(); w != n {
		t.Errorf("WriteRate under greedy = %v, under background = %v; the Budget must not pace a write (R19, AC14)", w, n)
	}
	wc, _ := wide.WriteCeiling()
	nc, _ := narrow.WriteCeiling()
	if wc != nc {
		t.Errorf("WriteCeiling under greedy = %v, under background = %v; the Budget must not move the ceiling (R19, ADR-0007)", wc, nc)
	}

	if w, n := secondWriteAfter(t, config.TierGreedy), secondWriteAfter(t, config.TierBackground); w != n {
		t.Errorf("second DELETE released after %v under greedy and %v under background; the Budget must not pace a write (R19, AC14)", w, n)
	}
}

// secondWriteAfter measures, on the injected clock, how long a second DELETE waits behind
// the first on a governor that has observed the reference burst under tier.
func secondWriteAfter(t *testing.T, tier config.Tier) time.Duration {
	t.Helper()
	clk := baseClock()
	tr := respondWith(http.StatusOK, shareRemaining, shareResetOut, "{}")
	g := governor.New(tr, clk)
	g.SetBudget(tier)
	getN(t, g, shareBurst)
	tr.serve(http.StatusNoContent, shareRemaining, shareResetOut, "")

	start := clk.Now()
	del(t, g)
	issued := make(chan time.Time, 1)
	go func() {
		del(t, g)
		issued <- clk.Now()
	}()
	if err := clk.BlockUntilContext(context.Background(), 1); err != nil {
		t.Fatalf("block until the second write parks: %v", err)
	}
	// Step the clock in small increments rather than one large Advance, because a released
	// writer reports the advanced now whatever its real deadline was. The first step after
	// which the writer is no longer parked is its release, to within one step.
	const step = 50 * time.Millisecond
	for i := 0; i < 400; i++ {
		clk.Advance(step)
		parked, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		err := clk.BlockUntilContext(parked, 1)
		cancel()
		if err != nil {
			return (<-issued).Sub(start)
		}
	}
	t.Fatal("the second write never released")
	return 0
}
