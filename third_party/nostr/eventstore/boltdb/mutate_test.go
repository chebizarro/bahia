package boltdb

import (
	"errors"
	"path/filepath"
	"slices"
	"testing"

	"fiatjaf.com/nostr"
	"go.etcd.io/bbolt"
)

func TestReplaceEventAtomicRollbackAndCommit(t *testing.T) {
	backend := &BoltBackend{Path: filepath.Join(t.TempDir(), "events.bolt")}
	if err := backend.Init(); err != nil {
		t.Fatal(err)
	}
	defer backend.Close()
	key := nostr.Generate()
	old := nostr.Event{Kind: 30078, CreatedAt: 100, Tags: nostr.Tags{{"d", "app"}, {"t", "old"}}, Content: "active payload"}
	next := nostr.Event{Kind: old.Kind, CreatedAt: 101, Tags: nostr.Tags{{"d", "app"}, {"t", "new"}}, Content: "candidate"}
	for _, ev := range []*nostr.Event{&old, &next} {
		if err := ev.Sign(key); err != nil {
			t.Fatal(err)
		}
	}
	if err := backend.SaveEvent(old); err != nil {
		t.Fatal(err)
	}
	check := func(want nostr.Event) {
		t.Helper()
		got := slices.Collect(backend.QueryEvents(nostr.Filter{Kinds: []nostr.Kind{want.Kind}, Authors: []nostr.PubKey{want.PubKey}}, 10))
		if len(got) != 1 || got[0].ID != want.ID {
			t.Fatalf("coordinate after mutation = %v, want %s", got, want.ID.Hex())
		}
		for _, ev := range []nostr.Event{old, next} {
			held := slices.Collect(backend.QueryEvents(nostr.Filter{Tags: nostr.TagMap{"t": []string{ev.Tags[1][1]}}}, 10))
			if (len(held) == 1) != (ev.ID == want.ID) {
				t.Fatalf("tag index not atomic for %s", ev.ID.Hex())
			}
		}
	}
	refused := errors.New("metadata write failed")
	err := backend.ReplaceEventAtomic(next, []nostr.ID{old.ID}, func(tx *bbolt.Tx) error {
		bucket, err := tx.CreateBucketIfNotExists([]byte("disposition"))
		if err != nil {
			return err
		}
		if err := bucket.Put(next.ID[:], []byte("committed")); err != nil {
			return err
		}
		return refused
	})
	if !errors.Is(err, refused) {
		t.Fatalf("got %v, want metadata failure", err)
	}
	check(old)
	if err := backend.DB.View(func(tx *bbolt.Tx) error {
		if tx.Bucket([]byte("disposition")) != nil {
			t.Error("metadata survived rollback")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := backend.ReplaceEventAtomic(next, []nostr.ID{old.ID}, func(tx *bbolt.Tx) error {
		bucket, err := tx.CreateBucketIfNotExists([]byte("disposition"))
		if err != nil {
			return err
		}
		return bucket.Put(next.ID[:], []byte("committed"))
	}); err != nil {
		t.Fatal(err)
	}
	check(next)
	if err := backend.ReplaceEventAtomic(next, []nostr.ID{next.ID}, nil); err == nil {
		t.Fatal("self-removal must fail")
	}
	check(next)
}
