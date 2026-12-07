package dispatcher

import (
	"math"
	"testing"
	"time"
)

const platformCap = 20

func TestTuningFillsWhatItLeavesOutWhenTheResultIsUsable(t *testing.T) {
	if got := (Tuning{}).OrDefault(); got != DefaultTuning {
		t.Fatalf("zero tuning = %+v, want the defaults", got)
	}
	got := Tuning{RiseWithin: 1.1}.OrDefault()
	want := Tuning{StableRuns: DefaultTuning.StableRuns, RiseWithin: 1.1, HalveBeyond: DefaultTuning.HalveBeyond}
	if got != want {
		t.Fatalf("partial tuning = %+v, want %+v", got, want)
	}
}

func TestNextConcurrency(t *testing.T) {
	solo := 10 * time.Minute
	for name, tt := range map[string]struct {
		cur    Concurrency
		obs    Observation
		wantN  int
		wantSt int
	}{
		"a stable median counts toward a rise": {
			Concurrency{N: 2, Stable: 1}, Observation{Solo: solo, Loaded: 12 * time.Minute}, 2, 2},
		"the fifth stable median raises N by one": {
			Concurrency{N: 2, Stable: 4}, Observation{Solo: solo, Loaded: 11 * time.Minute}, 3, 0},
		"a median exactly at the rise band is stable": {
			Concurrency{N: 2, Stable: 4}, Observation{Solo: 100 * time.Second, Loaded: 125 * time.Second}, 3, 0},
		"a median between the bands holds N and restarts the count": {
			Concurrency{N: 4, Stable: 3}, Observation{Solo: solo, Loaded: 14 * time.Minute}, 4, 0},
		"a median past the fall band halves N": {
			Concurrency{N: 6, Stable: 3}, Observation{Solo: solo, Loaded: 16 * time.Minute}, 3, 0},
		"a median exactly at the fall band holds N": {
			Concurrency{N: 4, Stable: 3}, Observation{Solo: 100 * time.Second, Loaded: 150 * time.Second}, 4, 0},
		"a rate-limit stop halves N": {
			Concurrency{N: 5, Stable: 3}, Observation{Solo: solo, Loaded: solo, RateLimited: true}, 2, 0},
		"halving never goes below one": {
			Concurrency{N: 1}, Observation{RateLimited: true}, 1, 0},
		"a rise from 15 stays at 15": {
			Concurrency{N: MaxRunsAtOnce, Stable: 4}, Observation{Solo: solo, Loaded: solo}, 15, 0},
		"N above 15 is brought down to it": {
			Concurrency{N: platformCap}, Observation{}, 15, 0},
		"an unset N reads as one": {
			Concurrency{}, Observation{Solo: solo, Loaded: solo}, 1, 1},
		"no solo baseline holds N": {
			Concurrency{N: 3, Stable: 2}, Observation{Loaded: solo}, 3, 2},
		"no loaded median holds N": {
			Concurrency{N: 3, Stable: 2}, Observation{Solo: solo}, 3, 2},
	} {
		t.Run(name, func(t *testing.T) {
			got := NextConcurrency(tt.cur, tt.obs, DefaultTuning, platformCap)
			if got.N != tt.wantN || got.Stable != tt.wantSt {
				t.Fatalf("got %+v, want N %d stable %d", got, tt.wantN, tt.wantSt)
			}
		})
	}
}

func TestNextConcurrencyIsHeldToAPlatformCapUnderFifteen(t *testing.T) {
	solo := 10 * time.Minute
	for name, cur := range map[string]Concurrency{
		"a rise from the cap": {N: 12, Stable: 4},
		"N above the cap":     {N: 15},
	} {
		t.Run(name, func(t *testing.T) {
			if got := NextConcurrency(cur, Observation{Solo: solo, Loaded: solo}, DefaultTuning, 12); got.N != 12 {
				t.Fatalf("got %+v, want N 12", got)
			}
		})
	}
}

func TestRecommend(t *testing.T) {
	solo := 10 * time.Minute
	stable := Observation{Solo: solo, Loaded: 12 * time.Minute}
	for name, tt := range map[string]struct {
		prev Recommendation
		n    int
		obs  Observation
		want Recommendation
	}{
		"a stable median counts toward one more": {
			Recommendation{N: 2, Stable: 2, Basis: BasisSteady}, 2, stable, Recommendation{N: 2, Stable: 3, Basis: BasisSteady}},
		"the fifth stable median recommends one more": {
			Recommendation{N: 2, Stable: 4, Basis: BasisSteady}, 2, stable, Recommendation{N: 3, Stable: 5, Basis: BasisRise}},
		"a stable median after a rise keeps recommending one more": {
			Recommendation{N: 3, Stable: 5, Basis: BasisRise}, 2, stable, Recommendation{N: 3, Stable: 5, Basis: BasisRise}},
		"a median between the bands recommends N and restarts the count": {
			Recommendation{N: 3, Stable: 5, Basis: BasisRise}, 2, Observation{Solo: solo, Loaded: 14 * time.Minute},
			Recommendation{N: 2, Basis: BasisSteady}},
		"a slow median recommends half": {
			Recommendation{N: 2, Stable: 3, Basis: BasisSteady}, 4, Observation{Solo: solo, Loaded: 16 * time.Minute},
			Recommendation{N: 2, Basis: BasisSlow}},
		"a rate-limit stop recommends half": {
			Recommendation{}, 5, Observation{RateLimited: true}, Recommendation{N: 2, Basis: BasisRateLimited}},
		"halving one recommends one": {
			Recommendation{}, 1, Observation{RateLimited: true}, Recommendation{N: 1, Basis: BasisSteady}},
		"no medians leave the recommendation as it was": {
			Recommendation{N: 1, Basis: BasisSlow}, 2, Observation{Solo: solo}, Recommendation{N: 1, Basis: BasisSlow}},
		"15 holds the recommendation at N": {
			Recommendation{N: MaxRunsAtOnce, Stable: 4, Basis: BasisSteady}, MaxRunsAtOnce, stable,
			Recommendation{N: 15, Basis: BasisSteady}},
	} {
		t.Run(name, func(t *testing.T) {
			if got := Recommend(tt.prev, tt.n, tt.obs, DefaultTuning, platformCap); got != tt.want {
				t.Fatalf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestOrDefaultReadsAnUnusableTuningAsTheDefaults(t *testing.T) {
	for name, tt := range map[string]Tuning{
		"a negative count":        {StableRuns: -2},
		"an inverted band":        {StableRuns: 3, RiseWithin: 1.6, HalveBeyond: 1.4},
		"equal bands":             {RiseWithin: 1.4, HalveBeyond: 1.4},
		"a negative rise band":    {RiseWithin: -2},
		"a negative fall band":    {RiseWithin: 1.2, HalveBeyond: -2},
		"a rise band that is NaN": {RiseWithin: math.NaN()},
		"an infinite rise band":   {RiseWithin: math.Inf(1)},
		"a fall band that is NaN": {HalveBeyond: math.NaN()},
		"an infinite fall band":   {HalveBeyond: math.Inf(1)},
	} {
		t.Run(name, func(t *testing.T) {
			if got := tt.OrDefault(); got != DefaultTuning {
				t.Fatalf("OrDefault = %+v, want %+v", got, DefaultTuning)
			}
		})
	}
}

func TestRunsAtOnceMaxNeverGoesBelowOne(t *testing.T) {
	for _, platformLimit := range []int{0, -3} {
		if got := RunsAtOnceMax(platformLimit); got != MinRunsAtOnce {
			t.Fatalf("RunsAtOnceMax(%d) = %d, want %d", platformLimit, got, MinRunsAtOnce)
		}
	}
	if got := RunsAtOnceMax(20); got != MaxRunsAtOnce {
		t.Fatalf("RunsAtOnceMax(20) = %d, want %d", got, MaxRunsAtOnce)
	}
}

func TestNextConcurrencyNeverGoesBelowOneRunAtOnce(t *testing.T) {
	solo := 10 * time.Minute
	for name, tt := range map[string]struct {
		cur    Concurrency
		obs    Observation
		limit  int
		wantN  int
		wantSt int
	}{
		"a zero cap with no evidence stops at one": {
			Concurrency{N: 4}, Observation{}, 0, 1, 0},
		"a zero cap mid-band stops at one": {
			Concurrency{N: 4, Stable: 3}, Observation{Solo: solo, Loaded: 14 * time.Minute}, 0, 1, 0},
		"a negative cap stops at one": {
			Concurrency{N: 4}, Observation{Solo: solo, Loaded: 14 * time.Minute}, -3, 1, 0},
		"an unset N stops at one at the cap": {
			Concurrency{}, Observation{Solo: solo, Loaded: 14 * time.Minute}, platformCap, 1, 0},
		"a negative N stops at one at the cap": {
			Concurrency{N: -3}, Observation{Solo: solo, Loaded: 14 * time.Minute}, platformCap, 1, 0},
	} {
		t.Run(name, func(t *testing.T) {
			got := NextConcurrency(tt.cur, tt.obs, DefaultTuning, tt.limit)
			if got.N != tt.wantN || got.Stable != tt.wantSt {
				t.Fatalf("got %+v, want N %d stable %d", got, tt.wantN, tt.wantSt)
			}
		})
	}
}

// TestNextConcurrencyReadsAnUnusableTuningAsTheDefaults: a 1.2x loaded median is
// stable under the defaults and would halve or rise at once under the zero or
// inverted tuning, so only the defaults hold N and count it.
func TestNextConcurrencyReadsAnUnusableTuningAsTheDefaults(t *testing.T) {
	solo := 10 * time.Minute
	settled := Observation{Solo: solo, Loaded: 12 * time.Minute}
	for name, tuning := range map[string]Tuning{
		"a zero tuning":        {},
		"an inverted band":     {StableRuns: 1, RiseWithin: 1.3, HalveBeyond: 1.2},
		"a negative count":     {StableRuns: -1},
		"a negative rise band": {RiseWithin: -2},
	} {
		t.Run(name, func(t *testing.T) {
			if got := NextConcurrency(Concurrency{N: 2, Stable: 1}, settled, tuning, platformCap); got != (Concurrency{N: 2, Stable: 2}) {
				t.Fatalf("got %+v, want N 2 stable 2", got)
			}
		})
	}
}

func TestRecommendNeverGoesBelowOneRunAtOnce(t *testing.T) {
	solo := 10 * time.Minute
	held := Observation{Solo: solo, Loaded: 14 * time.Minute}
	for name, tt := range map[string]struct {
		n     int
		limit int
		want  Recommendation
	}{
		"a zero cap recommends one": {
			2, 0, Recommendation{N: 1, Basis: BasisSlow}},
		"a negative cap recommends one": {
			2, -3, Recommendation{N: 1, Basis: BasisSlow}},
		"an owner N of zero recommends one": {
			0, platformCap, Recommendation{N: 1, Basis: BasisSteady}},
		"a negative owner N recommends one": {
			-3, platformCap, Recommendation{N: 1, Basis: BasisSteady}},
	} {
		t.Run(name, func(t *testing.T) {
			if got := Recommend(Recommendation{}, tt.n, held, DefaultTuning, tt.limit); got != tt.want {
				t.Fatalf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestRecommendReadsAnUnusableTuningAsTheDefaults(t *testing.T) {
	solo := 10 * time.Minute
	settled := Observation{Solo: solo, Loaded: 12 * time.Minute}
	for name, tt := range map[string]struct {
		prev Recommendation
		tun  Tuning
		want Recommendation
	}{
		"a rise reports the defaulted count": {
			Recommendation{N: 2, Stable: 4, Basis: BasisSteady}, Tuning{},
			Recommendation{N: 3, Stable: DefaultTuning.StableRuns, Basis: BasisRise}},
		"an inverted band rises only at the default count": {
			Recommendation{N: 2, Stable: 1, Basis: BasisSteady},
			Tuning{StableRuns: 1, RiseWithin: 1.3, HalveBeyond: 1.2},
			Recommendation{N: 2, Stable: 2, Basis: BasisSteady}},
	} {
		t.Run(name, func(t *testing.T) {
			if got := Recommend(tt.prev, 2, settled, tt.tun, platformCap); got != tt.want {
				t.Fatalf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}
