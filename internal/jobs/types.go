package jobs

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

const (
	maxPayloadBytes  = 1 << 20
	maxProgressBytes = 64 << 10
	maxMessageRunes  = 2048
)

var (
	// ErrNotFound means the requested durable record does not exist.
	ErrNotFound = errors.New("durable job record not found")
	// ErrLeaseLost means a worker no longer owns a live fencing token.
	ErrLeaseLost = errors.New("job lease is no longer valid")
	// ErrCancellationRequested prevents a worker from publishing success after
	// the user has requested cancellation.
	ErrCancellationRequested = errors.New("job cancellation has been requested")
	// ErrCancellationNotRequested prevents a worker from inventing a cancelled
	// terminal state without a durable cancellation request.
	ErrCancellationNotRequested = errors.New("job cancellation has not been requested")
	// ErrIdempotencyConflict means a key was reused for different immutable input.
	ErrIdempotencyConflict = errors.New("idempotency key was reused with different input")

	identifierPattern = regexp.MustCompile(`^[a-z][a-z0-9._-]{0,99}$`)
	uuidPattern       = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
)

// State is the durable lifecycle state of a job.
type State string

const (
	StateQueued    State = "queued"
	StateWaiting   State = "waiting"
	StateRunning   State = "running"
	StateSucceeded State = "succeeded"
	StateCancelled State = "cancelled"
	StateDead      State = "dead"
)

// OutboxState is the durable delivery state of an outbox event.
type OutboxState string

const (
	OutboxPending   OutboxState = "pending"
	OutboxLeased    OutboxState = "leased"
	OutboxPublished OutboxState = "published"
	OutboxDead      OutboxState = "dead"
)

// Options bounds leases, retry delays, and recovery work per claim.
type Options struct {
	LeaseDuration time.Duration
	RetryBase     time.Duration
	RetryMax      time.Duration
	ReapLimit     int
}

func (options Options) normalized() (Options, error) {
	if options.LeaseDuration == 0 {
		options.LeaseDuration = 30 * time.Second
	}
	if options.RetryBase == 0 {
		options.RetryBase = time.Second
	}
	if options.RetryMax == 0 {
		options.RetryMax = 15 * time.Minute
	}
	if options.ReapLimit == 0 {
		options.ReapLimit = 100
	}
	if options.LeaseDuration < time.Millisecond || options.LeaseDuration > 24*time.Hour {
		return Options{}, fmt.Errorf("lease duration must be between 1ms and 24h")
	}
	if options.RetryBase < time.Millisecond || options.RetryBase > 24*time.Hour {
		return Options{}, fmt.Errorf("retry base must be between 1ms and 24h")
	}
	if options.RetryMax < options.RetryBase || options.RetryMax > 7*24*time.Hour {
		return Options{}, fmt.Errorf("retry maximum must be at least the retry base and no more than 7d")
	}
	if options.ReapLimit < 1 || options.ReapLimit > 1000 {
		return Options{}, fmt.Errorf("reap limit must be between 1 and 1000")
	}
	return options, nil
}

// RetryDelay returns the bounded exponential delay after an attempt. Attempts
// are one-based and the result never exceeds RetryMax.
func (options Options) RetryDelay(attempt int16) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	delay := options.RetryBase
	for current := int16(1); current < attempt; current++ {
		if delay >= options.RetryMax/2 {
			return options.RetryMax
		}
		delay *= 2
	}
	if delay > options.RetryMax {
		return options.RetryMax
	}
	return delay
}

// Job is a durable unit of work. Lease fields are populated only while it is
// running. JSON documents are normalized before persistence.
type Job struct {
	ID                string          `json:"id"`
	Queue             string          `json:"queue"`
	Kind              string          `json:"kind"`
	Payload           json.RawMessage `json:"payload"`
	State             State           `json:"state"`
	Priority          int16           `json:"priority"`
	IdempotencyKey    string          `json:"idempotency_key,omitempty"`
	MaxAttempts       int16           `json:"max_attempts"`
	AttemptCount      int32           `json:"attempt_count"`
	FailureCount      int16           `json:"failure_count"`
	AvailableAt       time.Time       `json:"available_at"`
	LeaseOwner        string          `json:"lease_owner,omitempty"`
	LeaseToken        string          `json:"lease_token,omitempty"`
	LeaseExpiresAt    *time.Time      `json:"lease_expires_at,omitempty"`
	CancelRequestedAt *time.Time      `json:"cancel_requested_at,omitempty"`
	Progress          json.RawMessage `json:"progress"`
	Result            json.RawMessage `json:"result,omitempty"`
	LastErrorCode     string          `json:"last_error_code,omitempty"`
	LastErrorMessage  string          `json:"last_error_message,omitempty"`
	CreatedAt         time.Time       `json:"created_at"`
	UpdatedAt         time.Time       `json:"updated_at"`
	StartedAt         *time.Time      `json:"started_at,omitempty"`
	FinishedAt        *time.Time      `json:"finished_at,omitempty"`
}

// Lease identifies one fenced job attempt.
type Lease struct {
	JobID    string `json:"job_id"`
	WorkerID string `json:"worker_id"`
	Token    string `json:"token"`
}

// CurrentLease returns the fencing identity carried by a running job.
func (job Job) CurrentLease() Lease {
	return Lease{JobID: job.ID, WorkerID: job.LeaseOwner, Token: job.LeaseToken}
}

// EnqueueRequest defines the immutable input used for idempotency comparison.
type EnqueueRequest struct {
	Queue          string
	Kind           string
	Payload        json.RawMessage
	Priority       int16
	IdempotencyKey string
	MaxAttempts    int16
	AvailableAt    time.Time
}

// EnqueueResult distinguishes a new job from an idempotent replay.
type EnqueueResult struct {
	Job     Job  `json:"job"`
	Created bool `json:"created"`
}

// Failure is a classified, already-redacted worker failure. Retryable errors
// use the repository's bounded exponential retry policy.
type Failure struct {
	Code      string
	Message   string
	Retryable bool
}

// Completion carries a result document and zero or more events to append in
// the same transaction as the successful job transition.
type Completion struct {
	Result json.RawMessage
	Events []NewEvent
}

// NewEvent is immutable input for a transactional outbox row.
type NewEvent struct {
	Topic          string
	AggregateType  string
	AggregateID    string
	Payload        json.RawMessage
	IdempotencyKey string
	MaxAttempts    int16
	AvailableAt    time.Time
}

// Event is one transactional outbox record.
type Event struct {
	ID               int64           `json:"id"`
	Topic            string          `json:"topic"`
	AggregateType    string          `json:"aggregate_type"`
	AggregateID      string          `json:"aggregate_id"`
	Payload          json.RawMessage `json:"payload"`
	IdempotencyKey   string          `json:"idempotency_key,omitempty"`
	State            OutboxState     `json:"state"`
	MaxAttempts      int16           `json:"max_attempts"`
	AttemptCount     int16           `json:"attempt_count"`
	AvailableAt      time.Time       `json:"available_at"`
	LeaseOwner       string          `json:"lease_owner,omitempty"`
	LeaseToken       string          `json:"lease_token,omitempty"`
	LeaseExpiresAt   *time.Time      `json:"lease_expires_at,omitempty"`
	LastErrorCode    string          `json:"last_error_code,omitempty"`
	LastErrorMessage string          `json:"last_error_message,omitempty"`
	CreatedAt        time.Time       `json:"created_at"`
	UpdatedAt        time.Time       `json:"updated_at"`
	PublishedAt      *time.Time      `json:"published_at,omitempty"`
	DeadAt           *time.Time      `json:"dead_at,omitempty"`
}

// EventLease identifies one fenced outbox delivery attempt.
type EventLease struct {
	EventID  int64  `json:"event_id"`
	WorkerID string `json:"worker_id"`
	Token    string `json:"token"`
}

// CurrentLease returns the fencing identity carried by a leased event.
func (event Event) CurrentLease() EventLease {
	return EventLease{EventID: event.ID, WorkerID: event.LeaseOwner, Token: event.LeaseToken}
}

func normalizeEnqueue(request EnqueueRequest) (EnqueueRequest, error) {
	if err := validateIdentifier("queue", request.Queue); err != nil {
		return EnqueueRequest{}, err
	}
	if err := validateIdentifier("job kind", request.Kind); err != nil {
		return EnqueueRequest{}, err
	}
	payload, err := normalizeJSONObject(request.Payload, maxPayloadBytes, true)
	if err != nil {
		return EnqueueRequest{}, fmt.Errorf("job payload: %w", err)
	}
	request.Payload = payload
	request.IdempotencyKey = strings.TrimSpace(request.IdempotencyKey)
	if len(request.IdempotencyKey) > 512 {
		return EnqueueRequest{}, fmt.Errorf("idempotency key must not exceed 512 bytes")
	}
	if request.MaxAttempts == 0 {
		request.MaxAttempts = 5
	}
	if request.MaxAttempts < 1 || request.MaxAttempts > 100 {
		return EnqueueRequest{}, fmt.Errorf("max attempts must be between 1 and 100")
	}
	return request, nil
}

func normalizeEvent(event NewEvent) (NewEvent, error) {
	if err := validateIdentifier("event topic", event.Topic); err != nil {
		return NewEvent{}, err
	}
	if err := validateIdentifier("aggregate type", event.AggregateType); err != nil {
		return NewEvent{}, err
	}
	event.AggregateID = strings.TrimSpace(event.AggregateID)
	if event.AggregateID == "" || len(event.AggregateID) > 512 {
		return NewEvent{}, fmt.Errorf("aggregate ID must contain between 1 and 512 bytes")
	}
	payload, err := normalizeJSONObject(event.Payload, maxPayloadBytes, true)
	if err != nil {
		return NewEvent{}, fmt.Errorf("event payload: %w", err)
	}
	event.Payload = payload
	event.IdempotencyKey = strings.TrimSpace(event.IdempotencyKey)
	if len(event.IdempotencyKey) > 512 {
		return NewEvent{}, fmt.Errorf("event idempotency key must not exceed 512 bytes")
	}
	if event.MaxAttempts == 0 {
		event.MaxAttempts = 10
	}
	if event.MaxAttempts < 1 || event.MaxAttempts > 100 {
		return NewEvent{}, fmt.Errorf("event max attempts must be between 1 and 100")
	}
	return event, nil
}

func normalizeFailure(failure Failure) (Failure, error) {
	if err := validateIdentifier("failure code", failure.Code); err != nil {
		return Failure{}, err
	}
	failure.Message = strings.TrimSpace(failure.Message)
	if len([]rune(failure.Message)) > maxMessageRunes {
		return Failure{}, fmt.Errorf("failure message must not exceed %d characters", maxMessageRunes)
	}
	return failure, nil
}

func normalizeProgress(progress json.RawMessage) (json.RawMessage, error) {
	if len(progress) == 0 {
		return nil, nil
	}
	return normalizeJSONObject(progress, maxProgressBytes, false)
}

func normalizeResult(result json.RawMessage) (json.RawMessage, error) {
	if len(result) == 0 {
		return nil, nil
	}
	return normalizeJSON(result, maxPayloadBytes)
}

func validateIdentifier(name, value string) error {
	if !identifierPattern.MatchString(value) {
		return fmt.Errorf("%s must match %s", name, identifierPattern.String())
	}
	return nil
}

func validateWorkerID(workerID string) (string, error) {
	workerID = strings.TrimSpace(workerID)
	if workerID == "" || len(workerID) > 200 {
		return "", fmt.Errorf("worker ID must contain between 1 and 200 bytes")
	}
	return workerID, nil
}

func validUUID(value string) bool {
	return uuidPattern.MatchString(strings.ToLower(value))
}

func normalizeJSONObject(document json.RawMessage, maximum int, useDefault bool) (json.RawMessage, error) {
	if len(document) == 0 && useDefault {
		document = json.RawMessage(`{}`)
	}
	normalized, err := normalizeJSON(document, maximum)
	if err != nil {
		return nil, err
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(normalized, &object); err != nil || object == nil {
		return nil, fmt.Errorf("must be a JSON object")
	}
	return normalized, nil
}

func normalizeJSON(document json.RawMessage, maximum int) (json.RawMessage, error) {
	if len(document) == 0 {
		return nil, fmt.Errorf("must not be empty")
	}
	if len(document) > maximum {
		return nil, fmt.Errorf("must not exceed %d bytes", maximum)
	}
	var value any
	if err := json.Unmarshal(document, &value); err != nil {
		return nil, fmt.Errorf("invalid JSON: %w", err)
	}
	normalized, err := json.Marshal(value)
	if err != nil {
		return nil, fmt.Errorf("normalize JSON: %w", err)
	}
	if len(normalized) > maximum {
		return nil, fmt.Errorf("must not exceed %d bytes", maximum)
	}
	return normalized, nil
}
