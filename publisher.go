package events

import (
	"context"
	"fmt"
	"time"

	"github.com/nats-io/nats.go"
	"go.uber.org/zap"
)

// Publisher publishes events from the outbox to JetStream.
type Publisher struct {
	out          *JetStreamAdapter
	repo         OutboxRepository
	logger       *zap.Logger
	batchSize    int
	pollInterval time.Duration
	onParked     ParkedFunc
}

// PublisherConfig holds configuration for the publisher.
type PublisherConfig struct {
	JetStream    nats.JetStreamContext
	Repository   OutboxRepository
	Logger       *zap.Logger
	BatchSize    int           // Number of events to process per batch
	PollInterval time.Duration // How often to poll for pending events
	// OnParked is told about an event that will not be tried again. Optional.
	OnParked ParkedFunc
}

// DefaultPublisherConfig returns a default configuration.
func DefaultPublisherConfig(js nats.JetStreamContext, repo OutboxRepository, logger *zap.Logger) PublisherConfig {
	return PublisherConfig{
		JetStream:    js,
		Repository:   repo,
		Logger:       logger,
		BatchSize:    100,
		PollInterval: 2 * time.Second,
	}
}

// NewPublisher creates a new outbox publisher.
func NewPublisher(cfg PublisherConfig) *Publisher {
	log := cfg.Logger.Named("outbox-publisher")
	return &Publisher{
		out:          NewJetStreamAdapter(cfg.JetStream, log),
		repo:         cfg.Repository,
		logger:       log,
		batchSize:    cfg.BatchSize,
		pollInterval: cfg.PollInterval,
		onParked:     cfg.OnParked,
	}
}

// Start begins publishing events from the outbox in the background.
// This should be called as a goroutine.
func (p *Publisher) Start(ctx context.Context) error {
	ticker := time.NewTicker(p.pollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			p.logger.Info("outbox publisher stopped")
			return nil
		case <-ticker.C:
			if err := p.processBatch(ctx); err != nil {
				p.logger.Error("failed to process batch", zap.Error(err))
			}
		}
	}
}

// processBatch processes a batch of pending events.
func (p *Publisher) processBatch(ctx context.Context) error {
	records, err := p.repo.GetPendingRecords(ctx, p.batchSize)
	if err != nil {
		return fmt.Errorf("get pending records: %w", err)
	}
	deliver(ctx, p.repo, p.logger, p.onParked, records, p.out.Publish)
	return nil
}
