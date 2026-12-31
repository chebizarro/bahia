package runtime

import "sync"

// applyGate keeps this daemon's own replacement apart from the Compose
// applies it runs in-process for other services.
//
// An in-process apply stops and recreates a container from inside this
// process. When the daemon replaces itself in the middle of one, that apply
// dies with it: the other service's old container is already stopped and its
// new one is never started, and nothing brings it back. Builds of the daemon
// and of a service released from the same merge finish seconds apart, so the
// two do meet.
//
// A replacement therefore waits for the applies in flight, and no apply starts
// once a replacement is under way. An apply that waits behind a replacement
// has touched nothing when the process ends.
type applyGate struct{ mu sync.RWMutex }

// composeApplies is the gate of this process.
var composeApplies applyGate

// apply runs one in-process apply.
func (g *applyGate) apply(run func() error) error {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return run()
}

// replaceSelf waits for the applies in flight and holds new ones back until
// done is called. done is for a replacement that failed or found nothing to
// replace; one that succeeds ends this process.
func (g *applyGate) replaceSelf() (done func()) {
	g.mu.Lock()
	return g.mu.Unlock
}
