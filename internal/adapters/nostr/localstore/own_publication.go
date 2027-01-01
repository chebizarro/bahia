package localstore

import (
	"encoding/json"
	"errors"
	"fmt"

	"fiatjaf.com/nostr"
	"go.etcd.io/bbolt"
)

var ownCandidatesBucket = []byte("bahiaOwnPublicationCandidatesV1")
var ownRefusalsBucket = []byte("bahiaOwnPublicationRefusalsV1")

func coordinateEvent(ev nostr.Event) bool { return ev.Kind.IsAddressable() || ev.Kind.IsReplaceable() }

func (s *Store) validateOwnEvent(ev nostr.Event) error {
	if !ev.CheckID() || !ev.VerifySignature() {
		return errors.New("own publication has invalid id or signature")
	}
	s.admissionMu.RLock()
	judge := s.admission
	s.admissionMu.RUnlock()
	if judge != nil {
		return judge(ev)
	}
	return nil
}

// StageOwnEvent durably dedupes a signed coordinate candidate without replacing
// the committed canonical head. SaveEvent suppresses its own relay echoes until
// CommitOwnEvent. Refused IDs remain suppressed across restart and outbox prune.
// Regular events retain their ordinary pre-publish dedupe behavior.
func (s *Store) StageOwnEvent(ev nostr.Event) error {
	if !coordinateEvent(ev) {
		if !ev.CheckID() || !ev.VerifySignature() {
			return errors.New("own publication has invalid id or signature")
		}
		_, err := s.SaveEvent(ev)
		return err
	}
	if err := s.validateOwnEvent(ev); err != nil {
		return err
	}
	s.shared.saveMu.Lock()
	defer s.shared.saveMu.Unlock()
	if s.hasLocked(ev.ID) {
		return nil
	}
	if deleted, err := s.deletedLocked(ev); err != nil {
		return err
	} else if deleted {
		return errors.New("own publication is deleted by a retained deletion request")
	}
	raw, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	return s.backend().DB.Update(func(tx *bbolt.Tx) error {
		bucket, err := tx.CreateBucketIfNotExists(ownCandidatesBucket)
		if err != nil {
			return err
		}
		return bucket.Put(ev.ID[:], raw)
	})
}

func (s *Store) ownEventBlocked(id nostr.ID) (bool, error) {
	blocked := false
	err := s.backend().DB.View(func(tx *bbolt.Tx) error {
		for _, name := range [][]byte{ownCandidatesBucket, ownRefusalsBucket} {
			if bucket := tx.Bucket(name); bucket != nil && bucket.Get(id[:]) != nil {
				blocked = true
			}
		}
		return nil
	})
	return blocked, err
}

// CommitOwnEvent atomically installs an eligible publisher outcome and retires
// the echo barrier. NIP-01 ordering preserves any concurrent newer winner.
// Event bytes, extended tag indexes, marker retirement and candidate disposition
// commit together: validation or persistence failure cannot discard the old head.
func (s *Store) CommitOwnEvent(ev nostr.Event) error {
	if !coordinateEvent(ev) {
		if !ev.CheckID() || !ev.VerifySignature() {
			return errors.New("own publication has invalid id or signature")
		}
		_, err := s.SaveEvent(ev)
		return err
	}
	if err := s.validateOwnEvent(ev); err != nil {
		return err
	}
	s.shared.saveMu.Lock()
	stored := false
	defer func() {
		s.shared.saveMu.Unlock()
		if stored {
			s.shared.changes.emit(Change{Event: &ev})
		}
	}()
	if deleted, err := s.deletedLocked(ev); err != nil {
		return err
	} else if deleted {
		return errors.New("own publication is deleted by a retained deletion request")
	}
	var err error
	stored, err = s.coords().ReplaceAtomic(s.scan, ev, func(tx *bbolt.Tx) error {
		for _, name := range [][]byte{ownCandidatesBucket, ownRefusalsBucket} {
			if bucket := tx.Bucket(name); bucket != nil {
				if err := bucket.Delete(ev.ID[:]); err != nil {
					return err
				}
			}
		}
		bucket := tx.Bucket(undeliveredBucket)
		key := []byte(undeliveredKey(ev))
		if raw := bucket.Get(key); raw != nil {
			var marker Undelivered
			if err := json.Unmarshal(raw, &marker); err != nil {
				return err
			}
			if olderThan(marker, ev) {
				return bucket.Delete(key)
			}
		}
		return nil
	})
	return err
}

// AbortOwnEvent rejects an uncommitted candidate, not the accepted coordinate.
// It never deletes or rolls back a committed head, including a newer winner.
func (s *Store) AbortOwnEvent(ev nostr.Event) error {
	if !coordinateEvent(ev) {
		return s.DeleteEvent(ev.ID)
	}
	s.shared.saveMu.Lock()
	defer s.shared.saveMu.Unlock()
	return s.backend().DB.Update(func(tx *bbolt.Tx) error {
		pending := tx.Bucket(ownCandidatesBucket)
		if pending == nil || pending.Get(ev.ID[:]) == nil {
			return nil
		}
		if err := pending.Delete(ev.ID[:]); err != nil {
			return err
		}
		refused, err := tx.CreateBucketIfNotExists(ownRefusalsBucket)
		if err != nil {
			return err
		}
		return refused.Put(ev.ID[:], []byte{1})
	})
}

// OwnEventCommitted distinguishes a locally committed output from a staged or
// refused candidate. A failed outbox row alone cannot establish this fact.
func (s *Store) OwnEventCommitted(ev nostr.Event) (bool, error) {
	s.shared.saveMu.Lock()
	defer s.shared.saveMu.Unlock()
	blocked, err := s.ownEventBlocked(ev.ID)
	if err != nil || blocked {
		return false, err
	}
	return s.hasLocked(ev.ID), nil
}

// PendingOwnEvents returns durable candidates for one startup repair pass.
// Relay delivery and retry budgets remain exclusively owned by the outbox.
func (s *Store) PendingOwnEvents() ([]nostr.Event, error) {
	var events []nostr.Event
	err := s.backend().DB.View(func(tx *bbolt.Tx) error {
		bucket := tx.Bucket(ownCandidatesBucket)
		if bucket == nil {
			return nil
		}
		return bucket.ForEach(func(id, raw []byte) error {
			var ev nostr.Event
			if err := json.Unmarshal(raw, &ev); err != nil {
				return err
			}
			if !ev.CheckID() || !ev.VerifySignature() || string(ev.ID[:]) != string(id) {
				return fmt.Errorf("corrupt own publication candidate")
			}
			events = append(events, ev)
			return nil
		})
	})
	return events, err
}
