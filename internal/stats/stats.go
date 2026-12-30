// Package stats holds the small amount of numerical code that several
// packages share.
package stats

import "math"

// Logit returns the log-odds of p, which is kept away from 0 and 1.
func Logit(p float64) float64 {
	p = min(max(p, 0.01), 0.99)
	return math.Log(p / (1 - p))
}

// NormalCDF returns the probability that a standard normal value is below z.
func NormalCDF(z float64) float64 { return math.Erfc(-z/math.Sqrt2) / 2 }

// MeanSD returns the mean and standard deviation of the values.
func MeanSD(v []float64) (mean, sd float64) {
	if len(v) == 0 {
		return 0, 0
	}
	for _, x := range v {
		mean += x
	}
	mean /= float64(len(v))
	for _, x := range v {
		sd += (x - mean) * (x - mean)
	}
	return mean, math.Sqrt(sd / float64(len(v)))
}

// Z95 is the two-sided 95% point of the normal distribution.
const Z95 = 1.959964

// Wilson returns the 95% Wilson score interval for a success rate. Successes
// may be fractional, because some outcomes are graded between 0 and 1.
func Wilson(successes, n float64) (low, high float64) {
	if n <= 0 {
		return 0, 1
	}
	p, z2 := successes/n, Z95*Z95
	centre := (p + z2/(2*n)) / (1 + z2/n)
	half := Z95 / (1 + z2/n) * math.Sqrt(p*(1-p)/n+z2/(4*n*n))
	return max(0, centre-half), min(1, centre+half)
}

// Ridge fits y = w·x by least squares with a penalty that pulls the weights
// toward a starting point. It keeps only the sufficient statistics, so it can
// learn from a stream, and its zero value with a dimension set is ready to use.
type Ridge struct {
	Dim   int       `json:"dim"`
	Gram  []float64 `json:"gram"`  // sum of x xᵀ, row by row
	Cross []float64 `json:"cross"` // sum of y x
	N     float64   `json:"n"`
}

// NewRidge returns an empty regression with the given number of features.
func NewRidge(dim int) *Ridge {
	return &Ridge{Dim: dim, Gram: make([]float64, dim*dim), Cross: make([]float64, dim)}
}

// Add records an observation. Earlier ones are first discounted by decay, so
// that the fit follows changes; use 1 to weigh all observations equally.
func (r *Ridge) Add(x []float64, y, decay float64) {
	for i := range r.Gram {
		r.Gram[i] *= decay
	}
	for i := range r.Dim {
		r.Cross[i] = r.Cross[i]*decay + x[i]*y
		for j := range r.Dim {
			r.Gram[i*r.Dim+j] += x[i] * x[j]
		}
	}
	r.N = r.N*decay + 1
}

// Fit returns the weights that minimise the squared error plus
// penalty·|w-start|².
func (r *Ridge) Fit(start []float64, penalty float64) []float64 {
	a, b := make([]float64, len(r.Gram)), make([]float64, r.Dim)
	copy(a, r.Gram)
	for i := range r.Dim {
		a[i*r.Dim+i] += penalty
		b[i] = r.Cross[i] + penalty*start[i] //nolint:gosec // one weight for each dimension
	}
	return solve(a, b)
}

// solve solves a·x = b for a symmetric positive definite matrix by Cholesky
// decomposition. It overwrites both arguments.
func solve(a, b []float64) []float64 {
	n := len(b)
	for i := range n {
		for j := range i + 1 {
			sum := a[i*n+j]
			for k := range j {
				sum -= a[i*n+k] * a[j*n+k]
			}
			if i == j {
				a[i*n+i] = math.Sqrt(max(sum, 1e-12))
			} else {
				a[i*n+j] = sum / a[j*n+j]
			}
		}
	}
	for i := range n {
		for k := range i {
			b[i] -= a[i*n+k] * b[k]
		}
		b[i] /= a[i*n+i]
	}
	for i := n - 1; i >= 0; i-- {
		for k := i + 1; k < n; k++ {
			b[i] -= a[k*n+i] * b[k]
		}
		b[i] /= a[i*n+i]
	}
	return b
}

// AnyTime returns the half width of a 95 % interval for a mean that stays
// valid when it is looked at again after every new observation. An ordinary
// interval does not: whoever checks two equal models every day finds a "winner"
// in a third of all cases. Sd is the standard deviation of one observation.
func AnyTime(sd, n float64) float64 {
	if n <= 0 {
		return math.Inf(1)
	}
	const alpha, tightest = 0.05, 100 // the interval is narrowest around this many observations
	l := -2 * math.Log(alpha)
	rho := (l + math.Log(l+1)) / tightest
	return sd * math.Sqrt(2*(n*rho+1)/(n*n*rho)*math.Log(math.Sqrt(n*rho+1)/alpha))
}
