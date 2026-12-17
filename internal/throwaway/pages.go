// Package throwaway is a small helper used to try out code reviews. It is never merged.
package throwaway

// PageCount returns how many pages of size items are needed to show total items: 0 for none, and a last, partly
// filled page counts. size is at least 1.
func PageCount(total, size int) int {
	return (total + size - 1) / size
}

// Page returns the items of page n (the first page is 1), or nil when there is no such page.
func Page(items []string, n, size int) []string {
	if n < 1 {
		return nil
	}
	start := (n - 1) * size
	if start >= len(items) {
		return nil
	}
	return items[start:min(start+size, len(items))]
}
