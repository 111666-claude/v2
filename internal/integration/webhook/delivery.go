// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"miniflux.app/v2/internal/crypto"
	"miniflux.app/v2/internal/metric"
	"miniflux.app/v2/internal/model"
)

const (
	// DefaultPollInterval is how often the dispatcher scans for due records
	// when no enqueue wakeup is received.
	DefaultPollInterval = 2 * time.Second

	// DefaultBatchSize bounds the number of records fetched per sweep.
	DefaultBatchSize = 10

	// DefaultMaxAttempts is the finite retry budget per event, including the
	// first attempt. After it is exhausted the record reaches the failed
	// terminal state and stops being retried.
	DefaultMaxAttempts = 8

	// DefaultInitialBackoff is the delay before the first retry; subsequent
	// retries double it up to DefaultMaxBackoff.
	DefaultInitialBackoff = 5 * time.Second
	DefaultMaxBackoff     = 5 * time.Minute

	// DefaultHTTPTimeout bounds a single delivery attempt so a stalled
	// receiver cannot pin the dispatcher loop indefinitely.
	DefaultHTTPTimeout = 10 * time.Second

	// maxLastErrorLength keeps the persisted error message bounded.
	maxLastErrorLength = 1024
)

// DeliveryEnqueuer persists a new delivery record. *storage.Storage implements it.
type DeliveryEnqueuer interface {
	CreateWebhookDelivery(delivery *model.WebhookDelivery) error
}

// DeliveryRepository is the persistence boundary used by the dispatcher.
// *storage.Storage implements it.
type DeliveryRepository interface {
	DeliveryEnqueuer
	ListDueWebhookDeliveries(limit int) (model.WebhookDeliveries, error)
	MarkWebhookDeliverySucceeded(id, attempts int64) error
	MarkWebhookDeliveryRetry(id, attempts int64, lastError string, nextAttemptAt time.Time) error
	MarkWebhookDeliveryFailed(id, attempts int64, lastError string) error
}

// DeliverySender performs one HTTP delivery attempt for a persisted record.
type DeliverySender interface {
	Deliver(ctx context.Context, delivery *model.WebhookDelivery) error
}

// Options configures the delivery dispatcher. Zero values are replaced by
// the production defaults in Normalized.
type Options struct {
	PollInterval   time.Duration
	BatchSize      int
	MaxAttempts    int
	InitialBackoff time.Duration
	MaxBackoff     time.Duration
	HTTPTimeout    time.Duration
	Now            func() time.Time
}

// DefaultOptions returns the production retry and polling settings.
func DefaultOptions() Options {
	return Options{
		PollInterval:   DefaultPollInterval,
		BatchSize:      DefaultBatchSize,
		MaxAttempts:    DefaultMaxAttempts,
		InitialBackoff: DefaultInitialBackoff,
		MaxBackoff:     DefaultMaxBackoff,
		HTTPTimeout:    DefaultHTTPTimeout,
	}
}

// Normalized returns a copy with zero values filled by defaults.
func (o Options) Normalized() Options {
	if o.PollInterval <= 0 {
		o.PollInterval = DefaultPollInterval
	}
	if o.BatchSize <= 0 {
		o.BatchSize = DefaultBatchSize
	}
	if o.MaxAttempts <= 0 {
		o.MaxAttempts = DefaultMaxAttempts
	}
	if o.InitialBackoff <= 0 {
		o.InitialBackoff = DefaultInitialBackoff
	}
	if o.MaxBackoff <= 0 {
		o.MaxBackoff = DefaultMaxBackoff
	}
	if o.HTTPTimeout <= 0 {
		o.HTTPTimeout = DefaultHTTPTimeout
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.InitialBackoff > o.MaxBackoff {
		o.MaxBackoff = o.InitialBackoff
	}
	return o
}

// backoffDelay returns the delay before the retry following the given attempt
// number (attempt starts at 1 for the first failed attempt).
func (o Options) backoffDelay(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	shift := attempt - 1
	if shift > 20 {
		shift = 20
	}
	delay := o.InitialBackoff * time.Duration(int64(1)<<shift)
	if delay <= 0 || delay > o.MaxBackoff {
		delay = o.MaxBackoff
	}
	return delay
}

// httpDeliverySender sends the exact persisted payload with the persisted
// event ID and signature material.
type httpDeliverySender struct {
	timeout time.Duration
}

// NewHTTPSender creates the default HTTP delivery sender with the given
// per-attempt timeout.
func NewHTTPSender(timeout time.Duration) DeliverySender {
	if timeout <= 0 {
		timeout = DefaultHTTPTimeout
	}
	return &httpDeliverySender{timeout: timeout}
}

func (s *httpDeliverySender) Deliver(ctx context.Context, delivery *model.WebhookDelivery) error {
	return PostRequestBody(
		ctx,
		delivery.WebhookURL,
		delivery.WebhookSecret,
		delivery.EventType,
		delivery.EventID,
		[]byte(delivery.Payload),
		s.timeout,
	)
}

// Dispatcher scans the persisted delivery table and delivers due records
// with finite exponential-backoff retries. The loop is single-goroutine and
// processes records sequentially; state transitions are committed to the
// database after every attempt, so a process restart simply resumes whatever
// remains pending.
type Dispatcher struct {
	repo   DeliveryRepository
	sender DeliverySender
	opts   Options

	stop      chan struct{}
	stopOnce  sync.Once
	wg        sync.WaitGroup
	runCtx    context.Context
	cancelRun context.CancelFunc
}

// NewDispatcher creates a dispatcher using the default HTTP sender.
func NewDispatcher(repo DeliveryRepository, opts Options) *Dispatcher {
	opts = opts.Normalized()
	runCtx, cancelRun := context.WithCancel(context.Background())
	return &Dispatcher{
		repo:      repo,
		sender:    NewHTTPSender(opts.HTTPTimeout),
		opts:      opts,
		stop:      make(chan struct{}),
		runCtx:    runCtx,
		cancelRun: cancelRun,
	}
}

// NewDispatcherWithSender creates a dispatcher with a custom sender, mainly
// useful for tests.
func NewDispatcherWithSender(repo DeliveryRepository, sender DeliverySender, opts Options) *Dispatcher {
	opts = opts.Normalized()
	if sender == nil {
		sender = NewHTTPSender(opts.HTTPTimeout)
	}
	runCtx, cancelRun := context.WithCancel(context.Background())
	return &Dispatcher{
		repo:      repo,
		sender:    sender,
		opts:      opts,
		stop:      make(chan struct{}),
		runCtx:    runCtx,
		cancelRun: cancelRun,
	}
}

// Start launches the background delivery loop. It performs an initial sweep
// immediately, which is what resumes deliveries left by a previous process.
func (d *Dispatcher) Start() {
	d.wg.Add(1)
	go d.run()
}

// Shutdown stops the loop and waits for the in-progress sweep to finish.
// The run context is canceled so blocked HTTP attempts return promptly.
func (d *Dispatcher) Shutdown() {
	d.stopOnce.Do(func() {
		close(d.stop)
		d.cancelRun()
	})
	d.wg.Wait()
}

func (d *Dispatcher) run() {
	defer d.wg.Done()

	d.ProcessOnce(d.runCtx)

	ticker := time.NewTicker(d.opts.PollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-d.stop:
			return
		case <-ticker.C:
			d.ProcessOnce(d.runCtx)
		}
	}
}

// ProcessOnce runs one sweep: it fetches the due batch and attempts each
// delivery once, persisting the resulting state. It returns the number of
// records handled. Per-record persistence failures are logged and do not
// interrupt the batch, so one failing destination cannot block the others.
func (d *Dispatcher) ProcessOnce(ctx context.Context) int {
	deliveries, err := d.repo.ListDueWebhookDeliveries(d.opts.BatchSize)
	if err != nil {
		slog.Error("Unable to list due webhook deliveries", slog.Any("error", err))
		return 0
	}

	for _, delivery := range deliveries {
		d.deliverOne(ctx, delivery)
	}

	return len(deliveries)
}

func (d *Dispatcher) deliverOne(ctx context.Context, delivery *model.WebhookDelivery) {
	attemptCtx, cancel := context.WithTimeout(ctx, d.opts.HTTPTimeout)
	defer cancel()

	err := d.sender.Deliver(attemptCtx, delivery)
	now := d.opts.Now()
	attempts := int64(delivery.Attempts + 1)

	if err == nil {
		if markErr := d.repo.MarkWebhookDeliverySucceeded(delivery.ID, attempts); markErr != nil {
			slog.Error("Unable to mark webhook delivery as succeeded",
				slog.Int64("delivery_id", delivery.ID),
				slog.String("event_id", delivery.EventID),
				slog.Any("error", markErr),
			)
			return
		}

		metric.WebhookDeliveryAttempts.WithLabelValues(metric.WebhookDeliveryResultSuccess).Inc()
		slog.Info("Webhook event delivered",
			slog.Int64("delivery_id", delivery.ID),
			slog.String("event_id", delivery.EventID),
			slog.String("event_type", delivery.EventType),
			slog.Int64("user_id", delivery.UserID),
			slog.Int64("feed_id", delivery.FeedID),
			slog.Int("attempts", int(attempts)),
		)
		return
	}

	permanent, statusCode := classifyDeliveryError(err)
	lastError := truncateDeliveryError(err.Error())

	if permanent || int(attempts) >= d.opts.MaxAttempts {
		if markErr := d.repo.MarkWebhookDeliveryFailed(delivery.ID, attempts, lastError); markErr != nil {
			slog.Error("Unable to mark webhook delivery as failed",
				slog.Int64("delivery_id", delivery.ID),
				slog.String("event_id", delivery.EventID),
				slog.Any("error", markErr),
			)
			return
		}

		metric.WebhookDeliveryAttempts.WithLabelValues(metric.WebhookDeliveryResultFailed).Inc()
		slog.Error("Webhook delivery reached its final failed state",
			slog.Int64("delivery_id", delivery.ID),
			slog.String("event_id", delivery.EventID),
			slog.String("event_type", delivery.EventType),
			slog.Int64("feed_id", delivery.FeedID),
			slog.Int("attempts", int(attempts)),
			slog.Int("status_code", statusCode),
			slog.Bool("permanent_error", permanent),
			slog.Any("error", err),
		)
		return
	}

	nextAttemptAt := now.Add(d.opts.backoffDelay(int(attempts)))
	if markErr := d.repo.MarkWebhookDeliveryRetry(delivery.ID, attempts, lastError, nextAttemptAt); markErr != nil {
		slog.Error("Unable to schedule webhook delivery retry",
			slog.Int64("delivery_id", delivery.ID),
			slog.String("event_id", delivery.EventID),
			slog.Any("error", markErr),
		)
		return
	}

	metric.WebhookDeliveryAttempts.WithLabelValues(metric.WebhookDeliveryResultRetry).Inc()
	slog.Warn("Webhook delivery attempt failed; retry scheduled",
		slog.Int64("delivery_id", delivery.ID),
		slog.String("event_id", delivery.EventID),
		slog.String("event_type", delivery.EventType),
		slog.Int64("feed_id", delivery.FeedID),
		slog.Int("attempt", int(attempts)),
		slog.Int("max_attempts", d.opts.MaxAttempts),
		slog.Int("status_code", statusCode),
		slog.Duration("retry_delay", nextAttemptAt.Sub(now)),
		slog.Any("error", err),
	)
}

// classifyDeliveryError tells whether a failed attempt should not be retried.
// HTTP 4xx responses other than 408 and 429 indicate a permanent problem
// (wrong URL, rejected credentials, malformed request); transport errors,
// timeouts, 408, 429 and 5xx are transient.
func classifyDeliveryError(err error) (permanent bool, statusCode int) {
	var statusErr *HTTPStatusError
	if errors.As(err, &statusErr) {
		return isPermanentHTTPStatus(statusErr.StatusCode), statusErr.StatusCode
	}
	return false, 0
}

func isPermanentHTTPStatus(statusCode int) bool {
	return statusCode >= http.StatusBadRequest &&
		statusCode < http.StatusInternalServerError &&
		statusCode != http.StatusRequestTimeout &&
		statusCode != http.StatusTooManyRequests
}

func truncateDeliveryError(message string) string {
	if len(message) <= maxLastErrorLength {
		return message
	}
	return message[:maxLastErrorLength]
}

// EnqueueNewEntries builds the compatible new-entries event body, assigns the
// stable event ID and persists a pending delivery record. The returned event
// ID must be sent as X-Miniflux-Event-ID on every attempt of this event.
func EnqueueNewEntries(repo DeliveryEnqueuer, feed *model.Feed, entries model.Entries, webhookURL, webhookSecret string) (string, error) {
	if webhookURL == "" {
		return "", errors.New(`webhook: missing webhook URL`)
	}
	if len(entries) == 0 {
		return "", nil
	}

	requestBody, err := json.Marshal(NewNewEntriesEvent(feed, entries))
	if err != nil {
		return "", fmt.Errorf("webhook: unable to encode request body: %v", err)
	}

	eventID := crypto.GenerateUUID()
	delivery := &model.WebhookDelivery{
		EventID:       eventID,
		UserID:        feed.UserID,
		FeedID:        feed.ID,
		EventType:     NewEntriesEventType,
		WebhookURL:    webhookURL,
		WebhookSecret: webhookSecret,
		Payload:       string(requestBody),
		Status:        model.WebhookDeliveryStatusPending,
		NextAttemptAt: time.Now(),
	}

	if err := repo.CreateWebhookDelivery(delivery); err != nil {
		return "", err
	}

	return eventID, nil
}
