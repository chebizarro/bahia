package runtime

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/openagentsinc/bahia/internal/domain"
	"go.uber.org/zap"
)

// What a service's environment holds must reach the container byte for byte.
// Compose interpolates "$" in a project file and in an env file, strips
// quotes and treats " #" as a comment in an env file; a password or a JSON
// value carrying any of those would arrive changed.
func TestComposeEnvironmentValuesReachTheServiceVerbatim(t *testing.T) {
	dir := t.TempDir()
	tricky := map[string]string{
		"DOLLAR":   "pa$$word$HOME${PATH}end",
		"HASH":     "abc #not-a-comment",
		"QUOTED":   `"double" and 'single'`,
		"JSON":     `{"a":"b c","n":1}`,
		"SPACES":   "  lead and trail  ",
		"EQUALS":   "a=b==",
		"BACKSLSH": `C:\path\n`,
		"PLAIN":    "wss://relay.example/?x=1&y=2",
		"MIXED":    `it's $HOME \ "x" ${Y} #z`,
		"EMPTYISH": " ",
	}
	env := map[string]string{}
	var refs []domain.DesiredSecretRef
	secrets := map[string]string{}
	for k, v := range tricky {
		env["LIT_"+k] = v
		refs = append(refs, domain.DesiredSecretRef{EnvVar: "SEC_" + k, RedactedValue: "<redacted:" + k + ">"})
		secrets["SEC_"+k] = v
	}
	spec := domain.DesiredServiceSpec{ServiceID: uuid.New(), StableServiceKey: "api",
		ImageRef: "registry.example/api@sha256:" + strings.Repeat("a", 64), Env: env, SecretRefs: refs}
	unit := &domain.DesiredDeploymentUnitPlan{Services: []domain.DesiredServiceSpec{spec}}
	result, err := NewComposeRenderer().RenderEnvironmentPlan(context.Background(), &domain.DesiredEnvironmentPlan{Services: []domain.DesiredServiceSpec{spec}})
	if err != nil {
		t.Fatal(err)
	}
	if err := resolveComposeEnvMaterial(result, unit, map[string]map[string]string{"api": secrets}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, composeFileName), result.ComposeYAML, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, ".bahia", "env"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".bahia", "env", "api.env"), []byte(result.EnvMaterial["api"]), 0o600); err != nil {
		t.Fatal(err)
	}
	executor := NewSDKComposeExecutor(NewComposeRuntime(dir, zap.NewNop()), zap.NewNop())
	t.Cleanup(func() { _ = executor.Close() })
	t.Setenv("HOME", "/host-home")
	loaded, err := executor.loadProject(context.Background(), dir, nil)
	if err != nil {
		t.Fatalf("load: %v\n%s\n%s", err, result.ComposeYAML, result.EnvMaterial["api"])
	}
	got := loaded.Services["api"].Environment
	for k, want := range tricky {
		for _, name := range []string{"LIT_" + k, "SEC_" + k} {
			value := got[name]
			if value == nil || *value != want {
				shown := "<unset>"
				if value != nil {
					shown = *value
				}
				t.Errorf("%s = %q, want %q", name, shown, want)
			}
		}
	}
}
