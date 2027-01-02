package hiveci

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"fiatjaf.com/nostr"

	"github.com/openagentsinc/bahia/internal/domain"
	"github.com/openagentsinc/bahia/internal/kinds"
)

// ErrNoReleaseEvidence marks a build result that does not claim to be a
// release: it names no SBOM or no provenance statement. Such a result is not
// refused; there is simply nothing to attest.
var ErrNoReleaseEvidence = errors.New("workflow result carries no release evidence")

// Size limits for the documents the attestor reads from the registry. The
// attestation then records each document's real size.
const (
	maxReleaseManifestBytes   = 4 << 20
	maxReleaseSBOMBytes       = 64 << 20
	maxReleaseProvenanceBytes = 1 << 20
)

// ReleaseAttestationSigner signs as the attestor's own identity. It is never
// the service key: a release is attested by a key that does nothing else.
type ReleaseAttestationSigner interface {
	GetPublicKey(context.Context) (string, error)
	Sign(context.Context, *nostr.Event) error
}

// ReleaseAttestor turns a successful build result that carries complete
// release evidence into a signed release attestation. It reads the signed run
// and result, fetches the image manifest, the SBOM and the provenance
// statement by digest, and signs only what the release verifier accepts.
type ReleaseAttestor struct {
	evidence ReleaseEvidence
	verifier *ReleaseIngestor
	signer   ReleaseAttestationSigner
}

func NewReleaseAttestor(evidence ReleaseEvidence, verifier *ReleaseIngestor, signer ReleaseAttestationSigner) *ReleaseAttestor {
	return &ReleaseAttestor{evidence: evidence, verifier: verifier, signer: signer}
}

// Attest returns the signed attestation for the build result with this event
// ID. ErrNoReleaseEvidence means the result is an ordinary build; any other
// error is the reason this release was not attested.
func (a *ReleaseAttestor) Attest(ctx context.Context, resultEventID string) (*nostr.Event, error) {
	if a == nil || a.evidence == nil || a.verifier == nil || a.signer == nil {
		return nil, fmt.Errorf("%w: release attestor dependencies are not configured", ErrReleaseEvidenceUnavailable)
	}
	workerResult, err := a.evidence.GetWorkflowResultEvent(ctx, resultEventID)
	if err != nil {
		return nil, fmt.Errorf("%w: load signed 5402: %w", ErrReleaseEvidenceUnavailable, err)
	}
	if workerResult == nil {
		return nil, fmt.Errorf("%w: signed 5402 %s is missing", ErrReleaseLineagePending, resultEventID)
	}
	sbomDigest, provenanceDigest := optionalTag(workerResult, "sbom_digest"), optionalTag(workerResult, "provenance_digest")
	if optionalTag(workerResult, "status") != "success" || sbomDigest == "" || provenanceDigest == "" {
		return nil, ErrNoReleaseEvidence
	}
	runEventID := optionalTag(workerResult, "e")
	run, err := a.evidence.GetWorkflowRunEvent(ctx, runEventID)
	if err != nil {
		return nil, fmt.Errorf("%w: load signed 5401: %w", ErrReleaseEvidenceUnavailable, err)
	}
	if run == nil {
		return nil, fmt.Errorf("%w: signed 5401 %s is missing", ErrReleaseLineagePending, runEventID)
	}
	attestor, err := a.signer.GetPublicKey(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: attestor identity: %w", ErrReleaseEvidenceUnavailable, err)
	}

	lineage := domain.HiveCIReleaseLineage{
		WorkflowRunEventID: run.ID.Hex(), ResultEventID: workerResult.ID.Hex(),
		RepoAddress: optionalTag(run, "a"), Ref: "refs/heads/" + strings.TrimPrefix(optionalTag(run, "branch"), "refs/heads/"),
		ReleaseMarkEventID: optionalTag(run, "release-mark"), PREventID: optionalTag(run, "pr"), ReviewEventID: optionalTag(run, "review"),
		Commit: optionalTag(run, "commit"), Tree: optionalTag(run, "tree"),
		Workflow: optionalTag(run, "workflow"), WorkflowDigest: optionalTag(run, "workflow-digest"),
	}
	tests, err := releaseTestSummary(workerResult)
	if err != nil {
		return nil, err
	}
	repository := optionalTag(workerResult, "image_repo")
	manifest, err := a.describeManifest(ctx, repository, optionalTag(workerResult, "image_digest"))
	if err != nil {
		return nil, err
	}
	sbom, err := a.describe(ctx, "sbom", domain.HiveCIReleaseArtifact{
		Repository: repository, Digest: sbomDigest, MediaType: cycloneDXJSONMediaType, Size: maxReleaseSBOMBytes,
	})
	if err != nil {
		return nil, err
	}
	provenance, err := a.describe(ctx, "provenance", domain.HiveCIReleaseArtifact{
		Repository: repository, Digest: provenanceDigest, MediaType: inTotoJSONMediaType, Size: maxReleaseProvenanceBytes,
	})
	if err != nil {
		return nil, err
	}
	identity, err := releaseIdentity(lineage)
	if err != nil {
		return nil, fmt.Errorf("%w: release identity: %w", ErrInvalidRelease, err)
	}
	result := domain.HiveCIReleaseResult{
		SchemaVersion: domain.HiveCIReleaseSchema, ResultType: domain.HiveCIReleaseResultType,
		Status: "success", ReleaseIdentity: identity, Lineage: lineage,
		Execution: domain.HiveCIReleaseExecution{
			Status: "success", ExitCode: 0, WorkerIdentity: workerResult.PubKey.Hex(),
			BuildEnvironmentImageDigest: optionalTag(workerResult, "build_image"),
			Tests:                       tests, DurableLogReference: optionalTag(workerResult, "log_url"),
		},
		ImageTag: optionalTag(workerResult, "image_tag"), Manifest: manifest, SBOM: sbom, Provenance: provenance,
		ArtifactAttestation: domain.HiveCISignetArtifactAttestation{
			Type: signetAttestationType, SignerPubkey: attestor,
			Subjects: []domain.HiveCIReleaseArtifact{manifest, sbom, provenance},
		},
	}
	// The attestation is dated as its build result is: attesting the same
	// result again gives the same event, which the ledger takes as a replay.
	event, err := newReleaseAttestationEvent(result, workerResult.CreatedAt.Time())
	if err != nil {
		return nil, err
	}
	if err := a.signer.Sign(ctx, event); err != nil {
		return nil, fmt.Errorf("%w: sign release attestation: %w", ErrReleaseEvidenceUnavailable, err)
	}
	if _, err := a.verifier.Verify(ctx, event); err != nil {
		return nil, err
	}
	return event, nil
}

// describeManifest fetches the image manifest under either name a registry
// stores a single image by, and describes what it found.
func (a *ReleaseAttestor) describeManifest(ctx context.Context, repository, digest string) (domain.HiveCIReleaseArtifact, error) {
	var firstErr error
	for _, mediaType := range []string{ociImageManifestMediaType, dockerManifestMediaType} {
		descriptor, err := a.describe(ctx, "manifest", domain.HiveCIReleaseArtifact{
			Repository: repository, Digest: digest, MediaType: mediaType, Size: maxReleaseManifestBytes,
		})
		if err == nil {
			return descriptor, nil
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	return domain.HiveCIReleaseArtifact{}, firstErr
}

// describe fetches one document by digest and returns its descriptor with the
// size and media type the registry actually holds.
func (a *ReleaseAttestor) describe(ctx context.Context, name string, wanted domain.HiveCIReleaseArtifact) (domain.HiveCIReleaseArtifact, error) {
	object, err := a.evidence.ResolveArtifact(ctx, wanted)
	if err != nil {
		return domain.HiveCIReleaseArtifact{}, fmt.Errorf("%w: resolve %s by digest: %w", ErrReleaseEvidenceUnavailable, name, err)
	}
	described := wanted
	described.Size, described.MediaType = int64(len(object.Content)), object.MediaType
	if err := verifyResolvedArtifact(name, described, object); err != nil {
		return domain.HiveCIReleaseArtifact{}, err
	}
	return described, nil
}

// releaseTestSummary reads the test counts the worker signed.
func releaseTestSummary(workerResult *nostr.Event) (domain.HiveCIReleaseTestSummary, error) {
	var counts [4]int
	for index, tag := range []string{"tests_total", "tests_passed", "tests_failed", "tests_skipped"} {
		value, err := strconv.Atoi(optionalTag(workerResult, tag))
		if err != nil || value < 0 {
			return domain.HiveCIReleaseTestSummary{}, fmt.Errorf("%w: workflow result %s is not a count", ErrInvalidRelease, tag)
		}
		counts[index] = value
	}
	summary := domain.HiveCIReleaseTestSummary{Status: "none", Total: counts[0], Passed: counts[1], Failed: counts[2], Skipped: counts[3]}
	if summary.Total > 0 {
		summary.Status = "success"
	}
	if summary.Failed > 0 {
		summary.Status = "failure"
	}
	return summary, nil
}

// newReleaseAttestationEvent builds the unsigned kind-4903 release
// attestation for a release document: the canonical envelope as content and
// every fact a relay filter or a reader needs as a tag.
func newReleaseAttestationEvent(result domain.HiveCIReleaseResult, at time.Time) (*nostr.Event, error) {
	artifact := releaseArtifactReference(result.Manifest)
	content, err := json.Marshal(domain.ReleaseAttestationEnvelope{
		V: 1, Type: domain.ReleaseAttestationEnvelopeType,
		Payload: domain.ReleaseAttestationPayload{
			ReleaseID: result.ReleaseIdentity, WorkflowRunID: result.Lineage.WorkflowRunEventID,
			ResultID:     result.Lineage.ResultEventID,
			SourceCommit: result.Lineage.Commit, SourceRepo: result.Lineage.RepoAddress,
			Artifact: artifact, Digest: result.Manifest.Digest,
			SBOMRef: result.SBOM.Digest, ProvenanceRef: result.Provenance.Digest,
			SignetEvidence: map[string]any{
				"type": result.ArtifactAttestation.Type, "signer_pubkey": result.ArtifactAttestation.SignerPubkey,
			},
			AttestedAt: at.UTC().Format(time.RFC3339),
		},
		Meta: domain.ReleaseAttestationMeta{HiveCIRelease: result},
	})
	if err != nil {
		return nil, fmt.Errorf("%w: encode release attestation: %w", ErrInvalidRelease, err)
	}
	event := &nostr.Event{
		Kind: kinds.CASAudit, CreatedAt: nostr.Timestamp(at.Unix()), Content: string(content),
		Tags: nostr.Tags{
			{"domain", domain.ReleaseAttestationDomain}, {"type", domain.ReleaseAttestationAuditType},
			{"schema", domain.ReleaseAttestationSchema}, {"t", domain.ReleaseAttestationTopic},
			{"run", result.Lineage.WorkflowRunEventID}, {"e", result.Lineage.ResultEventID},
			{"artifact", artifact}, {"release", result.ReleaseIdentity},
			{"a", result.Lineage.RepoAddress}, {"ref", result.Lineage.Ref},
			{"commit", result.Lineage.Commit}, {"tree", result.Lineage.Tree},
			{"workflow", result.Lineage.Workflow}, {"workflow-digest", result.Lineage.WorkflowDigest},
			{"worker", result.Execution.WorkerIdentity}, {"build-image", result.Execution.BuildEnvironmentImageDigest},
			{"log_url", result.Execution.DurableLogReference}, {"image_repo", result.Manifest.Repository},
			{"image_digest", result.Manifest.Digest}, {"sbom_digest", result.SBOM.Digest},
			{"provenance_digest", result.Provenance.Digest},
		},
	}
	for _, optional := range []nostr.Tag{
		{"image_tag", result.ImageTag}, {"release-mark", result.Lineage.ReleaseMarkEventID},
		{"pr", result.Lineage.PREventID}, {"review", result.Lineage.ReviewEventID},
	} {
		if optional[1] != "" {
			event.Tags = append(event.Tags, optional)
		}
	}
	return event, nil
}
