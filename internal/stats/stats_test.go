package stats

import (
	"math"
	"testing"
)

func TestRidgeRecoversWeights(t *testing.T) {
	want := []float64{2, -1, 0.5}
	r := NewRidge(3)
	for i := range 200 {
		x := []float64{1, math.Sin(float64(i)), math.Cos(float64(3 * i))}
		r.Add(x, want[0]*x[0]+want[1]*x[1]+want[2]*x[2], 1)
	}
	for i, got := range r.Fit(make([]float64, 3), 1e-6) {
		if math.Abs(got-want[i]) > 1e-3 {
			t.Errorf("weight %d: got %.4f, want %.4f", i, got, want[i])
		}
	}
	// Without data the fit is the starting point.
	if got := NewRidge(1).Fit([]float64{7}, 1)[0]; math.Abs(got-7) > 1e-9 {
		t.Errorf("got %v, want 7", got)
	}
}

func TestWilson(t *testing.T) {
	// Reference values from R: prop.test(8, 10, correct = FALSE).
	low, high := Wilson(8, 10)
	if math.Abs(low-0.4902) > 1e-3 || math.Abs(high-0.9433) > 1e-3 {
		t.Errorf("got %.4f to %.4f", low, high)
	}
	if low, high := Wilson(0, 0); low != 0 || high != 1 {
		t.Errorf("no data must give the full range, got %v to %v", low, high)
	}
}
