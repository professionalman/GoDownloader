package nativehttp

import "sync"

const (
	// maxOpenConnections and maxHostConnections limit the connections of all downloads together, so that many parallel
	// downloads do not overload a home router or get the user blocked by one server.
	maxOpenConnections = 64
	maxHostConnections = 16
)

// connBudget counts the connections in use. The first connection of a download never waits, so a limit can slow a
// download down but never stop it.
type connBudget struct {
	mu      sync.Mutex
	open    int
	perHost map[string]int
}

func newConnBudget() *connBudget { return &connBudget{perHost: map[string]int{}} }

func (b *connBudget) acquire(host string, must bool) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !must && (b.open >= maxOpenConnections || b.perHost[host] >= maxHostConnections) {
		return false
	}
	b.open++
	b.perHost[host]++
	return true
}

func (b *connBudget) release(host string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.open--
	if b.perHost[host]--; b.perHost[host] <= 0 {
		delete(b.perHost, host)
	}
}
