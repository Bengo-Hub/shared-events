package events

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"go.uber.org/zap"
)

const (
	// retryBase and retryCap shape the wait between two tries of one event: 5s, 10s, 20s and so on, up
	// to 30 minutes.
	retryBase = 5 * time.Second
	retryCap  = 30 * time.Minute
)

// RetryDelay is how long an event waits after its attempts-th failed try. The repository spreads it by a
// quarter either way, so events that failed together are not all tried again together.
func RetryDelay(attempts int) time.Duration {
	if attempts <= 0 {
		return 0
	}
	if attempts > 20 { // far past the cap; keeps the shift small
		return retryCap
	}
	return min(retryCap, retryBase<<(attempts-1))
}

// ParkedFunc is told about an event that will not be tried again: raise an alert, then send it with
// SQLOutboxRepository.ReplayFailed once the cause is fixed. It must not publish through the same outbox.
type ParkedFunc func(ctx context.Context, record *OutboxRecord, reason string)

// EventOutboxParked is what ParkedAlert publishes, on the subject <service>.outbox.parked.
const EventOutboxParked = "outbox.parked"

// ParkedAlert returns a ParkedFunc that tells the platform's people through out, straight to the broker
// and not through the outbox. All alerts of one service in one hour share an event id, so a hundred parked
// events on two replicas reach the reader as one message. It names the first event.
func ParkedAlert(service string, out EventPublisher, log *zap.Logger) ParkedFunc {
	return func(ctx context.Context, record *OutboxRecord, reason string) {
		hour := time.Now().UTC().Truncate(time.Hour)
		alert := NewEvent(EventOutboxParked, service, record.ID, record.TenantID, map[string]any{
			"service": service, "event_id": record.ID.String(), "event_type": record.EventType,
			"reason": reason, "created_at": record.CreatedAt.UTC().Format(time.RFC3339),
			"notification": map[string]any{"target": "platform_admin"},
		})
		alert.ID = uuid.NewSHA1(uuid.NameSpaceURL, []byte(service+"/"+EventOutboxParked+"/"+hour.Format(time.RFC3339)))
		if err := out.Publish(ctx, alert); err != nil {
			log.Error("nobody was told about a parked event", zap.String("event_id", record.ID.String()), zap.Error(err))
		}
	}
}

// ErrBadEvent is returned for an event no try can deliver.
var ErrBadEvent = errors.New("event can never be delivered")

// failer is a repository that can say whether a failure parked the event, and park one at once.
// SQLOutboxRepository is one. Any other repository is asked to MarkAsFailed.
type failer interface {
	Fail(ctx context.Context, id uuid.UUID, reason string, at time.Time, permanent bool) (parked bool, err error)
}

// releaser is a repository that can hand claimed events back untried.
type releaser interface {
	Release(ctx context.Context, ids []uuid.UUID) error
}

// decodeRecord rebuilds the event of an outbox row. A row that holds only the event's payload, and not
// the event, has no type: it used to be published as "." and reached nobody.
func decodeRecord(record *OutboxRecord) (*Event, error) {
	event, err := FromJSON(record.Payload)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid event payload: %v", ErrBadEvent, err)
	}
	if event.AggregateType == "" || event.EventType == "" {
		return nil, fmt.Errorf("%w: the row holds no event envelope (use CreateOutboxRecordInTx)", ErrBadEvent)
	}
	if strings.ContainsAny(event.Subject(), " \t\r\n*>") {
		return nil, fmt.Errorf("%w: %q is not a subject", ErrBadEvent, event.Subject())
	}
	return event, nil
}

// permanent reports a failure that trying again cannot fix.
func permanent(err error) bool {
	return errors.Is(err, ErrBadEvent) || errors.Is(err, nats.ErrBadSubject) || errors.Is(err, nats.ErrMaxPayload)
}

// brokerAway reports a failure of the connection and not of the event, so the next event would fail the
// same way.
func brokerAway(err error) bool {
	for _, e := range []error{nats.ErrDisconnected, nats.ErrConnectionClosed, nats.ErrConnectionReconnecting,
		nats.ErrNoServers, nats.ErrTimeout, context.DeadlineExceeded} {
		if errors.Is(err, e) {
			return true
		}
	}
	return false
}

// deliver sends a claimed batch through publish and records each result. When the broker is away the
// batch stops there and the rest goes back untried: each would only wait for the same timeout, and the
// claim would run out meanwhile. The same happens when the service is shutting down. Results are still
// recorded then, because an event that went out and was not marked would go out again.
func deliver(ctx context.Context, repo OutboxRepository, log *zap.Logger, onParked ParkedFunc, records []*OutboxRecord,
	publish func(context.Context, *Event) error) {
	stopping := ctx
	ctx = context.WithoutCancel(ctx)
	for i, record := range records {
		if stopping.Err() != nil {
			release(ctx, repo, log, records[i:])
			return
		}
		event, err := decodeRecord(record)
		if err == nil {
			err = publish(ctx, event)
		}
		if err == nil {
			if merr := repo.MarkAsPublished(ctx, record.ID, time.Now().UTC()); merr != nil {
				log.Error("failed to mark event as published", zap.String("event_id", record.ID.String()), zap.Error(merr))
			}
			continue
		}
		recordFailure(ctx, repo, log, onParked, record, err)
		if rest := records[i+1:]; brokerAway(err) && len(rest) > 0 {
			release(ctx, repo, log, rest)
			return
		}
	}
}

func recordFailure(ctx context.Context, repo OutboxRepository, log *zap.Logger, onParked ParkedFunc, record *OutboxRecord, cause error) {
	log = log.With(zap.String("event_id", record.ID.String()), zap.String("event_type", record.EventType),
		zap.Int("attempt", record.Attempts+1), zap.NamedError("cause", cause))
	parked := false
	var err error
	if f, ok := repo.(failer); ok {
		parked, err = f.Fail(ctx, record.ID, cause.Error(), time.Now().UTC(), permanent(cause))
	} else {
		err = repo.MarkAsFailed(ctx, record.ID, cause.Error(), time.Now().UTC())
	}
	switch {
	case err != nil:
		log.Error("event not published, and its failure was not recorded", zap.Error(err))
	case parked:
		log.Error("event parked as FAILED: it is not tried again until it is replayed")
		if onParked != nil {
			onParked(ctx, record, cause.Error())
		}
	default:
		log.Warn("event not published, will be tried again")
	}
}

func release(ctx context.Context, repo OutboxRepository, log *zap.Logger, records []*OutboxRecord) {
	r, ok := repo.(releaser)
	if !ok {
		return // the claim runs out by itself
	}
	ids := make([]uuid.UUID, len(records))
	for i, rec := range records {
		ids[i] = rec.ID
	}
	if err := r.Release(ctx, ids); err != nil {
		log.Warn("untried events not released; their claim runs out by itself", zap.Int("count", len(ids)), zap.Error(err))
	}
}
