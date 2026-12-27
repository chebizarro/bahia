package reconcile

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"fiatjaf.com/nostr"
	cascadia "git.sharegap.net/cascadia/cascadia-go"
	"git.sharegap.net/cascadia/cascadia-go/worker"
	"git.sharegap.net/cascadia/cascadia-go/worker/drivers/maintenance"
	"github.com/openagentsinc/bahia/internal/controlplane"
	"go.uber.org/zap"
)

type hygieneWireRelay struct {
	events []nostr.Event
}

func (r *hygieneWireRelay) Publish(_ context.Context, event nostr.Event) (int, error) {
	r.events = append(r.events, event)
	return 1, nil
}

type hygieneWorkerPublisher struct{ relay *hygieneWireRelay }

func (p hygieneWorkerPublisher) Publish(ctx context.Context, event nostr.Event) error {
	_, err := p.relay.Publish(ctx, event)
	return err
}

func TestMaintenanceExchangeDoesNotPublishPaths(t *testing.T) {
	ctx := context.Background()
	service, err := controlplane.NewPrivateKeySigner(nostr.Generate().Hex())
	if err != nil {
		t.Fatal(err)
	}
	host, err := controlplane.NewPrivateKeySigner(nostr.Generate().Hex())
	if err != nil {
		t.Fatal(err)
	}
	serviceKey, err := service.GetPublicKey(ctx)
	if err != nil {
		t.Fatal(err)
	}
	hostKey, err := host.GetPublicKey(ctx)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	path := filepath.Join(root, "private-observation.tmp")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	driver, err := maintenance.New(maintenance.Policy{ScanRoots: []string{root}, ProtectedPaths: []string{filepath.Join(root, "protected")}, QuarantineDir: t.TempDir(), CruftGlobs: []string{"*.tmp"}})
	if err != nil {
		t.Fatal(err)
	}
	relay := &hygieneWireRelay{}
	runtime, err := worker.NewRuntime(worker.RuntimeConfig{
		Driver: driver, Authorizer: worker.NewControllerAllowlist(serviceKey.Hex()),
		Signer: host, Publisher: hygieneWorkerPublisher{relay},
	})
	if err != nil {
		t.Fatal(err)
	}
	source, err := NewContextVMHygieneObservationSource(serviceKey.Hex(), zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	transport := controlplane.NewEncryptedRequestTransport(nil, controlplane.NewEncryptedResponder(relay, service, zap.NewNop()), nil, zap.NewNop())
	var result cascadia.CascadiaMaintenanceScanResultV1Payload
	transport.RegisterContextVMResponseHandler(func(ctx context.Context, response controlplane.ContextVMResponseEnvelope) {
		source.AcknowledgeMaintenanceResponse(ctx, response)
		if err := json.Unmarshal(response.Result, &result); err != nil {
			t.Fatal(err)
		}
	})
	publisher := controlplane.NewMaintenanceCommandPublisher(relay, service, source)
	// Put the path in the RPC ID too: status/audit must not echo caller IDs.
	receipt, err := publisher.PublishScan(ctx, controlplane.MaintenanceCommand{WorkerPubKey: hostKey.Hex(), Paths: []string{path}, IdempotencyKey: path})
	if err != nil {
		t.Fatal(err)
	}
	if len(relay.events) != 1 || relay.events[0].Kind != cascadia.NIP59_GIFT_WRAP {
		t.Fatal("command did not publish exactly one gift wrap")
	}
	if resp, err := runtime.HandleGiftWrap(ctx, &relay.events[0]); err != nil || resp.Error != nil {
		t.Fatal("worker did not execute the wrapped scan")
	}
	counts := map[nostr.Kind]int{}
	for _, event := range relay.events {
		counts[event.Kind]++
		switch event.Kind {
		case cascadia.CAS_INTENT:
			t.Fatal("relay received a plaintext ContextVM event")
		case cascadia.CAS_AUDIT, worker.CASStatus30315, cascadia.NIP59_GIFT_WRAP:
			if strings.Contains(event.String(), root) {
				t.Fatalf("kind %d leaked a filesystem path", event.Kind)
			}
		}
		if event.Kind == cascadia.NIP59_GIFT_WRAP && event.Tags.ContainsAny("p", []string{serviceKey.Hex()}) {
			transport.HandleContextVMEvent(ctx, &event)
		}
	}
	if counts[cascadia.NIP59_GIFT_WRAP] != 2 || counts[cascadia.CAS_AUDIT] != 1 || counts[worker.CASStatus30315] != 1 || len(relay.events) != 4 {
		t.Fatalf("unexpected wire event counts or response loop: %v, total=%d", counts, len(relay.events))
	}
	observation, err := source.Latest(ctx, receipt.WorkerPubKey)
	if err != nil || observation != nil || len(source.pending) != 0 {
		t.Fatal("response did not retire the correlation without creating an observation")
	}
	if err := result.Validate(); err != nil || len(result.Candidates) != 1 || result.Candidates[0].Path != path {
		t.Fatal("authenticated response did not deliver the canonical scan candidate")
	}
}
