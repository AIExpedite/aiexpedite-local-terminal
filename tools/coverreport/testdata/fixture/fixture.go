// Package coverfixture is source for the hand-written profile cover.out,
// which names its statement blocks by line and column.
package coverfixture

// Covered runs in full.
func Covered(a, b int) int {
	sum := a + b
	return sum
}

// Uncovered never runs.
func Uncovered(s string) string {
	out := s + s
	return out
}

// Partial runs, but not its negative branch.
func Partial(n int) int {
	if n < 0 {
		n = -n
		return n
	}
	return n * 2
}
