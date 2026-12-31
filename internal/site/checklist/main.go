// Command checklist says whether a file is a whole public suffix list: scripts/refresh-suffix-list.sh runs it.
package main

import (
	"fmt"
	"os"

	"github.com/collies-ai/collie-agent/internal/site"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: checklist FILE")
		os.Exit(2)
	}
	b, err := os.ReadFile(os.Args[1])
	if err == nil {
		err = site.Check(b)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s is not a good public suffix list: %v\n", os.Args[1], err)
		os.Exit(1)
	}
}
