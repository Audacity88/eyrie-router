package projectstate

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"strings"
	"time"

	"github.com/Audacity88/eyrie-router/internal/approvals"
)

func contains(a []string, s string) bool {
	for _, v := range a {
		if v == s {
			return true
		}
	}
	return false
}
func terminal(s string) bool { return s == "merged" || s == "done" }
func profile(kind string, risky bool) []string {
	if kind == "noncode" {
		return []string{"rubric", "accept"}
	}
	if risky {
		return []string{"tests", "dow", "astra", "probe", "merge_yes"}
	}
	return []string{"tests", "dow", "astra", "merge_yes"}
}
func isGate(g string) bool {
	return contains([]string{"tests", "dow", "astra", "probe", "rubric", "accept", "merge_yes"}, g)
}
func workOwner(ctx context.Context, tx *sql.Tx, actor, project, target string) error {
	return authorizeWrite(ctx, tx, actor, project, target, "")
}

// Check current owner rows inside the operation's write transaction, including
// retries and replays. A Operator approval never substitutes for project ownership.
func authorizeWorkApproval(ctx context.Context, tx *sql.Tx, actor, project, item, action string, r WorkRequest) error {
	switch action {
	case "merge-yes/request", "merge-yes/apply", "abort-dispatch/request", "abort-dispatch/apply":
		return workOwner(ctx, tx, actor, project, "merge")
	case "lower-gates/request", "lower-gates/apply":
	default:
		return nil
	}
	if err := workOwner(ctx, tx, actor, project, "approver"); err == nil {
		return nil
	} else if !errors.Is(err, ErrForbidden) {
		return err
	}
	w, err := getWork(ctx, tx, project, item)
	if err != nil {
		return err
	}
	// Recheck the original scope on recovery and replay even after the policy
	// change has committed. Otherwise a removed gate would escape revocation.
	var snapshot string
	if action == "lower-gates/apply" {
		err = tx.QueryRowContext(ctx, `SELECT snapshot FROM work_events WHERE project_id=? AND item_id=? AND actor=? AND action='lower-gates/request' AND detail=?`, project, item, actor, r.ApprovalID).Scan(&snapshot)
	} else {
		err = tx.QueryRowContext(ctx, `SELECT snapshot FROM work_events WHERE project_id=? AND item_id=? AND actor=? AND action=? AND request_id=?`, project, item, actor, action, r.RequestID).Scan(&snapshot)
	}
	if err == nil {
		w, err = decodeWorkSnapshot(snapshot)
		if err != nil {
			return err
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	targets := []string{}
	if r.GatesRequired != nil {
		gates := canonicalOwners(r.GatesRequired)
		risky := w.Risky
		if r.Risky != nil {
			risky = *r.Risky
		}
		// editWork retains probe whenever the resulting policy is risky.
		if risky && !contains(gates, "probe") {
			gates = append(gates, "probe")
		}
		for _, gate := range w.GatesRequired {
			if !contains(gates, gate) {
				target := "gate:" + gate
				if gate == "merge_yes" {
					target = "merge"
				}
				targets = append(targets, target)
			}
		}
	}
	if w.Risky && r.Risky != nil && !*r.Risky {
		targets = append(targets, "gate:probe")
	}
	if len(targets) == 0 {
		// A no-op or gate-raising proposal still needs a queue gate owner.
		if gateAgent(ctx, tx, w, actor) {
			return nil
		}
		return ErrForbidden
	}
	for _, target := range targets {
		if err := workOwner(ctx, tx, actor, project, target); err != nil {
			return err
		}
	}
	return nil
}

func gateAgent(ctx context.Context, tx *sql.Tx, w WorkItem, actor string) bool {
	for _, g := range w.GatesRequired {
		target := "gate:" + g
		if g == "merge_yes" {
			target = "merge"
		}
		if workOwner(ctx, tx, actor, w.ProjectID, target) == nil {
			return true
		}
	}
	return false
}
func claimPreferred(ctx context.Context, tx *sql.Tx, w WorkItem, actor string, now int64) (bool, error) {
	if w.Status != "changes_requested" || w.Claimant == actor {
		return true, nil
	}
	var verdict sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT MAX(ts) FROM work_events WHERE item_id=? AND to_status='changes_requested' AND (action='send-back' OR (action='gate' AND result='fail'))`, w.ID).Scan(&verdict); err != nil {
		return false, err
	}
	return !verdict.Valid || now-verdict.Int64 >= 900000, nil
}
func validRef(s string) bool {
	if s == "" || strings.HasPrefix(s, "-") || strings.HasPrefix(s, "/") || strings.HasSuffix(s, "/") || strings.HasSuffix(s, ".") || strings.ContainsAny(s, " ~^:?*[\\\x00\r\n\t") || strings.Contains(s, "..") || strings.Contains(s, "@{") || strings.Contains(s, "//") || s == "@" {
		return false
	}
	for _, p := range strings.Split(s, "/") {
		if strings.HasPrefix(p, ".") || strings.HasSuffix(p, ".lock") {
			return false
		}
		for _, r := range p {
			if r < 32 || r == 127 {
				return false
			}
		}
	}
	return true
}

var workTagPattern = regexp.MustCompile(`^[a-z0-9-]{1,32}$`)
var workSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)
var workDigest = regexp.MustCompile(`^[0-9a-f]{64}$`)

func validateWork(w WorkItem) error {
	for _, id := range []string{w.ID, w.ProjectID, w.Owner, w.CreatedBy} {
		if err := validateID(id); err != nil {
			return err
		}
	}
	if w.Kind != "code" && w.Kind != "noncode" {
		return ErrBadBody
	}
	for _, text := range []string{w.Branch, w.TargetBranch, w.Head, w.MergeCommit, w.DispatchBy, w.DispatchID, w.DispatchTargetTip, w.BlockedFrom, w.Claimant, w.Status} {
		if err := validateBody(text); err != nil {
			return err
		}
	}
	if !singleLine(w.Title) {
		return ErrBadTitle
	}
	for _, p := range []struct {
		s string
		n int
	}{{w.Title, 200}, {w.Spec, 16384}, {w.Acceptance, 8192}, {w.BlockedReason, 4096}} {
		if len(p.s) > p.n {
			return ErrTooLarge
		}
		if err := validateBody(p.s); err != nil {
			return err
		}
	}
	if len(w.SkillTags) > 10 || len(w.GatesRequired) > 7 || len(w.GatesRequired) == 0 || w.MaxAttempts < 1 {
		return ErrBadBody
	}
	for _, tag := range w.SkillTags {
		if !workTagPattern.MatchString(tag) {
			return ErrBadBody
		}
	}
	seen := map[string]bool{}
	for _, g := range w.GatesRequired {
		if !isGate(g) || seen[g] {
			return ErrBadBody
		}
		seen[g] = true
	}
	for _, d := range w.DependsOn {
		if err := validateID(d); err != nil {
			return err
		}
		if d == w.ID {
			return ErrBadBody
		}
	}
	if w.Kind == "code" && !validRef(w.TargetBranch) {
		return ErrBadBody
	}
	if err := validateBody(w.TargetBranch); err != nil {
		return err
	}
	return nil
}
func clearLease(w *WorkItem) { w.LeaseTokenSHA256 = ""; w.LeaseExpiresAt = 0 }
func clearDispatch(w *WorkItem) {
	w.DispatchBy = ""
	w.DispatchID = ""
	w.DispatchTargetTip = ""
	w.DispatchExpiresAt = 0
}
func leaseHash(token string) (string, error) {
	if len(token) != 47 || !strings.HasPrefix(token, "eyl_") {
		return "", ErrLeaseLost
	}
	b, err := base64.RawURLEncoding.Strict().DecodeString(token[4:])
	if err != nil || len(b) != 32 {
		return "", ErrLeaseLost
	}
	return agentKeyHash(token), nil
}
func checkLease(w WorkItem, actor string, r WorkRequest, now int64) error {
	h, err := leaseHash(r.LeaseToken)
	if err != nil {
		return err
	}
	if w.Status != "claimed" || w.Claimant != actor || w.Epoch != r.Epoch || now >= w.LeaseExpiresAt || subtle.ConstantTimeCompare([]byte(h), []byte(w.LeaseTokenSHA256)) != 1 {
		return ErrLeaseLost
	}
	return nil
}
func leaseDuration(s int64) int64 {
	if s <= 0 {
		return int64(30 * time.Minute / time.Millisecond)
	}
	if s >= 7200 {
		return int64(2 * time.Hour / time.Millisecond)
	}
	return s * 1000
}
func randomDispatch() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b[:]), nil
}
func workFingerprint(project, item, action, gate string, r WorkRequest) string {
	method := "POST"
	if action == "edit" {
		method = "PATCH"
	}
	b, _ := json.Marshal(struct {
		Method, Route, Project, Item, Gate string
		Body                               WorkRequest
		Version                            int64
		BodySHA256                         string
	}{method, "work/" + action, project, item, gate, r, r.Version, r.BodySHA256})
	return approvals.HashPayload(b)
}
func replayGate(action, gate string) string {
	if action == "merge-yes/apply" {
		return "merge_yes"
	}
	return gate
}

func replayWork(ctx context.Context, tx *sql.Tx, actor, request, project, item, action, gate, hash string) (WorkItem, bool, error) {
	e, err := scanWorkEvent(tx.QueryRowContext(ctx, `SELECT `+workEventColumns+` FROM work_events WHERE actor=? AND request_id=?`, actor, request))
	if errors.Is(err, sql.ErrNoRows) {
		return WorkItem{}, false, nil
	}
	if err != nil {
		return WorkItem{}, false, err
	}
	if e.RequestSHA256 != hash || e.ProjectID != project || e.Action != action || e.Gate != replayGate(action, gate) || (item != "" && e.ItemID != item) {
		return WorkItem{}, false, ErrRequestIDReused
	}
	w, err := decodeWorkSnapshot(e.Snapshot)
	return w, true, err
}
func recordWork(ctx context.Context, tx *sql.Tx, old, w WorkItem, actor, action, gate, request, hash, detail, result, approval, binding string, now int64) error {
	if !workTransitionAllowed(action, old.Status, w.Status) {
		return ErrBadTransition
	}
	w.Version = old.Version + 1
	w.UpdatedAt = now
	if err := saveWork(ctx, tx, old, w); err != nil {
		return err
	}
	return appendWorkEvent(ctx, tx, old, w, actor, action, gate, request, hash, detail, result, approval, binding, now)
}

// appendWorkEvent also journals approval requests without changing the item.
// Pending requests must not change a frozen reservation or its recovery guard.
func appendWorkEvent(ctx context.Context, tx *sql.Tx, old, w WorkItem, actor, action, gate, request, hash, detail, result, approval, binding string, now int64) error {
	res, err := tx.ExecContext(ctx, `INSERT INTO work_events(item_id,project_id,action,from_status,to_status,actor,epoch,submission,head,item_version,request_id,request_sha256,snapshot,gate,result,detail,approval_id,binding_sha256,summary,ts) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, w.ID, w.ProjectID, action, old.Status, w.Status, actor, w.Epoch, w.Submission, w.Head, w.Version, request, hash, workSnapshot(w), gate, result, detail, approval, binding, action, now)
	if err != nil {
		return err
	}
	seq, err := res.LastInsertId()
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO work_outbox(event_seq,project_id,item_id,created_at) VALUES(?,?,?,?)`, seq, w.ProjectID, w.ID, now)
	return err
}
func releaseStatus(ctx context.Context, tx *sql.Tx, w WorkItem) (string, error) {
	var s string
	err := tx.QueryRowContext(ctx, `SELECT from_status FROM work_events WHERE item_id=? AND action='claim' AND epoch=? ORDER BY seq DESC LIMIT 1`, w.ID, w.Epoch).Scan(&s)
	if err != nil {
		return "", err
	}
	if s != "changes_requested" {
		s = "open"
	}
	return s, nil
}
func expireWork(ctx context.Context, tx *sql.Tx, w WorkItem, now int64) (WorkItem, error) {
	if w.Status != "claimed" || now < w.LeaseExpiresAt {
		return w, nil
	}
	old := w
	s, err := releaseStatus(ctx, tx, w)
	if err != nil {
		return w, err
	}
	w.Status = s
	clearLease(&w)
	rid := fmt.Sprintf("expire:%s:%d", w.ID, w.Epoch)
	err = recordWork(ctx, tx, old, w, "eyrie", "expire", "", rid, agentKeyHash(rid), "", "", "", "", now)
	w.Version++
	w.UpdatedAt = now
	return w, err
}

func blockWorkAttemptLimit(ctx context.Context, tx *sql.Tx, w WorkItem, now int64) (WorkItem, error) {
	old := w
	w.BlockedFrom = w.Status
	w.Status = "blocked"
	w.BlockedReason = "attempt limit"
	rid := fmt.Sprintf("limit:%s:%d", w.ID, w.Epoch)
	err := recordWork(ctx, tx, old, w, "eyrie", "block", "", rid, agentKeyHash(rid), "", "", "", "", now)
	w.Version++
	w.UpdatedAt = now
	return w, err
}

func depsReady(ctx context.Context, tx *sql.Tx, w WorkItem) bool {
	for _, id := range w.DependsOn {
		d, err := getWork(ctx, tx, w.ProjectID, id)
		if err != nil || !terminal(d.Status) {
			return false
		}
	}
	return true
}
func allGates(ctx context.Context, tx *sql.Tx, w WorkItem, final bool) (bool, error) {
	gates, err := queryWorkGates(ctx, tx, w.ID)
	if err != nil {
		return false, err
	}
	for _, required := range w.GatesRequired {
		if !final && (required == "merge_yes" || required == "accept") {
			continue
		}
		pass := false
		for _, g := range gates {
			if g.Gate == required && g.Result == "pass" && g.Head == w.Head && g.Submission == w.Submission {
				pass = true
			}
		}
		if !pass {
			return false, nil
		}
	}
	return true, nil
}
func recomputeWork(ctx context.Context, tx *sql.Tx, w *WorkItem) error {
	if w.Status != "approved" && w.Status != "in_review" {
		return nil
	}
	ok, err := allGates(ctx, tx, *w, false)
	if err != nil {
		return err
	}
	w.Status = "in_review"
	if ok {
		w.Status = "approved"
	}
	return nil
}
func clearGates(ctx context.Context, tx *sql.Tx, id string) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM work_gate_results WHERE item_id=?`, id)
	return err
}
func setWorkGate(ctx context.Context, tx *sql.Tx, w WorkItem, actor, gate, result, detail, approval string, now int64) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO work_gate_results(item_id,submission,gate,head,result,by_agent,detail,approval_id,ts) VALUES(?,?,?,?,?,?,?,?,?) ON CONFLICT(item_id,gate) DO UPDATE SET submission=excluded.submission,head=excluded.head,result=excluded.result,by_agent=excluded.by_agent,detail=excluded.detail,approval_id=excluded.approval_id,ts=excluded.ts`, w.ID, w.Submission, gate, w.Head, result, actor, detail, approval, now)
	return err
}
func workRequestValid(r WorkRequest) error {
	if len(r.RequestID) == 0 || len(r.RequestID) > 64 {
		return ErrBadBody
	}
	if err := validateLiteralText(r.RequestID, false); err != nil {
		return err
	}
	if err := validateBody(r.RequestID); err != nil {
		return err
	}
	for _, s := range []string{r.Detail, r.Reason} {
		if len(s) > 4096 {
			return ErrTooLarge
		}
		if err := validateBody(s); err != nil {
			return err
		}
	}
	return nil
}

// Work performs one whole-operation retry under the existing immediate write
// transaction boundary. Only the authenticated actor is used for authority.
func (g *Guard) Work(ctx context.Context, actor, project, item, action, gate string, r WorkRequest) (out WorkItem, err error) {
	if err = validateID(project); err != nil {
		return
	}
	if item != "" {
		if err = validateID(item); err != nil {
			return
		}
	}
	if err = workRequestValid(r); err != nil {
		return
	}
	hash := workFingerprint(project, item, action, gate, r)
	var operationErr error
	var binding approvals.Binding
	var consumer string
	var recovering, consume bool
	finish := func(ctx context.Context) error {
		if !consume {
			return nil
		}
		return g.consumeApproval(ctx, r.ApprovalID, binding, consumer, recovering)
	}
	var finishFn func(context.Context) error
	if strings.HasSuffix(action, "/apply") {
		finishFn = finish
	}
	err = g.withAgentFinish(ctx, actor, writeRetryBudget, func(ctx context.Context, tx *sql.Tx) error {
		operationErr = nil
		consume = false
		if e := authorizeWorkApproval(ctx, tx, actor, project, item, action, r); e != nil {
			return e
		}
		if w, ok, e := replayWork(ctx, tx, actor, r.RequestID, project, item, action, gate, hash); e != nil {
			return e
		} else if ok {
			out = w
			return nil
		}
		now := g.store.now().UTC().UnixMilli()
		if _, e := getProject(ctx, tx, project); e != nil {
			return e
		}
		if action == "create" {
			if e := workOwner(ctx, tx, actor, project, "work"); e != nil {
				return e
			}
			id := r.ID
			if id == "" {
				var e error
				id, e = newWorkID(now)
				if e != nil {
					return e
				}
			}
			var existing int
			if e := tx.QueryRowContext(ctx, `SELECT count(*) FROM work_items WHERE id=?`, id).Scan(&existing); e != nil {
				return e
			}
			if existing > 0 {
				return ErrExists
			}
			if _, e := getWork(ctx, tx, project, id); e == nil {
				return ErrExists
			} else if !errors.Is(e, ErrNotFound) {
				return e
			}
			w := WorkItem{ID: id, ProjectID: project, Kind: r.Kind, Title: r.Title, SkillTags: r.SkillTags, DependsOn: r.DependsOn, Owner: r.Owner, CreatedBy: actor, Status: "open", MaxAttempts: r.MaxAttempts, TargetBranch: r.TargetBranch, Version: 1, CreatedAt: now, UpdatedAt: now}
			if w.Owner == "" {
				w.Owner = actor
			}
			if w.MaxAttempts == 0 {
				w.MaxAttempts = 5
			}
			if r.Spec != nil {
				w.Spec = *r.Spec
			}
			if r.Acceptance != nil {
				w.Acceptance = *r.Acceptance
			}
			if r.Risky != nil {
				w.Risky = *r.Risky
			}
			w.SkillTags = canonicalOwners(w.SkillTags)
			w.DependsOn = canonicalOwners(w.DependsOn)
			w.GatesRequired = profile(w.Kind, w.Risky)
			if e := validateWork(w); e != nil {
				return e
			}
			if e := requireAgent(ctx, tx, w.Owner); e != nil {
				return e
			}
			for _, d := range w.DependsOn {
				if _, e := getWork(ctx, tx, project, d); e != nil {
					return e
				}
			}
			var live, recent int
			if e := tx.QueryRowContext(ctx, `SELECT count(*) FROM work_items WHERE created_by=? AND status NOT IN('merged','done')`, actor).Scan(&live); e != nil {
				return e
			}
			if e := tx.QueryRowContext(ctx, `SELECT count(*) FROM work_events WHERE actor=? AND action='create' AND ts>?`, actor, now-int64(time.Hour/time.Millisecond)).Scan(&recent); e != nil {
				return e
			}
			if live >= 200 || recent >= 30 {
				return ErrQuota
			}
			if e := recordWork(ctx, tx, WorkItem{}, w, actor, action, "", r.RequestID, hash, "", "", "", "", now); e != nil {
				return e
			}
			out = w
			return nil
		}
		id := item
		if action == "claim" && id == "" {
			id = r.ItemID
		}
		if action == "claim" {
			if e := workOwner(ctx, tx, actor, project, "work"); e != nil {
				return e
			}
			if _, e := leaseHash(r.LeaseToken); e != nil {
				return ErrBadBody
			}
			if id == "" {
				rows, e := tx.QueryContext(ctx, `SELECT `+workColumns+` FROM work_items WHERE project_id=? AND status IN('open','changes_requested','claimed') ORDER BY created_at,id`, project)
				if e != nil {
					return e
				}
				candidates := []WorkItem{}
				for rows.Next() {
					w, e := scanWork(rows)
					if e != nil {
						rows.Close()
						return e
					}
					candidates = append(candidates, w)
				}
				e = rows.Err()
				rows.Close()
				if e != nil {
					return e
				}
				for _, w := range candidates {
					match := true
					for _, tag := range r.SkillTags {
						if !contains(w.SkillTags, tag) {
							match = false
						}
					}
					if !match || gateAgent(ctx, tx, w, actor) || !depsReady(ctx, tx, w) || w.Status == "claimed" && now < w.LeaseExpiresAt {
						continue
					}
					// Preview expiry so claimant preference uses the release status.
					candidate := w
					if w.Status == "claimed" {
						w.Status, e = releaseStatus(ctx, tx, w)
						if e != nil {
							return e
						}
					}
					if !workPreferred(ctx, tx, w, actor, now) {
						continue
					}
					if w.Attempts >= w.MaxAttempts {
						// Expiry and the limit block belong to this same claim
						// transaction, which continues to the next eligible item.
						w, e = expireWork(ctx, tx, candidate, now)
						if e != nil {
							return e
						}
						if _, e = blockWorkAttemptLimit(ctx, tx, w, now); e != nil {
							return e
						}
						continue
					}
					id = w.ID
					break
				}
				if id == "" {
					// Commit any exhausted-item blocks even if none can be claimed.
					operationErr = ErrNotFound
					return nil
				}
			}
		}
		w, e := getWork(ctx, tx, project, id)
		if e != nil {
			return e
		}
		readItem := w
		w, e = expireWork(ctx, tx, w, now)
		if e != nil {
			return e
		}
		old := w
		if w.Status == "merging" && action != "merge" && action != "merge/abort" && action != "abort-dispatch/apply" {
			return ErrBadTransition
		}
		// Approval recovery checks precede normal stale version and status checks.
		if strings.HasSuffix(action, "/apply") {
			if g.appr == nil {
				return ErrForbidden
			}

			var requestSnapshot string
			if e := tx.QueryRowContext(ctx, `SELECT snapshot FROM work_events WHERE project_id=? AND item_id=? AND actor=? AND action=? AND detail=?`, project, id, actor, strings.TrimSuffix(action, "/apply")+"/request", r.ApprovalID).Scan(&requestSnapshot); e != nil {
				if errors.Is(e, sql.ErrNoRows) {
					return approvals.ErrMismatch
				}
				return e
			}
			// Expiry is a mutation in this transaction. Approval bindings and
			// recovery guards must use the row read before that mutation.
			bindingItem := readItem
			approved, ae := callApproval(ctx, func(ctx context.Context) (approvals.Request, error) { return g.appr.Get(ctx, r.ApprovalID) })
			if ae != nil {
				return ae
			}
			if approved.State == approvals.Consumed {
				bindingItem, ae = decodeWorkSnapshot(requestSnapshot)
				if ae != nil {
					return ae
				}
			}

			binding, e = workApprovalBinding(actor, bindingItem, action, r)
			if e != nil {
				return e
			}
			consumer = workConsumerRef(r.ApprovalID, binding, readItem)
			recovering, e = g.checkApproval(ctx, r.ApprovalID, binding, consumer)
			if e != nil {
				return e
			}
		}
		leased := action == "renew" || action == "release" || action == "submit" || action == "block" && r.LeaseToken != ""
		// If-Match describes the row the caller could read. Lazy expiry and
		// the requested mutation still commit atomically against that row.
		if action != "claim" && !leased && r.Version != readItem.Version {
			return ErrWorkStaleVersion
		}
		if terminal(w.Status) {
			return ErrBadTransition
		}
		eventGate, eventResult, eventDetail := gate, r.Result, r.Detail
		if r.Reason != "" {
			eventDetail = r.Reason
		}
		switch action {
		case "claim":
			if w.Status != "open" && w.Status != "changes_requested" {
				if w.Status == "claimed" {
					return ErrAlreadyClaimed
				}
				return ErrBadTransition
			}
			if gateAgent(ctx, tx, w, actor) {
				return ErrForbidden
			}
			if !depsReady(ctx, tx, w) {
				return ErrBadTransition
			}
			if !workPreferred(ctx, tx, w, actor, now) {
				return ErrAlreadyClaimed
			}
			if w.Attempts >= w.MaxAttempts {
				w, e = blockWorkAttemptLimit(ctx, tx, w, now)
				if e != nil {
					return e
				}
				out = w
				operationErr = ErrBadTransition
				return nil
			}
			var n int
			if e := tx.QueryRowContext(ctx, `SELECT count(*) FROM work_items WHERE claimant=? AND status='claimed' AND lease_expires_at>?`, actor, now).Scan(&n); e != nil {
				return e
			}
			if n >= 5 {
				return ErrQuota
			}
			h, _ := leaseHash(r.LeaseToken)
			if e := tx.QueryRowContext(ctx, `SELECT count(*) FROM work_events WHERE item_id=? AND action='claim' AND json_extract(snapshot,'$.lease_token_sha256')=?`, id, h).Scan(&n); e != nil {
				return e
			}
			if n > 0 {
				return ErrLeaseLost
			}
			w.Status = "claimed"
			w.Epoch++
			w.Attempts++
			w.Claimant = actor
			w.ClaimedAt = now
			w.LeaseTokenSHA256 = h
			w.LeaseExpiresAt = now + leaseDuration(r.LeaseS)
		case "renew", "release", "submit":
			if e := checkLease(w, actor, r, now); e != nil {
				operationErr = e
				out = w
				return nil
			}
			switch action {
			case "renew":
				end := now + leaseDuration(r.LeaseS)
				limit := w.ClaimedAt + 43200000
				if end > limit {
					end = limit
				}
				if end <= now {
					operationErr = ErrLeaseLost
					out = w
					return nil
				}
				w.LeaseExpiresAt = end
			case "release":
				w.Status, e = releaseStatus(ctx, tx, w)
				if e != nil {
					return e
				}
				clearLease(&w)
			case "submit":
				if w.Kind == "code" {
					if !workSHA.MatchString(r.Head) || r.Branch != "work/"+w.ID {
						return ErrBadBody
					}
				} else if !workDigest.MatchString(r.Head) || r.Branch != "" {
					return ErrBadBody
				}
				w.Head = r.Head
				w.Branch = r.Branch
				w.Submission++
				w.Status = "in_review"
				clearLease(&w)
				if e := clearGates(ctx, tx, id); e != nil {
					return e
				}
			}
		case "gate":
			if w.Status != "in_review" && w.Status != "approved" {
				return ErrBadTransition
			}
			if r.Head != w.Head || r.Submission != w.Submission || gate == "merge_yes" && r.TargetBranch != w.TargetBranch {
				return ErrStaleHead
			}
			if !isGate(gate) || !contains(w.GatesRequired, gate) || r.Result != "pass" && r.Result != "fail" {
				return ErrBadBody
			}
			if actor == w.Claimant {
				return ErrForbidden
			}
			var n int
			if e := tx.QueryRowContext(ctx, `SELECT count(*) FROM work_events WHERE item_id=? AND action='submit' AND head=? AND actor=?`, id, w.Head, actor).Scan(&n); e != nil {
				return e
			}
			if n > 0 {
				return ErrForbidden
			}
			target := "gate:" + gate
			if gate == "merge_yes" {
				target = "merge"
			}
			if gate == "accept" && actor == w.Owner {
			} else if e := workOwner(ctx, tx, actor, project, target); e != nil {
				return e
			}
			if (gate == "merge_yes" || gate == "accept") && w.Status != "approved" {
				return ErrBadTransition
			}
			if e := setWorkGate(ctx, tx, w, actor, gate, r.Result, r.Detail, "", now); e != nil {
				return e
			}
			if r.Result == "fail" {
				w.Status = "changes_requested"
			} else if e := recomputeWork(ctx, tx, &w); e != nil {
				return e
			}
		case "block":
			if w.Status == "blocked" {
				return ErrBadTransition
			}
			if r.LeaseToken != "" {
				if e := checkLease(w, actor, r, now); e != nil {
					return e
				}
			} else if actor != w.Owner {
				return ErrForbidden
			}
			if strings.TrimSpace(r.Reason) == "" {
				return ErrBadBody
			}
			w.BlockedFrom = w.Status
			w.BlockedReason = r.Reason
			w.Status = "blocked"
			clearLease(&w)
		case "unblock":
			if w.Status != "blocked" {
				return ErrBadTransition
			}
			if actor != w.Owner {
				return ErrForbidden
			}
			switch w.BlockedFrom {
			case "open", "claimed":
				w.Status = "open"
			case "changes_requested":
				w.Status = "changes_requested"
			case "in_review", "approved":
				var sub int64
				if e := tx.QueryRowContext(ctx, `SELECT submission FROM work_events WHERE item_id=? AND action='block' ORDER BY seq DESC LIMIT 1`, id).Scan(&sub); e != nil {
					return e
				}
				if sub != w.Submission {
					w.Status = "changes_requested"
				} else {
					w.Status = "in_review"
					if e := recomputeWork(ctx, tx, &w); e != nil {
						return e
					}
				}
			default:
				return ErrBadTransition
			}
			w.Attempts = 0
			w.BlockedFrom = ""
			w.BlockedReason = ""
		case "send-back":
			if w.Status != "approved" {
				return ErrBadTransition
			}
			if actor != w.Owner {
				if e := workOwner(ctx, tx, actor, project, "merge"); e != nil {
					return e
				}
			}
			if strings.TrimSpace(r.Reason) == "" {
				return ErrBadBody
			}
			w.Status = "changes_requested"
		case "edit":
			if e := editWork(ctx, tx, actor, &w, r, false); e != nil {
				return e
			}
		case "lower-gates/apply":
			if e := editWork(ctx, tx, actor, &w, r, true); e != nil {
				return e
			}
			consume = true
		case "merge-yes/apply":
			if w.Status != "approved" {
				return ErrBadTransition
			}
			eventGate = "merge_yes"
			eventResult = "pass"
			if e := setWorkGate(ctx, tx, w, actor, eventGate, eventResult, "", r.ApprovalID, now); e != nil {
				return e
			}
			consume = true
		case "merge/begin":
			if w.Status != "approved" || w.Kind != "code" {
				return ErrBadTransition
			}
			if e := workOwner(ctx, tx, actor, project, "merge"); e != nil {
				return e
			}
			if r.Head != w.Head || r.Submission != w.Submission || r.TargetBranch != w.TargetBranch {
				return ErrStaleHead
			}
			if !workSHA.MatchString(r.TargetTip) {
				return ErrBadBody
			}
			ok, e := allGates(ctx, tx, w, true)
			if e != nil {
				return e
			}
			if !ok || !contains(w.GatesRequired, "merge_yes") {
				return ErrBadTransition
			}
			w.DispatchID, e = randomDispatch()
			if e != nil {
				return e
			}
			w.Status = "merging"
			w.DispatchBy = actor
			w.DispatchTargetTip = r.TargetTip
			w.DispatchExpiresAt = now + 900000
		case "merge", "merge/abort":
			if r.DispatchID != w.DispatchID {
				return ErrWorkStaleVersion
			}
			if w.Status != "merging" {
				return ErrBadTransition
			}
			if w.DispatchBy != actor {
				return ErrForbidden
			}
			if action == "merge" {
				if r.Submission != w.Submission || r.Head != w.Head || r.TargetBranch != w.TargetBranch || r.TargetTip != w.DispatchTargetTip {
					return ErrStaleHead
				}
				if !workSHA.MatchString(r.MergeCommit) {
					return ErrBadBody
				}
				if g.workMergeVerifier == nil {
					return ErrForbidden
				}
				if e := g.workMergeVerifier(ctx, project, r.MergeCommit, w.DispatchTargetTip, w.Head); e != nil {
					return e
				}
				w.Status = "merged"
				w.MergeCommit = r.MergeCommit
			} else {
				if strings.TrimSpace(r.Reason) == "" {
					return ErrBadBody
				}
				w.Status = "approved"
			}
			clearDispatch(&w)
		case "abort-dispatch/apply":
			if w.Status != "merging" {
				return ErrBadTransition
			}
			w.Status = "approved"
			clearDispatch(&w)
			consume = true
		case "done":
			if w.Status != "approved" || w.Kind != "noncode" {
				return ErrBadTransition
			}
			if actor != w.Owner {
				if e := workOwner(ctx, tx, actor, project, "gate:accept"); e != nil {
					return e
				}
			}
			ok, e := allGates(ctx, tx, w, true)
			if e != nil {
				return e
			}
			if !ok {
				return ErrBadTransition
			}
			w.Status = "done"
		default:
			return ErrBadTransition
		}
		if e := validateWork(w); e != nil {
			return e
		}
		approval, bindingHash := "", ""
		if consume {
			approval = r.ApprovalID
			b, _ := json.Marshal(binding)
			bindingHash = approvals.HashPayload(b)
		}
		if e := recordWork(ctx, tx, old, w, actor, action, eventGate, r.RequestID, hash, eventDetail, eventResult, approval, bindingHash, now); e != nil {
			return e
		}
		w.Version++
		w.UpdatedAt = now
		out = w
		return nil
	}, finishFn)
	if err == nil {
		err = operationErr
	}
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		err = ErrBusy
	}
	return
}

func editWork(ctx context.Context, tx *sql.Tx, actor string, w *WorkItem, r WorkRequest, lower bool) error {
	kindChanged := r.Kind != "" && r.Kind != w.Kind
	substantive := r.Spec != nil || r.Acceptance != nil || kindChanged || r.TargetBranch != "" && r.TargetBranch != w.TargetBranch || r.DependsOn != nil
	content := substantive || r.Kind != "" || r.TargetBranch != "" || r.SkillTags != nil || r.Title != "" || r.Reason != ""
	if !content && r.Risky == nil && r.GatesRequired == nil {
		return ErrBadBody
	}
	if content {
		if w.Status != "open" && w.Status != "blocked" && w.Status != "changes_requested" {
			return ErrBadTransition
		}
		if actor != w.Owner {
			return ErrForbidden
		}
	}
	if r.Spec != nil {
		w.Spec = *r.Spec
	}
	if r.Acceptance != nil {
		w.Acceptance = *r.Acceptance
	}
	if r.Kind != "" {
		w.Kind = r.Kind
	}
	if r.TargetBranch != "" {
		w.TargetBranch = r.TargetBranch
	}
	if r.Title != "" {
		w.Title = r.Title
	}
	if r.SkillTags != nil {
		w.SkillTags = canonicalOwners(r.SkillTags)
	}
	if r.DependsOn != nil {
		w.DependsOn = canonicalOwners(r.DependsOn)
		for _, d := range w.DependsOn {
			if d == w.ID {
				return ErrBadBody
			}
			dep, e := getWork(ctx, tx, w.ProjectID, d)
			if e != nil {
				return e
			}
			if dep.ID == w.ID || workDependsOn(ctx, tx, w.ProjectID, dep.ID, w.ID, map[string]bool{}) {
				return ErrBadBody
			}
		}
	}
	if r.Reason != "" {
		w.BlockedReason = r.Reason
	}
	if substantive {
		w.Submission++
		if e := clearGates(ctx, tx, w.ID); e != nil {
			return e
		}
	}
	if kindChanged || r.Risky != nil || r.GatesRequired != nil {
		if terminal(w.Status) || w.Status == "merging" {
			return ErrBadTransition
		}
		if !lower && (r.Risky != nil || r.GatesRequired != nil) {
			if e := workOwner(ctx, tx, actor, w.ProjectID, "work"); e != nil {
				return e
			}
		}
		risky := w.Risky
		if r.Risky != nil {
			risky = *r.Risky
		}
		gates := w.GatesRequired
		if r.GatesRequired != nil {
			gates = canonicalOwners(r.GatesRequired)
		}
		if kindChanged {
			// A new kind adds its profile without discarding requirements from
			// the old policy. Only a separate Operator-approved lowering may do that.
			gates = canonicalOwners(append(append([]string{}, gates...), profile(w.Kind, risky)...))
		}
		if risky && !contains(gates, "probe") {
			gates = append(append([]string{}, gates...), "probe")
		}
		if !lower {
			if w.Risky && !risky {
				return ErrForbidden
			}
			for _, g := range w.GatesRequired {
				if !contains(gates, g) {
					return ErrForbidden
				}
			}
		}
		w.Risky = risky
		w.GatesRequired = gates
		if e := recomputeWork(ctx, tx, w); e != nil {
			return e
		}
	}
	return nil
}

func workApprovalBinding(actor string, w WorkItem, action string, r WorkRequest) (approvals.Binding, error) {
	payload := map[string]any{"project": w.ProjectID, "item": w.ID}
	name := ""
	switch strings.TrimSuffix(strings.TrimSuffix(action, "/apply"), "/request") {
	case "merge-yes":
		name = "work.merge"
		payload["submission"] = w.Submission
		payload["head"] = w.Head
		payload["target_branch"] = w.TargetBranch
	case "abort-dispatch":
		name = "work.abort_dispatch"
		payload["dispatch_id"] = w.DispatchID
		payload["dispatch_by"] = w.DispatchBy
		payload["submission"] = w.Submission
		payload["head"] = w.Head
		payload["target_branch"] = w.TargetBranch
		payload["dispatch_target_tip"] = w.DispatchTargetTip
	case "lower-gates":
		if r.Risky == nil || r.GatesRequired == nil {
			return approvals.Binding{}, ErrBadBody
		}
		name = "work.lower_gates"
		payload["item_version"] = w.Version
		payload["gates_required"] = canonicalOwners(r.GatesRequired)
		payload["risky"] = *r.Risky
	default:
		return approvals.Binding{}, ErrBadBody
	}
	data, _ := json.Marshal(payload)
	return approvals.Binding{Actor: actor, Project: w.ProjectID, Target: "work:" + w.ID, Action: name, PayloadHash: approvals.HashPayload(data)}, nil
}
func workConsumerRef(id string, b approvals.Binding, w WorkItem) string {
	data, _ := json.Marshal(struct {
		ID      string
		Binding approvals.Binding
		Item    string
		Version int64
	}{id, b, w.ID, w.Version})
	return "work:" + approvals.HashPayload(data)
}

// RequestWorkApproval journals the pending request without mutating the item or
// consuming the approval. The current item version is the lower-policy guard.
func (g *Guard) RequestWorkApproval(ctx context.Context, actor, project, item, action string, r WorkRequest) (out approvals.Request, err error) {
	if g.appr == nil {
		return out, ErrForbidden
	}
	if err = workRequestValid(r); err != nil {
		return
	}
	if err = validateID(project); err != nil {
		return
	}
	if err = validateID(item); err != nil {
		return
	}
	hash := workFingerprint(project, item, action, "", r)
	err = g.withAgent(ctx, actor, func(ctx context.Context, tx *sql.Tx) error {
		if e := authorizeWorkApproval(ctx, tx, actor, project, item, action, r); e != nil {
			return e
		}
		if _, ok, e := replayWork(ctx, tx, actor, r.RequestID, project, item, action, "", hash); e != nil {
			return e
		} else if ok {
			var id string
			if e := tx.QueryRowContext(ctx, `SELECT detail FROM work_events WHERE actor=? AND request_id=?`, actor, r.RequestID).Scan(&id); e != nil {
				return e
			}
			var e error
			out, e = callApproval(ctx, func(ctx context.Context) (approvals.Request, error) { return g.appr.Get(ctx, id) })
			return e
		}
		w, e := getWork(ctx, tx, project, item)
		if e != nil {
			return e
		}
		if r.Version != w.Version {
			return ErrWorkStaleVersion
		}
		switch action {
		case "merge-yes/request":
			if w.Status != "approved" {
				return ErrBadTransition
			}
			if r.Submission != w.Submission || r.Head != w.Head || r.TargetBranch != w.TargetBranch {
				return ErrStaleHead
			}
		case "abort-dispatch/request":
			if w.Status != "merging" {
				return ErrBadTransition
			}
			if r.DispatchID != w.DispatchID {
				return ErrWorkStaleVersion
			}
		case "lower-gates/request":
			if w.Status == "merging" || terminal(w.Status) {
				return ErrBadTransition
			}
			if r.Risky == nil || r.GatesRequired == nil {
				return ErrBadBody
			}
			// Validate the proposed policy without executing editWork's
			// transactional side effects, such as clearing current gates.
			copy := w
			copy.Risky = *r.Risky
			copy.GatesRequired = canonicalOwners(r.GatesRequired)
			if copy.Risky && !contains(copy.GatesRequired, "probe") {
				copy.GatesRequired = append(copy.GatesRequired, "probe")
			}
			if e := validateWork(copy); e != nil {
				return e
			}
		default:
			return ErrBadBody
		}
		b, e := workApprovalBinding(actor, w, action, r)
		if e != nil {
			return e
		}
		out, e = callApproval(ctx, func(ctx context.Context) (approvals.Request, error) {
			return g.appr.Create(ctx, b, "Approve "+action+" for "+w.ID, approvalTTL)
		})
		if e != nil {
			return e
		}
		now := g.store.now().UTC().UnixMilli()
		return appendWorkEvent(ctx, tx, w, w, actor, action, "", r.RequestID, hash, out.ID, "", "", "", now)
	})
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		err = ErrBusy
	}
	return
}

func workDependsOn(ctx context.Context, tx *sql.Tx, project, id, target string, seen map[string]bool) bool {
	if id == target {
		return true
	}
	if seen[id] {
		return false
	}
	seen[id] = true
	w, e := getWork(ctx, tx, project, id)
	if e != nil {
		return true
	}
	for _, d := range w.DependsOn {
		if workDependsOn(ctx, tx, project, d, target, seen) {
			return true
		}
	}
	return false
}

func workPreferred(ctx context.Context, tx *sql.Tx, w WorkItem, actor string, now int64) bool {
	ok, e := claimPreferred(ctx, tx, w, actor, now)
	return e == nil && ok
}

// newWorkID encodes the server timestamp and 80 random bits as a ULID.
func newWorkID(now int64) (string, error) {
	var b [16]byte
	for i := 5; i >= 0; i-- {
		b[i] = byte(now)
		now >>= 8
	}
	if _, e := rand.Read(b[6:]); e != nil {
		return "", e
	}
	n := new(big.Int).SetBytes(b[:])
	const alphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	var out [26]byte
	for i := 25; i >= 0; i-- {
		out[i] = alphabet[n.Uint64()&31]
		n.Rsh(n, 5)
	}
	return string(out[:]), nil
}
