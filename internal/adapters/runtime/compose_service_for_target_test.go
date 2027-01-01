package runtime

import "testing"

func TestComposeServiceForTarget(t *testing.T) {
	// Compose service -> container name.
	project := map[string]string{
		"web":          "bahia-web",
		"khatru-relay": "khatru-relay",
		"a":            "shared",
		"b":            "shared",
		"plain":        "",
	}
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
