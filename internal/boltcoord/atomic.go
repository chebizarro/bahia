package boltcoord

import (
	"slices"

	"fiatjaf.com/nostr"
	"go.etcd.io/bbolt"
)

// ReplaceAtomic is Replace with the extended tag index and caller metadata in
// the event replacement's transaction. Callers serialize it with all writes.
// Metadata also runs when the coordinate already holds this event or a newer
// winner; in that case no event or tag entry is changed.
func (st Store) ReplaceAtomic(scan Scan, event nostr.Event, metadata func(*bbolt.Tx) error) (bool, error) {
	// The store's own Versions finds a long d through the tag index. The plain
	// function would read every event the author has of that kind here, under
	// the callers' write lock.
	current := slices.Collect(st.Versions(scan, CoordinateOf(event), 0, unbounded))
	if len(current) > 0 && !nostr.IsOlder(current[0], event) {
		if metadata == nil {
			return false, nil
		}
		return false, st.backend.DB.Update(metadata)
	}
	ids := make([]nostr.ID, 0, len(current))
	for _, old := range current {
		ids = append(ids, old.ID)
	}
	err := st.backend.ReplaceEventAtomic(event, ids, func(tx *bbolt.Tx) error {
		bucket := tx.Bucket(st.tags.bucket)
		for _, old := range current {
			for _, key := range tagKeys(old) {
				if err := bucket.Delete(key); err != nil {
					return err
				}
			}
		}
		for _, key := range tagKeys(event) {
			if err := bucket.Put(key, nil); err != nil {
				return err
			}
		}
		if metadata != nil {
			return metadata(tx)
		}
		return nil
	})
	return err == nil, err
}
