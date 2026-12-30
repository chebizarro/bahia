package service

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/openagentsinc/bahia/internal/domain"
	"github.com/openagentsinc/bahia/internal/repository"
)

type replayEnvRepo struct {
	repository.EnvironmentRepository
	row     *domain.Environment
	updates []domain.Environment
}

func (r *replayEnvRepo) GetByID(context.Context, uuid.UUID) (*domain.Environment, error) {
	if r.row == nil {
		return nil, repository.ErrNotFound
	}
	row := *r.row
	return &row, nil
}

func (r *replayEnvRepo) Update(_ context.Context, env *domain.Environment) error {
	r.updates = append(r.updates, *env)
	return nil
}

type replaySvcRepo struct {
	repository.ServiceRepository
	row     *domain.Service
	updates []domain.Service
}

func (r *replaySvcRepo) GetByID(context.Context, uuid.UUID) (*domain.Service, error) {
	row := *r.row
	return &row, nil
}

func (r *replaySvcRepo) Update(_ context.Context, svc *domain.Service) error {
	r.updates = append(r.updates, *svc)
	return nil
}

type replayedRecord struct {
	Family      string
	Tombstone   bool
	Environment *domain.Environment
	Service     *domain.Service
}

// A daemon replays its own registry records into the index at every start.
// The repository stamps any write that does not advance the revision with the
// current time, so a replayed record must not be written at all.
func TestEnvironmentApplierDoesNotRewriteARowAlreadyAtTheRecordsRevision(t *testing.T) {
	id := uuid.New()
	revision := time.Date(2026, 12, 30, 11, 49, 7, 215979000, time.UTC)
	targeting := domain.EnvironmentTargeting{DefaultUnitKey: "web"}
	record := &domain.Environment{ID: id, Name: "edge", CreatedAt: revision, UpdatedAt: revision}

	for name, stored := range map[string]time.Time{
		"same revision":           revision,
		"row ahead of the record": revision.Add(2 * time.Hour),
	} {
		t.Run(name, func(t *testing.T) {
			repo := &replayEnvRepo{row: &domain.Environment{ID: id, Name: "edge", Targeting: targeting, CreatedAt: revision, UpdatedAt: stored}}
			if err := environmentApplier(repo)(context.Background(), replayedRecord{Family: "environment", Environment: record}); err != nil {
				t.Fatal(err)
			}
			if len(repo.updates) != 0 {
				t.Fatalf("replayed record rewrote the row (revision requested %s)", repo.updates[0].UpdatedAt)
			}
		})
	}

	t.Run("newer record is applied and keeps the row's targeting", func(t *testing.T) {
		repo := &replayEnvRepo{row: &domain.Environment{ID: id, Name: "edge", Targeting: targeting, CreatedAt: revision, UpdatedAt: revision}}
		newer := *record
		newer.Name = "edge-renamed"
		newer.UpdatedAt = revision.Add(time.Minute)
		if err := environmentApplier(repo)(context.Background(), replayedRecord{Family: "environment", Environment: &newer}); err != nil {
			t.Fatal(err)
		}
		if len(repo.updates) != 1 {
			t.Fatalf("newer record caused %d updates, want 1", len(repo.updates))
		}
		got := repo.updates[0]
		if got.Name != "edge-renamed" || !got.UpdatedAt.Equal(newer.UpdatedAt) {
			t.Fatalf("applied %q at %s", got.Name, got.UpdatedAt)
		}
		if got.Targeting.DefaultUnitKey != "web" {
			t.Fatalf("applying a record dropped the row's targeting: %+v", got.Targeting)
		}
	})
}

func TestServiceApplierDoesNotRewriteARowAlreadyAtTheRecordsRevision(t *testing.T) {
	id := uuid.New()
	revision := time.Date(2026, 12, 30, 11, 49, 7, 215979000, time.UTC)
	record := &domain.Service{ID: id, Name: "web", CreatedAt: revision, UpdatedAt: revision}
	repo := &replaySvcRepo{row: &domain.Service{ID: id, Name: "web", CreatedAt: revision, UpdatedAt: revision}}
	if err := serviceApplier(repo)(context.Background(), replayedRecord{Family: "service", Service: record}); err != nil {
		t.Fatal(err)
	}
	if len(repo.updates) != 0 {
		t.Fatal("replayed service record rewrote the row")
	}
	newer := *record
	newer.UpdatedAt = revision.Add(time.Minute)
	if err := serviceApplier(repo)(context.Background(), replayedRecord{Family: "service", Service: &newer}); err != nil {
		t.Fatal(err)
	}
	if len(repo.updates) != 1 {
		t.Fatalf("newer service record caused %d updates, want 1", len(repo.updates))
	}
}

// The adoption index is rebuilt from the same records at every start.
func TestAdoptionIndexRebuildDoesNotRewriteRowsAlreadyAtTheRecordsRevision(t *testing.T) {
	id := uuid.New()
	revision := time.Date(2026, 12, 30, 11, 49, 7, 215979000, time.UTC)
	for name, stored := range map[string]time.Time{"same revision": revision, "row ahead of the record": revision.Add(2 * time.Hour)} {
		t.Run(name, func(t *testing.T) {
			envs := &replayEnvRepo{row: &domain.Environment{ID: id, Name: "edge", UpdatedAt: stored}}
			if err := upsertIndexEnvironment(context.Background(), envs, domain.Environment{ID: id, Name: "edge", UpdatedAt: revision}); err != nil {
				t.Fatal(err)
			}
			svcs := &replaySvcRepo{row: &domain.Service{ID: id, Name: "web", UpdatedAt: stored}}
			if err := upsertIndexService(context.Background(), svcs, domain.Service{ID: id, Name: "web", UpdatedAt: revision}); err != nil {
				t.Fatal(err)
			}
			if len(envs.updates) != 0 || len(svcs.updates) != 0 {
				t.Fatalf("index rebuild rewrote %d environment and %d service rows", len(envs.updates), len(svcs.updates))
			}
		})
	}
	envs := &replayEnvRepo{row: &domain.Environment{ID: id, Name: "edge", UpdatedAt: revision}}
	if err := upsertIndexEnvironment(context.Background(), envs, domain.Environment{ID: id, Name: "edge-2", UpdatedAt: revision.Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if len(envs.updates) != 1 || envs.updates[0].Name != "edge-2" {
		t.Fatalf("a newer record was not indexed: %+v", envs.updates)
	}
}
