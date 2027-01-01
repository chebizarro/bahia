package signet

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"
)

func budgetNonce(i int) string { return fmt.Sprintf("%08x-0000-4000-8000-000000000001", i) }

func requireAdmissionQuota(t *testing.T, err error) {
	t.Helper()
	var refusal *BackendAdmissionError
	if !errors.As(err, &refusal) || refusal.Kind != "refused" || refusal.Reason != "quota" {
		t.Fatalf("want nonterminal quota refusal, got %v", err)
	}
}

func TestAdmissionBudgetReservesEachRecoveryCommandAndClose(t *testing.T) {
	var budget BackendAdmissionBudget
	for i := 0; i < admissionOrdinaryCalls-1; i++ {
		if err := budget.Admit(budgetNonce(i), "offer"); err != nil {
			t.Fatal(err)
		}
	}
	if err := budget.Admit(budgetNonce(admissionOrdinaryCalls-1), "begin"); err != nil {
		t.Fatal("last Begin lacks reserved completion capacity", err)
	}
	for i := 0; i < 16; i++ {
		requireAdmissionQuota(t, budget.Admit(budgetNonce(admissionMaxExchanges+100+i), "begin"))
	}
	if len(budget.ids) != admissionOrdinaryCalls {
		t.Fatal("quota refusals consumed recovery capacity")
	}
	for group, command := range []string{"status", "uncertain", "finish", "drain", "detach"} {
		for i := 0; i < admissionRecoveryCalls; i++ {
			if err := budget.Admit(budgetNonce(admissionOrdinaryCalls+group*admissionRecoveryCalls+i), command); err != nil {
				t.Fatalf("%s reserve: %v", command, err)
			}
		}
		requireAdmissionQuota(t, budget.Admit(budgetNonce(admissionMaxExchanges+200+group), command))
	}
	if len(budget.ids) != admissionMaxExchanges {
		t.Fatal("hard bound bypassed or nonce history evicted")
	}
	for i := 0; i < admissionMaxExchanges; i++ {
		if _, exists := budget.ids[budgetNonce(i)]; !exists {
			t.Fatal("nonce evicted", i)
		}
	}
	if err := budget.Admit(budgetNonce(0), "finish"); err == nil {
		t.Fatal("admitted nonce reused")
	}
	requireAdmissionQuota(t, budget.Admit(budgetNonce(admissionMaxExchanges+300), "begin"))
	if err := budget.Admit(budgetNonce(admissionMaxExchanges+301), "close"); err != nil {
		t.Fatal("Close refused at hard bound", err)
	}
	if len(budget.ids) != admissionMaxExchanges {
		t.Fatal("Close allocated another retained correlation")
	}
	if err := budget.Admit(budgetNonce(admissionMaxExchanges+302), "finish"); err == nil {
		t.Fatal("terminal budget reopened")
	}
}

func TestAdmissionClientQuotaDoesNotFreezeOrRearm(t *testing.T) {
	client := admissionTestState()
	for i := 0; i < admissionOrdinaryCalls; i++ {
		if err := client.budget.Admit(budgetNonce(i), "offer"); err != nil {
			t.Fatal(err)
		}
	}
	for _, command := range []string{"begin", "offer", "open"} {
		_, err := client.Call(t.Context(), budgetNonce(admissionMaxExchanges+400), command, json.RawMessage(`{}`))
		requireAdmissionQuota(t, err)
		if client.frozen {
			t.Fatal("quota froze completion transport")
		}
	}
	if len(client.budget.ids) != admissionOrdinaryCalls {
		t.Fatal("refused commands registered authority nonces")
	}
}
