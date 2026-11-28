package projectstate

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Audacity88/eyrie-router/internal/approvals"
)

// Guard is the agent write boundary. Callers must get agentID from
// Authenticate, never from an untrusted actor field or a project record.
// The raw Store remains trusted infrastructure and must not be exposed to agents.
type Guard struct {
	store             *Store
	appr              *approvals.Store
	workMergeVerifier WorkMergeVerifier
}

func NewGuard(store *Store, appr *approvals.Store) *Guard {
	return &Guard{store: store, appr: appr}
}

const approvalTTL = 72 * time.Hour

// ErrApprovalQuota means the requester or project pending state approval
// limit was reached, across owner changes and decided marks.
var ErrApprovalQuota = errors.New("projectstate: pending approval quota exceeded")

// createStateApproval checks both quotas and inserts in one approvals
// transaction, after validation releases the state write lock.
func (g *Guard) createStateApproval(ctx context.Context, binding approvals.Binding, summary string) (approvals.Request, error) {
	r, err := callApproval(ctx, func(ctx context.Context) (approvals.Request, error) {
		return g.appr.CreateState(ctx, binding, summary, approvalTTL)
	})
	if errors.Is(err, approvals.ErrStateQuota) {
		return approvals.Request{}, ErrApprovalQuota
	}
	return r, err
}

// ErrReconcile means a consumed approval cannot recover against newer state.
// It retains ErrAlreadyConsumed compatibility for callers handling replays.
var ErrReconcile = validationError("recovery state changed; reconcile the approved change", approvals.ErrAlreadyConsumed)

// withAgent checks identity under the same immediate transaction as the write.
// This also serializes against revocation and owner changes on other handles.
func (g *Guard) withAgent(ctx context.Context, agentID string, fn func(context.Context, *sql.Tx) error) error {
	return g.withAgentFinish(ctx, agentID, writeRetryBudget, fn, nil)
}

func (g *Guard) withAgentFinish(ctx context.Context, agentID string, budget time.Duration, fn func(context.Context, *sql.Tx) error, finish func(context.Context) error) error {
	return g.store.writeTransaction(ctx, budget, func(ctx context.Context, tx *sql.Tx) error {
		if err := requireAgent(ctx, tx, agentID); err != nil {
			return err
		}
		return fn(ctx, tx)
	}, finish)
}

// OperatorDecider is the exact identity SPS-6 must pass to approvals.Decide.
const OperatorDecider = "operator"

func (g *Guard) checkApproval(ctx context.Context, id string, binding approvals.Binding, consumerRef string) (bool, error) {
	approved, err := callApproval(ctx, func(ctx context.Context) (approvals.Request, error) {
		return g.appr.Get(ctx, id)
	})
	if err != nil {
		return false, err
	}
	recovering := approved.State == approvals.Consumed
	// A refused replay must identify a foreign action before reporting expiry
	// or ordering. The version-bearing consumer reference alone cannot tell a
	// foreign reference from an intervening project write.
	if recovering && approved.Binding != binding {
		return false, approvals.ErrMismatch
	}
	switch approved.State {
	case approvals.Consumed:
		if !approved.ExpiresAt.After(g.store.now().UTC()) {
			return false, validationError("recovery expired; reconcile the approved change", approvals.ErrExpired)
		}
		if approved.ConsumerRef != consumerRef {
			return false, ErrReconcile
		}
	case approvals.Expired:
		return false, approvals.ErrExpired
	case approvals.Approved:
	default:
		return false, approvals.ErrNotApproved
	}
	if approved.DecidedBy != OperatorDecider {
		return false, ErrForbidden
	}
	if approved.Binding != binding {
		return false, approvals.ErrMismatch
	}
	return recovering, nil
}

func (g *Guard) consumeApproval(ctx context.Context, id string, binding approvals.Binding, consumerRef string, recovering bool) error {
	approved, err := callApproval(ctx, func(ctx context.Context) (approvals.Request, error) {
		// ConsumeFor first accesses this context after acquiring its mutex.
		// Before that boundary callApproval can still fence a cancelled call.
		finishCtx := &approvalFinishContext{Context: ctx}
		defer finishCtx.close()
		return g.appr.ConsumeFor(finishCtx, id, binding, consumerRef)
	})
	if err != nil {
		return err
	}
	if approved.DecidedBy != OperatorDecider {
		return ErrForbidden
	}
	// A recovery can expire while waiting on the approvals database. Check
	// again before allowing the state COMMIT. First consumption retains the
	// approvals store's atomic expiry check and disconnect semantics.
	if recovering && !approved.ExpiresAt.After(g.store.now().UTC()) {
		return validationError("recovery expired; reconcile the approved change", approvals.ErrExpired)
	}
	return nil
}

func ownerTarget(target string) error {
	switch target {
	case "work", "merge", "gate:astra", "gate:tests", "gate:dow", "gate:probe", "gate:rubric", "gate:accept", "approver":
		return nil
	}
	if target == "owners" || target == "decisions" {
		return ErrBadSection
	}
	return validateSection(target)
}

// canonicalOwners normalizes the payload before binding and semantic validation.
func canonicalOwners(owners []string) []string {
	set := make(map[string]bool, len(owners))
	for _, id := range owners {
		set[id] = true
	}
	out := make([]string, 0, len(set))
	for id := range set {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

func validateOwners(owners []string) error {
	if len(owners) > 20 {
		return errors.New("projectstate: at most 20 owners allowed")
	}
	for _, id := range owners {
		if err := validateID(id); err != nil {
			return err
		}
	}
	return nil
}

func ownerBinding(requesterID, projectID, target string, owners []string) approvals.Binding {
	payload, _ := json.Marshal(struct {
		Project string   `json:"project"`
		Target  string   `json:"target"`
		Owners  []string `json:"owners"`
	}{projectID, target, owners})
	return approvals.Binding{Actor: requesterID, Project: projectID, Target: "projectstate:" + target,
		Action: "projectstate.set_owners", PayloadHash: approvals.HashPayload(payload)}
}

func (g *Guard) RequestOwnerChange(ctx context.Context, requesterID, projectID, target string, owners []string) (approvals.Request, error) {
	canonical := canonicalOwners(owners)
	err := g.withAgent(ctx, requesterID, func(ctx context.Context, tx *sql.Tx) error {
		if err := validateID(projectID); err != nil {
			return err
		}
		if err := ownerTarget(target); err != nil {
			return err
		}
		if err := validateOwners(canonical); err != nil {
			return err
		}
		if _, err := getProject(ctx, tx, projectID); err != nil {
			return err
		}
		for _, id := range canonical {
			if err := requireAgent(ctx, tx, id); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return approvals.Request{}, err
	}

	display := strings.Join(canonical, ", ")
	if len(canonical) == 0 {
		display = "(none)"
	}
	return g.createStateApproval(ctx, ownerBinding(requesterID, projectID, target, canonical),
		fmt.Sprintf("Set owners of %s %s to %s", projectID, target, display))
}

// ApplyOwnerChange validates and writes state before consuming the approval.
// Cancellation before consumption rolls back without using Operator's approval.
// Consumption and COMMIT survive a later disconnect, with bounded deadlines.
// Lock order is state DB, then approvals DB. ConsumeFor permits recovery after
// a failed COMMIT by retrying this exact server-bound change.
func (g *Guard) ApplyOwnerChange(ctx context.Context, approvalID, requesterID, projectID, target string, owners []string) (Change, error) {
	canonical := canonicalOwners(owners)
	binding := ownerBinding(requesterID, projectID, target, canonical)
	var change Change
	var consumerRef string
	var recovering bool
	err := g.withAgentFinish(ctx, requesterID, rightsRetryBudget, func(ctx context.Context, tx *sql.Tx) error {
		// An already committed owner change must not be applied twice or
		// overwrite a subsequent change. The immutable audit event is proof.
		var applied int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM changes WHERE project_id = ? AND section = 'owners' AND actor = 'operator' AND summary = ?`,
			projectID, fmt.Sprintf("owners of %s set (approval %s)", target, approvalID)).Scan(&applied); err != nil {
			return err
		}
		if applied != 0 {
			return approvals.ErrAlreadyConsumed
		}
		project, projectErr := getProject(ctx, tx, projectID)
		consumerRef = approvalConsumerRef(approvalID, binding, project.Version)
		var err error
		recovering, err = g.checkApproval(ctx, approvalID, binding, consumerRef)
		if err != nil {
			return err
		}
		if err := validateID(projectID); err != nil {
			return err
		}
		if err := ownerTarget(target); err != nil {
			return err
		}
		if err := validateOwners(canonical); err != nil {
			return err
		}
		if projectErr != nil {
			return projectErr
		}
		for _, id := range canonical {
			if err := requireAgent(ctx, tx, id); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM owners WHERE project_id = ? AND target = ?`, projectID, target); err != nil {
			return err
		}
		for _, id := range canonical {
			if _, err := tx.ExecContext(ctx, `INSERT INTO owners (project_id, target, agent_id) VALUES (?, ?, ?)`, projectID, target, id); err != nil {
				return err
			}
		}
		body, err := renderOwners(ctx, tx, projectID)
		if err != nil {
			return err
		}
		_, change, err = g.renderSection(ctx, tx, projectID, "owners", body, "operator",
			fmt.Sprintf("owners of %s set (approval %s)", target, approvalID))
		return err
	}, func(ctx context.Context) error {
		return g.consumeApproval(ctx, approvalID, binding, consumerRef, recovering)
	})
	if err != nil {
		return Change{}, err
	}
	return change, nil
}

func renderOwners(ctx context.Context, tx *sql.Tx, projectID string) (string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT target, agent_id FROM owners WHERE project_id = ? ORDER BY agent_id`, projectID)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	byTarget := make(map[string][]string)
	for rows.Next() {
		var target, id string
		if err := rows.Scan(&target, &id); err != nil {
			return "", err
		}
		byTarget[target] = append(byTarget[target], id)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	targets := make([]string, 0, len(byTarget))
	for target := range byTarget {
		targets = append(targets, target)
	}
	sort.Slice(targets, func(i, j int) bool {
		a, b := ownerTargetOrder(targets[i]), ownerTargetOrder(targets[j])
		if a == b {
			return targets[i] < targets[j]
		}
		return a < b
	})
	lines := make([]string, 0, len(targets))
	for _, target := range targets {
		lines = append(lines, "- "+target+": "+strings.Join(byTarget[target], ", "))
	}
	return strings.Join(lines, "\n"), nil
}

func ownerTargetOrder(target string) int {
	switch target {
	case "work":
		return 1000
	case "merge":
		return 1001
	case "gate:astra":
		return 1002
	case "gate:tests":
		return 1003
	case "gate:probe":
		return 1004
	case "gate:rubric":
		return 1005
	case "gate:accept":
		return 1006
	case "approver":
		return 1007
	case "gate:dow":
		return 1008
	}
	return sectionOrder(target)
}

func authorizeWrite(ctx context.Context, tx *sql.Tx, agentID, projectID, target, actor string) error {
	if actor != "" && actor != agentID || target == "owners" || target == "decisions" {
		return ErrForbidden
	}
	if err := ownerTarget(target); err != nil {
		return err
	}
	ancestor := target
	if strings.HasPrefix(target, "state/") {
		ancestor = "state"
	}
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM owners WHERE project_id = ? AND agent_id = ? AND target IN (?, ?)`,
		projectID, agentID, target, ancestor).Scan(&count); err != nil {
		return err
	}
	if count == 0 {
		return ErrForbidden
	}
	return nil
}

func (g *Guard) PutSection(ctx context.Context, agentID string, req PutRequest) (Section, Change, error) {
	var section Section
	var change Change
	err := g.withAgent(ctx, agentID, func(ctx context.Context, tx *sql.Tx) error {
		if err := authorizeWrite(ctx, tx, agentID, req.ProjectID, req.Section, req.Actor); err != nil {
			return err
		}
		req.Actor = agentID
		var err error
		section, change, err = g.writeSection(ctx, tx, req, 0, false, false)
		return err
	})
	if err != nil {
		return Section{}, Change{}, err
	}
	return section, change, nil
}

func (g *Guard) Revert(ctx context.Context, agentID string, req RevertRequest) (Section, Change, error) {
	var section Section
	var change Change
	err := g.withAgent(ctx, agentID, func(ctx context.Context, tx *sql.Tx) error {
		if err := authorizeWrite(ctx, tx, agentID, req.ProjectID, req.Section, req.Actor); err != nil {
			return err
		}
		if req.Summary == "" {
			req.Summary = fmt.Sprintf("revert to v%d", req.ToVersion)
		}
		var err error
		section, change, err = g.writeSection(ctx, tx, PutRequest{ProjectID: req.ProjectID, Section: req.Section,
			Actor: agentID, Summary: req.Summary, BasedOn: req.BasedOn}, req.ToVersion, true, false)
		return err
	})
	if err != nil {
		return Section{}, Change{}, err
	}
	return section, change, nil
}

func currentSection(ctx context.Context, tx *sql.Tx, projectID, name string) (Section, error) {
	section, err := scanSection(tx.QueryRowContext(ctx, `SELECT section, body, version, actor, ts FROM sections WHERE project_id = ? AND section = ?`, projectID, name))
	if errors.Is(err, sql.ErrNoRows) {
		return Section{Name: name}, nil
	}
	return section, err
}

// AppendOpenItem permits contributions without granting replacement rights.
// Reads and writes share an immediate transaction, so concurrent appenders
// normally cannot become stale. A stale attempt is retried at most five times.
func (g *Guard) AppendOpenItem(ctx context.Context, agentID, projectID, text string) (Section, Change, error) {
	var section Section
	var change Change
	var err error
	for attempt := 0; attempt <= 5; attempt++ {
		err = g.withAgent(ctx, agentID, func(ctx context.Context, tx *sql.Tx) error {
			if strings.ContainsAny(text, "\r\n\u0085\u2028\u2029") {
				return validationError("text must be a single line", ErrBadBody)
			}
			if len(text) < 1 || len(text) > 500 {
				return ErrBadBody
			}
			if err := validateLiteralText(text, false); err != nil {
				return err
			}
			if err := validateBody(text); err != nil {
				return err
			}
			current, err := currentSection(ctx, tx, projectID, "open_items")
			if err != nil {
				return err
			}
			body := current.Body
			if body != "" && !strings.HasSuffix(body, "\n") {
				body += "\n"
			}
			line := fmt.Sprintf("- [ ] %s (%s, %s)", literalDecisionText(text), agentID, g.store.now().UTC().Format("2006-01-02"))
			if err := checkOpenItemQuota(ctx, tx, agentID, projectID, current.Body, line); err != nil {
				return err
			}
			body += line
			section, change, err = g.writeSection(ctx, tx, PutRequest{ProjectID: projectID, Section: "open_items",
				Actor: agentID, Body: body, BasedOn: current.Version, Summary: "open item added by " + agentID}, 0, false, false)
			return err
		})
		if !errors.Is(err, ErrStale) {
			break
		}
	}
	if err != nil {
		return Section{}, Change{}, err
	}
	return section, change, nil
}

// Decision is information about a proposal and Operator's recorded decision. Its
// text is never interpreted as an instruction or an approval.
type Decision struct {
	ID         string    `json:"id"`
	ProjectID  string    `json:"project_id"`
	Text       string    `json:"text"`
	Status     string    `json:"status"`
	ProposedBy string    `json:"proposed_by"`
	DecidedBy  string    `json:"decided_by"`
	Evidence   string    `json:"evidence"`
	CreatedAt  time.Time `json:"created_at"`
	DecidedAt  time.Time `json:"decided_at"`
}

var decisionLineBreaks = strings.NewReplacer("\r\n", "\n", "\r", "\n", "\u0085", "\n", "\u2028", "\n", "\u2029", "\n")

// validateLiteralText rejects invisible direction/identity changes and controls.
// Decisions retain their existing paragraph line breaks; items are single-line.
func validateLiteralText(text string, multiline bool) error {
	for _, r := range text {
		if multiline && strings.ContainsRune("\r\n\u0085\u2028\u2029", r) {
			continue
		}
		if unicode.IsControl(r) || r >= 0x202a && r <= 0x202e || r >= 0x2066 && r <= 0x2069 ||
			r >= 0x200b && r <= 0x200d || r == 0x2060 || r == 0xfeff {
			return fmt.Errorf("%w: disallowed control or invisible character", ErrBadBody)
		}
	}
	return nil
}

func validateDecisionText(text string) error {
	if len(text) < 1 || len(text) > 1000 || !utf8.ValidString(text) {
		return ErrBadBody
	}
	if err := validateLiteralText(text, true); err != nil {
		return err
	}
	paragraph := decisionLineBreaks.Replace(text)
	for _, line := range strings.Split(paragraph, "\n") {
		if strings.TrimSpace(line) == "" {
			return validationError("text must be a single line", ErrBadBody)
		}
	}
	return validateBody(text)
}

// literalDecisionText keeps a wrapped paragraph inside one Markdown list entry.
// Escape all ASCII punctuation so proposal markup, HTML and entities remain
// literal text. Storage and approval bindings retain the original text.
func literalDecisionText(text string) string {
	var out strings.Builder
	for _, r := range decisionLineBreaks.Replace(text) {
		if r == '\n' {
			out.WriteByte(' ')
			continue
		}
		if r >= '!' && r <= '/' || r >= ':' && r <= '@' || r >= '[' && r <= '`' || r >= '{' && r <= '~' {
			out.WriteByte('\\')
		}
		out.WriteRune(r)
	}
	return out.String()
}

func (g *Guard) ProposeDecision(ctx context.Context, agentID, projectID, text string) (Decision, error) {
	var decision Decision
	err := g.withAgent(ctx, agentID, func(ctx context.Context, tx *sql.Tx) error {
		if err := validateID(projectID); err != nil {
			return err
		}
		if err := validateDecisionText(text); err != nil {
			return err
		}
		if _, err := getProject(ctx, tx, projectID); err != nil {
			return err
		}
		var entropy [8]byte
		if _, err := rand.Read(entropy[:]); err != nil {
			return err
		}
		decision = Decision{ID: "dec_" + hex.EncodeToString(entropy[:]), ProjectID: projectID,
			Text: text, Status: "proposed", ProposedBy: agentID, CreatedAt: g.store.now().UTC()}
		if err := checkDecisionQuota(ctx, tx, decision); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO decisions (id, project_id, text, status, proposed_by, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
			decision.ID, projectID, text, decision.Status, agentID, decision.CreatedAt.UnixNano()); err != nil {
			return err
		}
		return g.renderDecisions(ctx, tx, projectID, "decision proposed by "+agentID, agentID)
	})
	if err != nil {
		return Decision{}, err
	}
	return decision, nil
}

func getDecision(ctx context.Context, tx *sql.Tx, projectID, decisionID string) (Decision, error) {
	var d Decision
	var created, decided int64
	err := tx.QueryRowContext(ctx, `SELECT id, project_id, text, status, proposed_by, decided_by, evidence, created_at, decided_at FROM decisions WHERE project_id = ? AND id = ?`, projectID, decisionID).
		Scan(&d.ID, &d.ProjectID, &d.Text, &d.Status, &d.ProposedBy, &d.DecidedBy, &d.Evidence, &created, &decided)
	if errors.Is(err, sql.ErrNoRows) {
		return Decision{}, ErrNotFound
	}
	if err != nil {
		return Decision{}, err
	}
	d.CreatedAt = time.Unix(0, created).UTC()
	if decided != 0 {
		d.DecidedAt = time.Unix(0, decided).UTC()
	}
	return d, nil
}

func decisionBinding(agentID string, d Decision) approvals.Binding {
	payload, _ := json.Marshal(struct {
		Project    string `json:"project"`
		DecisionID string `json:"decision_id"`
		Text       string `json:"text"`
	}{d.ProjectID, d.ID, d.Text})
	return approvals.Binding{Actor: agentID, Project: d.ProjectID, Target: "projectstate:decisions",
		Action: "projectstate.mark_decided", PayloadHash: approvals.HashPayload(payload)}
}

func (g *Guard) RequestDecided(ctx context.Context, agentID, projectID, decisionID string) (approvals.Request, error) {
	var d Decision
	err := g.withAgent(ctx, agentID, func(ctx context.Context, tx *sql.Tx) error {
		var err error
		d, err = getDecision(ctx, tx, projectID, decisionID)
		if err != nil {
			return err
		}
		if d.Status != "proposed" {
			return ErrBadTransition
		}
		return nil
	})
	if err != nil {
		return approvals.Request{}, err
	}
	return g.createStateApproval(ctx, decisionBinding(agentID, d), "Mark decision "+d.ID+" in "+projectID+" decided")
}

// ApplyDecided validates and renders under the state write lock, then consumes
// immediately before COMMIT. Before consumption, cancellation leaves the approval
// available. After consumption begins, client cancellation cannot roll back state.
// A failed COMMIT can be retried with the same server-derived consumer reference.
func (g *Guard) ApplyDecided(ctx context.Context, approvalID, agentID, projectID, decisionID string) (Decision, error) {
	var d Decision
	var binding approvals.Binding
	var consumerRef string
	var recovering bool
	err := g.withAgentFinish(ctx, agentID, writeRetryBudget, func(ctx context.Context, tx *sql.Tx) error {
		var err error
		d, err = getDecision(ctx, tx, projectID, decisionID)
		if err != nil {
			return err
		}
		if d.Status != "proposed" && d.Evidence == "approval:"+approvalID {
			return approvals.ErrAlreadyConsumed
		}
		binding = decisionBinding(agentID, d)
		project, err := getProject(ctx, tx, projectID)
		if err != nil {
			return err
		}
		consumerRef = approvalConsumerRef(approvalID, binding, project.Version)
		recovering, err = g.checkApproval(ctx, approvalID, binding, consumerRef)
		if err != nil {
			return err
		}
		if d.Status != "proposed" {
			return ErrBadTransition
		}
		d.Status, d.DecidedBy, d.Evidence, d.DecidedAt = "decided", OperatorDecider, "approval:"+approvalID, g.store.now().UTC()
		if _, err := tx.ExecContext(ctx, `UPDATE decisions SET status = ?, decided_by = ?, evidence = ?, decided_at = ? WHERE id = ? AND project_id = ? AND status = 'proposed'`,
			d.Status, d.DecidedBy, d.Evidence, d.DecidedAt.UnixNano(), d.ID, projectID); err != nil {
			return err
		}
		return g.renderDecisions(ctx, tx, projectID, "decision decided (approval "+approvalID+")", OperatorDecider)
	}, func(ctx context.Context) error {
		return g.consumeApproval(ctx, approvalID, binding, consumerRef, recovering)
	})
	if err != nil {
		return Decision{}, err
	}
	return d, nil
}

// Each agent may hold at most eight open proposals and 4 KiB of rendered
// proposal lines per project. Seven agents at their byte quota leave 4 KiB
// for decided entries and the omission marker. Deciding releases this quota.
const (
	MaxOpenDecisionsPerAgent     = 8
	MaxOpenDecisionBytesPerAgent = 4 * 1024
	decisionBodyBudget           = 32768
)

var ErrQuota = errors.New("projectstate: agent open contribution quota exceeded")

func decisionLine(d Decision) string {
	line := fmt.Sprintf("- [%s] %s (proposed by %s, %s", d.Status, literalDecisionText(d.Text), d.ProposedBy, d.CreatedAt.UTC().Format("2006-01-02"))
	if d.Status == "decided" {
		line += "; decided by " + d.DecidedBy + ", evidence " + d.Evidence
	}
	return line + ")"
}

func checkDecisionQuota(ctx context.Context, tx *sql.Tx, proposed Decision) error {
	rows, err := tx.QueryContext(ctx, `SELECT text, created_at FROM decisions WHERE project_id = ? AND proposed_by = ? AND status = 'proposed'`, proposed.ProjectID, proposed.ProposedBy)
	if err != nil {
		return err
	}
	defer rows.Close()
	count, size := 1, len(decisionLine(proposed))+1
	for rows.Next() {
		var text string
		var created int64
		if err := rows.Scan(&text, &created); err != nil {
			return err
		}
		count++
		size += len(decisionLine(Decision{Text: text, Status: "proposed", ProposedBy: proposed.ProposedBy, CreatedAt: time.Unix(0, created)})) + 1
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if count > MaxOpenDecisionsPerAgent || size > MaxOpenDecisionBytesPerAgent {
		return ErrQuota
	}
	return nil
}

func (g *Guard) renderDecisions(ctx context.Context, tx *sql.Tx, projectID, summary, notificationActor string) error {
	// Open proposals first, then newest decided timestamps. rowid breaks clock
	// ties deterministically. Overflow remains in the table and prior history.
	rows, err := tx.QueryContext(ctx, `SELECT status, text, proposed_by, created_at, decided_by, evidence FROM decisions WHERE project_id = ? ORDER BY (status = 'proposed') DESC, CASE WHEN status = 'decided' THEN decided_at ELSE created_at END DESC, rowid DESC`, projectID)
	if err != nil {
		return err
	}
	var lines []string
	size, omitted := 0, 0
	// Reserve enough for the omission count even at SQLite's maximum row count.
	const markerReserve = len("\n- 9223372036854775807 older decisions omitted; full list in history")
	for rows.Next() {
		var d Decision
		var created int64
		if err := rows.Scan(&d.Status, &d.Text, &d.ProposedBy, &created, &d.DecidedBy, &d.Evidence); err != nil {
			_ = rows.Close()
			return err
		}
		d.CreatedAt = time.Unix(0, created)
		line := decisionLine(d)
		if size+len(line)+1 > decisionBodyBudget-markerReserve {
			omitted++
			continue
		}
		lines = append(lines, line)
		size += len(line) + 1
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return err
	}
	if omitted > 0 {
		lines = append(lines, fmt.Sprintf("- %d older decisions omitted; full list in history", omitted))
	}
	_, change, err := g.renderSection(ctx, tx, projectID, "decisions", strings.Join(lines, "\n"), "eyrie", summary)
	if err != nil {
		return err
	}
	// Preserve the system-render audit actor while retaining the authenticated
	// initiator for self-wake suppression. The attribution commits with the change.
	if err := validateID(notificationActor); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO notify_actor(change_seq,agent_id) VALUES(?,?)`, change.Seq, notificationActor)
	return err
}

func (g *Guard) renderSection(ctx context.Context, tx *sql.Tx, projectID, name, body, actor, summary string) (Section, Change, error) {
	current, err := currentSection(ctx, tx, projectID, name)
	if err != nil {
		return Section{}, Change{}, err
	}
	return g.writeSection(ctx, tx, PutRequest{ProjectID: projectID, Section: name, Body: body,
		Actor: actor, Summary: summary, BasedOn: current.Version}, 0, false, true)
}

// writeSection mirrors the SPS-1 write inside the caller's immediate transaction.
// Keeping authorization, row changes, history, and outbox in that transaction
// prevents rights from changing between an eligibility check and a commit.
// Managed renders record approved owner changes even when their body is unchanged.
func (g *Guard) writeSection(ctx context.Context, tx *sql.Tx, req PutRequest, revertOf uint64, revert, allowUnchanged bool) (Section, Change, error) {
	if err := validateWrite(req.ProjectID, req.Section, req.Actor, req.Summary); err != nil {
		return Section{}, Change{}, err
	}
	if !revert {
		if err := validateBody(req.Body); err != nil {
			return Section{}, Change{}, err
		}
	}
	p, err := getProject(ctx, tx, req.ProjectID)
	if err != nil {
		return Section{}, Change{}, err
	}
	current, err := scanSection(tx.QueryRowContext(ctx, `SELECT section, body, version, actor, ts
		FROM sections WHERE project_id = ? AND section = ?`, req.ProjectID, req.Section))
	if errors.Is(err, sql.ErrNoRows) {
		current = Section{Name: req.Section}
	} else if err != nil {
		return Section{}, Change{}, err
	}
	if current.Version != req.BasedOn {
		return Section{}, Change{}, &StaleError{Current: current}
	}
	if revert {
		if revertOf == 0 || revertOf > math.MaxInt64 {
			return Section{}, Change{}, ErrNotFound
		}
		err := tx.QueryRowContext(ctx, `SELECT body FROM section_history WHERE project_id = ? AND section = ? AND version = ?`,
			req.ProjectID, req.Section, revertOf).Scan(&req.Body)
		if errors.Is(err, sql.ErrNoRows) {
			return Section{}, Change{}, ErrNotFound
		}
		if err != nil {
			return Section{}, Change{}, err
		}
		if err := validateBody(req.Body); err != nil {
			return Section{}, Change{}, err
		}
	}
	// A missing section and an existing empty section are different states.
	if !allowUnchanged && current.Version != 0 && current.Body == req.Body {
		return Section{}, Change{}, ErrNoChange
	}
	if current.Version >= math.MaxInt64 || p.Version >= math.MaxInt64 {
		return Section{}, Change{}, errors.New("projectstate: version counter exhausted")
	}
	now := g.store.now().UTC()
	next := Section{Name: req.Section, Body: req.Body, Version: req.BasedOn + 1, UpdatedBy: req.Actor, UpdatedAt: now}
	sum := sha256.Sum256([]byte(req.Body))
	change := Change{ProjectID: req.ProjectID, Section: req.Section, FromVersion: req.BasedOn,
		ToVersion: next.Version, ProjectVersion: p.Version + 1, Actor: req.Actor, Summary: req.Summary,
		BodySHA256: hex.EncodeToString(sum[:]), RevertOf: revertOf, TS: now}
	if _, err := tx.ExecContext(ctx, `INSERT INTO sections (project_id, section, body, version, actor, ts) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (project_id, section) DO UPDATE SET body = excluded.body, version = excluded.version, actor = excluded.actor, ts = excluded.ts`,
		req.ProjectID, req.Section, req.Body, next.Version, req.Actor, now.UnixNano()); err != nil {
		return Section{}, Change{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE projects SET version = ?, updated_at = ? WHERE id = ?`,
		change.ProjectVersion, now.UnixNano(), req.ProjectID); err != nil {
		return Section{}, Change{}, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO section_history (project_id, section, version, body, actor, ts) VALUES (?, ?, ?, ?, ?, ?)`,
		req.ProjectID, req.Section, next.Version, req.Body, req.Actor, now.UnixNano()); err != nil {
		return Section{}, Change{}, err
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO changes
		(project_id, section, from_version, to_version, project_version, actor, summary, body_sha256, imported, revert_of, ts)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, req.ProjectID, req.Section, req.BasedOn,
		next.Version, change.ProjectVersion, req.Actor, req.Summary, change.BodySHA256, false, revertOf, now.UnixNano())
	if err != nil {
		return Section{}, Change{}, err
	}
	change.Seq, err = result.LastInsertId()
	if err != nil {
		return Section{}, Change{}, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO outbox (change_seq, project_id, section, project_version, actor, created_at)
		VALUES (?, ?, ?, ?, ?, ?)`, change.Seq, req.ProjectID, req.Section, change.ProjectVersion, req.Actor, now.UnixNano()); err != nil {
		return Section{}, Change{}, err
	}
	return next, change, nil
}

// Include the complete binding, approval identity and pre-mutation project
// version, never a client ref. Every committed project write advances version,
// so a failed state COMMIT is recoverable only while the project is unchanged.
func approvalConsumerRef(id string, b approvals.Binding, version uint64) string {
	payload, _ := json.Marshal(struct {
		ID      string
		Binding approvals.Binding
		Version uint64
	}{id, b, version})
	return "projectstate:" + approvals.HashPayload(payload)
}
