package throwaway

import (
	"slices"
	"testing"
)

func TestPages(t *testing.T) {
	for total, want := range map[int]int{0: 0, 1: 1, 2: 1, 3: 2, 4: 2, 5: 3} {
		if got := PageCount(total, 2); got != want {
			t.Errorf("PageCount(%d, 2) = %d, want %d", total, got, want)
		}
	}
	items := []string{"a", "b", "c", "d", "e"}
	for n, want := range map[int][]string{-1: nil, 0: nil, 1: {"a", "b"}, 2: {"c", "d"}, 3: {"e"}, 4: nil} {
		if got := Page(items, n, 2); !slices.Equal(got, want) {
			t.Errorf("Page(%d) = %v, want %v", n, got, want)
		}
	}
}
