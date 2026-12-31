package runtime

import (
	"errors"
	"testing"
)

// The daemon's own replacement waits for an apply in flight, and no apply
// starts while a replacement is under way.
func TestApplyGateKeepsSelfReplacementAndAppliesApart(t *testing.T) {
	var gate applyGate
	started, finish, finished := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	failure := errors.New("apply failed")
	go func() {
		finished <- gate.apply(func() error {
			close(started)
			<-finish
			return failure
		})
	}()
	<-started
	if gate.mu.TryLock() {
		t.Fatal("a replacement could start while an apply is in flight")
	}
	if !gate.mu.TryRLock() {
		t.Fatal("a second apply could not run beside the first")
	}
	gate.mu.RUnlock()

	close(finish)
	if err := <-finished; !errors.Is(err, failure) {
		t.Fatalf("apply returned %v, want its own error", err)
	}

	done := gate.replaceSelf()
	if gate.mu.TryRLock() {
		t.Fatal("an apply could start while a replacement is under way")
	}
	done()
	if err := gate.apply(func() error { return nil }); err != nil {
		t.Fatalf("apply after a replacement that did not happen: %v", err)
	}
}
