package notifyoutbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Dispatcher defaults (API_OUTBOX §2).
const (
	DefaultInterval = 5 * time.Second
	DefaultBatch    = 20
	DefaultTimeout  = 5 * time.Second
	// EventsPath is appended to NOTIFY_ANALYTICS_URL.
	EventsPath = "/v1/monitor/events"
	// KeyHeader carries NOTIFY_MONITOR_KEY.
	KeyHeader = "X-MM-Monitor-Key"
	// UserAgent identifies the dispatcher to the receiver.
	UserAgent = "media-manipulator-api/notify-outbox"
	// logEvery throttles delivery-failure logs (no log spam while the
	// receiver is absent).
	logEvery = 10 * time.Minute
)

// ErrNoKey: the dispatcher never sends without NOTIFY_MONITOR_KEY (fail closed).
var ErrNoKey = errors.New("notifyoutbox: NOTIFY_MONITOR_KEY is not set")

// Row is one claimed, undelivered outbox row.
type Row struct {
	ID         string
	Type       string
	OccurredAt time.Time
	TestMode   bool
	Payload    json.RawMessage
	Attempts   int
}

// ClaimTx is one dispatcher pass's transaction: the claimed rows stay locked
// (FOR UPDATE SKIP LOCKED) until Commit or Rollback.
type ClaimTx interface {
	Due(ctx context.Context, limit int) ([]Row, error)
	MarkDelivered(ctx context.Context, ids []string) error
	MarkRetry(ctx context.Context, id string, delay time.Duration, lastErr string) error
	Commit(ctx context.Context) error
	Rollback(ctx context.Context) error
}

// Store opens claim transactions. PgStore is the Postgres one.
type Store interface {
	Begin(ctx context.Context) (ClaimTx, error)
}

// Claim and state SQL. Due rows only, oldest schedule first; SKIP LOCKED so
// two API processes (or an overlapping pass) never deliver the same row twice
// concurrently. The receiver dedupes on id regardless (at-least-once).
const (
	claimSQL = `SELECT id::text, type, occurred_at, test_mode, payload, attempts
FROM mm_notify_outbox
WHERE delivered_at IS NULL AND next_attempt_at <= now()
ORDER BY next_attempt_at, created_at
LIMIT $1
FOR UPDATE SKIP LOCKED`
	markDeliveredSQL = `UPDATE mm_notify_outbox SET delivered_at = now(), last_error = NULL WHERE id = ANY($1::uuid[])`
	markRetrySQL     = `UPDATE mm_notify_outbox
SET attempts = attempts + 1, next_attempt_at = now() + make_interval(secs => $2), last_error = $3
WHERE id = $1::uuid`
	// BacklogSQL feeds mm_notify_outbox_pending / _oldest_seconds (AA09 collector).
	BacklogSQL = `SELECT count(*), COALESCE(GREATEST(EXTRACT(EPOCH FROM (now() - min(created_at))), 0), 0)::float8
FROM mm_notify_outbox WHERE delivered_at IS NULL`
)

// PgStore is the Postgres Store.
type PgStore struct{ Pool *pgxpool.Pool }

// Begin starts a claim transaction.
func (s PgStore) Begin(ctx context.Context) (ClaimTx, error) {
	if s.Pool == nil {
		return nil, ErrNoDB
	}
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return pgClaimTx{tx}, nil
}

type pgClaimTx struct{ tx pgx.Tx }

func (t pgClaimTx) Due(ctx context.Context, limit int) ([]Row, error) {
	rows, err := t.tx.Query(ctx, claimSQL, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Row
	for rows.Next() {
		var r Row
		var payload []byte
		if err := rows.Scan(&r.ID, &r.Type, &r.OccurredAt, &r.TestMode, &payload, &r.Attempts); err != nil {
			return nil, err
		}
		r.Payload = json.RawMessage(payload)
		out = append(out, r)
	}
	return out, rows.Err()
}

func (t pgClaimTx) MarkDelivered(ctx context.Context, ids []string) error {
	_, err := t.tx.Exec(ctx, markDeliveredSQL, ids)
	return err
}

func (t pgClaimTx) MarkRetry(ctx context.Context, id string, delay time.Duration, lastErr string) error {
	_, err := t.tx.Exec(ctx, markRetrySQL, id, delay.Seconds(), lastErr)
	return err
}

func (t pgClaimTx) Commit(ctx context.Context) error   { return t.tx.Commit(ctx) }
func (t pgClaimTx) Rollback(ctx context.Context) error { return t.tx.Rollback(ctx) }

// Backlog reads the undelivered count and the age of the oldest undelivered
// row (database clock).
func Backlog(ctx context.Context, pool *pgxpool.Pool) (pending int64, oldestSeconds float64, err error) {
	if pool == nil {
		return 0, 0, ErrNoDB
	}
	err = pool.QueryRow(ctx, BacklogSQL).Scan(&pending, &oldestSeconds)
	return pending, oldestSeconds, err
}

// wireEvent is one element of the POST body (the AA17 contract).
type wireEvent struct {
	ID         string          `json:"id"`
	Type       string          `json:"type"`
	OccurredAt string          `json:"occurred_at"`
	TestMode   bool            `json:"test_mode"`
	Payload    json.RawMessage `json:"payload"`
}

// Body builds the request body {"events":[{id,type,occurred_at,test_mode,payload}]}.
func Body(rows []Row) ([]byte, error) {
	evs := make([]wireEvent, 0, len(rows))
	for _, r := range rows {
		p := r.Payload
		if len(p) == 0 {
			p = json.RawMessage(`{}`)
		}
		evs = append(evs, wireEvent{ID: r.ID, Type: r.Type, OccurredAt: r.OccurredAt.UTC().Format(time.RFC3339Nano),
			TestMode: r.TestMode, Payload: p})
	}
	return json.Marshal(struct {
		Events []wireEvent `json:"events"`
	}{evs})
}

// Dispatcher delivers due rows at-least-once.
type Dispatcher struct {
	Store Store
	// URL is the full endpoint ({NOTIFY_ANALYTICS_URL}/v1/monitor/events).
	URL string
	// Key is NOTIFY_MONITOR_KEY, a secret: sent only in KeyHeader, never logged.
	Key      string
	Client   *http.Client
	Metrics  Metrics
	Log      *slog.Logger
	Interval time.Duration
	Batch    int

	mu         sync.Mutex
	lastLog    time.Time
	suppressed int
	now        func() time.Time
}

// New builds a dispatcher. It refuses an empty key (ErrNoKey): with the flag
// on and no key the dispatcher does not start and rows keep accumulating.
func New(store Store, baseURL, key string, m Metrics, log *slog.Logger) (*Dispatcher, error) {
	if strings.TrimSpace(key) == "" {
		return nil, ErrNoKey
	}
	if store == nil {
		return nil, ErrNoDB
	}
	if log == nil {
		log = slog.Default()
	}
	return &Dispatcher{
		Store:    store,
		URL:      strings.TrimRight(strings.TrimSpace(baseURL), "/") + EventsPath,
		Key:      key,
		Client:   &http.Client{Timeout: DefaultTimeout},
		Metrics:  m,
		Log:      log,
		Interval: DefaultInterval,
		Batch:    DefaultBatch,
	}, nil
}

func (d *Dispatcher) clock() time.Time {
	if d.now != nil {
		return d.now()
	}
	return time.Now()
}

// Run passes immediately, then every Interval until ctx ends.
func (d *Dispatcher) Run(ctx context.Context) {
	interval := d.Interval
	if interval <= 0 {
		interval = DefaultInterval
	}
	if d.Metrics != nil {
		d.Metrics.SetWorkerInterval(WorkerLabel, interval)
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		_ = d.Pass(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// deliveryError is a failed POST, reduced to a class.
type deliveryError struct {
	class  string // http_<status> | timeout | network
	status int
}

func (e *deliveryError) Error() string { return "notify outbox delivery failed: " + e.class }

// rejected reports a refusal: a 4xx other than 408 and 429 (those two, 5xx,
// timeouts and network errors are the receiver's or the path's trouble, not
// the content's). Nil-safe.
func (e *deliveryError) rejected() bool {
	return e != nil && e.status >= 400 && e.status < 500 &&
		e.status != http.StatusRequestTimeout && e.status != http.StatusTooManyRequests
}

// Pass claims up to Batch due rows in one transaction, POSTs them, and marks
// them delivered (2xx) or schedules each for a retry. A refusal (4xx other
// than 408/429) of a batch of more than one row is resolved row by row in the
// same pass (isolate), so one rejected event never holds the others back;
// 5xx, 408, 429, timeouts and network errors retry the whole batch. It
// returns nil when the pass completed without a failure (an empty pass
// counts) and stamps the worker heartbeat; a database or delivery failure
// (a refused row included) returns the error and no heartbeat. Rows are
// never deleted here.
func (d *Dispatcher) Pass(ctx context.Context) error {
	if strings.TrimSpace(d.Key) == "" {
		return ErrNoKey
	}
	batch := d.Batch
	if batch <= 0 {
		batch = DefaultBatch
	}
	tx, err := d.Store.Begin(ctx)
	if err != nil {
		d.logFailure("could not open the claim transaction", "db")
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Due(ctx, batch)
	if err != nil {
		d.logFailure("could not claim due rows", "db")
		return err
	}
	if len(rows) == 0 {
		if err := tx.Commit(ctx); err != nil {
			return err
		}
		d.succeeded()
		return nil
	}
	sendErr := d.send(ctx, rows)
	if sendErr == nil {
		ids := make([]string, len(rows))
		for i, r := range rows {
			ids[i] = r.ID
		}
		if err := tx.MarkDelivered(ctx, ids); err != nil {
			d.logFailure("delivered but could not mark rows (they will be re-sent; the receiver dedupes)", "db")
			return err
		}
		if err := tx.Commit(ctx); err != nil {
			return err
		}
		if d.Metrics != nil {
			d.Metrics.NotifyOutboxDelivered(OutcomeDelivered, len(rows))
		}
		d.succeeded()
		return nil
	}
	var de *deliveryError
	class := "network"
	if errors.As(sendErr, &de) {
		class = de.class
	}
	// One event the receiver rejects must not hold the rest of its batch
	// back: on a refusal resend the rows one at a time (isolate).
	if len(rows) > 1 && de.rejected() {
		return d.isolate(ctx, tx, rows)
	}
	for _, r := range rows {
		if err := tx.MarkRetry(ctx, r.ID, Backoff(r.Attempts+1), class); err != nil {
			d.logFailure("could not schedule a retry", "db")
			return err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	if d.Metrics != nil {
		d.Metrics.NotifyOutboxDelivered(OutcomeRetry, len(rows))
	}
	// A 4xx other than 408/429 is still retried (the receiver may be mid-
	// deploy) but logged at ERROR: it usually means a wrong key or contract.
	if de.rejected() {
		d.logAt(slog.LevelError, "monitor refused the batch; rows will be retried", class, len(rows))
	} else {
		d.logAt(slog.LevelWarn, "monitor unreachable; rows will be retried", class, len(rows))
	}
	return sendErr
}

// isolate handles a batch of more than one row the receiver refused with a
// 4xx other than 408/429: in the same claim transaction (the rows stay
// locked) it resends the rows one at a time, so only the rows the receiver
// rejects on their own back off and every other row is marked delivered.
// At-least-once is kept (a row is marked delivered only after a 2xx for a
// request that carried it) and nothing is dropped (a rejected row is retried
// on the normal backoff, for ever). If a single send fails with anything but
// a refusal (5xx, 408, 429, timeout, network), that row and every row not yet
// resent back off together, exactly like a whole-batch failure.
func (d *Dispatcher) isolate(ctx context.Context, tx ClaimTx, rows []Row) error {
	var delivered []string
	var firstErr error
	retried, rejected := 0, 0
	transport, rejectClass := "", ""
	for i := range rows {
		err := d.send(ctx, rows[i:i+1])
		if err == nil {
			delivered = append(delivered, rows[i].ID)
			continue
		}
		if firstErr == nil {
			firstErr = err
		}
		var de *deliveryError
		class := "network"
		if errors.As(err, &de) {
			class = de.class
		}
		retry := rows[i : i+1]
		if de.rejected() {
			rejected++
			if rejectClass == "" {
				rejectClass = class
			}
		} else {
			retry, transport = rows[i:], class
		}
		for _, r := range retry {
			if err := tx.MarkRetry(ctx, r.ID, Backoff(r.Attempts+1), class); err != nil {
				d.logFailure("could not schedule a retry", "db")
				return err
			}
		}
		retried += len(retry)
		if transport != "" {
			break
		}
	}
	if len(delivered) > 0 {
		if err := tx.MarkDelivered(ctx, delivered); err != nil {
			d.logFailure("delivered but could not mark rows (they will be re-sent; the receiver dedupes)", "db")
			return err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	if d.Metrics != nil {
		if len(delivered) > 0 {
			d.Metrics.NotifyOutboxDelivered(OutcomeDelivered, len(delivered))
		}
		if retried > 0 {
			d.Metrics.NotifyOutboxDelivered(OutcomeRetry, retried)
		}
	}
	switch {
	case rejected > 0:
		d.logAt(slog.LevelError, fmt.Sprintf("monitor refused %d of %d events sent one at a time; the others were delivered or retried as usual", rejected, len(rows)), rejectClass, retried)
	case transport != "":
		d.logAt(slog.LevelWarn, "monitor unreachable while resending a refused batch; rows will be retried", transport, retried)
	}
	if firstErr != nil {
		return firstErr
	}
	d.succeeded()
	return nil
}

func (d *Dispatcher) succeeded() {
	if d.Metrics != nil {
		d.Metrics.WorkerSucceeded(WorkerLabel)
	}
}

func (d *Dispatcher) send(ctx context.Context, rows []Row) error {
	body, err := Body(rows)
	if err != nil {
		return &deliveryError{class: "encode"}
	}
	client := d.Client
	if client == nil {
		client = &http.Client{Timeout: DefaultTimeout}
	}
	reqCtx, cancel := context.WithTimeout(ctx, DefaultTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, d.URL, bytes.NewReader(body))
	if err != nil {
		return &deliveryError{class: "network"}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", UserAgent)
	req.Header.Set(KeyHeader, d.Key)
	resp, err := client.Do(req)
	if err != nil {
		var ne net.Error
		if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()) {
			return &deliveryError{class: "timeout"}
		}
		return &deliveryError{class: "network"}
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	return &deliveryError{class: fmt.Sprintf("http_%d", resp.StatusCode), status: resp.StatusCode}
}

func (d *Dispatcher) logFailure(msg, class string) { d.logAt(slog.LevelWarn, msg, class, 0) }

// logAt logs at most once per logEvery, carrying how many were suppressed.
// Never the key, the URL's credentials, or a payload.
func (d *Dispatcher) logAt(level slog.Level, msg, class string, rows int) {
	d.mu.Lock()
	now := d.clock()
	if !d.lastLog.IsZero() && now.Sub(d.lastLog) < logEvery {
		d.suppressed++
		d.mu.Unlock()
		return
	}
	suppressed := d.suppressed
	d.lastLog, d.suppressed = now, 0
	d.mu.Unlock()
	log := d.Log
	if log == nil {
		log = slog.Default()
	}
	log.Log(context.Background(), level, "notify outbox: "+msg, "class", class, "rows", rows, "suppressed", suppressed)
}
