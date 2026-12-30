package domain

import "context"

type recoveredDeploymentRunKey struct{}

// WithRecoveredDeploymentRun marks ctx as carrying a deployment run that the
// daemon found unfinished when it started, as opposed to one it was just asked
// to carry out.
func WithRecoveredDeploymentRun(ctx context.Context) context.Context {
	return context.WithValue(ctx, recoveredDeploymentRunKey{}, true)
}

// IsRecoveredDeploymentRun reports whether ctx carries a recovered run.
func IsRecoveredDeploymentRun(ctx context.Context) bool {
	recovered, _ := ctx.Value(recoveredDeploymentRunKey{}).(bool)
	return recovered
}
