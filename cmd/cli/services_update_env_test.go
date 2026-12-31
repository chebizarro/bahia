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

func TestChangeAdoptedSupervisionReplacesOnlyWhatIsGiven(t *testing.T) {
	svc := adoptedServiceWith(map[string]string{"PORT": "3337"})
	svc.RuntimeConfig.Adopted.Restart = "no"
	unlessStopped := "unless-stopped"

	require.NoError(t, changeAdoptedSupervision(svc, &unlessStopped, nil))
	require.Equal(t, "unless-stopped", svc.RuntimeConfig.Adopted.Restart)
	require.Nil(t, svc.RuntimeConfig.Adopted.Healthcheck)

	healthcheck, err := shellHealthcheck("curl -f http://127.0.0.1:3337/health", "30s", "10s", "40s", 3)
	require.NoError(t, err)
	require.NoError(t, changeAdoptedSupervision(svc, nil, healthcheck))
	require.Equal(t, &domain.HealthcheckConfig{Test: []string{"CMD-SHELL", "curl -f http://127.0.0.1:3337/health"},
		Interval: "30s", Timeout: "10s", StartPeriod: "40s", Retries: 3}, svc.RuntimeConfig.Adopted.Healthcheck)
	require.Equal(t, "unless-stopped", svc.RuntimeConfig.Adopted.Restart)
	require.Equal(t, map[string]string{"PORT": "3337"}, svc.RuntimeConfig.Adopted.Environment)
	require.Equal(t, []string{"/data:/data"}, svc.RuntimeConfig.Adopted.Volumes)
}

func TestChangeAdoptedSupervisionRefusals(t *testing.T) {
	sometimes, always := "sometimes", "always"
	require.ErrorContains(t, changeAdoptedSupervision(adoptedServiceWith(nil), &sometimes, nil), "want no, always, unless-stopped or on-failure")
	managed := &domain.Service{RuntimeConfig: &domain.ServiceRuntimeConfig{Managed: &domain.ManagedRuntimeConfig{}}}
	require.ErrorContains(t, changeAdoptedSupervision(managed, &always, nil), "is not an adopted service")
	require.NoError(t, changeAdoptedSupervision(managed, nil, nil))
}

func TestChangeAdoptedStopGrace(t *testing.T) {
	svc := adoptedServiceWith(map[string]string{"PORT": "3337"})
	svc.RuntimeConfig.Adopted.Restart = "unless-stopped"
	grace := "45s"
	require.NoError(t, changeAdoptedStopGrace(svc, &grace))
	require.Equal(t, "45s", svc.RuntimeConfig.Adopted.StopGracePeriod)
	require.Equal(t, "unless-stopped", svc.RuntimeConfig.Adopted.Restart)
	require.Equal(t, map[string]string{"PORT": "3337"}, svc.RuntimeConfig.Adopted.Environment)
	require.NoError(t, changeAdoptedStopGrace(svc, nil))
	require.Equal(t, "45s", svc.RuntimeConfig.Adopted.StopGracePeriod)

	for value, refusal := range map[string]string{"soon": "want a duration such as 45s", "500ms": "want whole seconds", "0s": "want whole seconds", "1500ms": "want whole seconds"} {
		value := value
		require.ErrorContains(t, changeAdoptedStopGrace(adoptedServiceWith(nil), &value), refusal, value)
	}
	managed := &domain.Service{RuntimeConfig: &domain.ServiceRuntimeConfig{Managed: &domain.ManagedRuntimeConfig{}}}
	require.ErrorContains(t, changeAdoptedStopGrace(managed, &grace), "is not an adopted service")
}

func TestShellHealthcheck(t *testing.T) {
	none, err := shellHealthcheck("", "", "", "", 0)
	require.NoError(t, err)
	require.Nil(t, none)

	for name, build := range map[string]func() error{
		"need --set-healthcheck-cmd": func() error { _, err := shellHealthcheck("", "30s", "", "", 0); return err },
		"want a positive duration":   func() error { _, err := shellHealthcheck("true", "soon", "", "", 0); return err },
		"want a positive number":     func() error { _, err := shellHealthcheck("true", "", "", "", -1); return err },
	} {
		require.ErrorContains(t, build(), name)
	}
}
