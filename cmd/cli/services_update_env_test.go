package main

import (
	"testing"

	"github.com/google/uuid"
	"github.com/openagentsinc/bahia/internal/domain"
	"github.com/stretchr/testify/require"
)

func adoptedServiceWith(environment map[string]string) *domain.Service {
	return &domain.Service{ID: uuid.Must(uuid.NewV7()), RuntimeConfig: &domain.ServiceRuntimeConfig{
		Adopted: &domain.AdoptedRuntimeConfig{TargetName: "bridge", Volumes: []string{"/data:/data"}, Environment: environment},
	}}
}

func TestChangeAdoptedEnvironmentTouchesOnlyWhatIsNamed(t *testing.T) {
	svc := adoptedServiceWith(map[string]string{"RELAY_URLS": "wss://a,wss://b", "LOG_LEVEL": "info", "OLD": "1"})

	require.NoError(t, changeAdoptedEnvironment(svc, map[string]string{"RELAY_URLS": "wss://b", "NEW": ""}, []string{"OLD"}))

	require.Equal(t, map[string]string{"RELAY_URLS": "wss://b", "LOG_LEVEL": "info", "NEW": ""}, svc.RuntimeConfig.Adopted.Environment)
	require.Equal(t, []string{"/data:/data"}, svc.RuntimeConfig.Adopted.Volumes)
}

func TestChangeAdoptedEnvironmentRefusals(t *testing.T) {
	for _, tc := range []struct {
		name    string
		svc     *domain.Service
		set     map[string]string
		remove  []string
		refusal string
	}{
		{name: "not an adopted service", svc: &domain.Service{RuntimeConfig: &domain.ServiceRuntimeConfig{Managed: &domain.ManagedRuntimeConfig{}}},
			set: map[string]string{"A": "1"}, refusal: "is not an adopted service"},
		{name: "removing a value that is not there", svc: adoptedServiceWith(map[string]string{"A": "1"}),
			remove: []string{"B"}, refusal: "no plain environment value of that name"},
		{name: "setting and removing the same value", svc: adoptedServiceWith(map[string]string{"A": "1"}),
			set: map[string]string{"A": "2"}, remove: []string{"A"}, refusal: "both --set-env and --unset-env"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.ErrorContains(t, changeAdoptedEnvironment(tc.svc, tc.set, tc.remove), tc.refusal)
			if tc.svc.RuntimeConfig.Adopted != nil {
				require.Equal(t, map[string]string{"A": "1"}, tc.svc.RuntimeConfig.Adopted.Environment)
			}
		})
	}
}

func TestChangeAdoptedEnvironmentWithNothingToChangeLeavesAnyServiceAlone(t *testing.T) {
	managed := &domain.Service{RuntimeConfig: &domain.ServiceRuntimeConfig{Managed: &domain.ManagedRuntimeConfig{}}}
	require.NoError(t, changeAdoptedEnvironment(managed, nil, nil))
}

func TestEnvironmentAssignments(t *testing.T) {
	environment, err := environmentAssignments([]string{"RELAY_URLS=wss://relay.example/?a=b", "EMPTY="})
	require.NoError(t, err)
	require.Equal(t, map[string]string{"RELAY_URLS": "wss://relay.example/?a=b", "EMPTY": ""}, environment)

	for assignment, refusal := range map[string]string{"NOVALUE": "want KEY=VALUE", "=x": "want KEY=VALUE", " A=x": "want KEY=VALUE"} {
		_, err := environmentAssignments([]string{assignment})
		require.ErrorContains(t, err, refusal, assignment)
	}
	_, err = environmentAssignments([]string{"A=1", "A=2"})
	require.ErrorContains(t, err, "names A twice")
}
