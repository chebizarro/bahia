package runtime

import (
	"reflect"
	"testing"
)

func TestReferencesToRemoveKeepsUsedImagesAndTheNewestUnused(t *testing.T) {
	const repo = "harbor.example/cascadia/bahia"
	digest := func(n string) string { return repo + "@sha256:" + n }
	images := []hostImage{
		{ID: "running", Created: 60, References: []string{digest("60")}},
		{ID: "previous", Created: 50, References: []string{digest("50")}},
		{ID: "older", Created: 40, References: []string{digest("40")}},
		{ID: "stopped-container", Created: 30, References: []string{digest("30")}},
		{ID: "old", Created: 20, References: []string{digest("20"), repo + ":master-abc"}},
		{ID: "oldest", Created: 10, References: []string{digest("10")}},
		// Never of this repository, whatever their age:
		{ID: "web", Created: 1, References: []string{"harbor.example/cascadia/bahia-web@sha256:01"}},
		{ID: "web-tag", Created: 1, References: []string{"harbor.example/cascadia/bahia-web:master"}},
		{ID: "shared", Created: 1, References: []string{digest("02"), "local/bahia:keep"}},
		{ID: "hand-built", Created: 1, References: []string{"local/bahia-controlplane:latest"}},
		{ID: "untagged", Created: 1},
	}
	inUse := map[string]struct{}{"running": {}, "stopped-container": {}}

	got := referencesToRemove(images, inUse, repo, 2)
	want := [][]string{{digest("20"), repo + ":master-abc"}, {digest("10")}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("to remove:\n got %v\nwant %v", got, want)
	}

	if got := referencesToRemove(images, inUse, repo, 4); got != nil {
		t.Fatalf("four unused images and keep 4, yet to remove: %v", got)
	}
	if got := referencesToRemove(images, inUse, repo, 0); len(got) != 4 {
		t.Fatalf("keep 0 removes every unused image of the repository and no other: %v", got)
	}
	if got := referencesToRemove(images, inUse, "", 0); got != nil {
		t.Fatalf("no repository named, yet to remove: %v", got)
	}
	if got := referencesToRemove(images, inUse, repo, -1); got != nil {
		t.Fatalf("negative keep, yet to remove: %v", got)
	}
}

func TestTagOfARepositoryIsNotATagOfALongerOne(t *testing.T) {
	for ref, want := range map[string]bool{
		"registry.example/app:v1":         true,
		"registry.example/app:":           false,
		"registry.example/app":            false,
		"registry.example/app-web:v1":     false,
		"registry.example/app/sub:v1":     false,
		"registry.example/app@sha256:aa":  false,
		"registry.example/app:v1@sha256:": false,
	} {
		if got := isTagOf(ref, "registry.example/app"); got != want {
			t.Errorf("isTagOf(%q) = %t, want %t", ref, got, want)
		}
	}
	// A registry with a port: the port is not a tag of the bare host.
	if isTagOf("registry.example:5000/app", "registry.example") {
		t.Error("a registry port was read as a tag")
	}
}
