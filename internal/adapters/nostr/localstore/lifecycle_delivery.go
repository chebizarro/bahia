package localstore

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"fiatjaf.com/nostr"
	"github.com/google/uuid"
	"go.etcd.io/bbolt"
)

// ErrDeliveryIntegrity identifies invalid retained/proof bindings, not an
// operational storage failure. Recovery must surface it without timed replay.
var ErrDeliveryIntegrity = errors.New("canonical delivery integrity conflict")

var lifecycleProvenanceBucket = []byte("bahiaLifecycleDeliveryProvenanceV1")

// LifecycleProvenance binds publisher evidence to a retained canonical effect
// checkpoint. Admission is not delivery evidence.
type LifecycleProvenance struct {
	EventID      string `json:"event_id"`
	Family       string `json:"family"`
	ReceiptKey   string `json:"receipt_key"`
	Phase        string `json:"phase"`
	Sequence     int    `json:"sequence"`
	SnapshotHash string `json:"snapshot_hash"`
	Target       string `json:"target"`
}

func lifecycleScope(family string) string {
	switch family {
	case "canonical-auto-apply-v1":
		return "auto-apply"
	case "canonical-tool-build-v1":
		return "tool-build"
	case "canonical-tool-deploy-v1":
		return "tool-deploy"
	case "canonical-tool-decision-v1":
		return "tool-decision"
	case "canonical-llm-route-v1":
		return "llm-route"
	default:
		return ""
	}
}

// AdmitLifecycleCheckpoint verifies the retained receipt and configured service
// publisher authority, then atomically admits the exact checkpoint and immutable
// proof eligibility. Generic Enqueue and control-record writes cannot do this.
// A legacy receipt binds only to the independently supplied publisher target;
// historical counters cannot substitute for a new eligible verification round.
func (o *Outbox) AdmitLifecycleCheckpoint(family, key string, event nostr.Event, authority nostr.PubKey, target string) (OutboxEntry, error) {
	if o.shared.readOnly {
		return OutboxEntry{}, ErrReadOnly
	}
	scope := lifecycleScope(family)
	id, err := uuid.Parse(key)
	if err != nil || id == uuid.Nil || key != id.String() || scope == "" || strings.ContainsRune(target, 0) {
		return OutboxEntry{}, fmt.Errorf("%w: lifecycle receipt family, key and configured target are required", ErrDeliveryIntegrity)
	}
	if event.PubKey != authority || authority == (nostr.PubKey{}) || !event.CheckID() || !event.VerifySignature() {
		return OutboxEntry{}, fmt.Errorf("%w: lifecycle checkpoint publisher authority or signature is invalid", ErrDeliveryIntegrity)
	}
	release, acquired := o.TryDelivery(event.ID)
	if !acquired {
		return OutboxEntry{}, errors.New("lifecycle checkpoint delivery is in flight; admission must be retried")
	}
	defer release()
	var entry OutboxEntry
	err = o.shared.db.Update(func(tx *bbolt.Tx) error {
		records := tx.Bucket(controlRecordsBucket)
		if records == nil || records.Get(controlRecordKey(family, key)) == nil {
			return fmt.Errorf("%w: lifecycle receipt is absent", ErrDeliveryIntegrity)
		}
		raw := records.Get(controlRecordKey(family, key))
		var receipt struct {
			Snapshot   json.RawMessage `json:"snapshot"`
			Digest     string          `json:"digest"`
			Phase      string          `json:"phase"`
			Sequence   int             `json:"sequence"`
			Checkpoint nostr.Event     `json:"checkpoint"`
			Target     *string         `json:"delivery_target"`
		}
		if err := json.Unmarshal(raw, &receipt); err != nil {
			return fmt.Errorf("%w: %w", ErrDeliveryIntegrity, err)
		}
		var snapshot struct {
			IntentID   string `json:"intent_id"`
			DecisionID string `json:"decision_event_id"`
			Actor      string `json:"decision_actor"`
		}
		if err := json.Unmarshal(receipt.Snapshot, &snapshot); err != nil {
			return fmt.Errorf("%w: %w", ErrDeliveryIntegrity, err)
		}
		var content struct {
			IntentID   string `json:"intent_id"`
			DecisionID string `json:"decision_event_id"`
			Hash       string `json:"snapshot_hash"`
			Phase      string `json:"phase"`
			Sequence   int    `json:"sequence"`
		}
		if err := json.Unmarshal([]byte(event.Content), &content); err != nil {
			return fmt.Errorf("%w: %w", ErrDeliveryIntegrity, err)
		}
		left, err := json.Marshal(receipt.Checkpoint)
		if err != nil {
			return err
		}
		right, err := json.Marshal(event)
		if err != nil {
			return err
		}
		status := "pending"
		switch receipt.Phase {
		case "accepted":
			status = "accepted"
		case "effect_started", "effect_observed":
		case "terminal":
			status = "success"
		case "refused":
			status = "rejected"
		case "superseded", "recovery_required":
			status = "error"
		default:
			return fmt.Errorf("%w: invalid lifecycle receipt phase", ErrDeliveryIntegrity)
		}
		if !bytes.Equal(left, right) || receipt.Sequence < 1 || snapshot.IntentID != key ||
			receipt.Digest != fmt.Sprintf("sha256:%x", sha256.Sum256(receipt.Snapshot)) ||
			content.IntentID != key || content.DecisionID != snapshot.DecisionID || content.Hash != receipt.Digest ||
			content.Phase != receipt.Phase || content.Sequence != receipt.Sequence ||
			event.Kind != 30315 || outboxTag(event.Tags, "d") != "intent-status:"+snapshot.Actor+":"+scope+":"+key ||
			outboxTag(event.Tags, "p") != snapshot.Actor || outboxTag(event.Tags, "e") != snapshot.DecisionID ||
			outboxTag(event.Tags, "intent_id") != key || outboxTag(event.Tags, "status") != status ||
			outboxTag(event.Tags, "domain") != "intent" || outboxTag(event.Tags, "t") != "intent-status" ||
			(receipt.Target != nil && *receipt.Target != target) {
			return fmt.Errorf("%w: lifecycle checkpoint conflicts with retained receipt or target", ErrDeliveryIntegrity)
		}
		if _, err := nostr.IDFromHex(snapshot.DecisionID); err != nil {
			return fmt.Errorf("%w: invalid lifecycle decision id", ErrDeliveryIntegrity)
		}
		if _, err := nostr.PubKeyFromHex(snapshot.Actor); err != nil {
			return fmt.Errorf("%w: invalid lifecycle decision actor", ErrDeliveryIntegrity)
		}
		provenance := LifecycleProvenance{EventID: event.ID.Hex(), Family: family, ReceiptKey: key,
			Phase: receipt.Phase, Sequence: receipt.Sequence, SnapshotHash: receipt.Digest, Target: target}
		encoded, err := json.Marshal(provenance)
		if err != nil {
			return err
		}
		bucket, err := tx.CreateBucketIfNotExists(lifecycleProvenanceBucket)
		if err != nil {
			return err
		}
		prior := bucket.Get(event.ID[:])
		if prior != nil && !bytes.Equal(prior, encoded) {
			return fmt.Errorf("%w: lifecycle provenance conflict", ErrDeliveryIntegrity)
		}
		if proofRaw := tx.Bucket(outboxDeliveryProofsBucket).Get(event.ID[:]); proofRaw != nil {
			var proof DeliveryProof
			if err := json.Unmarshal(proofRaw, &proof); err != nil {
				return fmt.Errorf("%w: %w", ErrDeliveryIntegrity, err)
			}
			if prior == nil || proof.Lifecycle == nil || *proof.Lifecycle != provenance || !proof.ValidFor(event, target) {
				return fmt.Errorf("%w: lifecycle checkpoint has conflicting proof provenance", ErrDeliveryIntegrity)
			}
			if tx.Bucket(outboxEntriesBucket).Get(event.ID[:]) == nil {
				entry = OutboxEntry{Event: event, Target: target, State: OutboxPublished, Delivered: true}
				return nil
			}
		}
		entry, _, err = admitOutboxEntry(tx, OutboxEntry{Event: event, Target: target})
		if err != nil {
			return err
		}
		if prior == nil {
			// Do not promote an old generic row's relay counters into evidence.
			// Failed entries remain failed until explicit operator Retry.
			if entry.State == OutboxPublished {
				if err := tx.Bucket(outboxPublishedBucket).Delete(settledKey(entry.SettledAt, event.ID)); err != nil {
					return err
				}
				entry.State = OutboxPending
				if err := tx.Bucket(outboxPendingBucket).Put(pendingKey(target, entry.EnqueuedAt, event.ID), nil); err != nil {
					return err
				}
			}
			if entry.State == OutboxPending {
				entry.Relays = nil
				entry.Delivered = false
				entry.Policy = DeliveryPolicy{}
				entry.SettledAt = time.Time{}
				value, err := json.Marshal(entry)
				if err != nil {
					return err
				}
				if err := tx.Bucket(outboxEntriesBucket).Put(event.ID[:], value); err != nil {
					return err
				}
			}
			if err := bucket.Put(event.ID[:], encoded); err != nil {
				return err
			}
		}
		if receipt.Target == nil {
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(raw, &fields); err != nil {
				return err
			}
			fields["delivery_target"], err = json.Marshal(target)
			if err != nil {
				return err
			}
			value, err := json.Marshal(fields)
			if err != nil {
				return err
			}
			return records.Put(controlRecordKey(family, key), value)
		}
		return nil
	})
	return entry, err
}

func lifecycleProvenance(tx *bbolt.Tx, id nostr.ID) (*LifecycleProvenance, error) {
	bucket := tx.Bucket(lifecycleProvenanceBucket)
	if bucket == nil || bucket.Get(id[:]) == nil {
		return nil, nil
	}
	var value LifecycleProvenance
	if err := json.Unmarshal(bucket.Get(id[:]), &value); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrDeliveryIntegrity, err)
	}
	if value.EventID != id.Hex() || lifecycleScope(value.Family) == "" {
		return nil, fmt.Errorf("%w: invalid lifecycle provenance", ErrDeliveryIntegrity)
	}
	return &value, nil
}

func lifecycleUnproven(tx *bbolt.Tx, id nostr.ID) (bool, error) {
	provenance, err := lifecycleProvenance(tx, id)
	if err != nil || provenance == nil {
		return false, err
	}
	proofs := tx.Bucket(outboxDeliveryProofsBucket)
	if proofs == nil || proofs.Get(id[:]) == nil {
		return true, nil
	}
	var proof DeliveryProof
	if err := json.Unmarshal(proofs.Get(id[:]), &proof); err != nil {
		return false, err
	}
	return proof.Lifecycle == nil || *proof.Lifecycle != *provenance || !proof.ValidFor(proof.Event, provenance.Target), nil
}

func (p LifecycleProvenance) validFor(event nostr.Event, target string) bool {
	var content struct {
		IntentID string `json:"intent_id"`
		Phase    string `json:"phase"`
		Sequence int    `json:"sequence"`
		Hash     string `json:"snapshot_hash"`
	}
	return json.Unmarshal([]byte(event.Content), &content) == nil &&
		p.EventID == event.ID.Hex() && p.Target == target && lifecycleScope(p.Family) != "" &&
		p.ReceiptKey == content.IntentID && p.ReceiptKey == outboxTag(event.Tags, "intent_id") &&
		p.Phase == content.Phase && p.Sequence == content.Sequence && p.Sequence > 0 &&
		p.SnapshotHash != "" && p.SnapshotHash == content.Hash
}
