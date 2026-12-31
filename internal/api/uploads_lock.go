package api

import "sync"

// uploadGate serializes requests that touch one upload session. A client
// retry and the request it retries must not append the same bytes twice.
type uploadGate struct {
	mu    sync.Mutex
	slots map[string]*uploadSlot
}

type uploadSlot struct {
	mu   sync.Mutex
	refs int
}

// lock returns a function that releases the mutex for uuid. An empty uuid
// is not a session and locks nothing.
func (g *uploadGate) lock(uuid string) func() {
	if uuid == "" {
		return func() {}
	}
	g.mu.Lock()
	if g.slots == nil {
		g.slots = make(map[string]*uploadSlot)
	}
	s := g.slots[uuid]
	if s == nil {
		s = &uploadSlot{}
		g.slots[uuid] = s
	}
	s.refs++
	g.mu.Unlock()

	s.mu.Lock()
	return func() {
		s.mu.Unlock()
		g.mu.Lock()
		s.refs--
		if s.refs == 0 {
			delete(g.slots, uuid)
		}
		g.mu.Unlock()
	}
}
