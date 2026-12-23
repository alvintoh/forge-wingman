package money

import (
	"math"
	"testing"
)

func TestFromUSDRoundsToTheNearestMicro(t *testing.T) {
	for _, tt := range []struct {
		usd  float64
		want Micros
	}{
		{0, 0},
		{1, 1_000_000},
		{0.5, 500_000},
		{0.0000004, 0},
		{0.0000006, 1},
		{12.3456785, 12_345_679}, // rounds half away from zero at the micro boundary
	} {
		if got := FromUSD(tt.usd); got != tt.want {
			t.Errorf("FromUSD(%v) = %d, want %d", tt.usd, got, tt.want)
		}
	}
}

func TestFromUSDReturnsZeroForNaNAndNegativeAmounts(t *testing.T) {
	for _, usd := range []float64{math.NaN(), math.Inf(-1), -1, -0.0000001, -1e300} {
		if got := FromUSD(usd); got != 0 {
			t.Errorf("FromUSD(%v) = %d, want zero micros", usd, got)
		}
	}
}

func TestFromUSDSaturatesAtTheInt64Ceiling(t *testing.T) {
	// 9.3e12 dollars is 9.3e18 micros, above 2^63.
	for _, usd := range []float64{math.Inf(1), 1e300, 9.3e12} {
		if got := FromUSD(usd); got != Micros(math.MaxInt64) {
			t.Errorf("FromUSD(%v) = %d, want math.MaxInt64", usd, got)
		}
	}
	// Exactly 2^63 micros is the boundary >= must catch, since
	// float64(math.MaxInt64) rounds up to it. The premise is asserted here
	// rather than assumed: if the division and multiplication ever failed to
	// land on 2^63, this case would not test the boundary at all.
	boundary := math.Ldexp(1, 63) / float64(Dollar)
	if product := boundary * float64(Dollar); product != math.Ldexp(1, 63) {
		t.Fatalf("boundary premise: %v dollars is %v micros, want 2^63", boundary, product)
	}
	if got := FromUSD(boundary); got != Micros(math.MaxInt64) {
		t.Errorf("FromUSD(%v) = %d, want math.MaxInt64 at the 2^63 boundary", boundary, got)
	}
	// Just inside the ceiling: 9e18 micros, below 2^63, converts as it is.
	if got, want := FromUSD(9e12), Micros(9_000_000_000_000_000_000); got != want {
		t.Errorf("FromUSD(9e12) = %d, want %d", got, want)
	}
}

func TestUSDRoundTripsFromUSD(t *testing.T) {
	if got := (12 * Dollar).USD(); got != 12 {
		t.Fatalf("USD() = %v, want 12", got)
	}
}

func TestPlusHoldsAtTheMaximumAndNeverCreditsANegative(t *testing.T) {
	for _, tt := range []struct{ m, n, want Micros }{
		{2, 3, 5},
		{math.MaxInt64, 1, math.MaxInt64},
		{5, -3, 5},
	} {
		if got := tt.m.Plus(tt.n); got != tt.want {
			t.Errorf("%d plus %d = %d, want %d", tt.m, tt.n, got, tt.want)
		}
	}
}

func TestScaleUpRoundsUpAndHoldsAtTheMaximum(t *testing.T) {
	for name, tt := range map[string]struct{ m, num, den, want Micros }{
		"exact":                        {m: 1_500_000, num: 60, den: 15, want: 6_000_000},
		"rounds up":                    {m: 1, num: 60, den: 100, want: 1},
		"a product past 64 bits":       {m: math.MaxInt64, num: 60, den: 60, want: math.MaxInt64},
		"a result past the maximum":    {m: math.MaxInt64, num: 3, den: 2, want: math.MaxInt64},
		"a result past 64 bits":        {m: math.MaxInt64, num: 60, den: 1, want: math.MaxInt64},
		"no divisor is the maximum":    {m: 1, num: 60, den: 0, want: math.MaxInt64},
		"a negative amount is nothing": {m: -5, num: 60, den: 15},
	} {
		if got := tt.m.ScaleUp(tt.num, tt.den); got != tt.want {
			t.Errorf("%s: %d, want %d", name, got, tt.want)
		}
	}
}
