# Shared Events Library

**Repository:** `github.com/Bengo-Hub/shared-events`

Standardized event publishing library for Codevertex microservices, implementing the transactional outbox pattern for reliable event delivery.

## Features

- ✅ **Transactional Outbox Pattern** - Guaranteed event delivery with database transactions
- ✅ **NATS JetStream Integration** - Reliable event publishing
- ✅ **Background Publisher Worker** - Automatic event processing
- ✅ **Event Versioning** - Schema version support
- ✅ **Retry Logic** - Growing waits with jitter for about a day (v0.14.0+)
- ✅ **Dead Letter Handling** - Parked events raise a hook and can be replayed (v0.14.0+)
- ✅ **Multi-replica safe** - outbox rows are claimed with `FOR UPDATE SKIP LOCKED` (v0.6.2+) and every JetStream publish carries `Nats-Msg-Id` (v0.7.0+) so a republish is dropped by the server
- ✅ **Cross-pod fan-out** - `Broadcaster` relays WebSocket/SSE hub messages and cache invalidations to every replica (v0.7.0+)

## Installation

```bash
go get github.com/Bengo-Hub/shared-events@v0.7.0
```

## Usage

### 1. Define Outbox Table

Each service needs an `outbox_events` table. If using Ent, add to your schema:

```go
// internal/ent/schema/outboxevent.go
package schema

import (
	"time"
	"entgo.io/ent"
	"entgo.io/ent/schema/field"
	"github.com/google/uuid"
)

type OutboxEvent struct {
	ent.Schema
}

func (OutboxEvent) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).Default(uuid.New).Immutable(),
		field.UUID("tenant_id", uuid.UUID{}),
		field.String("aggregate_type").NotEmpty(),
		field.UUID("aggregate_id", uuid.UUID{}),
		field.String("event_type").NotEmpty(),
		field.JSON("payload", map[string]any{}),
		field.String("status").Default("PENDING"),
		field.Int("attempts").Default(0),
		field.Time("last_attempt_at").Optional(),
		field.Time("published_at").Optional(),
		field.String("error_message").Optional(),
		field.Time("created_at").Default(time.Now).Immutable(),
	}
}
```

### 2. Implement OutboxRepository

Either use the provided `SQLOutboxRepository` or implement your own:

```go
import (
	"github.com/Bengo-Hub/shared-events"
	"database/sql"
)

// Using SQL repository
outboxRepo := events.NewSQLOutboxRepository(db)

// Or implement custom repository
type CustomOutboxRepository struct {
	entClient *ent.Client
}

func (r *CustomOutboxRepository) CreateOutboxRecord(ctx context.Context, tx *sql.Tx, record *events.OutboxRecord) error {
	// Implementation using Ent or your ORM
}
```

### 3. Publish Events with Outbox

```go
import (
	"context"
	"database/sql"
	events "github.com/Bengo-Hub/shared-events"
	"github.com/google/uuid"
)

// In your domain service method
func (s *SubscriptionService) CreateSubscription(ctx context.Context, tenantID uuid.UUID, planID uuid.UUID) (*Subscription, error) {
	// Begin transaction
	tx, err := outboxRepo.BeginTx(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	// Perform domain operation
	subscription, err := s.repo.Create(ctx, tx, &Subscription{
		TenantID: tenantID,
		PlanID:   planID,
		Status:   "active",
	})
	if err != nil {
		return nil, err
	}

	// Create event
	event := events.NewEvent(
		"subscription.created",
		"subscription",
		subscription.ID,
		tenantID,
		map[string]interface{}{
			"subscription_id": subscription.ID,
			"plan_id":         planID,
			"tenant_id":       tenantID,
			"status":          subscription.Status,
		},
	)

	// Store event in outbox (same transaction)
	if err := events.PublishWithOutbox(ctx, tx, outboxRepo, event); err != nil {
		return nil, err
	}

	// Commit transaction
	if err := tx.Commit(); err != nil {
		return nil, err
	}

	return subscription, nil
}
```

### 4. Start Background Publisher

```go
import (
	"context"
	"github.com/Bengo-Hub/shared-events"
	"github.com/nats-io/nats.go"
	"go.uber.org/zap"
)

// In app initialization
func (a *App) StartOutboxPublisher(ctx context.Context) error {
	// Create NATS JetStream context
	js, err := natsConn.JetStream()
	if err != nil {
		return err
	}

	// Create publisher
	cfg := events.DefaultPublisherConfig(js, outboxRepo, logger)
	publisher := events.NewPublisher(cfg)

	// Start in background
	go func() {
		if err := publisher.Start(ctx); err != nil {
			logger.Error("outbox publisher failed", zap.Error(err))
		}
	}()

	return nil
}
```

## Event Structure

Events follow a standard structure:

```json
{
  "id": "uuid",
  "event_type": "subscription.created",
  "aggregate_type": "subscription",
  "aggregate_id": "uuid",
  "tenant_id": "uuid",
  "payload": {
    "subscription_id": "uuid",
    "plan_id": "uuid",
    "status": "active"
  },
  "metadata": {
    "source": "subscription-service",
    "correlation_id": "uuid"
  },
  "timestamp": "2024-12-05T10:30:00Z",
  "version": "1.0"
}
```

## NATS Subject Format

Events are published to NATS subjects following the pattern:
```
{aggregate_type}.{event_type}
```

Example:
- `subscription.created`
- `subscription.upgraded`
- `order.placed`
- `invoice.paid`

### Deduplication header

`EventHeaders(event)` builds the headers for every JetStream publish. It sets `Nats-Msg-Id` to
the event ID, so if a pod dies after publishing but before marking the outbox row published,
the replica that reclaims the row republishes into the stream's duplicate window and JetStream
drops the copy. Consumers still need idempotency (`IdempotencyStore`) for redeliveries.

### Idempotency ledger retention

`IdempotencyStore` keeps one `processed_events` row per consumed event. Call
`Prune(ctx, events.DefaultProcessedRetention, 0)` once a day (v0.8.0): it deletes claims older than
30 days in batches of 5000, using the `processed_at` index `EnsureSchema` creates. Without it the
table grows with every event ever consumed; a redelivery storm in August 2026 left 4.8M rows (about
1 GB) in subscriptions-api.

## Cross-pod fan-out (Broadcaster)

Hubs keep their clients in memory, so a broadcast raised on one pod must be relayed to the
others. `Broadcaster` does that over core NATS with a plain (non-queue) subscription, so every
pod receives every message. Subjects are `_rt.<namespace>.<topic>.<tenant>.<scope>`; the `_rt.`
prefix sits outside every `{service}.>` stream, so nothing is persisted.

```go
b := events.NewBroadcaster(log, natsConn, "pos")
_ = b.Subscribe("notif", func(m events.BroadcastMessage) {
    hub.sendLocal(m.TenantID, m.Scope, m.Data) // deliver to this pod's sockets only
})
// Anywhere on any pod:
_ = b.Publish("notif", tenantID.String(), "user:"+userID.String(), payload)
```

- `Publish` delivers to this pod's handlers first, then relays; each pod ignores its own echo,
  so no replica delivers twice.
- Delivery is best effort (a reconnecting pod misses messages). Keep a client resync path.
- Never use `QueueSubscribe` for fan-out: a queue group gives each message to one pod only.
- A nil connection turns it into a local bus (tests, local dev).

### FanoutHub (v0.7.1)

The shared registry for every WebSocket/SSE hub. A hub subscribes each connection
(`Subscribe(tenant, scopes...)`), runs its own socket write loop over `sub.C`, and publishes with
`Publish(tenant, scope, data)`: scope `""` reaches the whole tenant, `"user:<id>"` /
`"outlet:<id>"` / `"task:<id>"` only subscribers holding that scope, on every replica, never
across tenants. Full buffers drop (counted in `sub.Dropped`). `WildcardScope` (`"*"`) subscribers get
every scoped message of their tenant (v0.7.2).

`Pump(ctx, Socket, sub, hello, reply)` (v0.7.3) is the one socket write loop: hello frame,
hub messages, 5s write deadline, 25s ping, client-frame replies. `Socket` is three functions, so
any WebSocket library adapts in a few lines and this module stays dependency-free.

## Configuration

Customize publisher behavior:

```go
cfg := events.PublisherConfig{
	JetStream:    js,
	Repository:   outboxRepo,
	Logger:       logger,
	BatchSize:    100,             // Events per batch
	PollInterval: 2 * time.Second, // Poll frequency
	// Told about an event that will not be tried again
	OnParked: events.ParkedAlert("treasury", events.NewJetStreamAdapter(js, logger), logger),
}
publisher := events.NewPublisher(cfg)
```

## Retries, parking and replay (v0.14.0+)

- A failed event waits 5s, 10s, 20s and so on up to 30 minutes, spread by a quarter either way. After
  56 tries, about 24 hours, it is parked as FAILED. No new column is needed: the wait comes from
  `attempts` and `last_attempt_at`.
- When the broker itself is away, a poll tries one event and hands the rest back untried.
- An event nobody could receive (not JSON, no event envelope, not a valid subject) is parked at once.
  Always write the outbox through `CreateOutboxRecordInTx`, which stores the whole event.
- `OnParked` runs once for each parked event. `ParkedAlert("treasury", adapter, log)` publishes
  `treasury.outbox.parked` straight to the broker, one message an hour for a service, which
  notifications-api emails to the platform's people.
- `SQLOutboxRepository.ReplayFailed(ctx, ids...)` sends parked events again once the cause is fixed.
- `NATSAdapter` and `JetStreamAdapter` return an error without a connection. Before v0.14.0 they
  reported success, and the poller then deleted the event unsent.

Upgrading: `PublisherConfig` lost `MaxRetries`, `RetryDelay` and `MaxAttempts`. No service set them, and
only the first of the three limits ever applied.

## Best Practices

1. **Always use transactions** - Store events in the same transaction as domain operations
2. **Idempotent consumers** - Design event handlers to be idempotent
3. **Event versioning** - Use version field for schema evolution
4. **Monitor failed events** - Alert on events that exceed max attempts
5. **Batch processing** - Adjust batch size based on event volume

## Testing

```go
// Mock repository for testing
type MockOutboxRepository struct {
	records []*events.OutboxRecord
}

func (m *MockOutboxRepository) CreateOutboxRecord(ctx context.Context, tx *sql.Tx, record *events.OutboxRecord) error {
	m.records = append(m.records, record)
	return nil
}

// ... implement other methods
```

## Migration from Direct Publishing

If you're currently publishing directly to NATS:

1. Add `outbox_events` table
2. Replace direct `js.Publish()` calls with `PublishWithOutbox()`
3. Start background publisher worker
4. Deploy and monitor

Events will now be reliably delivered even if NATS is temporarily unavailable.


## Low-balance alerts (`balancealert`, v0.11.0+)

One contract for every kind of credit: tenant wallets in subscriptions-api (AI credits, eTIMS API tokens, SMS, WhatsApp and any service added to its credit registry) and the platform owner's provider balances in marketflow-ai (fal, Higgsfield, ElevenLabs). Each raises `billing.balance.low` (aggregate `billing`, event type `balance.low`), and notifications-api has one consumer for it.

- `Crossed(before, after, lowMark)` is the check for a spend path; `LevelOf(remaining, lowMark)` is the check for a poller.
- `LowMark(total, ratio)` is the mark (default ratio 0.20).
- `Alert.DedupeKey()` is the "once" key: scope, owner, resource, level, period and an optional epoch.
- `Notify(ctx, claim, ttl, alert, publish)` claims the key, then publishes. The caller supplies the claim (Redis `ClaimOnce`, or a ledger marker inside the spend's own transaction) and the publish (a JetStream publish or an outbox insert).

The stream that owns `billing.>` is subscriptions-api's `subscription` stream.

## Tenant merge (`tenantmerge.go`, v0.13.0+)

The contract between auth-api and each service when one business is merged into another as one more of its outlets. auth sends `auth.tenant.merge.requested` on its `auth` stream. Each service named in the request's steps moves what the source holds and answers on `<service>.tenant.merge.completed` or `<service>.tenant.merge.failed`.

- `ParseTenantMergeRequest(data)` reads the request from its envelope and refuses one without a merge id, without both tenants, or into the same tenant.
- `req.StepFor(service)` is the service's step (`History` is the owner's choice to move past activity too). A retry names only the step being retried, so a service that isn't asked does nothing.
- `TenantMergeAnswer(service, req, TenantMergeCompleted|TenantMergeFailed, extra)` builds the answer event. Write it through the outbox in the same transaction as the move. auth reads `rows` from a completed answer and `reason` from a failed one.

Design: auth-api `docs/superpowers/specs/2026-12-19-tenant-merge-design.md`.
