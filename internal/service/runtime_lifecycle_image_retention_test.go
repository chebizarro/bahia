package service

import (
	"context"
	"errors"
	"testing"

	"github.com/openagentsinc/bahia/internal/adapters/runtime"
	"github.com/openagentsinc/bahia/internal/domain"
	"go.uber.org/zap"
)

type retainingRuntime struct {
	runtime.Runtime
	calls []string
	keep  int
	err   error
}

func (r *retainingRuntime) RetainImages(_ context.Context, repo string, keep int) (runtime.ImageRetention, error) {
	r.calls = append(r.calls, repo)
	r.keep = keep
	return runtime.ImageRetention{Removed: 1}, r.err
}

// Every deploy pulls an image and nothing else removes the old ones. After a
// successful deploy the service's repository is trimmed on the host; a service
// built without the option keeps every image, and a failure to trim is not a
// failure of the deploy.
func TestSuccessfulDeployTrimsTheServicesOldImages(t *testing.T) {
	svc := &domain.Service{Name: "bahia-relay"}
	const repo = "harbor.example/cascadia/bahia"

	off := &RuntimeLifecycleService{logger: zap.NewNop(), keepImages: -1}
	rt := &retainingRuntime{}
	off.retainImages(context.Background(), rt, svc, repo)
	if len(rt.calls) != 0 {
		t.Fatalf("retention is off, yet the runtime was asked: %v", rt.calls)
	}
	if made := NewRuntimeLifecycleService(nil, nil, nil, nil, nil, nil, nil, nil); made.keepImages >= 0 {
		t.Fatalf("a service built without the option would remove images (keep %d)", made.keepImages)
	}

	on := NewRuntimeLifecycleService(nil, nil, nil, nil, nil, nil, nil, nil, WithRuntimeLifecycleImageRetention(3))
	on.retainImages(context.Background(), rt, svc, repo)
	if len(rt.calls) != 1 || rt.calls[0] != repo || rt.keep != 3 {
		t.Fatalf("runtime asked %v with keep %d, want [%s] with keep 3", rt.calls, rt.keep, repo)
	}
	on.retainImages(context.Background(), rt, svc, "  ")
	if len(rt.calls) != 1 {
		t.Fatalf("a deploy with no image repository asked for retention: %v", rt.calls)
	}

	failing := &retainingRuntime{err: errors.New("docker is busy")}
	on.retainImages(context.Background(), failing, svc, repo) // must not panic or propagate

	var plain runtime.Runtime
	on.retainImages(context.Background(), plain, svc, repo) // a runtime that keeps no images
}
