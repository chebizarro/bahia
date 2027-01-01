package signet

const (
	admissionMaxExchanges  = 8192
	admissionRecoveryCalls = 8
	admissionOrdinaryCalls = admissionMaxExchanges - 5*admissionRecoveryCalls
)

// BackendAdmissionBudget retains admitted correlations for one helper lifetime.
// Its zero value is ready for use. Callers serialize access. After the ordinary
// allowance is spent, only bounded recovery/shutdown calls and terminal Close
// remain available; no admitted nonce is evicted or reused.
type BackendAdmissionBudget struct {
	ids      map[string]struct{}
	ordinary int
	recovery [5]int
	closed   bool
}

// Admit reserves a correlation before dispatch. A quota refusal never dispatches
// or registers an authority nonce, and cannot consume another command's reserve.
// Close needs no retained slot because it irreversibly ends this budget.
func (b *BackendAdmissionBudget) Admit(id, command string) error {
	if b.closed || !admissionUUID.MatchString(id) {
		return admissionInvalid()
	}
	if _, exists := b.ids[id]; exists {
		return admissionInvalid()
	}
	if command == "close" {
		b.closed = true
		return nil
	}
	if len(b.ids) >= admissionMaxExchanges {
		return &BackendAdmissionError{Kind: "refused", Reason: "quota"}
	}
	if b.ordinary < admissionOrdinaryCalls {
		b.ordinary++
	} else {
		recovery := -1
		switch command {
		case "status":
			recovery = 0
		case "uncertain":
			recovery = 1
		case "finish":
			recovery = 2
		case "drain":
			recovery = 3
		case "detach":
			recovery = 4
		}
		if recovery < 0 || b.recovery[recovery] >= admissionRecoveryCalls {
			return &BackendAdmissionError{Kind: "refused", Reason: "quota"}
		}
		b.recovery[recovery]++
	}
	if b.ids == nil {
		b.ids = make(map[string]struct{})
	}
	b.ids[id] = struct{}{}
	return nil
}
