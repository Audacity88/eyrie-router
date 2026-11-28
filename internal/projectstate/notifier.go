package projectstate

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"
)

// StateWakePayload contains no project text. SummarySHA256 hashes the JSON
// array of summaries in change-sequence order, preserving summary boundaries.
type StateWakePayload struct {
	Type          string   `json:"type"`
	ProjectID     string   `json:"project_id"`
	Version       uint64   `json:"version"`
	Sections      []string `json:"sections"`
	AgentID       string   `json:"agent_id"`
	SummarySHA256 string   `json:"summary_sha256"`
	MessageID     string   `json:"message_id"`
}

// WakeSender sends one attempt. The bridge adapter reuses Waker's transport.
// Implementations must respect cancellation and return within ten seconds.
type WakeSender interface {
	SendStateWake(context.Context, string, StateWakePayload) error
}

type NotifyOptions struct {
	PollInterval time.Duration
	BatchWindow  time.Duration
	RetryDelays  []time.Duration
}
type Notifier struct {
	store  *Store
	sender WakeSender
	opts   NotifyOptions
}

func NewNotifier(store *Store, sender WakeSender, opts NotifyOptions) *Notifier {
	if opts.PollInterval <= 0 {
		opts.PollInterval = 200 * time.Millisecond
	}
	if opts.BatchWindow <= 0 {
		opts.BatchWindow = 60 * time.Second
	}
	if len(opts.RetryDelays) != 3 {
		opts.RetryDelays = []time.Duration{2 * time.Second, 10 * time.Second, 30 * time.Second}
	} else {
		opts.RetryDelays = append([]time.Duration(nil), opts.RetryDelays...)
	}
	return &Notifier{store: store, sender: sender, opts: opts}
}

// Run keeps scheduling independent of network latency. A slow subscriber must
// not delay another subscriber's leading edge. Every claim is committed before
// its goroutine starts, and every request has a ten-second deadline.
func (n *Notifier) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	defer wg.Wait()
	ticker := time.NewTicker(n.opts.PollInterval)
	defer ticker.Stop()
	for {
		if err := n.store.prepareNotifications(ctx, n.opts.BatchWindow); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if !IsTransient(err) {
				cancel()
				return err
			}
		} else {
			for {
				delivery, err := n.store.claimNotification(ctx)
				if err != nil {
					if ctx.Err() != nil {
						return ctx.Err()
					}
					if IsTransient(err) {
						break
					}
					cancel()
					return err
				}
				if delivery == nil {
					break
				}
				wg.Add(1)
				go func(d *claimedNotification) { defer wg.Done(); _ = n.send(ctx, d) }(delivery)
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// Step processes one attempt, useful to deterministic local tests and probes.
func (n *Notifier) Step(ctx context.Context) error {
	if err := n.store.prepareNotifications(ctx, n.opts.BatchWindow); err != nil {
		return err
	}
	d, err := n.store.claimNotification(ctx)
	if err != nil || d == nil {
		return err
	}
	return n.send(ctx, d)
}
func (n *Notifier) send(ctx context.Context, d *claimedNotification) error {
	lock, err := n.store.tryNotificationLock(d.payload.MessageID)
	if err != nil || lock == nil {
		return err
	}
	defer lock.Close()
	// Keep the original lease deadline, including a monotonic deadline for
	// pauses or wall-clock rollback after claim. Never give a resumed holder a
	// fresh ten seconds past the point where another worker may reclaim it.
	remaining := d.leaseUntil.Sub(n.store.now())
	if remaining <= 0 || !time.Now().Before(d.deadline) {
		return nil
	}
	var current bool
	if err := n.store.readDB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM notify_delivery WHERE message_id=? AND state='pending' AND lease_token=? AND lease_until>?)`, d.payload.MessageID, d.token, n.store.now().UTC().UnixNano()).Scan(&current); err != nil {
		return readError(err)
	}
	if !current {
		return nil
	}
	deadline := d.deadline
	if wallDeadline := time.Now().Add(d.leaseUntil.Sub(n.store.now())); wallDeadline.Before(deadline) {
		deadline = wallDeadline
	}
	leaseCtx, stopLease := context.WithDeadline(ctx, deadline)
	defer stopLease()
	attemptCtx, cancel := context.WithTimeout(leaseCtx, 10*time.Second)
	defer cancel()
	if attemptCtx.Err() != nil {
		return nil
	}
	err = n.sender.SendStateWake(attemptCtx, d.ref, d.payload)
	cancel()
	class := ""
	if err != nil {
		class = "wake_failed"
	}
	// Never persist adapter/HTTP error text. A URL can be present even in a
	// wrapped network error from an otherwise trusted transport.
	finishCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer stop()
	err = n.store.finishNotification(finishCtx, d, class, n.opts.RetryDelays)
	if err == nil && (class == "" || d.attempts >= 4) {
		retireNotificationLock(lock)
	}
	return err
}
func validNotifyError(class string) bool {
	return class == "" || class == "wake_failed" || class == "attempts_exhausted"
}

func (s *Store) prepareNotifications(ctx context.Context, window time.Duration) error {
	// Empty polls must not repeatedly take the write lock and starve attempt
	// completions. Eligibility is rechecked in the immediate transaction below.
	var ready bool
	if err := s.readDB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM outbox o WHERE o.state='pending' AND NOT EXISTS(SELECT 1 FROM notify_processed p WHERE p.outbox_id=o.id))`).Scan(&ready); err != nil {
		return readError(err)
	}
	if !ready {
		return nil
	}
	return s.writeTransaction(ctx, writeRetryBudget, func(ctx context.Context, tx *sql.Tx) error {
		now := s.now().UTC().UnixNano()
		rows, err := tx.QueryContext(ctx, `SELECT o.id,o.project_id,o.section,COALESCE(a.agent_id,o.actor),o.created_at FROM outbox o LEFT JOIN notify_actor a ON a.change_seq=o.change_seq WHERE o.state='pending' AND NOT EXISTS(SELECT 1 FROM notify_processed p WHERE p.outbox_id=o.id) ORDER BY o.id LIMIT 500`)
		if err != nil {
			return err
		}
		type item struct {
			id                      int64
			created                 int64
			project, section, actor string
		}
		var items []item
		for rows.Next() {
			var i item
			if err := rows.Scan(&i.id, &i.project, &i.section, &i.actor, &i.created); err != nil {
				rows.Close()
				return err
			}
			items = append(items, i)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		for _, i := range items {
			rows, err := tx.QueryContext(ctx, `SELECT s.project_id,s.agent_id,s.sections,s.wake_ref,s.created_at FROM subscription s JOIN agents a ON a.agent_id=s.agent_id WHERE s.project_id=? AND a.revoked_at=0 ORDER BY s.agent_id`, i.project)
			if err != nil {
				return err
			}
			var subs []Subscription
			for rows.Next() {
				sub, err := scanSubscription(rows)
				if err != nil {
					rows.Close()
					return corrupt("invalid subscription")
				}
				subs = append(subs, sub)
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return err
			}
			for _, sub := range subs {
				if sub.AgentID == i.actor || !sub.matches(i.section) {
					continue
				}
				var until int64
				var trailing string
				err := tx.QueryRowContext(ctx, `SELECT until_at,trailing_id FROM notify_window WHERE project_id=? AND agent_id=?`, i.project, sub.AgentID).Scan(&until, &trailing)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return err
				}
				id := trailing
				due := until
				if until <= i.created {
					// A fixed window starts at the leading edge. Later matching writes
					// get exactly one trailing batch due at its end, even when first
					// polled after that deadline. Membership uses the write timestamp.
					id = uuid.NewString()
					due = now
					until = s.now().UTC().Add(window).UnixNano()
					trailing = ""
					if _, err := tx.ExecContext(ctx, `INSERT INTO notify_window(project_id,agent_id,until_at,trailing_id) VALUES(?,?,?,'') ON CONFLICT(project_id,agent_id) DO UPDATE SET until_at=excluded.until_at,trailing_id=''`, i.project, sub.AgentID, until); err != nil {
						return err
					}
				} else if id == "" {
					id = uuid.NewString()
					if _, err := tx.ExecContext(ctx, `UPDATE notify_window SET trailing_id=? WHERE project_id=? AND agent_id=?`, id, i.project, sub.AgentID); err != nil {
						return err
					}
				}
				if _, err := tx.ExecContext(ctx, `INSERT INTO notify_delivery(message_id,project_id,agent_id,wake_ref,next_attempt_at,created_at) VALUES(?,?,?,?,?,?) ON CONFLICT(message_id) DO NOTHING`, id, i.project, sub.AgentID, sub.WakeRef, due, now); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `INSERT INTO notify_delivery_changes(message_id,outbox_id) VALUES(?,?)`, id, i.id); err != nil {
					return err
				}
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO notify_processed(outbox_id) VALUES(?)`, i.id); err != nil {
				return err
			}
		}
		return finalizeOutbox(ctx, tx)
	}, nil)
}

type claimedNotification struct {
	payload    StateWakePayload
	ref, token string
	attempts   int
	leaseUntil time.Time
	deadline   time.Time
}

const notificationLease = 30 * time.Second

func (s *Store) claimNotification(ctx context.Context) (claim *claimedNotification, err error) {
	var ready bool
	now := s.now().UTC().UnixNano()
	if err := s.readDB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM notify_delivery WHERE state='pending' AND next_attempt_at<=? AND lease_until<=?)`, now, now).Scan(&ready); err != nil {
		return nil, readError(err)
	}
	if !ready {
		return nil, nil
	}
	var locks, exhaustedLocks []*os.File
	releaseLocks := func() {
		for _, lock := range locks {
			_ = lock.Close()
		}
		locks, exhaustedLocks = nil, nil
	}
	defer releaseLocks()
	err = s.writeTransaction(ctx, writeRetryBudget, func(ctx context.Context, tx *sql.Tx) error {
		// A transaction retry has rolled back; release its locks before selecting
		// again. Successful claims keep their fence until COMMIT completes.
		releaseLocks()
		claim = nil
		now := s.now().UTC()
		// A crashed final attempt cannot acquire an unbounded fifth send.
		rows, err := tx.QueryContext(ctx, `SELECT message_id FROM notify_delivery WHERE state='pending' AND attempts=4 AND lease_until<=? AND next_attempt_at<=?`, now.UnixNano(), now.UnixNano())
		if err != nil {
			return err
		}
		var exhausted []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			lock, err := s.tryNotificationLock(id)
			if err != nil {
				rows.Close()
				return err
			}
			if lock != nil {
				locks = append(locks, lock)
				exhaustedLocks = append(exhaustedLocks, lock)
				exhausted = append(exhausted, id)
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		for _, id := range exhausted {
			if _, err := tx.ExecContext(ctx, `UPDATE notify_delivery SET state='failed',lease_token='',lease_until=0,last_error_class='attempts_exhausted' WHERE message_id=?`, id); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO notify_failure(message_id) VALUES(?)`, id); err != nil {
				return err
			}
		}
		if len(exhausted) > 0 {
			if err := finalizeOutbox(ctx, tx); err != nil {
				return err
			}
		}
		var d claimedNotification
		var id string
		// Drain committed writes before freezing a mutable trailing batch. A
		// second worker can reach this transaction after a write committed but
		// before its own prepare pass, or while a >500-row backlog remains.
		// Leading edges and frozen retries must not wait behind that backlog.
		rows, err = tx.QueryContext(ctx, `SELECT message_id,wake_ref,attempts FROM notify_delivery d WHERE state='pending' AND next_attempt_at<=? AND lease_until<=? AND attempts<4 AND NOT EXISTS(SELECT 1 FROM notify_window w WHERE w.project_id=d.project_id AND w.agent_id=d.agent_id AND w.trailing_id=d.message_id AND EXISTS(SELECT 1 FROM outbox o WHERE o.project_id=d.project_id AND o.state='pending' AND NOT EXISTS(SELECT 1 FROM notify_processed p WHERE p.outbox_id=o.id))) ORDER BY next_attempt_at,created_at,message_id`, now.UnixNano(), now.UnixNano())
		if err != nil {
			return err
		}
		found := false
		for rows.Next() {
			if err := rows.Scan(&id, &d.ref, &d.attempts); err != nil {
				rows.Close()
				return err
			}
			lock, err := s.tryNotificationLock(id)
			if err != nil {
				rows.Close()
				return err
			}
			if lock != nil {
				locks = append(locks, lock)
				found = true
				break
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil || !found {
			return err
		}
		d.token = uuid.NewString()
		d.attempts++
		d.leaseUntil = now.Add(notificationLease)
		d.deadline = time.Now().Add(notificationLease)
		res, err := tx.ExecContext(ctx, `UPDATE notify_delivery SET attempts=attempts+1,lease_token=?,lease_until=?,next_attempt_at=? WHERE message_id=? AND state='pending' AND lease_until<=? AND attempts=?`, d.token, d.leaseUntil.UnixNano(), d.leaseUntil.UnixNano(), id, now.UnixNano(), d.attempts-1)
		if err != nil {
			return err
		}
		if err := transitionResult(res, nil); err != nil {
			return err
		}
		// Claiming freezes membership even if the wall clock later goes backward.
		if _, err := tx.ExecContext(ctx, `UPDATE notify_window SET trailing_id='' WHERE trailing_id=?`, id); err != nil {
			return err
		}
		d.payload, err = notificationPayload(ctx, tx, id)
		if err != nil {
			return err
		}
		claim = &d
		return nil
	}, nil)
	if err == nil {
		for _, lock := range exhaustedLocks {
			retireNotificationLock(lock)
		}
	}
	return claim, err
}
func notificationPayload(ctx context.Context, tx *sql.Tx, id string) (StateWakePayload, error) {
	p := StateWakePayload{Type: "eyrie.state_changed", MessageID: id}
	rows, err := tx.QueryContext(ctx, `SELECT c.project_id,c.project_version,c.section,COALESCE(a.agent_id,c.actor),c.summary FROM notify_delivery_changes dc JOIN outbox o ON o.id=dc.outbox_id JOIN changes c ON c.seq=o.change_seq LEFT JOIN notify_actor a ON a.change_seq=c.seq WHERE dc.message_id=? ORDER BY c.seq`, id)
	if err != nil {
		return p, err
	}
	defer rows.Close()
	sections := map[string]bool{}
	summaries := []string{}
	for rows.Next() {
		var section, summary string
		if err := rows.Scan(&p.ProjectID, &p.Version, &section, &p.AgentID, &summary); err != nil {
			return p, err
		}
		sections[section] = true
		summaries = append(summaries, summary)
	}
	if err := rows.Err(); err != nil {
		return p, err
	}
	if len(summaries) == 0 {
		return p, corrupt("empty notification batch")
	}
	for section := range sections {
		p.Sections = append(p.Sections, section)
	}
	sort.Strings(p.Sections)
	body, _ := json.Marshal(summaries)
	sum := sha256.Sum256(body)
	p.SummarySHA256 = hex.EncodeToString(sum[:])
	return p, nil
}
func (s *Store) finishNotification(ctx context.Context, d *claimedNotification, class string, delays []time.Duration) error {
	return s.writeTransaction(ctx, writeRetryBudget, func(ctx context.Context, tx *sql.Tx) error {
		state := "pending"
		next := s.now().UTC()
		if class == "" {
			state = "sent"
		} else if d.attempts >= 4 {
			state = "failed"
		} else {
			next = next.Add(delays[d.attempts-1])
		}
		result, err := tx.ExecContext(ctx, `UPDATE notify_delivery SET state=?,next_attempt_at=?,last_error_class=?,lease_token='',lease_until=0 WHERE message_id=? AND state='pending' AND lease_token=?`, state, next.UnixNano(), class, d.payload.MessageID, d.token)
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if count == 0 {
			return nil
		}
		if state == "failed" {
			if _, err := tx.ExecContext(ctx, `INSERT INTO notify_failure(message_id) VALUES(?)`, d.payload.MessageID); err != nil {
				return err
			}
		}
		return finalizeOutbox(ctx, tx)
	}, nil)
}
func finalizeOutbox(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `UPDATE outbox SET state=CASE WHEN EXISTS(SELECT 1 FROM notify_delivery_changes c JOIN notify_delivery d USING(message_id) WHERE c.outbox_id=outbox.id AND d.state='failed') THEN 'failed' ELSE 'sent' END,
 attempts=COALESCE((SELECT MAX(d.attempts) FROM notify_delivery_changes c JOIN notify_delivery d USING(message_id) WHERE c.outbox_id=outbox.id),0)
 WHERE state='pending' AND EXISTS(SELECT 1 FROM notify_processed p WHERE p.outbox_id=outbox.id)
 AND NOT EXISTS(SELECT 1 FROM notify_delivery_changes c JOIN notify_delivery d USING(message_id) WHERE c.outbox_id=outbox.id AND d.state='pending')`)
	return err
}
