// Package throwaway is a small helper used to try out code reviews. It is never merged.
package throwaway

// Clamp returns v limited to the range lo to hi.
func Clamp(v, lo, hi int) int {
	return max(lo, min(v, hi))
}
