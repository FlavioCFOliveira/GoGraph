package oracle

import (
	"errors"
	"fmt"
	"math"
	"math/big"
	"slices"
)

// ErrSingular reports a linear system without a unique solution.
var ErrSingular = errors.New("oracle: singular matrix")

// Solve returns the solution of a·x = b by Gaussian elimination with partial
// pivoting (Higham §9.1). a is square; a and b are not modified.
func Solve(a [][]float64, b []float64) ([]float64, error) {
	n := len(a)
	m := make([][]float64, n)
	for i := range m {
		m[i] = append(slices.Clone(a[i]), b[i])
	}
	for c := range n {
		p := c
		for i := c + 1; i < n; i++ {
			if math.Abs(m[i][c]) > math.Abs(m[p][c]) {
				p = i
			}
		}
		if m[p][c] == 0 {
			return nil, fmt.Errorf("%w: column %d", ErrSingular, c)
		}
		m[c], m[p] = m[p], m[c]
		for i := c + 1; i < n; i++ {
			f := m[i][c] / m[c][c]
			for j := c; j <= n && f != 0; j++ {
				m[i][j] -= f * m[c][j]
			}
		}
	}
	x := make([]float64, n)
	for i := n - 1; i >= 0; i-- {
		s := m[i][n]
		for j := i + 1; j < n; j++ {
			s -= m[i][j] * x[j]
		}
		x[i] = s / m[i][i]
	}
	return x, nil
}

// SolveRat is [Solve] in exact rational arithmetic. Keep n ≤ 30.
func SolveRat(a [][]*big.Rat, b []*big.Rat) ([]*big.Rat, error) {
	n := len(a)
	m := make([][]*big.Rat, n)
	for i := range m {
		m[i] = make([]*big.Rat, n+1)
		for j := range n {
			m[i][j] = new(big.Rat).Set(a[i][j])
		}
		m[i][n] = new(big.Rat).Set(b[i])
	}
	t := new(big.Rat)
	for c := range n {
		p := c
		for p < n && m[p][c].Sign() == 0 {
			p++
		}
		if p == n {
			return nil, fmt.Errorf("%w: column %d", ErrSingular, c)
		}
		m[c], m[p] = m[p], m[c]
		for i := range n {
			if i == c || m[i][c].Sign() == 0 {
				continue
			}
			f := new(big.Rat).Quo(m[i][c], m[c][c])
			for j := c; j <= n; j++ {
				m[i][j].Sub(m[i][j], t.Mul(f, m[c][j]))
			}
		}
	}
	x := make([]*big.Rat, n)
	for i := range x {
		x[i] = new(big.Rat).Quo(m[i][n], m[i][i])
	}
	return x, nil
}

// SymmetricEigen returns the eigenvalues of the symmetric matrix a in descending
// order and the matching unit eigenvectors, by cyclic Jacobi rotations (Golub
// and Van Loan, Matrix Computations, 4th ed., §8.5). a is not modified.
func SymmetricEigen(a [][]float64) (values []float64, vectors [][]float64) {
	n := len(a)
	m, v := make([][]float64, n), make([][]float64, n)
	var norm float64
	for i := range n {
		m[i] = slices.Clone(a[i])
		v[i] = make([]float64, n)
		v[i][i] = 1
		for _, x := range a[i] {
			norm += x * x
		}
	}
	for range 100 { // converges quadratically; a sweep count past 10 is unusual
		var off float64
		for p := range n {
			for q := p + 1; q < n; q++ {
				off += m[p][q] * m[p][q]
				if m[p][q] != 0 {
					rotate(m, v, p, q)
				}
			}
		}
		if off <= norm*1e-32 {
			break
		}
	}
	order := make([]int, n)
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(i, j int) int {
		switch {
		case m[i][i] > m[j][j]:
			return -1
		case m[i][i] < m[j][j]:
			return 1
		}
		return 0
	})
	for _, k := range order {
		values = append(values, m[k][k])
		vec := make([]float64, n)
		for i := range vec {
			vec[i] = v[i][k]
		}
		vectors = append(vectors, vec)
	}
	return values, vectors
}

// rotate applies the Jacobi rotation that annihilates m[p][q] and accumulates
// it in v.
func rotate(m, v [][]float64, p, q int) {
	theta := (m[q][q] - m[p][p]) / (2 * m[p][q])
	t := math.Copysign(1/(math.Abs(theta)+math.Hypot(theta, 1)), theta)
	c := 1 / math.Hypot(t, 1)
	s := t * c
	for k := range m {
		m[k][p], m[k][q] = c*m[k][p]-s*m[k][q], s*m[k][p]+c*m[k][q]
	}
	for k := range m {
		m[p][k], m[q][k] = c*m[p][k]-s*m[q][k], s*m[p][k]+c*m[q][k]
	}
	m[p][q], m[q][p] = 0, 0
	for k := range v {
		v[k][p], v[k][q] = c*v[k][p]-s*v[k][q], s*v[k][p]+c*v[k][q]
	}
}

// norm2 returns the Euclidean norm.
func norm2(x []float64) float64 {
	var s float64
	for _, v := range x {
		s += v * v
	}
	return math.Sqrt(s)
}

// normalise returns x scaled to unit Euclidean norm; a zero vector is returned
// as it is.
func normalise(x []float64) []float64 {
	out := slices.Clone(x)
	if n := norm2(x); n > 0 {
		for i := range out {
			out[i] /= n
		}
	}
	return out
}
