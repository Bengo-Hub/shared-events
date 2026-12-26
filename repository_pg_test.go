package events

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"go.uber.org/zap"
)

type outboxFixture struct {
	*SQLOutboxRepository
	t  *testing.T
	db *sql.DB
}

// newOutbox needs EVENTS_TEST_POSTGRES_URL (a scratch database). The table is the one of the README.
func newOutbox(t *testing.T) outboxFixture {
	t.Helper()
	dsn := os.Getenv("EVENTS_TEST_POSTGRES_URL")
	if dsn == "" {
		t.Skip("EVENTS_TEST_POSTGRES_URL not set")
	}
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	schema := "ob_" + uuid.NewString()[:8]
	if _, err := admin.Exec("CREATE SCHEMA " + schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.Exec("DROP SCHEMA " + schema + " CASCADE"); admin.Close() })
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	db, err := sql.Open("pgx", dsn+sep+"search_path="+schema)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(`CREATE TABLE outbox_events (
		id uuid PRIMARY KEY, tenant_id uuid NOT NULL, aggregate_type varchar NOT NULL, aggregate_id uuid NOT NULL,
		event_type varchar NOT NULL, payload jsonb NOT NULL, status varchar NOT NULL DEFAULT 'PENDING',
		attempts bigint NOT NULL DEFAULT 0, last_attempt_at timestamptz, published_at timestamptz,
		error_message varchar, created_at timestamptz NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	return outboxFixture{NewSQLOutboxRepository(db), t, db}
}

func (o outboxFixture) add(n int) []uuid.UUID {
	o.t.Helper()
	ids := make([]uuid.UUID, n)
	for i := range ids {
		ev := NewEvent("thing.done", "x", uuid.New(), uuid.New(), map[string]any{"i": i})
		ids[i] = ev.ID
		tx, err := o.BeginTx(context.Background())
		if err != nil {
			o.t.Fatal(err)
		}
		if err := CreateOutboxRecordInTx(context.Background(), tx, o, ev); err != nil {
			o.t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			o.t.Fatal(err)
		}
		o.exec(`UPDATE outbox_events SET created_at = $2 WHERE id = $1`, ev.ID, time.Now().Add(time.Duration(i)*time.Second))
	}
	return ids
}

func (o outboxFixture) exec(q string, args ...any) {
	o.t.Helper()
	if _, err := o.db.Exec(q, args...); err != nil {
		o.t.Fatal(err)
	}
}

func (o outboxFixture) row(id uuid.UUID) (status string, attempts int) {
	o.t.Helper()
	if err := o.db.QueryRow(`SELECT status, attempts FROM outbox_events WHERE id = $1`, id).Scan(&status, &attempts); err != nil {
		o.t.Fatal(err)
	}
	return status, attempts
}

func (o outboxFixture) claim() []*OutboxRecord {
	o.t.Helper()
	recs, err := o.GetPendingRecords(context.Background(), 100)
	if err != nil {
		o.t.Fatal(err)
	}
	return recs
}

func (o outboxFixture) poll(onParked ParkedFunc, publish func(context.Context, *Event) error) {
	o.t.Helper()
	deliver(context.Background(), o, zap.NewNop(), onParked, o.claim(), publish)
}

func TestOutboxSurvivesABrokerOutage(t *testing.T) {
	o := newOutbox(t)
	ids := o.add(5)

	// While the broker is away each poll tries one event and leaves the others untouched.
	tried := 0
	away := func(context.Context, *Event) error { tried++; return nats.ErrTimeout }
	for range 3 {
		o.poll(nil, away)
	}
	if tried != 3 {
		t.Fatalf("%d tries in 3 polls of an outage, want one a poll", tried)
	}
	for i, id := range ids {
		want := 0
		if i < 3 {
			want = 1
		}
		if st, n := o.row(id); st != StatusPending || n != want {
			t.Errorf("event %d: %s after %d attempts, want PENDING after %d", i, st, n, want)
		}
	}

	// It is back: the untried two go at once, the other three when their wait is over.
	var sent []uuid.UUID
	back := func(_ context.Context, e *Event) error { sent = append(sent, e.ID); return nil }
	o.poll(nil, back)
	if len(sent) != 2 {
		t.Fatalf("%d sent at once, want the 2 that never failed", len(sent))
	}
	o.exec(`UPDATE outbox_events SET last_attempt_at = last_attempt_at - interval '7 seconds'`)
	o.poll(nil, back)
	var left int
	if err := o.db.QueryRow(`SELECT count(*) FROM outbox_events`).Scan(&left); err != nil || left != 0 || len(sent) != 5 {
		t.Fatalf("%d sent, %d left (%v), want all 5 delivered once", len(sent), left, err)
	}
}

func TestOutboxWaitsBetweenTries(t *testing.T) {
	o := newOutbox(t)
	id := o.add(1)[0]
	for _, attempts := range []int{1, 2, 6, 10, MaxOutboxAttempts - 1} {
		for _, c := range []struct {
			share float64 // of the wait that has passed
			due   bool
		}{{0.74, false}, {1.26, true}} {
			passed := time.Duration(float64(RetryDelay(attempts)) * c.share)
			o.exec(`UPDATE outbox_events SET status = 'PENDING', attempts = $1, last_attempt_at = $2`, attempts, time.Now().Add(-passed))
			if got := len(o.claim()) == 1; got != c.due {
				t.Errorf("attempt %d, %s passed: due %v, want %v", attempts, passed, got, c.due)
			}
		}
	}
	// A claim whose owner died is taken over, whatever its attempts.
	o.exec(`UPDATE outbox_events SET status = 'PROCESSING', attempts = 40, last_attempt_at = $1`, time.Now().Add(-processingClaimStaleAfter-time.Second))
	if len(o.claim()) != 1 {
		t.Errorf("the stale claim on %s was not taken over", id)
	}
}

func TestOutboxGivesUpTellsAndReplays(t *testing.T) {
	o := newOutbox(t)
	id := o.add(1)[0]
	o.exec(`UPDATE outbox_events SET attempts = $1, last_attempt_at = now() - interval '1 hour'`, MaxOutboxAttempts-2)

	var told []string
	hook := func(_ context.Context, r *OutboxRecord, reason string) { told = append(told, r.EventType+": "+reason) }
	noStream := func(context.Context, *Event) error { return errors.New("no stream") }
	o.poll(hook, noStream)
	if st, _ := o.row(id); st != StatusPending || len(told) != 0 {
		t.Fatalf("one try before the last: %s, told %v", st, told)
	}
	o.exec(`UPDATE outbox_events SET last_attempt_at = now() - interval '1 hour'`)
	o.poll(hook, noStream)
	if st, n := o.row(id); st != StatusFailed || n != MaxOutboxAttempts {
		t.Fatalf("after the last try: %s after %d", st, n)
	}
	if len(told) != 1 || told[0] != "thing.done: no stream" {
		t.Fatalf("told %v, want one message with the reason", told)
	}
	o.exec(`UPDATE outbox_events SET last_attempt_at = now() - interval '9 days'`)
	if len(o.claim()) != 0 {
		t.Fatal("a parked event was tried again by itself")
	}

	if n, err := o.ReplayFailed(context.Background(), id, uuid.New()); err != nil || n != 1 {
		t.Fatalf("replayed %d, %v; want 1", n, err)
	}
	sent := 0
	o.poll(hook, func(context.Context, *Event) error { sent++; return nil })
	if sent != 1 {
		t.Fatal("the replayed event was not sent at once")
	}
	if n, err := o.ReplayFailed(context.Background()); err != nil || n != 0 {
		t.Fatalf("no ids: %d, %v", n, err)
	}
}

func TestOutboxParksABrokenEventAtOnceAndSendsTheRest(t *testing.T) {
	o := newOutbox(t)
	ids := o.add(3)
	o.exec(`UPDATE outbox_events SET payload = '{"invoice_id":"7"}' WHERE id = $1`, ids[0])
	told, sent := 0, 0
	o.poll(func(context.Context, *OutboxRecord, string) { told++ }, func(context.Context, *Event) error { sent++; return nil })
	if st, n := o.row(ids[0]); st != StatusFailed || n != 1 || told != 1 || sent != 2 {
		t.Fatalf("broken event %s after %d, told %d, sent %d; want FAILED at once and the other 2 sent", st, n, told, sent)
	}
}

func TestOutboxRecordsResultsWhenShuttingDown(t *testing.T) {
	o := newOutbox(t)
	o.add(3)
	ctx, stop := context.WithCancel(context.Background())
	deliver(ctx, o, zap.NewNop(), nil, o.claim(), func(context.Context, *Event) error { stop(); return nil })
	rows, err := o.db.Query(`SELECT status FROM outbox_events`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		got = append(got, s)
	}
	if len(got) != 2 || got[0] != StatusPending || got[1] != StatusPending {
		t.Fatalf("left %v, want the sent one gone and the other 2 released", got)
	}
}
