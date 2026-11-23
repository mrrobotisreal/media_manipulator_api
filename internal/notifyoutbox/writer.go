package notifyoutbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Querier is the Exec subset of pgx.Tx and *pgxpool.Pool, so a row can be
// written inside the caller's transaction or on its own.
type Querier interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
}

// insertSQL writes one row; the dispatcher columns take their defaults
// (attempts 0, next_attempt_at now(), delivered_at NULL). ON CONFLICT DO
// NOTHING makes a name-based id (a fact with no stored transition, e.g. a
// scheduled plan change) idempotent; random ids never collide.
const insertSQL = `INSERT INTO mm_notify_outbox (id, type, occurred_at, test_mode, payload)
VALUES ($1::uuid, $2, $3, $4, $5::jsonb)
ON CONFLICT (id) DO NOTHING`

// ErrNoDB is returned by a PoolWriter without a pool.
var ErrNoDB = errors.New("notifyoutbox: no database")

// Prepare fills a missing id (uuid.New) and occurred_at (now, UTC), validates
// the type and marshals the payload. It is exported so in-memory fakes apply
// exactly the same rules as Insert.
func Prepare(ev Event) (Event, []byte, error) {
	if !IsType(ev.Type) {
		return ev, nil, fmt.Errorf("notifyoutbox: unknown type %q", ev.Type)
	}
	if ev.ID == "" {
		ev.ID = uuid.New().String()
	} else if _, err := uuid.Parse(ev.ID); err != nil {
		return ev, nil, fmt.Errorf("notifyoutbox: id is not a uuid")
	}
	if ev.OccurredAt.IsZero() {
		ev.OccurredAt = time.Now()
	}
	ev.OccurredAt = ev.OccurredAt.UTC()
	payload := ev.Payload
	if payload == nil {
		payload = struct{}{}
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return ev, nil, fmt.Errorf("notifyoutbox: marshal payload: %w", err)
	}
	return ev, raw, nil
}

// Insert writes one row through q (a pgx.Tx to join the caller's
// transaction). A failure is counted in mm_notify_outbox_write_failures_total
// and returned; what it means for the caller is the caller's decision
// (billing fails its transaction, sign-up and contact carry on).
func Insert(ctx context.Context, q Querier, ev Event) error {
	ev, raw, err := Prepare(ev)
	if err == nil {
		if q == nil {
			err = ErrNoDB
		} else {
			_, err = q.Exec(ctx, insertSQL, ev.ID, ev.Type, ev.OccurredAt, ev.TestMode, string(raw))
		}
	}
	if err != nil {
		RecordWriteFailure(ev.Type)
		return err
	}
	return nil
}

// PoolWriter writes rows on their own (no surrounding transaction): the
// contact form, which has no business row to join.
type PoolWriter struct {
	Pool *pgxpool.Pool
	// Timeout bounds one insert (default 3 s).
	Timeout time.Duration
}

// Insert writes ev on the pool.
func (w PoolWriter) Insert(ctx context.Context, ev Event) error {
	if w.Pool == nil {
		RecordWriteFailure(ev.Type)
		return ErrNoDB
	}
	timeout := w.Timeout
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return Insert(ctx, w.Pool, ev)
}

// tableExistsSQL is the boot probe for the migration (to_regclass is NULL
// when the relation does not exist).
const tableExistsSQL = `SELECT to_regclass('public.mm_notify_outbox') IS NOT NULL`

// TableExists probes for mm_notify_outbox. A probe error reads as "exists"
// (the binding same-transaction behaviour stays on); only a definite "no"
// returns false.
func TableExists(ctx context.Context, pool *pgxpool.Pool) bool {
	if pool == nil {
		return true
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var ok bool
	if err := pool.QueryRow(ctx, tableExistsSQL).Scan(&ok); err != nil {
		return true
	}
	return ok
}
