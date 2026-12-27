package utils

import (
	"testing"
)

func TestCalculateFareRounded(t *testing.T) {
	baseFare := 5000.0
	perKmFare := 2000.0

	tests := []struct {
		name       string
		baseFare   float64
		perKmFare  float64
		distanceKm float64
		want       int64
	}{
		{"zero distance", baseFare, perKmFare, 0, 5000},
		{"one km", baseFare, perKmFare, 1, 7000},
		{"half km", baseFare, perKmFare, 0.5, 6000},
		{"0.25 km: 5500 rounds up to 6000", baseFare, perKmFare, 0.25, 6000},
		{"0.5 rounds up", baseFare, perKmFare, 0.5, 6000},
		{"2.4 km: 9800 rounds to 10000", baseFare, perKmFare, 2.4, 10000},
		{"negative distance treated as 0", baseFare, perKmFare, -1, 5000},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := CalculateFareRounded(tt.baseFare, tt.perKmFare, tt.distanceKm)
			if got != tt.want {
				t.Errorf("CalculateFareRounded(%v, %v, %v) = %d, want %d",
					tt.baseFare, tt.perKmFare, tt.distanceKm, got, tt.want)
			}
		})
	}
}

func TestCalculateFareTiered(t *testing.T) {
	base := 4000.0
	tier0_1 := 1500.0
	tier1_2 := 1200.0
	tier2Plus := 1000.0
	tests := []struct {
		name       string
		baseFare   float64
		t0_1       float64
		t1_2       float64
		t2Plus     float64
		distanceKm float64
		want       int64
	}{
		{"0 km", base, tier0_1, tier1_2, tier2Plus, 0, 4000},
		{"0.5 km => base + 0.5*tier0_1", base, tier0_1, tier1_2, tier2Plus, 0.5, 5000},              // 4000 + 750 = 4750 -> 5000
		{"1 km => base + 1*tier0_1", base, tier0_1, tier1_2, tier2Plus, 1, 6000},                    // 4000 + 1500 = 5500 -> 6000
		{"1.6 km => base + 1*tier0_1 + 0.6*tier1_2", base, tier0_1, tier1_2, tier2Plus, 1.6, 6000},  // 4000+1500+720 = 6220 -> 6000
		{"3.2 km => base + t0_1 + t1_2 + 1.2*t2Plus", base, tier0_1, tier1_2, tier2Plus, 3.2, 8000}, // 4000+1500+1200+1200 = 7900 -> 8000
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := CalculateFareTiered(tt.baseFare, tt.t0_1, tt.t1_2, tt.t2Plus, tt.distanceKm)
			if got != tt.want {
				t.Errorf("CalculateFareTiered(...) = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestRoundFareSom(t *testing.T) {
	cases := []struct{ in, want int64 }{
		{0, 0}, {-300, 0}, {499, 0}, {500, 1000}, {1000, 1000}, {5268, 5000},
		{5499, 5000}, {5500, 6000}, {5501, 6000}, {12750, 13000}, {16500, 17000},
	}
	for _, c := range cases {
		if got := RoundFareSom(c.in); got != c.want {
			t.Errorf("RoundFareSom(%d) = %d, want %d", c.in, got, c.want)
		}
	}
}

func TestFormatSoM(t *testing.T) {
	cases := []struct {
		in   int64
		want string
	}{
		{0, "0"},
		{7, "7"},
		{999, "999"},
		{1000, "1 000"},
		{25000, "25 000"},
		{250000, "250 000"},
		{1234567, "1 234 567"},
		{-25000, "-25 000"},
	}
	for _, c := range cases {
		if got := FormatSoM(c.in); got != c.want {
			t.Errorf("FormatSoM(%d) = %q, want %q", c.in, got, c.want)
		}
	}
}
