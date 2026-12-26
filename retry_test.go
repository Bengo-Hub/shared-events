package events

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"go.uber.org/zap"
)

func TestRetryDelayDoublesToACapAndAddsUpToADay(t *testing.T) {
	for attempts, want := range map[int]time.Duration{
		0: 0, 1: 5 * time.Second, 2: 10 * time.Second, 5: 80 * time.Second,
		9: 1280 * time.Second, 10: retryCap, 21: retryCap, 1000: retryCap,
	} {
		if got := RetryDelay(attempts); got != want {
			t.Errorf("RetryDelay(%d) = %s, want %s", attempts, got, want)
		}
	}
	var total time.Duration
	for a := 1; a < MaxOutboxAttempts; a++ {
		total += RetryDelay(a)
	}
	if total < 23*time.Hour || total > 25*time.Hour {
		t.Fatalf("an event is given up after %s, want about a day", total)
	}
}

func TestDecodeRecordRefusesWhatNobodyWouldReceive(t *testing.T) {
	good := NewEvent("invoice.paid", "treasury", uuid.New(), uuid.New(), map[string]any{"n": 1})
	payload, err := good.ToJSON()
	if err != nil {
		t.Fatal(err)
	}
	if ev, err := decodeRecord(&OutboxRecord{Payload: payload}); err != nil || ev.Subject() != "treasury.invoice.paid" {
		t.Fatalf("a whole event: %v, %v", ev, err)
	}
	spaced := NewEvent("invoice paid", "treasury", uuid.New(), uuid.New(), nil)
	spacedPayload, _ := spaced.ToJSON()
	for name, p := range map[string][]byte{
		"not JSON":           []byte(`{`),
		"a bare payload":     []byte(`{"invoice_id":"x","amount":5}`),
		"a space in subject": spacedPayload,
	} {
		if _, err := decodeRecord(&OutboxRecord{Payload: p}); !permanent(err) {
			t.Errorf("%s: %v, want a permanent error", name, err)
		}
	}
}

func TestAdaptersFailWithoutAConnection(t *testing.T) {
	ev := NewEvent("a.b", "x", uuid.New(), uuid.New(), nil)
	for name, p := range map[string]EventPublisher{
		"core": NewNATSAdapter(nil, zap.NewNop()), "jetstream": NewJetStreamAdapter(nil, zap.NewNop()),
	} {
		if err := p.Publish(context.Background(), ev); !brokerAway(err) {
			t.Errorf("%s: %v; a nil error here deletes the event unsent", name, err)
		}
	}
}

type sentEvents []*Event

func (s *sentEvents) Publish(_ context.Context, e *Event) error { *s = append(*s, e); return nil }

func TestParkedAlertIsOneMessageAnHour(t *testing.T) {
	var sent sentEvents
	for range 2 { // two replicas
		tell := ParkedAlert("treasury", &sent, zap.NewNop())
		tell(context.Background(), &OutboxRecord{ID: uuid.New(), EventType: "invoice.paid", CreatedAt: time.Now()}, "no stream")
	}
	if sent[0].Subject() != "treasury.outbox.parked" || sent[0].Payload["event_type"] != "invoice.paid" || sent[0].Payload["reason"] != "no stream" {
		t.Fatalf("alert = %s %v", sent[0].Subject(), sent[0].Payload)
	}
	// The hour may turn between the two calls, so compare only when it did not.
	if sent[0].Timestamp.Truncate(time.Hour).Equal(sent[1].Timestamp.Truncate(time.Hour)) && sent[0].ID != sent[1].ID {
		t.Fatal("two alerts of one hour have different ids, so both are delivered")
	}
}

// memRepo is a repository that only knows MarkAsFailed, as a service's own one may.
type memRepo struct {
	OutboxRepository
	failed, published []uuid.UUID
}

func (m *memRepo) MarkAsFailed(_ context.Context, id uuid.UUID, _ string, _ time.Time) error {
	m.failed = append(m.failed, id)
	return nil
}

func (m *memRepo) MarkAsPublished(_ context.Context, id uuid.UUID, _ time.Time) error {
	m.published = append(m.published, id)
	return nil
}

func TestDeliverWorksWithARepositoryThatOnlyMarks(t *testing.T) {
	var records []*OutboxRecord
	for range 3 {
		ev := NewEvent("a.b", "x", uuid.New(), uuid.New(), nil)
		payload, _ := ev.ToJSON()
		records = append(records, &OutboxRecord{ID: ev.ID, EventType: ev.EventType, Payload: payload})
	}
	repo := &memRepo{}
	deliver(context.Background(), repo, zap.NewNop(), nil, records, func(_ context.Context, e *Event) error {
		if e.ID == records[1].ID {
			return errors.New("no stream for this subject")
		}
		return nil
	})
	if len(repo.published) != 2 || len(repo.failed) != 1 || repo.failed[0] != records[1].ID {
		t.Fatalf("published %d, failed %v: one event's own failure must not hold the others", len(repo.published), repo.failed)
	}
}

// TestARealOutageIsRecognised stops a JetStream server under a live client.
func TestARealOutageIsRecognised(t *testing.T) {
	srv, err := server.NewServer(&server.Options{Host: "127.0.0.1", Port: -1, NoLog: true, NoSigs: true, JetStream: true, StoreDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	go srv.Start()
	t.Cleanup(func() { srv.Shutdown(); srv.WaitForShutdown() })
	if !srv.ReadyForConnections(10 * time.Second) {
		t.Fatal("nats server not ready")
	}
	nc, err := nats.Connect(srv.ClientURL(), nats.MaxReconnects(-1))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	// Longer than the client's own retries for a subject without a stream (twice, 250ms apart).
	js, err := nc.JetStream(nats.MaxWait(3 * time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := js.AddStream(&nats.StreamConfig{Name: "x", Subjects: []string{"x.>"}}); err != nil {
		t.Fatal(err)
	}
	out := NewJetStreamAdapter(js, zap.NewNop())
	if err := out.Publish(context.Background(), NewEvent("a.b", "x", uuid.New(), uuid.New(), nil)); err != nil {
		t.Fatal(err)
	}
	// A subject without a stream is this event's problem, not the broker's.
	if err := out.Publish(context.Background(), NewEvent("a.b", "nostream", uuid.New(), uuid.New(), nil)); err == nil || brokerAway(err) || permanent(err) {
		t.Fatalf("no stream: %v, want an error to try again for that event only", err)
	}
	srv.Shutdown()
	srv.WaitForShutdown()
	if err := out.Publish(context.Background(), NewEvent("a.b", "x", uuid.New(), uuid.New(), nil)); !brokerAway(err) {
		t.Fatalf("server stopped: %v, want it seen as the broker being away", err)
	}
}
