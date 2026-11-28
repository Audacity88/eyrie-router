package projectstate

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
)

const workColumns = `id,project_id,kind,title,spec,acceptance,skill_tags,risky,gates_required,depends_on,owner,created_by,status,blocked_from,blocked_reason,claimant,epoch,lease_token_sha256,lease_expires_at,claimed_at,attempts,max_attempts,head,branch,target_branch,submission,merge_commit,dispatch_by,dispatch_id,dispatch_target_tip,dispatch_expires_at,version,created_at,updated_at`
const workEventColumns = `seq,item_id,project_id,action,from_status,to_status,actor,epoch,submission,head,item_version,request_id,request_sha256,snapshot,gate,result,detail,approval_id,binding_sha256,summary,ts`

func scanWork(row scanner) (WorkItem, error) {
	var w WorkItem
	var tags, gates, deps string
	err := row.Scan(&w.ID, &w.ProjectID, &w.Kind, &w.Title, &w.Spec, &w.Acceptance, &tags, &w.Risky, &gates, &deps, &w.Owner, &w.CreatedBy, &w.Status, &w.BlockedFrom, &w.BlockedReason, &w.Claimant, &w.Epoch, &w.LeaseTokenSHA256, &w.LeaseExpiresAt, &w.ClaimedAt, &w.Attempts, &w.MaxAttempts, &w.Head, &w.Branch, &w.TargetBranch, &w.Submission, &w.MergeCommit, &w.DispatchBy, &w.DispatchID, &w.DispatchTargetTip, &w.DispatchExpiresAt, &w.Version, &w.CreatedAt, &w.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return w, ErrNotFound
	}
	if err != nil {
		return w, err
	}
	for _, p := range []struct {
		s string
		d *[]string
	}{{tags, &w.SkillTags}, {gates, &w.GatesRequired}, {deps, &w.DependsOn}} {
		if json.Unmarshal([]byte(p.s), p.d) != nil || *p.d == nil {
			return w, corrupt("invalid work array")
		}
	}
	return w, nil
}
func getWork(ctx context.Context, q rowQuerier, project, id string) (WorkItem, error) {
	return scanWork(q.QueryRowContext(ctx, `SELECT `+workColumns+` FROM work_items WHERE project_id=? AND id=?`, project, id))
}
func arrayJSON(a []string) string {
	if a == nil {
		a = []string{}
	}
	b, _ := json.Marshal(a)
	return string(b)
}
func workValues(w WorkItem) []any {
	return []any{w.ID, w.ProjectID, w.Kind, w.Title, w.Spec, w.Acceptance, arrayJSON(w.SkillTags), w.Risky, arrayJSON(w.GatesRequired), arrayJSON(w.DependsOn), w.Owner, w.CreatedBy, w.Status, w.BlockedFrom, w.BlockedReason, w.Claimant, w.Epoch, w.LeaseTokenSHA256, w.LeaseExpiresAt, w.ClaimedAt, w.Attempts, w.MaxAttempts, w.Head, w.Branch, w.TargetBranch, w.Submission, w.MergeCommit, w.DispatchBy, w.DispatchID, w.DispatchTargetTip, w.DispatchExpiresAt, w.Version, w.CreatedAt, w.UpdatedAt}
}

// The audit snapshot has the same flat field names as the complete item row.
// Public item/event JSON deliberately omits this internal digest.
type workSnapshotRow struct {
	WorkItem
	LeaseHash string `json:"lease_token_sha256"`
}

func workSnapshot(w WorkItem) string {
	b, _ := json.Marshal(workSnapshotRow{WorkItem: w, LeaseHash: w.LeaseTokenSHA256})
	return string(b)
}
func decodeWorkSnapshot(s string) (WorkItem, error) {
	var row workSnapshotRow
	if json.Unmarshal([]byte(s), &row) != nil {
		return WorkItem{}, corrupt("invalid work snapshot")
	}
	row.WorkItem.LeaseTokenSHA256 = row.LeaseHash
	return row.WorkItem, nil
}
func saveWork(ctx context.Context, tx *sql.Tx, old WorkItem, w WorkItem) error {
	vals := workValues(w)
	if old.Version == 0 {
		_, err := tx.ExecContext(ctx, `INSERT INTO work_items (`+workColumns+`) VALUES (`+strings.TrimSuffix(strings.Repeat("?,", len(vals)), ",")+`)`, vals...)
		return err
	}
	cols := strings.Split(workColumns, ",")
	sets := make([]string, len(cols))
	for i, c := range cols {
		sets[i] = c + "=?"
	}
	vals = append(vals, old.ID, old.Version, old.Status, old.Epoch)
	res, err := tx.ExecContext(ctx, `UPDATE work_items SET `+strings.Join(sets, ",")+` WHERE id=? AND version=? AND status=? AND epoch=?`, vals...)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n != 1 {
		return ErrWorkStaleVersion
	}
	return err
}
func scanWorkEvent(row scanner) (WorkEvent, error) {
	var e WorkEvent
	err := row.Scan(&e.Seq, &e.ItemID, &e.ProjectID, &e.Action, &e.FromStatus, &e.ToStatus, &e.Actor, &e.Epoch, &e.Submission, &e.Head, &e.ItemVersion, &e.RequestID, &e.RequestSHA256, &e.Snapshot, &e.Gate, &e.Result, &e.Detail, &e.ApprovalID, &e.BindingSHA256, &e.Summary, &e.TS)
	return e, err
}
func queryWorkEvents(ctx context.Context, tx *sql.Tx, suffix string, args ...any) ([]WorkEvent, error) {
	rows, err := tx.QueryContext(ctx, `SELECT `+workEventColumns+` FROM work_events `+suffix, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []WorkEvent{}
	for rows.Next() {
		e, err := scanWorkEvent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
func queryWorkGates(ctx context.Context, tx *sql.Tx, id string) ([]WorkGate, error) {
	rows, err := tx.QueryContext(ctx, `SELECT item_id,submission,gate,head,result,by_agent,detail,approval_id,ts FROM work_gate_results WHERE item_id=? ORDER BY gate`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []WorkGate{}
	for rows.Next() {
		var g WorkGate
		if err := rows.Scan(&g.ItemID, &g.Submission, &g.Gate, &g.Head, &g.Result, &g.ByAgent, &g.Detail, &g.ApprovalID, &g.TS); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}
func (s *Store) GetWork(ctx context.Context, project, id string) (out WorkRecord, err error) {
	defer func() { err = readError(err) }()
	if err = validateID(project); err != nil {
		return
	}
	if err = validateID(id); err != nil {
		return
	}
	tx, err := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return
	}
	defer tx.Rollback()
	out.Item, err = getWork(ctx, tx, project, id)
	if err != nil {
		return
	}
	out.Gates, err = queryWorkGates(ctx, tx, id)
	if err != nil {
		return
	}
	out.Events, err = queryWorkEvents(ctx, tx, `WHERE item_id=? ORDER BY seq DESC LIMIT 50`, id)
	return
}
func (s *Store) ListWork(ctx context.Context, project string, f WorkFilter) (out []WorkItem, err error) {
	defer func() { err = readError(err) }()
	if err = validateID(project); err != nil {
		return
	}
	tx, err := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return
	}
	defer tx.Rollback()
	if _, err = getProject(ctx, tx, project); err != nil {
		return
	}
	rows, err := tx.QueryContext(ctx, `SELECT `+workColumns+` FROM work_items WHERE project_id=? ORDER BY created_at,id`, project)
	if err != nil {
		return
	}
	defer rows.Close()
	out = []WorkItem{}
	for rows.Next() {
		w, e := scanWork(rows)
		if e != nil {
			return nil, e
		}
		if f.Status != "" && f.Status != w.Status || f.Claimant != "" && f.Claimant != w.Claimant || f.Tag != "" && !contains(w.SkillTags, f.Tag) {
			continue
		}
		out = append(out, w)
	}
	return out, rows.Err()
}
func (s *Store) WorkEvents(ctx context.Context, project string, since int64, limit int) (out []WorkEvent, err error) {
	defer func() { err = readError(err) }()
	if err = validateID(project); err != nil {
		return
	}
	tx, err := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return
	}
	defer tx.Rollback()
	if _, err = getProject(ctx, tx, project); err != nil {
		return
	}
	return queryWorkEvents(ctx, tx, `WHERE project_id=? AND seq>? ORDER BY seq LIMIT ?`, project, since, clampLimit(limit))
}

// validateWorkContents replays the complete event stream within Open's snapshot.
func validateWorkContents(tx *sql.Tx) (err error) {
	defer func() {
		if err != nil {
			err = validationError("work consistency check failed", err)
		}
	}()
	ctx := context.Background()
	events, err := queryWorkEvents(ctx, tx, `ORDER BY seq`)
	if err != nil {
		return validationError("work events", err)
	}
	items := map[string]WorkItem{}
	gates := map[string]map[string]WorkGate{}
	for _, e := range events {
		w, err := decodeWorkSnapshot(e.Snapshot)
		if err != nil {
			return err
		}
		old := items[e.ItemID]
		// Approval-request audit entries may repeat the unchanged current
		// snapshot. Mutations, including legacy versioned request entries,
		// must still advance the version exactly once.
		requestOnly := isWorkApprovalRequest(e.Action) && old.Version > 0 && w.Version == old.Version
		if isWorkApprovalRequest(e.Action) {
			copy := w
			if !requestOnly {
				// Older queue writers advanced version and UpdatedAt for requests.
				copy.Version, copy.UpdatedAt = old.Version, old.UpdatedAt
			}
			if !reflect.DeepEqual(copy, old) || !workTransitionAllowed(e.Action, old.Status, w.Status) || e.Gate != "" || e.Result != "" || e.ApprovalID != "" || e.BindingSHA256 != "" {
				return corrupt("work approval request mutated snapshot")
			}
		}
		if w.ID != e.ItemID || w.ProjectID != e.ProjectID || !requestOnly && w.Version != old.Version+1 || w.Version != e.ItemVersion || w.Status != e.ToStatus || old.Status != e.FromStatus || w.Epoch != e.Epoch || w.Submission != e.Submission || w.Head != e.Head {
			return corrupt("work event chain mismatch")
		}
		if (w.Status == "claimed") != (w.LeaseTokenSHA256 != "") || (w.Status == "claimed") != (w.LeaseExpiresAt > 0) {
			return corrupt("work lease mismatch")
		}
		if w.Submission != old.Submission || gates[w.ID] == nil {
			gates[w.ID] = map[string]WorkGate{}
		}
		if e.Gate != "" {
			gates[w.ID][e.Gate] = WorkGate{w.ID, e.Submission, e.Gate, e.Head, e.Result, e.Actor, e.Detail, e.ApprovalID, e.TS}
		}
		items[w.ID] = w
	}
	rows, err := tx.Query(`SELECT ` + workColumns + ` FROM work_items`)
	if err != nil {
		return err
	}
	count := 0
	for rows.Next() {
		w, err := scanWork(rows)
		if err != nil {
			rows.Close()
			return err
		}
		want, ok := items[w.ID]
		if !ok || !reflect.DeepEqual(w, want) {
			rows.Close()
			return corrupt("work replay differs from row")
		}
		count++
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	if count != len(items) {
		return corrupt("missing work row")
	}
	for id, want := range gates {
		got, err := queryWorkGates(ctx, tx, id)
		if err != nil {
			return err
		}
		if len(got) != len(want) {
			return corrupt("work gate count mismatch")
		}
		for _, g := range got {
			if !reflect.DeepEqual(g, want[g.Gate]) {
				return corrupt("work gate replay mismatch")
			}
		}
	}
	var bad bool
	for _, query := range []string{
		`SELECT EXISTS(SELECT 1 FROM work_outbox WHERE typeof(attempts)<>'integer' OR attempts<0 OR state NOT IN('pending','sent','failed'))`,
		`SELECT EXISTS(SELECT 1 FROM work_outbox o LEFT JOIN work_events e ON e.seq=o.event_seq WHERE e.seq IS NULL)`,
	} {
		if err := tx.QueryRow(query).Scan(&bad); err != nil {
			return err
		}
		if bad {
			return corrupt("invalid work outbox")
		}
	}
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM work_events e LEFT JOIN work_outbox o ON o.event_seq=e.seq WHERE o.id IS NULL OR o.project_id<>e.project_id OR o.item_id<>e.item_id OR o.created_at<>e.ts)`).Scan(&bad)
	if err != nil {
		return err
	}
	if bad {
		return corrupt("work outbox mismatch")
	}
	return nil
}

// WorkSummary keeps list responses bounded by item metadata rather than full
// specs, acceptance text, gate reports and audit history. Gates reports only the
// current head/submission and includes pending entries for required gates.
type WorkSummary struct {
	ID             string            `json:"id"`
	Title          string            `json:"title"`
	Status         string            `json:"status"`
	Claimant       string            `json:"claimant"`
	LeaseExpiresAt int64             `json:"lease_expires_at"`
	Version        int64             `json:"version"`
	Gates          map[string]string `json:"gates"`
}

func (s *Store) ListWorkSummaries(ctx context.Context, project string, f WorkFilter) (out []WorkSummary, err error) {
	defer func() { err = readError(err) }()
	if err = validateID(project); err != nil {
		return
	}
	tx, err := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return
	}
	defer tx.Rollback()
	if _, err = getProject(ctx, tx, project); err != nil {
		return
	}
	rows, err := tx.QueryContext(ctx, `SELECT id,title,status,claimant,lease_expires_at,version,skill_tags,gates_required FROM work_items WHERE project_id=? ORDER BY created_at,id`, project)
	if err != nil {
		return
	}
	out = []WorkSummary{}
	byID := map[string]int{}
	for rows.Next() {
		var summary WorkSummary
		var tagsJSON, gatesJSON string
		if err = rows.Scan(&summary.ID, &summary.Title, &summary.Status, &summary.Claimant, &summary.LeaseExpiresAt, &summary.Version, &tagsJSON, &gatesJSON); err != nil {
			rows.Close()
			return nil, err
		}
		var tags, gates []string
		if json.Unmarshal([]byte(tagsJSON), &tags) != nil || json.Unmarshal([]byte(gatesJSON), &gates) != nil {
			rows.Close()
			return nil, corrupt("invalid work summary arrays")
		}
		if f.Status != "" && f.Status != summary.Status || f.Claimant != "" && f.Claimant != summary.Claimant || f.Tag != "" && !contains(tags, f.Tag) {
			continue
		}
		summary.Gates = map[string]string{}
		for _, gate := range gates {
			summary.Gates[gate] = "pending"
		}
		byID[summary.ID] = len(out)
		out = append(out, summary)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	rows, err = tx.QueryContext(ctx, `SELECT g.item_id,g.gate,g.result FROM work_gate_results g JOIN work_items w ON w.id=g.item_id WHERE w.project_id=? AND g.submission=w.submission AND g.head=w.head ORDER BY g.item_id,g.gate`, project)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, gate, result string
		if err = rows.Scan(&id, &gate, &result); err != nil {
			return nil, err
		}
		if index, ok := byID[id]; ok {
			out[index].Gates[gate] = result
		}
	}
	return out, rows.Err()
}
