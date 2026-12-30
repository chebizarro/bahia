package runtime

import (
	"context"
	"strings"
	"testing"

	"github.com/openagentsinc/bahia/internal/domain"
)

// A service adopted from a Compose project is rendered under the name it had
// there, while its container name and Bahia's bookkeeping keep the stable key.
func TestComposeRendersAnAdoptedServiceUnderItsOwnComposeName(t *testing.T) {
	adopted := domain.DesiredServiceSpec{
		SchemaVersion: domain.DesiredStateSchemaVersion, StableServiceKey: "bahia-web", ImageRef: "registry.example/web@sha256:abc",
		ComposeExtension: &domain.ComposeExtension{ProjectName: "bahia-controlplane", ServiceName: "web"},
	}
	result, err := NewComposeRenderer().RenderEnvironmentPlan(context.Background(), &domain.DesiredEnvironmentPlan{Services: []domain.DesiredServiceSpec{adopted}})
	if err != nil {
		t.Fatal(err)
	}
	yaml := string(result.ComposeYAML)
	for _, want := range []string{"name: bahia-controlplane", "\n  web:\n", "container_name: bahia-web"} {
		if !strings.Contains(yaml, want) {
			t.Fatalf("rendered file lacks %q:\n%s", want, yaml)
		}
	}
	if strings.Contains(yaml, "\n  bahia-web:\n") {
		t.Fatalf("service is still keyed by its stable key:\n%s", yaml)
	}
	if len(result.Metadata.ServiceKeys) != 1 || result.Metadata.ServiceKeys[0] != "bahia-web" {
		t.Fatalf("render state service keys = %v, want the stable key", result.Metadata.ServiceKeys)
	}

	fragment, err := NewComposeFragmentRenderer().RenderServiceFragment("bahia-controlplane", adopted)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(fragment.FragmentYAML), "\n  web: !override\n") || fragment.ServiceKey != "bahia-web" {
		t.Fatalf("fragment key %q, yaml:\n%s", fragment.ServiceKey, fragment.FragmentYAML)
	}

	plain := adopted
	plain.ComposeExtension = &domain.ComposeExtension{ProjectName: "bahia-controlplane"}
	if got := composeServiceName(plain); got != "bahia-web" {
		t.Fatalf("a service with no adopted name renders as %q, want its stable key", got)
	}
}
