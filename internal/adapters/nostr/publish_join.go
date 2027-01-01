package nostr

import (
	"context"
	"errors"
	"fmt"

	"fiatjaf.com/nostr"
	"github.com/openagentsinc/bahia/internal/adapters/nostr/localstore"
)

func (p *Publisher) validateOwnEntry(entry localstore.OutboxEntry, ev nostr.Event) error {
	if entry.Target != p.target || entry.Event.ID != ev.ID || entry.Event.PubKey != ev.PubKey || entry.Event.Sig != ev.Sig || !entry.Event.CheckID() || !entry.Event.VerifySignature() ||
		(entry.State != localstore.OutboxPending && entry.State != localstore.OutboxPublished && entry.State != localstore.OutboxFailed) ||
		(entry.State == localstore.OutboxPublished && !entry.Delivered) {
		return fmt.Errorf("%w: own publication event, target or state conflict for %s", localstore.ErrDeliveryIntegrity, ev.ID.Hex())
	}
	return nil
}

// verifyOwnDelivery checks retained historical quorum evidence, not the current
// pool policy, a round count or a Delivered bit. This creates no delivery proof
// and grants no lifecycle eligibility; those remain publisher-round receipts.
func (p *Publisher) verifyOwnDelivery(entry localstore.OutboxEntry) error {
	policy := entry.Policy
	invalid := func() error {
		return fmt.Errorf("%w: own publication %s lacks historical target quorum", localstore.ErrDeliveryIntegrity, entry.Event.ID.Hex())
	}
	if !entry.Delivered || entry.Target != p.target || policy.Required < 1 || policy.Required > len(policy.WriteRelays) {
		return invalid()
	}
	seen := make(map[string]bool, len(policy.WriteRelays))
	accepted := 0
	for _, relay := range policy.WriteRelays {
		if relay == "" || seen[relay] {
			return invalid()
		}
		seen[relay] = true
		result := entry.Relays[relay]
		if result.Accepted {
			if result.Rejected != "" {
				return invalid()
			}
			accepted++
		}
	}
	if accepted < policy.Required {
		return invalid()
	}
	if !entry.PublisherRoundCommitted {
		// Legacy/admission metadata is not a completed publisher receipt.
		// A real retained exact receipt can establish bounded recovery; this
		// read never synthesizes one or backfills the completion marker.
		proof, found, err := p.localOutbox.GetDeliveryProof(entry.Event.ID)
		if err != nil {
			return err
		}
		if !found || !proof.ValidFor(entry.Event, p.target) {
			return fmt.Errorf("%w: publisher receipt is not committed for %s", localstore.ErrDeliveryIntegrity, entry.Event.ID.Hex())
		}
	}
	return nil
}

// joinLocalDelivery reads the owner's durable outcome without a second round.
// Both the read and queued-head commitment hold the shared guard, so a settling
// owner cannot retire output another caller has acknowledged as queued. It does
// not touch another round's tracker, relay state or attempt budget.
func (p *Publisher) joinLocalDelivery(ctx context.Context, ev nostr.Event) deliveryReport {
	release, err := p.localOutbox.LockDelivery(ctx, ev.ID)
	if err != nil {
		return deliveryReport{err: err}
	}
	defer release()
	entry, found, err := p.localOutbox.Get(ev.ID)
	if err != nil {
		return deliveryReport{err: err}
	}
	if !found {
		return deliveryReport{err: fmt.Errorf("%w: joined outbox entry absent", localstore.ErrDeliveryIntegrity)}
	}
	if err := p.validateOwnEntry(entry, ev); err != nil {
		return deliveryReport{err: err}
	}
	if entry.Delivered && entry.State != localstore.OutboxFailed {
		if err := p.verifyOwnDelivery(entry); err != nil {
			return deliveryReport{err: err}
		}
	}
	configured := normalizeRelayURLs(p.relayURLs())
	report := deliveryReport{required: p.requiredAcceptances(len(configured)), settled: entry.State != localstore.OutboxPending, delivered: entry.State != localstore.OutboxFailed && entry.Delivered, detail: entry.LastError}
	for _, relay := range configured {
		if entry.Relays[relay].Accepted {
			report.accepted++
		}
	}
	if entry.State == localstore.OutboxFailed {
		report.err = &PublishAbandonedError{EventID: ev.ID.Hex(), Accepted: report.accepted, Required: report.required, Detail: entry.LastError}
		if ev.Kind.IsAddressable() || ev.Kind.IsReplaceable() {
			report.err = errors.Join(report.err, p.forgetOwnEvent(ev))
		}
		return report
	}
	if err := p.keepOwnEvent(ev); err != nil {
		report.err = err
		report.settled = false
		return report
	}
	if entry.Delivered {
		p.clearOwnEventUndelivered(ev)
	} else {
		report.err = &PublishIncompleteError{EventID: ev.ID.Hex(), Accepted: report.accepted, Required: report.required, Detail: entry.LastError}
	}
	return report
}
