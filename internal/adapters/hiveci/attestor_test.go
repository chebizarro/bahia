package hiveci

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"fiatjaf.com/nostr"
	"go.uber.org/zap"

	"github.com/openagentsinc/bahia/internal/domain"
)

type keyAttestationSigner struct{ key nostr.SecretKey }

func (s keyAttestationSigner) GetPublicKey(context.Context) (string, error) {
	return s.key.Public().Hex(), nil
}

func (s keyAttestationSigner) Sign(_ context.Context, event *nostr.Event) error {
	return event.Sign(s.key)
}

func newFixtureAttestor(f *releaseFixture, key nostr.SecretKey) *ReleaseAttestor {
	return NewReleaseAttestor(f.evidence, f.ingestor, keyAttestationSigner{key: key})
}

// From the signed run, the signed result and the three documents in the
// registry alone, the attestor writes the release the fixture describes, and
// the release verifier records it.
func TestAttestorAttestsAResultWithCompleteEvidence(t *testing.T) {
	f := newReleaseFixture(t)
	event, err := newFixtureAttestor(f, f.attestor).Attest(context.Background(), f.workerResult.ID.Hex())
	if err != nil {
		t.Fatal(err)
	}
	if event.PubKey != f.attestor.Public() || !event.VerifySignature() {
		t.Fatalf("attestation is not signed by the attestor: %s", event.PubKey.Hex())
	}
	commit, err := f.ingestor.Ingest(context.Background(), event)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(commit.Release.Result, f.result) {
		t.Fatalf("attested release differs from the chain:\n got %+v\nwant %+v", commit.Release.Result, f.result)
	}
	again, err := newFixtureAttestor(f, f.attestor).Attest(context.Background(), f.workerResult.ID.Hex())
	if err != nil || again.ID != event.ID {
		t.Fatalf("attesting the same result again gave another event: %v", err)
	}
}

func TestAttestorLeavesAnOrdinaryBuildAlone(t *testing.T) {
	for _, missing := range []string{"sbom_digest", "provenance_digest"} {
		t.Run(missing, func(t *testing.T) {
			f := newReleaseFixture(t)
			replaceReleaseTag(t, f.workerResult, missing, "", f.worker)
			if _, err := newFixtureAttestor(f, f.attestor).Attest(context.Background(), f.workerResult.ID.Hex()); !errors.Is(err, ErrNoReleaseEvidence) {
				t.Fatalf("error = %v, want ErrNoReleaseEvidence", err)
			}
		})
	}
}

func TestAttestorSignsNothingTheVerifierRefuses(t *testing.T) {
	for _, tc := range []struct {
		name  string
		spoil func(*testing.T, *releaseFixture) *ReleaseAttestor
		want  error
	}{
		{name: "failed tests", want: ErrInvalidRelease, spoil: func(t *testing.T, f *releaseFixture) *ReleaseAttestor {
			replaceReleaseTag(t, f.workerResult, "tests_failed", "1", f.worker)
			return newFixtureAttestor(f, f.attestor)
		}},
		{name: "test count that is not a number", want: ErrInvalidRelease, spoil: func(t *testing.T, f *releaseFixture) *ReleaseAttestor {
			replaceReleaseTag(t, f.workerResult, "tests_total", "many", f.worker)
			return newFixtureAttestor(f, f.attestor)
		}},
		{name: "result signed by a key the run does not name", want: ErrReleaseWorkerNotAdmitted, spoil: func(t *testing.T, f *releaseFixture) *ReleaseAttestor {
			mustSignReleaseEvent(t, f.workerResult, nostr.Generate())
			return newFixtureAttestor(f, f.attestor)
		}},
		{name: "SBOM missing from the registry", want: ErrReleaseArtifactUnavailable, spoil: func(_ *testing.T, f *releaseFixture) *ReleaseAttestor {
			f.evidence.unavailable = f.result.SBOM.Digest
			return newFixtureAttestor(f, f.attestor)
		}},
		{name: "attestor key that is not trusted", want: ErrUntrustedReleaseAttestor, spoil: func(_ *testing.T, f *releaseFixture) *ReleaseAttestor {
			return newFixtureAttestor(f, nostr.Generate())
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReleaseFixture(t)
			event, err := tc.spoil(t, f).Attest(context.Background(), f.workerResult.ID.Hex())
			if !errors.Is(err, tc.want) || event != nil {
				t.Fatalf("event = %v, error = %v, want %v", event, err, tc.want)
			}
		})
	}
}

type publishedAttestations struct{ events []nostr.Event }

func (p *publishedAttestations) Publish(_ context.Context, event nostr.Event) (int, error) {
	p.events = append(p.events, event)
	return 1, nil
}

// A build result with complete evidence becomes an accepted release without
// anything else asking for it; seeing the result again records nothing new.
func TestSubscriberAttestsAndRecordsAReleaseResult(t *testing.T) {
	f := newReleaseFixture(t)
	published := &publishedAttestations{}
	accepted := 0
	subscriber := &Subscriber{logger: zap.NewNop(), releases: f.ingestor, evidence: openTestStore(t),
		onRelease: func(_ context.Context, commit domain.HiveCIReleaseCommitResult) {
			accepted++
			if commit.Release.Result.Manifest.Digest != f.result.Manifest.Digest {
				t.Fatalf("accepted another image: %+v", commit.Release.Result.Manifest)
			}
		}}
	subscriber.SetReleaseAttestor(newFixtureAttestor(f, f.attestor), published)

	subscriber.attestRelease(context.Background(), f.workerResult.ID.Hex())
	subscriber.attestRelease(context.Background(), f.workerResult.ID.Hex())
	if len(published.events) != 2 || published.events[0].ID != published.events[1].ID {
		t.Fatalf("published %d attestations, want the same one twice", len(published.events))
	}
	if accepted != 2 || f.store.commits != 1 {
		t.Fatalf("decisions=%d durable commits=%d, want two decisions and one commit", accepted, f.store.commits)
	}
}

func TestSubscriberPublishesNothingForAnOrdinaryBuild(t *testing.T) {
	f := newReleaseFixture(t)
	replaceReleaseTag(t, f.workerResult, "sbom_digest", "", f.worker)
	published := &publishedAttestations{}
	subscriber := &Subscriber{logger: zap.NewNop(), releases: f.ingestor, evidence: openTestStore(t)}
	subscriber.SetReleaseAttestor(newFixtureAttestor(f, f.attestor), published)
	subscriber.attestRelease(context.Background(), f.workerResult.ID.Hex())
	if len(published.events) != 0 || f.store.commits != 0 {
		t.Fatalf("published=%d commits=%d, want nothing", len(published.events), f.store.commits)
	}
}
