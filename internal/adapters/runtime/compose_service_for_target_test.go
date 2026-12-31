package runtime

import (
	"testing"

	"github.com/compose-spec/compose-go/v2/types"
)

func TestComposeServiceForTarget(t *testing.T) {
	project := &types.Project{Services: types.Services{
		"web":          {Name: "web", ContainerName: "bahia-web"},
		"khatru-relay": {Name: "khatru-relay", ContainerName: "khatru-relay"},
		"a":            {Name: "a", ContainerName: "shared"},
		"b":            {Name: "b", ContainerName: "shared"},
		"plain":        {Name: "plain"},
	}}
	for target, want := range map[string]string{
		"web":          "web",          // a service name is itself
		"bahia-web":    "web",          // an adopted container's own name
		"khatru-relay": "khatru-relay", // both names agree
		"shared":       "shared",       // two services claim the name: not guessed
		"absent":       "absent",       // unknown names are left for Compose to refuse
		"plain":        "plain",
	} {
		if got := composeServiceForTarget(project, target); got != want {
			t.Errorf("composeServiceForTarget(%q) = %q, want %q", target, got, want)
		}
	}
}
