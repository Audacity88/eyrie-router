package approvals

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
)

// Creating one separate table is an atomic, idempotent migration. Existing
// approvals keep their original schema and cannot acquire a consumer on replay.
const consumerSchema = `CREATE TABLE IF NOT EXISTS approval_consumers (
	approval_id TEXT PRIMARY KEY REFERENCES approvals(id),
	consumer_ref TEXT NOT NULL CHECK (length(consumer_ref) > 0)
);`

// ConsumeFor consumes an approval for one durable state change. Repeating the
// same binding and consumerRef returns the original consumption. Callers must
// derive consumerRef from the exact state change, never an untrusted request.
// A replay remains valid after expiry because it grants no new consumption.
// Consume retains its single-use semantics, including for these approvals.
func (s *Store) ConsumeFor(ctx context.Context, id string, b Binding, consumerRef string) (Request, error) {
	if consumerRef == "" || len(consumerRef) > 1024 {
		return Request{}, errors.New("approvals: consumer reference must contain 1..1024 bytes")
	}
	return s.consume(ctx, id, b, consumerRef)
}

func consumedFor(ctx context.Context, tx *sql.Tx, r Request, consumerRef string) (Request, error) {
	if r.ConsumerRef != consumerRef {
		return Request{}, ErrAlreadyConsumed
	}
	var err error
	r.NativeDecision, err = approvedNativeDecision(ctx, tx, r.ID)
	return r, err
}

func loadConsumer(ctx context.Context, q execQuerier, r Request) (Request, error) {
	if r.State != Consumed {
		return r, nil
	}
	err := q.QueryRowContext(ctx, `SELECT consumer_ref FROM approval_consumers WHERE approval_id = ?`, r.ID).Scan(&r.ConsumerRef)
	if errors.Is(err, sql.ErrNoRows) {
		return r, nil // Legacy Consume records have no replay identity.
	}
	return r, err
}

func approvedNativeDecision(ctx context.Context, tx *sql.Tx, id string) (string, error) {
	var decision, raw string
	err := tx.QueryRowContext(ctx, `SELECT decision, options FROM approval_native WHERE id = ?`, id).Scan(&decision, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var options []string
	if json.Unmarshal([]byte(raw), &options) != nil {
		return "", ErrMalformed
	}
	for _, option := range options {
		if option == decision && (decision == "approve" || decision == "approve_session") {
			return decision, nil
		}
	}
	return "", ErrNotApproved
}
