package servicesigner

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// deafRPC behaves as a bunker client whose reply subscription died: the
// request is sent and no reply ever arrives.
func deafRPC(ctx context.Context, _ string, _ []string) (string, error) {
	<-ctx.Done()
	return "", errors.New("context canceled")
}

func deafKeyer(t *testing.T, timeout time.Duration, reopen func() (nip46Session, error)) (*fakeBunker, *nip46Keyer, *atomic.Int32) {
	t.Helper()
	f, keyer, _ := newFakeBunker(t)
	ended := &atomic.Int32{}
	keyer.timeout = timeout
	keyer.rpc = deafRPC
	keyer.end = func() { ended.Add(1) }
	keyer.reopen = reopen
	return f, keyer, ended
}

func (f *fakeBunker) session() nip46Session {
	var mu sync.Mutex
	return nip46Session{end: func() {}, rpc: func(_ context.Context, method string, params []string) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		f.requests = append(f.requests, rpcRequest{method, append([]string(nil), params...)})
		return f.respond(method, params)
	}}
}

func TestNIP46UnansweredRequestReplacesTheSessionAndIsSentAgain(t *testing.T) {
	var f *fakeBunker
	reopened := 0
	f, keyer, ended := deafKeyer(t, 30*time.Millisecond, func() (nip46Session, error) {
		reopened++
		return f.session(), nil
	})
	event := unsignedEvent()
	if err := keyer.SignEvent(context.Background(), &event); err != nil {
		t.Fatalf("SignEvent on a deaf session: %v", err)
	}
	if !event.CheckID() || !event.VerifySignature() {
		t.Fatal("event was not signed")
	}
	if reopened != 1 || ended.Load() != 1 {
		t.Fatalf("reopened %d sessions and ended %d, want 1 and 1", reopened, ended.Load())
	}
	second := unsignedEvent()
	if err := keyer.SignEvent(context.Background(), &second); err != nil {
		t.Fatalf("SignEvent on the replaced session: %v", err)
	}
	if reopened != 1 {
		t.Fatalf("a working session was reopened (%d)", reopened)
	}
}

func TestNIP46CallersOfOneDeafSessionShareOneReconnect(t *testing.T) {
	var f *fakeBunker
	var reopened atomic.Int32
	f, keyer, _ := deafKeyer(t, 30*time.Millisecond, func() (nip46Session, error) {
		reopened.Add(1)
		return f.session(), nil
	})
	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			event := unsignedEvent()
			errs[i] = keyer.SignEvent(context.Background(), &event)
		}()
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("caller %d: %v", i, err)
		}
	}
	if got := reopened.Load(); got != 1 {
		t.Fatalf("reopened %d sessions for one deaf session, want 1", got)
	}
}

func TestNIP46FailedReconnectKeepsTheSessionAndTriesAgainNextTime(t *testing.T) {
	var f *fakeBunker
	reopened := 0
	f, keyer, ended := deafKeyer(t, 30*time.Millisecond, func() (nip46Session, error) {
		reopened++
		if reopened == 1 {
			return nip46Session{}, errors.New("bunker relays unreachable")
		}
		return f.session(), nil
	})
	event := unsignedEvent()
	err := keyer.SignEvent(context.Background(), &event)
	if err == nil || !strings.Contains(err.Error(), "bunker relays unreachable") {
		t.Fatalf("SignEvent = %v, want the reconnect failure", err)
	}
	if ended.Load() != 0 {
		t.Fatal("the old session was ended although no new one replaced it")
	}
	if err := keyer.SignEvent(context.Background(), &event); err != nil {
		t.Fatalf("SignEvent after the bunker came back: %v", err)
	}
	if reopened != 2 {
		t.Fatalf("reopened %d times, want 2", reopened)
	}
}

func TestNIP46CallerGivingUpEarlyOrClosedSessionDoesNotReconnect(t *testing.T) {
	reopened := 0
	_, keyer, _ := deafKeyer(t, time.Minute, func() (nip46Session, error) {
		reopened++
		return nip46Session{}, errors.New("must not be called")
	})
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(20*time.Millisecond, cancel)
	event := unsignedEvent()
	if err := keyer.SignEvent(ctx, &event); err == nil {
		t.Fatal("SignEvent succeeded on a deaf session")
	}
	if reopened != 0 {
		t.Fatalf("a caller that gave up early caused %d reconnects", reopened)
	}

	keyer.timeout = 20 * time.Millisecond
	keyer.cancel()
	if err := keyer.SignEvent(context.Background(), &event); !errors.Is(err, errClosed) {
		t.Fatalf("SignEvent on a closed session = %v, want errClosed", err)
	}
	if reopened != 0 {
		t.Fatalf("a closed session was reopened %d times", reopened)
	}
}
