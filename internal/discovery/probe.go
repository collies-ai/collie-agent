package discovery

import (
	"fmt"
	"sync"
	"time"
)

// FolderTimeout bounds how long reading one folder (finding its .git, reading its git config) may take, and
// RootTimeout how long walking one root folder may take. A folder the OS keeps collie-agent from reading can block
// open() instead of failing (macOS privacy protection on an external disk, a dead network mount): without a bound one
// such folder would stall the whole inventory, with nothing in the log. Tests replace them.
var (
	FolderTimeout = 10 * time.Second
	RootTimeout   = 2 * time.Minute
)

// Skipped is a folder discovery left out for a reason worth telling the person: it blocked, or its git config could
// not be read. Folders that are simply not repos, or repos without remotes, are not reported.
type Skipped struct {
	Path   string
	Source string // where the folder came from: SourceRoot, SourceClaude, SourceCodex or SourceScan
	Reason string
}

// blocked holds the folders whose read is still stuck, with when it started. The goroutine reading one cannot be
// interrupted (a blocked syscall), so a later scan skips the folder instead of leaving another goroutine behind; the
// entry goes away when the read returns.
var blocked sync.Map // path -> time.Time

// probe runs f, which reads path, for at most timeout. reason is "" when f returned in time, and says why it was given
// up on otherwise.
func probe[T any](path string, timeout time.Duration, f func() T) (v T, reason string) {
	if since, ok := blocked.Load(path); ok {
		return v, fmt.Sprintf("still blocked: reading it has not returned since %s", since.(time.Time).Format(time.RFC3339))
	}
	done := make(chan T, 1)
	go func() { done <- f() }()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case v = <-done:
		return v, ""
	case <-timer.C:
		blocked.Store(path, time.Now())
		go func() {
			<-done
			blocked.Delete(path)
		}()
		return v, fmt.Sprintf("blocked: reading it did not finish in %s", timeout)
	}
}

// collector gathers the folders a scan skipped. A nil collector drops them.
type collector struct {
	mu      sync.Mutex
	skipped []Skipped
	seen    map[string]bool
}

func (c *collector) skip(path, source, reason string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.seen[path] {
		return
	}
	if c.seen == nil {
		c.seen = map[string]bool{}
	}
	c.seen[path] = true
	c.skipped = append(c.skipped, Skipped{Path: path, Source: source, Reason: reason})
}
