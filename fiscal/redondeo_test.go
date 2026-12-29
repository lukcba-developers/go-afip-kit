package fiscal

import "testing"

func TestCalcularIVA_RoundsToNearestCent(t *testing.T) {
	cases := []struct {
		base     float64
		alicuota int
		want     float64
	}{
		{100.08, 5, 21.02}, // 21.0168
		{100.07, 5, 21.01}, // 21.0147
		{0.05, 4, 0.01},    // 0.00525
		{1.90, 9, 0.05},    // 0.0475
		{0.10, 9, 0},       // 0.0025
		{-100.08, 5, -21.02},
	}
	for _, tc := range cases {
		got, err := CalcularIVA(tc.base, tc.alicuota)
		if err != nil {
			t.Fatal(err)
		}
		if got != tc.want {
			t.Errorf("CalcularIVA(%v, %d) = %v, want %v", tc.base, tc.alicuota, got, tc.want)
		}
	}
}
