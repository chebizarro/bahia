package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/google/uuid"
)

// Synchronous fixture driver. Production recovery runs the intent-keyed loop;
// tests use this for bounded journal assertions without starting a runner.
func (c *LLMCanonicalController) reconcilePending(ctx context.Context) error {
	if c == nil || c.Outbox == nil {
		return fmt.Errorf("bahia-4f10q.2.2: LLM recovery store unavailable")
	}
	rows, err := c.Outbox.ListControlRecords(llmPendingFamily)
	if err != nil {
		return err
	}
	var failures []error
	for _, raw := range rows {
		var stage llmPending
		if json.Unmarshal(raw, &stage) != nil || stage.Snapshot.IntentID == uuid.Nil || stage.Snapshot.LLM == nil {
			failures = append(failures, fmt.Errorf("corrupt canonical LLM admission"))
			continue
		}
		if err := c.reconcileOne(ctx, stage); err != nil && !errors.Is(err, errAcceptanceProofPending) {
			failures = append(failures, fmt.Errorf("LLM deployment %s: %w", stage.Snapshot.IntentID, err))
		}
	}
	return errors.Join(failures...)
}

func (c *ToolCanonicalController) reconcilePending(ctx context.Context) error {
	if c == nil || c.Outbox == nil {
		return fmt.Errorf("bahia-4f10q.2.1: tool recovery store unavailable")
	}
	rows, err := c.Outbox.ListControlRecords(toolPendingFamily)
	if err != nil {
		return err
	}
	var failures []error
	for _, raw := range rows {
		var stage toolPending
		if err := json.Unmarshal(raw, &stage); err != nil || stage.Decision.IntentID == uuid.Nil {
			failures = append(failures, fmt.Errorf("corrupt canonical tool admission"))
			continue
		}
		if err := c.reconcileOne(ctx, stage); err != nil && !errors.Is(err, errAcceptanceProofPending) {
			failures = append(failures, fmt.Errorf("tool %s: %w", stage.Decision.IntentID, err))
		}
	}
	return errors.Join(failures...)
}
