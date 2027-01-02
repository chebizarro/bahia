package domain

import (
	"errors"
	"regexp"
	"strings"
	"time"
)

const (
	// HiveCIReleaseSchema is the inner provenance document carried under
	// meta.hiveci_release of a release attestation. Its result_type value is
	// that document's own vocabulary; it is NOT a Hive-CI kind-5402 subtype.
	HiveCIReleaseSchema         = "hiveci.release-provenance.v2"
	HiveCIReleaseResultType     = "RELEASE"
	HiveCIReleaseIdentityPrefix = "hiveci-release:v1:"

	// Terminal release attestation (cascadia-nips release_attestation):
	// kind 4903 with domain=release, type=attestation, schema
	// bahia.audit.release.v1, signed by a trusted attestor. hive-ci-protocol
	// defines a single kind-5402 semantic, so release evidence never rides 5402.
	ReleaseAttestationDomain       = "release"
	ReleaseAttestationAuditType    = "attestation"
	ReleaseAttestationSchema       = "bahia.audit.release.v1"
	ReleaseAttestationEnvelopeType = "release.attestation"
	// ReleaseAttestationTopic is the single-letter "t" topic stamped on
	// every release attestation so relay consumers can scope on #t.
	ReleaseAttestationTopic = "release-attestation"
)

// ReleaseAttestationPayload is the canonical bahia.audit.release.v1 payload.
type ReleaseAttestationPayload struct {
	ReleaseID      string         `json:"release_id"`
	WorkflowRunID  string         `json:"workflow_run_id"`
	ResultID       string         `json:"result_id,omitempty"`
	SourceCommit   string         `json:"source_commit"`
	SourceRepo     string         `json:"source_repo,omitempty"`
	Artifact       string         `json:"artifact"`
	Digest         string         `json:"digest"`
	SBOMRef        string         `json:"sbom_ref,omitempty"`
	ProvenanceRef  string         `json:"provenance_ref,omitempty"`
	SignetEvidence map[string]any `json:"signet_evidence,omitempty"`
	AttestedAt     string         `json:"attested_at"`
}

// ReleaseAttestationMeta carries the full Hive-CI provenance document that
// Bahia verifies byte-for-byte against registry evidence.
type ReleaseAttestationMeta struct {
	HiveCIRelease HiveCIReleaseResult `json:"hiveci_release"`
}

// ReleaseAttestationEnvelope is the kind-4903 content of a release attestation.
type ReleaseAttestationEnvelope struct {
	V       int                       `json:"v"`
	Type    string                    `json:"type"`
	Payload ReleaseAttestationPayload `json:"payload"`
	Meta    ReleaseAttestationMeta    `json:"meta"`
}

// HiveCIReleaseLineage is the chain of custody of a release: each field names
// a statement some party signed, and acceptance checks it against that
// statement. The release mark, pull request and review are named when they
// exist: a release tag has no pull request, and a review is optional.
type HiveCIReleaseLineage struct {
	// WorkflowRunEventID is the CI dispatcher's kind-5401 run.
	WorkflowRunEventID string `json:"workflow_run_event_id"`
	// ResultEventID is the CI worker's kind-5402 result of that run.
	ResultEventID string `json:"result_event_id"`
	RepoAddress   string `json:"repo_address"`
	// Ref is the release branch or tag the run was dispatched for.
	Ref string `json:"ref"`
	// ReleaseMarkEventID is the signed repository state that put Ref on Commit.
	ReleaseMarkEventID string `json:"release_mark_event_id,omitempty"`
	PREventID          string `json:"pr_event_id,omitempty"`
	ReviewEventID      string `json:"review_event_id,omitempty"`
	Commit             string `json:"commit"`
	Tree               string `json:"tree"`
	Workflow           string `json:"workflow"`
	// WorkflowDigest is the SHA-256 of the workflow file at Commit.
	WorkflowDigest string `json:"workflow_digest"`
}

type HiveCIReleaseTestSummary struct {
	Status  string `json:"status"`
	Total   int    `json:"total"`
	Passed  int    `json:"passed"`
	Failed  int    `json:"failed"`
	Skipped int    `json:"skipped"`
}

// HiveCIReleaseExecution is what the CI worker signed about the run.
// WorkerIdentity is the key that signed the result.
type HiveCIReleaseExecution struct {
	Status                      string                   `json:"status"`
	ExitCode                    int                      `json:"exit_code"`
	WorkerIdentity              string                   `json:"worker_identity"`
	BuildEnvironmentImageDigest string                   `json:"build_environment_image_digest"`
	Tests                       HiveCIReleaseTestSummary `json:"tests"`
	DurableLogReference         string                   `json:"durable_log_reference"`
}

type HiveCIReleaseArtifact struct {
	Repository string `json:"repository"`
	Digest     string `json:"digest"`
	MediaType  string `json:"media_type"`
	Size       int64  `json:"size"`
}

type HiveCISignetArtifactAttestation struct {
	Type         string                  `json:"type"`
	SignerPubkey string                  `json:"signer_pubkey"`
	Subjects     []HiveCIReleaseArtifact `json:"subjects"`
}

type HiveCIReleaseResult struct {
	SchemaVersion       string                          `json:"schema_version"`
	ResultType          string                          `json:"result_type"`
	Status              string                          `json:"status"`
	ReleaseIdentity     string                          `json:"release_identity"`
	Lineage             HiveCIReleaseLineage            `json:"lineage"`
	Execution           HiveCIReleaseExecution          `json:"execution"`
	ImageTag            string                          `json:"image_tag,omitempty"`
	Manifest            HiveCIReleaseArtifact           `json:"manifest"`
	SBOM                HiveCIReleaseArtifact           `json:"sbom"`
	Provenance          HiveCIReleaseArtifact           `json:"provenance"`
	ArtifactAttestation HiveCISignetArtifactAttestation `json:"artifact_attestation"`
}

// HiveCIAcceptedRelease is the validated durable ingest boundary. ImageTag is
// retained only as producer evidence; consumers must use Manifest.Digest.
// ResultEventID is the id of the accepted kind-4903 release attestation.
type HiveCIAcceptedRelease struct {
	Result                   HiveCIReleaseResult  `json:"result"`
	ResultEventID            string               `json:"result_event_id"`
	Attestor                 string               `json:"attestor"`
	Workflow                 string               `json:"workflow"`
	Branch                   string               `json:"branch"`
	PolicyID                 string               `json:"policy_id"`
	Policy                   HiveCIPipelinePolicy `json:"policy"`
	WorkflowRunSignedEvent   string               `json:"workflow_run_signed_event"`
	WorkerAdmissionEvidence  map[string]any       `json:"worker_admission_evidence"`
	RollbackCompatibility    map[string]any       `json:"rollback_compatibility"`
	HealthReadinessContracts map[string]any       `json:"health_readiness_contracts"`
	ContentDigest            string               `json:"content_digest"`
	SignedEvent              string               `json:"signed_event"`
	AcceptedAt               time.Time            `json:"accepted_at"`
}

type HiveCIReleaseCommitResult struct {
	Release HiveCIAcceptedRelease
	Replay  bool
}

// ErrHiveCIReleaseIncomplete is returned by Validate for an accepted release
// that lacks a field the ledger keys or replays on.
var ErrHiveCIReleaseIncomplete = errors.New("complete canonical accepted Hive-CI release is required")

var hiveCIReleaseDigestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// Validate reports whether the accepted release carries everything the
// accepted-release ledger needs: a v1 release identity, sha256 content and
// artifact digests, the attestation it was accepted from, and when.
func (r HiveCIAcceptedRelease) Validate() error {
	if !strings.HasPrefix(r.Result.ReleaseIdentity, HiveCIReleaseIdentityPrefix) ||
		!hiveCIReleaseDigestPattern.MatchString("sha256:"+strings.TrimPrefix(r.Result.ReleaseIdentity, HiveCIReleaseIdentityPrefix)) ||
		!hiveCIReleaseDigestPattern.MatchString(r.ContentDigest) ||
		!hiveCIReleaseDigestPattern.MatchString(r.Result.Manifest.Digest) ||
		!hiveCIReleaseDigestPattern.MatchString(r.Result.SBOM.Digest) ||
		!hiveCIReleaseDigestPattern.MatchString(r.Result.Provenance.Digest) ||
		r.ResultEventID == "" || r.Attestor == "" || r.SignedEvent == "" ||
		r.AcceptedAt.IsZero() {
		return ErrHiveCIReleaseIncomplete
	}
	return nil
}

// HiveCIReleaseConflict is a release attestation that names an accepted
// release identity with different content. It is quarantined beside the
// accepted release and never replaces it.
type HiveCIReleaseConflict struct {
	ReleaseIdentity          string    `json:"release_identity"`
	AcceptedContentDigest    string    `json:"accepted_content_digest"`
	ConflictingContentDigest string    `json:"conflicting_content_digest"`
	ResultEventID            string    `json:"result_event_id"`
	SignedEvent              string    `json:"signed_event"`
	QuarantinedAt            time.Time `json:"quarantined_at"`
}
