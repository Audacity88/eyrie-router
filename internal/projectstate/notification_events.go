package projectstate

import (
	"context"
	"database/sql"
)

// StateEvent contains only notification metadata and private stream cursors.
type StateEvent struct {
	Type       string   `json:"type"`
	ProjectID  string   `json:"project_id"`
	Version    uint64   `json:"version"`
	Sections   []string `json:"sections"`
	AgentID    string   `json:"agent_id"`
	ChangeSeq  int64    `json:"-"`
	FailureSeq int64    `json:"-"`
}

func (s *Store) StateEventCursors(ctx context.Context) (changeSeq, failureSeq int64, err error) {
	defer func() { err = readError(err) }()
	err = s.readDB.QueryRowContext(ctx, `SELECT COALESCE((SELECT MAX(seq) FROM changes),0),COALESCE((SELECT MAX(id) FROM notify_failure),0)`).Scan(&changeSeq, &failureSeq)
	return
}
func (s *Store) StateEventsSince(ctx context.Context, changeSeq, failureSeq int64) (events []StateEvent, err error) {
	defer func() { err = readError(err) }()
	tx, err := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT c.seq,c.project_id,c.project_version,c.section,COALESCE(a.agent_id,c.actor) FROM changes c LEFT JOIN notify_actor a ON a.change_seq=c.seq WHERE c.seq>? ORDER BY c.seq LIMIT 500`, changeSeq)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		e := StateEvent{Type: "project_state.changed"}
		var section string
		if err := rows.Scan(&e.ChangeSeq, &e.ProjectID, &e.Version, &section, &e.AgentID); err != nil {
			rows.Close()
			return nil, err
		}
		e.Sections = []string{section}
		events = append(events, e)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	rows, err = tx.QueryContext(ctx, `SELECT f.id,f.message_id,d.agent_id FROM notify_failure f JOIN notify_delivery d USING(message_id) WHERE f.id>? ORDER BY f.id LIMIT 500`, failureSeq)
	if err != nil {
		return nil, err
	}
	type failure struct {
		seq   int64
		id    string
		agent string
	}
	var failures []failure
	for rows.Next() {
		var f failure
		if err := rows.Scan(&f.seq, &f.id, &f.agent); err != nil {
			rows.Close()
			return nil, err
		}
		failures = append(failures, f)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	for _, f := range failures {
		p, err := notificationPayload(ctx, tx, f.id)
		if err != nil {
			return nil, err
		}
		events = append(events, StateEvent{Type: "project_state.notify_failed", ProjectID: p.ProjectID, Version: p.Version, Sections: p.Sections, AgentID: f.agent, FailureSeq: f.seq})
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return events, nil
}
