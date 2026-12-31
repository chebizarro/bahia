package controlplane

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/openagentsinc/bahia/internal/domain"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

type environmentsByName map[string]uuid.UUID

func (e environmentsByName) GetByName(_ context.Context, name string) (*domain.Environment, error) {
	id, found := e[name]
	if !found {
		return nil, nil
	}
	return &domain.Environment{ID: id, Name: name}, nil
}

func TestHiveCIPolicyNamingTwoTargetsIsRefused(t *testing.T) {
	policyEnvironment := uuid.MustParse(hiveCIPolicyIntent(uuid.Nil, "", "create").Content["environment_id"].(string))
	environments := environmentsByName{"bridge": policyEnvironment, "daemon": uuid.Must(uuid.NewV7())}

	for _, tc := range []struct {
		name, stagingEnvironment, refusal string
	}{
		{name: "the name is another environment", stagingEnvironment: "daemon", refusal: "a deployment follows the name"},
		{name: "the name is no environment", stagingEnvironment: "nowhere", refusal: "names no environment"},
		{name: "the name is the same environment", stagingEnvironment: "bridge"},
		{name: "no name", stagingEnvironment: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &policyIntentStore{policies: make(map[uuid.UUID]domain.HiveCIPipelinePolicy)}
			intent := hiveCIPolicyIntent(uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7()).String(), "create")
			intent.Content["metadata"] = map[string]any{"auto_deploy_staging": true, "staging_environment": tc.stagingEnvironment}
			operator := signHiveCIPolicyIntent(t, intent, hiveCIPolicyOperatorKey)
			processor := NewIntentProcessor(NewTrustSet([]string{operator}, zap.NewNop()), openTestStore(t),
				NewIntentStatusPublisher((&statusCollector{}).publish, &testSigner{}, zap.NewNop()),
				IntentProcessorConfig{EnabledDomains: map[string]bool{"hiveci-policy": true}}, zap.NewNop())
			processor.RegisterHandler("hiveci-policy", NewHiveCIPolicyIntentHandler(store).WithEnvironments(environments))

			err := processor.ProcessInProcess(t.Context(), intent)

			if tc.refusal == "" {
				require.NoError(t, err)
				require.Equal(t, 1, store.writes)
				return
			}
			require.ErrorContains(t, err, tc.refusal)
			require.Zero(t, store.writes)
		})
	}
}
