package domain

import "testing"

func TestAlignInterval(t *testing.T) {
	cases := map[int]int{
		0: 0, -5: -5, 1: 1, 7: 6, 8: 6, 9: 10, 11: 10, 13: 12, 14: 15, 15: 15, 17: 15, 18: 20, 25: 20, 26: 30, 45: 30, 46: 60, 59: 60,
		60: 60, 70: 60, 90: 60, 100: 120, 180: 180, 420: 360, 480: 360, 500: 600, 1500: 1200, 2700: 1800, 2701: 3600,
		3600: 3600, 5400: 3600, 5401: 7200, 18000: 14400, 36000: 28800, 86400: 86400, 200000: 86400,
	}
	for in, want := range cases {
		if got := AlignInterval(in); got != want {
			t.Errorf("AlignInterval(%d) = %d, want %d", in, got, want)
		}
	}
}
