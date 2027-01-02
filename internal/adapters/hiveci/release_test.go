package hiveci

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"github.com/google/uuid"
	"github.com/openagentsinc/bahia/internal/domain"
	"github.com/openagentsinc/bahia/internal/kinds"
	"github.com/openagentsinc/bahia/internal/repository"
	"go.uber.org/zap"
)

type releaseEvidenceFake struct {
	run             *nostr.Event
	result          *nostr.Event
	policies        []domain.HiveCIPipelinePolicy
	objects         map[string]ResolvedReleaseArtifact
	unavailable     string
	getRunErr       error
	getResultErr    error
	listPoliciesErr error
	resolveErr      error
}

func (f *releaseEvidenceFake) GetWorkflowRunEvent(context.Context, string) (*nostr.Event, error) {
	return f.run, f.getRunErr
}
func (f *releaseEvidenceFake) ListPipelinePolicies(context.Context) ([]domain.HiveCIPipelinePolicy, error) {
	return f.policies, f.listPoliciesErr
}
func (f *releaseEvidenceFake) GetWorkflowResultEvent(context.Context, string) (*nostr.Event, error) {
	return f.result, f.getResultErr
}
func (f *releaseEvidenceFake) ResolveArtifact(_ context.Context, artifact domain.HiveCIReleaseArtifact) (ResolvedReleaseArtifact, error) {
	if f.resolveErr != nil {
		return ResolvedReleaseArtifact{}, f.resolveErr
	}
	if artifact.Digest == f.unavailable {
		return ResolvedReleaseArtifact{}, nil
	}
	return f.objects[artifact.Digest], nil
}

func TestReleaseIngestorPreservesSentinelAndUnderlyingCause(t *testing.T) {
	cause := errors.New("release evidence cause")
	tests := []struct {
		name  string
		setup func(*releaseEvidenceFake)
	}{
		{name: "workflow run lookup", setup: func(f *releaseEvidenceFake) { f.getRunErr = cause }},
		{name: "policy lookup", setup: func(f *releaseEvidenceFake) { f.listPoliciesErr = cause }},
		{name: "workflow result lookup", setup: func(f *releaseEvidenceFake) { f.getResultErr = cause }},
		{name: "artifact lookup", setup: func(f *releaseEvidenceFake) { f.resolveErr = cause }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fixture := newReleaseFixture(t)
			tt.setup(fixture.evidence)

			_, err := fixture.ingestor.Ingest(context.Background(), fixture.event)
			if !errors.Is(err, ErrReleaseEvidenceUnavailable) {
				t.Fatalf("errors.Is(error, ErrReleaseEvidenceUnavailable) = false; error = %v", err)
			}
			if !errors.Is(err, cause) {
				t.Fatalf("errors.Is(error, cause) = false; error = %v", err)
			}
		})
	}
}

type releaseStoreFake struct {
	byIdentity map[string]string
	commits    int
}

func (s *releaseStoreFake) CommitAcceptedRelease(_ context.Context, release domain.HiveCIAcceptedRelease) (domain.HiveCIReleaseCommitResult, error) {
	if s.byIdentity == nil {
		s.byIdentity = map[string]string{}
	}
	if digest, exists := s.byIdentity[release.Result.ReleaseIdentity]; exists {
		if digest == release.ContentDigest {
			return domain.HiveCIReleaseCommitResult{Release: release, Replay: true}, nil
		}
		return domain.HiveCIReleaseCommitResult{}, repository.ErrHiveCIReleaseReplayConflict
	}
	s.byIdentity[release.Result.ReleaseIdentity] = release.ContentDigest
	s.commits++
	return domain.HiveCIReleaseCommitResult{Release: release}, nil
}

type releaseFixture struct {
	now      time.Time
	issuer   nostr.SecretKey
	attestor nostr.SecretKey
	// worker is the publisher key the run names; it signs the result.
	worker       nostr.SecretKey
	evidence     *releaseEvidenceFake
	store        *releaseStoreFake
	run          *nostr.Event
	workerResult *nostr.Event
	event        *nostr.Event
	result       domain.HiveCIReleaseResult
	ingestor     *ReleaseIngestor
}

func newReleaseFixture(t *testing.T) *releaseFixture {
	t.Helper()
	f := &releaseFixture{
		now:    time.Unix(1_800_000_000, 0).UTC(),
		issuer: nostr.Generate(), attestor: nostr.Generate(), worker: nostr.Generate(),
		store: &releaseStoreFake{},
	}
	lineage := domain.HiveCIReleaseLineage{
		RepoAddress: "30617:" + strings.Repeat("a", 64) + ":bahia", Ref: "refs/heads/main",
		PREventID: strings.Repeat("2", 64),
		Commit:    strings.Repeat("6", 40), Tree: strings.Repeat("7", 40),
		Workflow: ".gitea/workflows/release.yml", WorkflowDigest: strings.Repeat("8", 64),
	}
	execution := domain.HiveCIReleaseExecution{
		Status: "success", ExitCode: 0, WorkerIdentity: f.worker.Public().Hex(),
		BuildEnvironmentImageDigest: "sha256:" + strings.Repeat("9", 64),
		Tests:                       domain.HiveCIReleaseTestSummary{Status: "success", Total: 3, Passed: 3},
		DurableLogReference:         "https://blossom.example/" + strings.Repeat("b", 64) + ".txt",
	}
	// The run as the dispatcher publishes it, with the tree and the digest of
	// the workflow file it dispatched.
	f.run = &nostr.Event{
		Kind: kinds.HiveCIWorkflowRun, CreatedAt: nostr.Timestamp(f.now.Add(-2 * time.Minute).Unix()),
		Tags: nostr.Tags{
			{"a", lineage.RepoAddress}, {"commit", lineage.Commit}, {"branch", "main"},
			{"workflow", lineage.Workflow}, {"trigger", "push"}, {"triggered-by", strings.Repeat("c", 64)},
			{"publisher", f.worker.Public().Hex()}, {"t", "hive-ci"}, {"pr", lineage.PREventID},
			{"tree", lineage.Tree}, {"workflow-digest", lineage.WorkflowDigest},
		},
	}
	mustSignReleaseEvent(t, f.run, f.issuer)
	lineage.WorkflowRunEventID = f.run.ID.Hex()

	repositoryName := "harbor.example/team/bahia"
	manifestContent := []byte(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"digest":"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},"layers":[{"digest":"sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}]}`)
	sbomContent := []byte(`{"bomFormat":"CycloneDX","specVersion":"1.5"}`)
	manifest := releaseArtifactDescriptor(repositoryName, ociImageManifestMediaType, manifestContent)
	sbom := releaseArtifactDescriptor(repositoryName, cycloneDXJSONMediaType, sbomContent)
	provenanceContent, err := json.Marshal(map[string]any{
		"_type":         inTotoStatementType,
		"predicateType": releaseProvenanceType,
		"subject":       []any{map[string]any{"name": repositoryName, "digest": map[string]string{"sha256": strings.TrimPrefix(manifest.Digest, "sha256:")}}},
		"predicate": map[string]any{
			"repo_address": lineage.RepoAddress, "ref": lineage.Ref, "commit": lineage.Commit, "tree": lineage.Tree,
			"workflow": lineage.Workflow, "workflow_digest": lineage.WorkflowDigest,
			"build_environment_image_digest": execution.BuildEnvironmentImageDigest,
			"tests":                          execution.Tests, "sbom_digest": sbom.Digest,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	provenance := releaseArtifactDescriptor(repositoryName, inTotoJSONMediaType, provenanceContent)
	// The result as the worker publishes it, naming what the run produced.
	f.workerResult = &nostr.Event{
		Kind: kinds.HiveCIWorkflowResult, CreatedAt: nostr.Timestamp(f.now.Add(-time.Minute).Unix()),
		Tags: nostr.Tags{
			{"e", lineage.WorkflowRunEventID}, {"log_url", execution.DurableLogReference},
			{"status", "success"}, {"exit_code", "0"}, {"duration", "77"}, {"publisher", f.worker.Public().Hex()},
			{"image_repo", repositoryName}, {"image_tag", "release-20260821"}, {"image_digest", manifest.Digest},
			{"sbom_digest", sbom.Digest}, {"provenance_digest", provenance.Digest},
			{"build_image", execution.BuildEnvironmentImageDigest},
			{"tests_total", "3"}, {"tests_passed", "3"}, {"tests_failed", "0"}, {"tests_skipped", "0"},
		},
	}
	mustSignReleaseEvent(t, f.workerResult, f.worker)
	lineage.ResultEventID = f.workerResult.ID.Hex()
	identity, err := releaseIdentity(lineage)
	if err != nil {
		t.Fatal(err)
	}
	f.result = domain.HiveCIReleaseResult{
		SchemaVersion: domain.HiveCIReleaseSchema, ResultType: domain.HiveCIReleaseResultType,
		Status: "success", ReleaseIdentity: identity, Lineage: lineage, Execution: execution,
		ImageTag: "release-20260821", Manifest: manifest, SBOM: sbom, Provenance: provenance,
		ArtifactAttestation: domain.HiveCISignetArtifactAttestation{
			Type: signetAttestationType, SignerPubkey: f.attestor.Public().Hex(),
			Subjects: []domain.HiveCIReleaseArtifact{manifest, sbom, provenance},
		},
	}
	f.event = releaseEventFromResult(t, f.result, f.attestor, f.now)
	policy := domain.HiveCIPipelinePolicy{
		ID: uuid.New(), RepoCoordinate: lineage.RepoAddress,
		WorkflowPath: ".gitea/workflows/release.yml", BranchPattern: "main",
		Enabled: true, Metadata: map[string]any{
			"workflow_digest":          lineage.WorkflowDigest,
			"release_image_repository": repositoryName,
			"release_attestors":        []any{f.attestor.Public().Hex()},
		},
	}
	f.evidence = &releaseEvidenceFake{run: f.run, result: f.workerResult, policies: []domain.HiveCIPipelinePolicy{policy},
		objects: map[string]ResolvedReleaseArtifact{
			manifest.Digest:   {Content: manifestContent, MediaType: manifest.MediaType, Size: manifest.Size},
			sbom.Digest:       {Content: sbomContent, MediaType: sbom.MediaType, Size: sbom.Size},
			provenance.Digest: {Content: provenanceContent, MediaType: provenance.MediaType, Size: provenance.Size},
		},
	}
	f.ingestor = NewReleaseIngestor(f.evidence, f.store,
		[]string{f.attestor.Public().Hex()}, []string{f.issuer.Public().Hex()}, nil)
	f.ingestor.now = func() time.Time { return f.now }
	return f
}

func releaseArtifactDescriptor(repository, mediaType string, content []byte) domain.HiveCIReleaseArtifact {
	sum := sha256.Sum256(content)
	return domain.HiveCIReleaseArtifact{
		Repository: repository, MediaType: mediaType, Size: int64(len(content)),
		Digest: "sha256:" + hex.EncodeToString(sum[:]),
	}
}

// releaseAttestationEnvelope wraps a provenance document in the canonical
// bahia.audit.release.v1 envelope (cascadia-nips release_attestation).
func releaseAttestationEnvelope(result domain.HiveCIReleaseResult, at time.Time) domain.ReleaseAttestationEnvelope {
	return domain.ReleaseAttestationEnvelope{
		V: 1, Type: domain.ReleaseAttestationEnvelopeType,
		Payload: domain.ReleaseAttestationPayload{
			ReleaseID: result.ReleaseIdentity, WorkflowRunID: result.Lineage.WorkflowRunEventID,
			ResultID:     result.Lineage.ResultEventID,
			SourceCommit: result.Lineage.Commit, SourceRepo: result.Lineage.RepoAddress,
			Artifact: result.Manifest.Repository + "@" + result.Manifest.Digest, Digest: result.Manifest.Digest,
			SBOMRef: result.SBOM.Digest, ProvenanceRef: result.Provenance.Digest,
			SignetEvidence: map[string]any{"type": result.ArtifactAttestation.Type, "signer_pubkey": result.ArtifactAttestation.SignerPubkey},
			AttestedAt:     at.UTC().Format(time.RFC3339),
		},
		Meta: domain.ReleaseAttestationMeta{HiveCIRelease: result},
	}
}

func releaseEventFromResult(t *testing.T, result domain.HiveCIReleaseResult, signer nostr.SecretKey, at time.Time) *nostr.Event {
	t.Helper()
	content, err := json.Marshal(releaseAttestationEnvelope(result, at))
	if err != nil {
		t.Fatal(err)
	}
	event := &nostr.Event{
		Kind: kinds.CASAudit, CreatedAt: nostr.Timestamp(at.Unix()),
		Content: string(content),
		Tags: nostr.Tags{
			{"domain", domain.ReleaseAttestationDomain}, {"type", domain.ReleaseAttestationAuditType},
			{"schema", domain.ReleaseAttestationSchema}, {"t", domain.ReleaseAttestationTopic},
			{"run", result.Lineage.WorkflowRunEventID}, {"e", result.Lineage.ResultEventID},
			{"artifact", result.Manifest.Repository + "@" + result.Manifest.Digest},
			{"release", result.ReleaseIdentity}, {"a", result.Lineage.RepoAddress}, {"ref", result.Lineage.Ref},
			{"commit", result.Lineage.Commit}, {"tree", result.Lineage.Tree},
			{"workflow", result.Lineage.Workflow}, {"workflow-digest", result.Lineage.WorkflowDigest},
			{"worker", result.Execution.WorkerIdentity}, {"build-image", result.Execution.BuildEnvironmentImageDigest},
			{"log_url", result.Execution.DurableLogReference}, {"image_repo", result.Manifest.Repository},
			{"image_digest", result.Manifest.Digest}, {"sbom_digest", result.SBOM.Digest},
			{"provenance_digest", result.Provenance.Digest}, {"image_tag", result.ImageTag},
		},
	}
	for key, value := range map[string]string{
		"release-mark": result.Lineage.ReleaseMarkEventID, "pr": result.Lineage.PREventID, "review": result.Lineage.ReviewEventID,
	} {
		if value != "" {
			event.Tags = append(event.Tags, nostr.Tag{key, value})
		}
	}
	mustSignReleaseEvent(t, event, signer)
	return event
}

func mustSignReleaseEvent(t *testing.T, event *nostr.Event, signer nostr.SecretKey) {
	t.Helper()
	event.ID, event.Sig = nostr.ID{}, [64]byte{}
	if err := event.Sign(signer); err != nil {
		t.Fatal(err)
	}
}

func replaceReleaseTag(t *testing.T, event *nostr.Event, key, value string, signer nostr.SecretKey) {
	t.Helper()
	for index := range event.Tags {
		if event.Tags[index][0] == key {
			event.Tags[index][1] = value
			mustSignReleaseEvent(t, event, signer)
			return
		}
	}
	t.Fatalf("tag %s not found", key)
}

func TestReleaseIngestorAcceptsProducerContractAndReplaysExactly(t *testing.T) {
	f := newReleaseFixture(t)
	commit, err := f.ingestor.Ingest(context.Background(), f.event)
	if err != nil {
		t.Fatal(err)
	}
	if commit.Replay || commit.Release.Result.Manifest.Digest != f.result.Manifest.Digest ||
		commit.Release.Result.ImageTag != f.result.ImageTag || f.store.commits != 1 {
		t.Fatalf("unexpected first commit: %+v store=%+v", commit, f.store)
	}
	replay, err := f.ingestor.Ingest(context.Background(), f.event)
	if err != nil {
		t.Fatal(err)
	}
	if !replay.Replay || f.store.commits != 1 || len(f.store.byIdentity) != 1 {
		t.Fatalf("exact replay was not idempotent: %+v store=%+v", replay, f.store)
	}
}

func TestReleaseIngestorRejectsReplayConflict(t *testing.T) {
	f := newReleaseFixture(t)
	if _, err := f.ingestor.Ingest(context.Background(), f.event); err != nil {
		t.Fatal(err)
	}
	// The same release attested a second time, a second later: the same
	// identity with different signed content.
	conflict := releaseEventFromResult(t, f.result, f.attestor, f.now.Add(time.Second))
	if _, err := f.ingestor.Ingest(context.Background(), conflict); !errors.Is(err, repository.ErrHiveCIReleaseReplayConflict) {
		t.Fatalf("conflict error = %v", err)
	}
	if f.store.commits != 1 || len(f.store.byIdentity) != 1 {
		t.Fatalf("conflict mutated accepted state: %+v", f.store)
	}
}

// A result is the worker's when the key that signed it is the publisher its
// run names, or a worker the daemon trusts by key. Any other signer is not
// admitted, whatever the result says.
func TestReleaseResultSignerMustBeNamedByTheRunOrTrusted(t *testing.T) {
	f := newReleaseFixture(t)
	named := workflowRunEvidence{publisher: f.worker.Public().Hex()}
	other := workflowRunEvidence{publisher: nostr.Generate().Public().Hex()}

	trustedAs, err := f.ingestor.validateWorkflowResult(f.workerResult, named, f.result)
	if err != nil || trustedAs != "run publisher" {
		t.Fatalf("named publisher: %q, %v", trustedAs, err)
	}
	if _, err := f.ingestor.validateWorkflowResult(f.workerResult, other, f.result); !errors.Is(err, ErrReleaseWorkerNotAdmitted) {
		t.Fatalf("unnamed signer error = %v, want %v", err, ErrReleaseWorkerNotAdmitted)
	}
	f.ingestor.trustedWorkers = map[string]struct{}{f.worker.Public().Hex(): {}}
	trustedAs, err = f.ingestor.validateWorkflowResult(f.workerResult, other, f.result)
	if err != nil || trustedAs != "trusted worker" {
		t.Fatalf("trusted worker: %q, %v", trustedAs, err)
	}
}

func TestReleaseIngestorRejectsTrustLineagePolicyAndArtifactFailures(t *testing.T) {
	tests := []struct {
		name   string
		want   error
		mutate func(*testing.T, *releaseFixture)
	}{
		{name: "invalid signature", want: ErrInvalidRelease, mutate: func(_ *testing.T, f *releaseFixture) {
			f.event.Content += " "
		}},
		{name: "untrusted attestor", want: ErrUntrustedReleaseAttestor, mutate: func(_ *testing.T, f *releaseFixture) {
			f.ingestor.trustedAttestors = map[string]struct{}{}
		}},
		{name: "missing signed run", want: ErrReleaseLineagePending, mutate: func(_ *testing.T, f *releaseFixture) {
			f.evidence.run = nil
		}},
		{name: "invalid run signature", want: ErrInvalidRelease, mutate: func(_ *testing.T, f *releaseFixture) {
			f.run.Content = "tampered"
		}},
		{name: "untrusted run issuer", want: ErrReleasePolicyDenied, mutate: func(_ *testing.T, f *releaseFixture) {
			f.ingestor.trustedIssuers = map[string]struct{}{}
		}},
		{name: "missing signed result", want: ErrReleaseLineagePending, mutate: func(_ *testing.T, f *releaseFixture) {
			f.evidence.result = nil
		}},
		{name: "invalid result signature", want: ErrInvalidRelease, mutate: func(_ *testing.T, f *releaseFixture) {
			f.workerResult.Content = "tampered"
		}},
		{name: "wrong repository policy", want: ErrReleasePolicyDenied, mutate: func(_ *testing.T, f *releaseFixture) {
			f.evidence.policies[0].RepoCoordinate = "30617:" + strings.Repeat("f", 64) + ":other"
		}},
		{name: "wrong workflow policy", want: ErrReleasePolicyDenied, mutate: func(_ *testing.T, f *releaseFixture) {
			f.evidence.policies[0].WorkflowPath = ".gitea/workflows/other.yml"
		}},
		{name: "wrong branch policy", want: ErrReleasePolicyDenied, mutate: func(_ *testing.T, f *releaseFixture) {
			f.evidence.policies[0].BranchPattern = "release/*"
		}},
		{name: "pinned workflow digest mismatch", want: ErrReleasePolicyDenied, mutate: func(_ *testing.T, f *releaseFixture) {
			f.evidence.policies[0].Metadata["workflow_digest"] = strings.Repeat("0", 64)
		}},
		{name: "review required and none named", want: ErrReleasePolicyDenied, mutate: func(_ *testing.T, f *releaseFixture) {
			f.evidence.policies[0].Metadata["review_required"] = true
		}},
		{name: "missing release image repository constraint", want: ErrReleasePolicyDenied, mutate: func(_ *testing.T, f *releaseFixture) {
			delete(f.evidence.policies[0].Metadata, "release_image_repository")
		}},
		{name: "missing release attestors constraint", want: ErrReleasePolicyDenied, mutate: func(_ *testing.T, f *releaseFixture) {
			delete(f.evidence.policies[0].Metadata, "release_attestors")
		}},
		{name: "empty release attestors constraint", want: ErrReleasePolicyDenied, mutate: func(_ *testing.T, f *releaseFixture) {
			f.evidence.policies[0].Metadata["release_attestors"] = []any{}
		}},
		{name: "pull request lineage mismatch", want: ErrInvalidRelease, mutate: func(t *testing.T, f *releaseFixture) {
			replaceReleaseTag(t, f.run, "pr", strings.Repeat("0", 64), f.issuer)
		}},
		{name: "run for another branch", want: ErrInvalidRelease, mutate: func(t *testing.T, f *releaseFixture) {
			replaceReleaseTag(t, f.run, "branch", "experiment", f.issuer)
		}},
		{name: "result reports another image", want: ErrInvalidRelease, mutate: func(t *testing.T, f *releaseFixture) {
			replaceReleaseTag(t, f.workerResult, "image_digest", "sha256:"+strings.Repeat("f", 64), f.worker)
		}},
		{name: "result reports a failed test", want: ErrInvalidRelease, mutate: func(t *testing.T, f *releaseFixture) {
			replaceReleaseTag(t, f.workerResult, "tests_failed", "1", f.worker)
		}},
		{name: "result reports another SBOM", want: ErrInvalidRelease, mutate: func(t *testing.T, f *releaseFixture) {
			replaceReleaseTag(t, f.workerResult, "sbom_digest", "sha256:"+strings.Repeat("f", 64), f.worker)
		}},
		{name: "repository lineage mismatch", want: ErrInvalidRelease, mutate: func(t *testing.T, f *releaseFixture) {
			replaceReleaseTag(t, f.run, "a", "30617:"+strings.Repeat("f", 64)+":other", f.issuer)
		}},
		{name: "workflow digest lineage mismatch", want: ErrInvalidRelease, mutate: func(t *testing.T, f *releaseFixture) {
			replaceReleaseTag(t, f.run, "workflow-digest", strings.Repeat("0", 64), f.issuer)
		}},
		{name: "manifest missing", want: ErrInvalidRelease, mutate: func(t *testing.T, f *releaseFixture) {
			f.result.Manifest.Size = 0
			f.result.ArtifactAttestation.Subjects[0] = f.result.Manifest
			f.event = releaseEventFromResult(t, f.result, f.attestor, f.now)
		}},
		{name: "sbom missing", want: ErrInvalidRelease, mutate: func(t *testing.T, f *releaseFixture) {
			f.result.SBOM.Digest = ""
			f.result.ArtifactAttestation.Subjects[1] = f.result.SBOM
			f.event = releaseEventFromResult(t, f.result, f.attestor, f.now)
		}},
		{name: "provenance missing", want: ErrInvalidRelease, mutate: func(t *testing.T, f *releaseFixture) {
			f.result.Provenance.Size = 0
			f.result.ArtifactAttestation.Subjects[2] = f.result.Provenance
			f.event = releaseEventFromResult(t, f.result, f.attestor, f.now)
		}},
		{name: "descriptor unavailable", want: ErrReleaseArtifactUnavailable, mutate: func(_ *testing.T, f *releaseFixture) {
			f.evidence.unavailable = f.result.Manifest.Digest
		}},
		{name: "digest tag mismatch", want: ErrInvalidRelease, mutate: func(t *testing.T, f *releaseFixture) {
			replaceReleaseTag(t, f.event, "image_digest", "sha256:"+strings.Repeat("f", 64), f.attestor)
		}},
		{name: "attestation subjects mismatch", want: ErrInvalidRelease, mutate: func(t *testing.T, f *releaseFixture) {
			f.result.ArtifactAttestation.Subjects = f.result.ArtifactAttestation.Subjects[:2]
			f.event = releaseEventFromResult(t, f.result, f.attestor, f.now)
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			f := newReleaseFixture(t)
			test.mutate(t, f)
			if _, err := f.ingestor.Ingest(context.Background(), f.event); !errors.Is(err, test.want) {
				t.Fatalf("error = %v, want %v", err, test.want)
			}
			if f.store.commits != 0 {
				t.Fatalf("rejected release reached durable store: %+v", f.store)
			}
		})
	}
}

func TestReleaseIngestorRejectsUnverifiedSupplyChainBytes(t *testing.T) {
	tests := []struct {
		name   string
		want   error
		mutate func(*releaseFixture)
	}{
		{name: "missing manifest", want: ErrReleaseArtifactUnavailable, mutate: func(f *releaseFixture) {
			f.evidence.unavailable = f.result.Manifest.Digest
		}},
		{name: "missing SBOM", want: ErrReleaseArtifactUnavailable, mutate: func(f *releaseFixture) {
			f.evidence.unavailable = f.result.SBOM.Digest
		}},
		{name: "missing provenance", want: ErrReleaseArtifactUnavailable, mutate: func(f *releaseFixture) {
			f.evidence.unavailable = f.result.Provenance.Digest
		}},
		{name: "manifest digest mismatch", mutate: func(f *releaseFixture) {
			object := f.evidence.objects[f.result.Manifest.Digest]
			object.Content = append([]byte(nil), object.Content...)
			object.Content[0] ^= 1
			f.evidence.objects[f.result.Manifest.Digest] = object
		}},
		{name: "SBOM size mismatch", mutate: func(f *releaseFixture) {
			object := f.evidence.objects[f.result.SBOM.Digest]
			object.Size++
			f.evidence.objects[f.result.SBOM.Digest] = object
		}},
		{name: "provenance media type mismatch", mutate: func(f *releaseFixture) {
			object := f.evidence.objects[f.result.Provenance.Digest]
			object.MediaType = "application/json"
			f.evidence.objects[f.result.Provenance.Digest] = object
		}},
		{name: "invalid OCI structure", mutate: func(f *releaseFixture) {
			content := []byte(`{"schemaVersion":1}`)
			replaceResolvedContent(f, &f.result.Manifest, content)
		}},
		{name: "invalid SBOM structure", mutate: func(f *releaseFixture) {
			content := []byte(`{"bomFormat":"unknown"}`)
			replaceResolvedContent(f, &f.result.SBOM, content)
		}},
		{name: "provenance subject mismatch", mutate: func(f *releaseFixture) {
			content := []byte(`{"_type":"https://in-toto.io/Statement/v1","predicateType":"https://sharegap.net/hiveci/release-provenance/v1","subject":[],"predicate":{}}`)
			replaceResolvedContent(f, &f.result.Provenance, content)
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			f := newReleaseFixture(t)
			test.mutate(f)
			f.result.ArtifactAttestation.Subjects = []domain.HiveCIReleaseArtifact{f.result.Manifest, f.result.SBOM, f.result.Provenance}
			f.event = releaseEventFromResult(t, f.result, f.attestor, f.now)
			want := test.want
			if want == nil {
				want = ErrInvalidRelease
			}
			if _, err := f.ingestor.Ingest(context.Background(), f.event); !errors.Is(err, want) {
				t.Fatalf("error=%v, want %v", err, want)
			}
			if f.store.commits != 0 {
				t.Fatal("unverified supply-chain bytes reached durable store")
			}
		})
	}
}

func replaceResolvedContent(f *releaseFixture, descriptor *domain.HiveCIReleaseArtifact, content []byte) {
	oldDigest := descriptor.Digest
	*descriptor = releaseArtifactDescriptor(descriptor.Repository, descriptor.MediaType, content)
	delete(f.evidence.objects, oldDigest)
	f.evidence.objects[descriptor.Digest] = ResolvedReleaseArtifact{
		Content: content, MediaType: descriptor.MediaType, Size: descriptor.Size,
	}
}

func TestSubscriberDispatchesAcceptedReleaseAndExactReplay(t *testing.T) {
	f := newReleaseFixture(t)
	calls := 0
	subscriber := &Subscriber{logger: zap.NewNop(), releases: f.ingestor, evidence: openTestStore(t),
		onRelease: func(_ context.Context, commit domain.HiveCIReleaseCommitResult) {
			calls++
			if commit.Release.Result.Manifest.Digest != f.result.Manifest.Digest {
				t.Fatalf("subscriber changed accepted digest: %+v", commit.Release)
			}
		}}
	subscriber.handleReleaseAttestation(context.Background(), f.event)
	subscriber.handleReleaseAttestation(context.Background(), f.event)
	if calls != 2 || f.store.commits != 1 {
		t.Fatalf("release callback calls=%d durable commits=%d, want two decisions and one commit", calls, f.store.commits)
	}
}

func TestSubscriberDurablyReprocessesReleaseDeliveredBeforeWorkflowRun(t *testing.T) {
	f := newReleaseFixture(t)
	storedRun := f.run
	f.evidence.run = nil
	events := openTestStore(t)
	calls := 0
	subscriber := NewSubscriber(nil, newTestHiveRepo(), []string{f.issuer.Public().Hex()}, zap.NewNop(), nil)
	subscriber.now = func() time.Time { return f.now }
	subscriber.SetEvidenceStore(events)
	subscriber.SetReleaseAttestors([]string{f.attestor.Public().Hex()})
	subscriber.SetReleaseIngestor(f.ingestor, func(_ context.Context, commit domain.HiveCIReleaseCommitResult) {
		calls++
		if commit.Replay {
			t.Fatal("first reprocessed release unexpectedly reported replay")
		}
	})

	subscriber.handleEvent(context.Background(), f.event)
	if calls != 0 || f.store.commits != 0 {
		t.Fatalf("orphan release registered before lineage: callbacks=%d commits=%d", calls, f.store.commits)
	}
	if retained, _ := storedEvent(events, f.event.ID.Hex(), kinds.CASAudit); retained == nil {
		t.Fatal("orphan release was not durably retained")
	}

	f.evidence.run = storedRun
	subscriber.handleEvent(context.Background(), storedRun)
	if calls != 1 || f.store.commits != 1 {
		t.Fatalf("release not deterministically reprocessed after 5401: callbacks=%d commits=%d", calls, f.store.commits)
	}
}

// hive-ci-protocol defines exactly one kind-5402 semantic. A 5402 carrying
// the old result=RELEASE overload, or any ordinary result, is never a
// release; only a kind-4903 domain=release attestation with the canonical
// envelope is.
func TestReleaseIngestorAcceptsOnlyKind4903ReleaseAttestations(t *testing.T) {
	t.Run("ordinary 5402 is not consumed", func(t *testing.T) {
		f := newReleaseFixture(t)
		ordinary := &nostr.Event{Kind: kinds.HiveCIWorkflowResult,
			CreatedAt: nostr.Timestamp(f.now.Unix()), Tags: nostr.Tags{{"status", "success"}}}
		mustSignReleaseEvent(t, ordinary, f.attestor)
		if IsReleaseCandidate(ordinary) {
			t.Fatal("ordinary result classified as release")
		}
		if _, err := f.ingestor.Ingest(context.Background(), ordinary); !errors.Is(err, ErrNotRelease) {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("legacy result=RELEASE 5402 overload is rejected", func(t *testing.T) {
		f := newReleaseFixture(t)
		legacy := &nostr.Event{Kind: kinds.HiveCIWorkflowResult, CreatedAt: nostr.Timestamp(f.now.Unix()),
			Content: f.event.Content, Tags: append(nostr.Tags{{"e", f.result.Lineage.WorkflowRunEventID}, {"status", "success"}, {"result", "RELEASE"}}, f.event.Tags...)}
		mustSignReleaseEvent(t, legacy, f.attestor)
		if IsReleaseCandidate(legacy) {
			t.Fatal("5402 with result=RELEASE classified as release")
		}
		if _, err := f.ingestor.Ingest(context.Background(), legacy); !errors.Is(err, ErrNotRelease) {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("4903 without release domain/type is not a candidate", func(t *testing.T) {
		f := newReleaseFixture(t)
		replaceReleaseTag(t, f.event, "domain", "deployment", f.attestor)
		if IsReleaseCandidate(f.event) {
			t.Fatal("deployment audit classified as release")
		}
		if _, err := f.ingestor.Ingest(context.Background(), f.event); !errors.Is(err, ErrNotRelease) {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("wrong schema fails closed", func(t *testing.T) {
		f := newReleaseFixture(t)
		replaceReleaseTag(t, f.event, "schema", "bahia.audit.build.v1", f.attestor)
		if _, err := f.ingestor.Ingest(context.Background(), f.event); !errors.Is(err, ErrInvalidRelease) {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("non-canonical content fails closed", func(t *testing.T) {
		f := newReleaseFixture(t)
		f.event.Content = `{"v":1,"type":"build.change-record","payload":{}}`
		mustSignReleaseEvent(t, f.event, f.attestor)
		if _, err := f.ingestor.Ingest(context.Background(), f.event); !errors.Is(err, ErrInvalidRelease) {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("payload disagreeing with provenance document fails closed", func(t *testing.T) {
		f := newReleaseFixture(t)
		envelope := releaseAttestationEnvelope(f.result, f.now)
		envelope.Payload.Digest = "sha256:" + strings.Repeat("f", 64)
		content, err := json.Marshal(envelope)
		if err != nil {
			t.Fatal(err)
		}
		f.event.Content = string(content)
		mustSignReleaseEvent(t, f.event, f.attestor)
		if _, err := f.ingestor.Ingest(context.Background(), f.event); !errors.Is(err, ErrInvalidRelease) || !strings.Contains(err.Error(), "digest") {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("run tag must reference the 5401", func(t *testing.T) {
		f := newReleaseFixture(t)
		replaceReleaseTag(t, f.event, "run", strings.Repeat("0", 64), f.attestor)
		if _, err := f.ingestor.Ingest(context.Background(), f.event); !errors.Is(err, ErrInvalidRelease) {
			t.Fatalf("error = %v", err)
		}
	})
}
