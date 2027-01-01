package domain

import (
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestLegacySecretValueErrorNamesTheSecretAndTheRemedy(t *testing.T) {
	id := uuid.New()
	err := LegacySecretValueError(id, "DB_PASSWORD")
	if !errors.Is(err, ErrLegacySecretValue) {
		t.Fatalf("%v is not ErrLegacySecretValue", err)
	}
	for _, want := range []string{id.String(), "DB_PASSWORD", "rotate", "--credential-id"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("%q does not mention %q", err, want)
		}
	}
}
