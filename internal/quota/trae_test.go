package quota

import (
	"math"
	"testing"
)

func TestRoundTwoDecimals(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		in   float64
		want float64
	}{
		{name: "zero", in: 0, want: 0},
		{name: "negative_zero", in: math.Copysign(0, -1), want: 0},
		{name: "negative_rounds_to_zero", in: -0.001, want: 0},
		{name: "negative", in: -12.345, want: -12.35},
		{name: "long_fraction", in: 565.7995999999999, want: 565.8},
		{name: "exact_two_decimals", in: 12.34, want: 12.34},
		{name: "round_down", in: 12.344, want: 12.34},
		{name: "round_up", in: 12.346, want: 12.35},
		{name: "large_value", in: 123456789.987, want: 123456789.99},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := roundTwoDecimals(tc.in)
			if got != tc.want {
				t.Fatalf("roundTwoDecimals(%v) = %v, want %v", tc.in, got, tc.want)
			}
			if got == 0 && math.Signbit(got) {
				t.Fatalf("roundTwoDecimals(%v) returned -0", tc.in)
			}
		})
	}
}
