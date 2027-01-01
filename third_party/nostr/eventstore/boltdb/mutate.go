package boltdb

import (
	"fmt"

	"fiatjaf.com/nostr"
	"go.etcd.io/bbolt"
)

// ReplaceEventAtomic installs event, removes the exact superseded IDs selected
// by a serialized coordinate owner, and updates its metadata in one transaction.
// The caller must serialize coordinate selection with every write to that
// coordinate. An error, including from metadata, leaves all prior events intact.
func (b *BoltBackend) ReplaceEventAtomic(event nostr.Event, superseded []nostr.ID, metadata func(*bbolt.Tx) error) error {
	return b.DB.Update(func(tx *bbolt.Tx) error {
		for _, id := range superseded {
			if id == event.ID {
				return fmt.Errorf("replacement cannot remove itself")
			}
			if err := b.delete(tx, id); err != nil {
				return err
			}
		}
		if err := b.save(tx, event); err != nil {
			return err
		}
		if metadata != nil {
			return metadata(tx)
		}
		return nil
	})
}
