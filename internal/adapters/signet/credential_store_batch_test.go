package signet

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"github.com/google/uuid"
	"github.com/openagentsinc/bahia/internal/nostrout"
	"github.com/openagentsinc/bahia/internal/secretstore"
	"go.uber.org/zap"
)

// Once an Inspect has proven a credential's label (its id is a digest of the
// label, so the label cannot change) and Signet reports delivered versions,
// a resolve is one credential/deliver with expected_version.
func TestCredentialStoreResolvesInOneRoundTripOnceLabelAndVersionAreKnown(t *testing.T) {
	f := newVaultFixture(t, 10*time.Second)
	f.vault.set(func(v *fakeVault) { v.reportVersion = true })
	id := f.vault.put("bahia-vault", f.label("API_TOKEN"), 1, "active", "token-v1")

	resolve := func(version int) (string, error) {
		t.Helper()
		value, err := f.store.Resolve(f.ctx, ref(id, version), f.scope)
		if err != nil {
			return "", err
		}
		defer value.Zeroize()
		return string(value.Bytes()), nil
	}
	if got, err := resolve(1); err != nil || got != "token-v1" {
		t.Fatalf("first resolve = %q, %v", got, err)
	}
	if got := f.vault.seen(); !slices.Equal(got, []string{"credential/inspect", "credential/deliver"}) {
		t.Fatalf("first resolve: Signet saw %v", got)
	}
	if got, err := resolve(1); err != nil || got != "token-v1" {
		t.Fatalf("second resolve = %q, %v", got, err)
	}
	if got := f.vault.seen()[2:]; !slices.Equal(got, []string{"credential/deliver"}) {
		t.Fatalf("second resolve: Signet saw %v, want one deliver", got)
	}

	// A rotation is refused by Signet's expected_version in the same trip.
	f.vault.rotate(id, "token-v2")
	if _, err := resolve(1); !errors.Is(err, secretstore.ErrVersionMismatch) {
		t.Fatalf("stale pin = %v, want ErrVersionMismatch", err)
	}
	if got := f.vault.seen()[3:]; !slices.Equal(got, []string{"credential/deliver"}) {
		t.Fatalf("stale pin: Signet saw %v", got)
	}

	// The cached label is no licence across tenants: another scope takes the
	// full path and is refused before any delivery.
	other := secretstore.Scope{OrgID: uuid.New(), ServiceID: f.scope.ServiceID}
	if _, err := f.store.Resolve(f.ctx, ref(id, 2), other); !errors.Is(err, secretstore.ErrDenied) {
		t.Fatalf("other tenant = %v, want ErrDenied", err)
	}
	if got := f.vault.seen()[4:]; !slices.Equal(got, []string{"credential/inspect"}) {
		t.Fatalf("other tenant: Signet saw %v, want only an inspect", got)
	}

	// A Signet that stops reporting versions proves nothing about the pin:
	// the store discards that delivery and brackets a fresh one.
	f.vault.set(func(v *fakeVault) { v.reportVersion = false })
	if got, err := resolve(2); err != nil || got != "token-v2" {
		t.Fatalf("resolve without version reporting = %q, %v", got, err)
	}
	want := []string{"credential/deliver", "credential/inspect", "credential/deliver", "credential/inspect"}
	if got := f.vault.seen()[5:]; !slices.Equal(got, want) {
		t.Fatalf("fallback: Signet saw %v, want %v", got, want)
	}
}

// A multi-secret resolve is one declared outbound operation: its gift wraps
// are paced on the bulk lane, so it succeeds where single requests would
// exhaust the priority burst; a failure returns no value and names the
// failing request.
func TestCredentialStoreResolveAllIsPacedAndAllOrNothing(t *testing.T) {
	// Priority has room for the reply subscription's NIP-42 AUTH only.
	ctx, vault, store := openPacedStore(t, nostrout.PurposeBudget{RatePerMinute: 1, Burst: 1}, 1200, 20*time.Second)
	scope := secretstore.Scope{OrgID: uuid.New(), ServiceID: uuid.New()}
	reqs := putCredentials(vault, scope, "A", "B", "C")

	values, err := store.ResolveAll(ctx, reqs)
	if err != nil {
		t.Fatalf("ResolveAll: %v", err)
	}
	for i, name := range []string{"A", "B", "C"} {
		if got := string(values[i].Bytes()); got != "value-"+name {
			t.Fatalf("value %d = %q", i, got)
		}
	}
	secretstore.ZeroizeAll(values)

	revoked := vault.put("bahia-vault", scope.LabelPrefix()+"D", 1, "revoked", "gone")
	reqs = append(reqs[:1], secretstore.Request{Ref: ref(revoked, 1), Scope: scope})
	values, err = store.ResolveAll(ctx, reqs)
	var batch *secretstore.BatchError
	if values != nil || !errors.As(err, &batch) || batch.Index != 1 || !errors.Is(err, secretstore.ErrRevoked) {
		t.Fatalf("ResolveAll with a revoked credential = %v, %v", values, err)
	}

	// Outside an operation the same budget refuses a single resolve at once.
	if _, err := store.Resolve(ctx, reqs[0].Ref, scope); !errors.Is(err, secretstore.ErrUnavailable) {
		t.Fatalf("single resolve over the priority budget = %v", err)
	}
}

// A batch is admitted for its worst case: every request taking the
// one-round-trip path, getting no version back, and falling back to the
// bracketed path (four gift wraps).
func TestCredentialStoreResolveAllAdmitsTheFallbackWorstCase(t *testing.T) {
	f := newVaultFixture(t, 10*time.Second)
	f.vault.set(func(v *fakeVault) { v.reportVersion = true })
	var reqs []secretstore.Request
	for _, name := range []string{"A", "B"} {
		id := f.vault.put("bahia-vault", f.label(name), 1, "active", "value-"+name)
		if _, err := f.store.Inspect(f.ctx, id, f.scope); err != nil {
			t.Fatal(err)
		}
		reqs = append(reqs, secretstore.Request{Ref: ref(id, 1), Scope: f.scope})
	}
	// Prime version reporting, then make Signet stop reporting versions.
	value, err := f.store.Resolve(f.ctx, reqs[0].Ref, f.scope)
	if err != nil {
		t.Fatal(err)
	}
	value.Zeroize()
	f.vault.set(func(v *fakeVault) { v.reportVersion = false })
	f.store.setReportsVersion(true)
	before := len(f.vault.seen())
	values, err := f.store.ResolveAll(f.ctx, reqs)
	if err != nil {
		t.Fatalf("ResolveAll across a version-reporting change: %v", err)
	}
	secretstore.ZeroizeAll(values)
	// Both requests can start with the cached one-trip path before either
	// detects that Signet stopped reporting versions, then each brackets a
	// fresh delivery with metadata reads.
	if got := len(f.vault.seen()) - before; got != 8 {
		t.Fatalf("Signet saw %d requests, want 8", got)
	}
}

func TestCredentialStoreResolveAllOverlapsRepliesOnSharedSession(t *testing.T) {
	f := newVaultFixture(t, 10*time.Second)
	f.vault.set(func(v *fakeVault) { v.reportVersion = true })
	var reqs []secretstore.Request
	for _, name := range []string{"A", "B"} {
		id := f.vault.put("bahia-vault", f.label(name), 1, "active", "value-"+name)
		if _, err := f.store.Inspect(f.ctx, id, f.scope); err != nil {
			t.Fatal(err)
		}
		reqs = append(reqs, secretstore.Request{Ref: ref(id, 1), Scope: f.scope})
	}
	value, err := f.store.Resolve(f.ctx, reqs[0].Ref, f.scope)
	if err != nil {
		t.Fatal(err)
	}
	value.Zeroize()
	first, second, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	f.vault.set(func(v *fakeVault) {
		v.concurrentReplies = true
		v.afterDeliver = func(id string) {
			if id == reqs[0].Ref.CredentialID {
				close(first)
				<-release
			} else {
				close(second)
			}
		}
	})
	ctx, cancel := context.WithTimeout(f.ctx, 5*time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		values, err := f.store.ResolveAll(ctx, reqs)
		secretstore.ZeroizeAll(values)
		result <- err
	}()
	select {
	case <-first:
	case <-ctx.Done():
		close(release)
		t.Fatal("first delivery was not sent")
	}
	select {
	case <-second:
	case <-ctx.Done():
		close(release)
		t.Fatal("second delivery waited for the first reply")
	}
	close(release)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
}

// The bulk lane paces a batch's gift wraps, so the later requests of a batch
// queue for longer than one request timeout before they are sent. The
// timeout is for Signet's answer, counted from when a relay accepted the
// request: a service with more secrets than the lane carries in one timeout
// still gets all of them.
func TestCredentialStoreResolveAllOutlastsOneRequestTimeoutWhilePaced(t *testing.T) {
	// The lane carries 200 gift wraps a minute; a request waits 700 ms for
	// its answer, so the third request onwards is sent after that.
	ctx, vault, store := openPacedStore(t, generousBudget, 200, 700*time.Millisecond)
	scope := secretstore.Scope{OrgID: uuid.New(), ServiceID: uuid.New()}
	names := []string{"A", "B", "C", "D", "E", "F"}
	reqs := putCredentials(vault, scope, names...)

	values, err := store.ResolveAll(ctx, reqs)
	if err != nil {
		t.Fatalf("ResolveAll of %d secrets on a paced lane: %v", len(reqs), err)
	}
	defer secretstore.ZeroizeAll(values)
	for i, name := range names {
		if got := string(values[i].Bytes()); got != "value-"+name {
			t.Fatalf("value %d = %q", i, got)
		}
	}
}

var generousBudget = nostrout.PurposeBudget{RatePerMinute: 600_000, Burst: 100_000}

// openPacedStore opens a credential store on a fake vault whose outbound bulk
// lane carries bulkPerMinute gift wraps a minute, one at a time.
func openPacedStore(t *testing.T, priority nostrout.PurposeBudget, bulkPerMinute int, requestTimeout time.Duration) (context.Context, *fakeVault, *CredentialStore) {
	t.Helper()
	relayURL := recipientAuthRelay(t, relayOptions{})
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	vault := startFakeVault(t, ctx, relayURL)
	client := nostr.Generate()
	vault.provisioners[client.Public()] = true
	vault.grants["bahia-vault"] = client.Public()
	admission := nostrout.New(nostrout.Config{
		Aggregate: generousBudget,
		PurposeBudgets: map[nostrout.Purpose]nostrout.PurposeBudget{
			nostrout.PurposePriority: priority,
			nostrout.PurposeBulk:     {RatePerMinute: bulkPerMinute, Burst: 1},
			nostrout.PurposeState:    generousBudget, nostrout.PurposeGeneral: generousBudget, nostrout.PurposeSigner: generousBudget,
		},
		RelayWire: generousBudget, RelayWirePriority: generousBudget,
		MaxActivePublications: 1000, MaxRelayIdentities: 1000, MaxOpaqueWaiters: 1000,
	})
	store, err := OpenCredentialStore(ctx, CredentialStoreConfig{SignetPubkey: vault.key.Public(), Relays: []string{relayURL}, ClientKey: client,
		Owner: "bahia-vault", RequestTimeout: requestTimeout, OutboundAdmission: admission}, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	return ctx, vault, store
}

// putCredentials stores one active credential "value-<name>" per name in
// scope and returns the requests that resolve them, in order.
func putCredentials(vault *fakeVault, scope secretstore.Scope, names ...string) []secretstore.Request {
	reqs := make([]secretstore.Request, 0, len(names))
	for _, name := range names {
		id := vault.put("bahia-vault", scope.LabelPrefix()+name, 1, "active", "value-"+name)
		reqs = append(reqs, secretstore.Request{Ref: ref(id, 1), Scope: scope})
	}
	return reqs
}
