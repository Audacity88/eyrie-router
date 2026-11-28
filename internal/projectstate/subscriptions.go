package projectstate

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"
)

var ErrBadSubscription = errors.New("projectstate: invalid subscription")

type Subscription struct {
	ProjectID string    `json:"project_id"`
	AgentID   string    `json:"agent_id"`
	Sections  []string  `json:"sections"`
	WakeRef   string    `json:"wake_ref"`
	CreatedAt time.Time `json:"created_at"`
}

// ValidateWakeRef accepts only opaque names, never addresses or credentials.
func ValidateWakeRef(ref string) error {
	if len(ref) < 1 || len(ref) > 64 || validateSecrets(ref) != nil {
		return ErrBadSubscription
	}
	for i, c := range []byte(ref) {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || i > 0 && strings.ContainsRune("_.-", rune(c))) {
			return ErrBadSubscription
		}
	}
	return nil
}

func subscriptionSections(sections []string) ([]string, error) {
	if len(sections) == 1 && sections[0] == "all" {
		return []string{"all"}, nil
	}
	if len(sections) == 0 || len(sections) > 4 {
		return nil, ErrBadSubscription
	}
	seen := map[string]bool{}
	out := append([]string(nil), sections...)
	for _, section := range out {
		if seen[section] {
			return nil, ErrBadSubscription
		}
		seen[section] = true
		switch section {
		case "state", "owners", "open_items", "decisions":
		default:
			return nil, ErrBadSubscription
		}
	}
	sort.Strings(out)
	return out, nil
}

func scanSubscription(row scanner) (Subscription, error) {
	var sub Subscription
	var encoded string
	var created int64
	if err := row.Scan(&sub.ProjectID, &sub.AgentID, &encoded, &sub.WakeRef, &created); err != nil {
		return sub, err
	}
	if json.Unmarshal([]byte(encoded), &sub.Sections) != nil {
		return Subscription{}, ErrBadSubscription
	}
	sections, err := subscriptionSections(sub.Sections)
	if err != nil || validateID(sub.ProjectID) != nil || validateID(sub.AgentID) != nil || ValidateWakeRef(sub.WakeRef) != nil {
		return Subscription{}, ErrBadSubscription
	}
	canonical, _ := json.Marshal(sections)
	if string(canonical) != encoded {
		return Subscription{}, ErrBadSubscription
	}
	sub.Sections = sections
	sub.CreatedAt = time.Unix(0, created).UTC()
	return sub, nil
}

// Subscribe is an operator-only upsert. It changes no owners or access rights.
func (s *Store) Subscribe(ctx context.Context, sub Subscription) error {
	if validateID(sub.ProjectID) != nil || validateID(sub.AgentID) != nil || ValidateWakeRef(sub.WakeRef) != nil {
		return ErrBadSubscription
	}
	sections, err := subscriptionSections(sub.Sections)
	if err != nil {
		return err
	}
	encoded, _ := json.Marshal(sections)
	return s.writeTransaction(ctx, rightsRetryBudget, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := getProject(ctx, tx, sub.ProjectID); err != nil {
			return err
		}
		var active bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM agents WHERE agent_id=? AND revoked_at=0)`, sub.AgentID).Scan(&active); err != nil {
			return err
		}
		if !active {
			return ErrNotFound
		}
		// The old destination retains its scheduled deliveries, but subsequent
		// changes start a new window for the replacement destination.
		if _, err := tx.ExecContext(ctx, `DELETE FROM notify_window WHERE project_id=? AND agent_id=? AND NOT EXISTS(SELECT 1 FROM subscription WHERE project_id=? AND agent_id=? AND wake_ref=?)`, sub.ProjectID, sub.AgentID, sub.ProjectID, sub.AgentID, sub.WakeRef); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO subscription(project_id,agent_id,sections,wake_ref,created_at) VALUES(?,?,?,?,?) ON CONFLICT(project_id,agent_id) DO UPDATE SET sections=excluded.sections,wake_ref=excluded.wake_ref`, sub.ProjectID, sub.AgentID, string(encoded), sub.WakeRef, s.now().UTC().UnixNano())
		return err
	}, nil)
}

// Unsubscribe stops future batching. Already persisted deliveries remain durable.
func (s *Store) Unsubscribe(ctx context.Context, project, agent string) error {
	if validateID(project) != nil || validateID(agent) != nil {
		return ErrBadSubscription
	}
	return s.writeTransaction(ctx, rightsRetryBudget, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM notify_window WHERE project_id=? AND agent_id=?`, project, agent); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM subscription WHERE project_id=? AND agent_id=?`, project, agent)
		return err
	}, nil)
}
func (s *Store) ListSubscriptions(ctx context.Context, project string) (out []Subscription, err error) {
	defer func() { err = readError(err) }()
	if project != "" && validateID(project) != nil {
		return nil, ErrBadID
	}
	rows, err := s.readDB.QueryContext(ctx, `SELECT project_id,agent_id,sections,wake_ref,created_at FROM subscription WHERE (?='' OR project_id=?) ORDER BY project_id,agent_id`, project, project)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out = []Subscription{}
	for rows.Next() {
		sub, err := scanSubscription(rows)
		if err != nil {
			return nil, corrupt("invalid subscription")
		}
		out = append(out, sub)
	}
	return out, rows.Err()
}
func (sub Subscription) matches(section string) bool {
	if strings.HasPrefix(section, "state/") {
		section = "state"
	}
	for _, s := range sub.Sections {
		if s == "all" || s == section {
			return true
		}
	}
	return false
}

type NotifyProjectStatus struct {
	ProjectID string `json:"project_id"`
	Pending   int    `json:"pending"`
	Sent      int    `json:"sent"`
	Failed    int    `json:"failed"`
}
type FailedDelivery struct {
	ID             string `json:"id"`
	ProjectID      string `json:"project_id"`
	AgentID        string `json:"agent_id"`
	Attempts       int    `json:"attempts"`
	LastErrorClass string `json:"last_error_class"`
}
type NotifyStatus struct {
	Projects []NotifyProjectStatus `json:"projects"`
	Failed   []FailedDelivery      `json:"failed"`
}

func (s *Store) NotifyStatus(ctx context.Context, project string) (status NotifyStatus, err error) {
	defer func() { err = readError(err) }()
	if project != "" && validateID(project) != nil {
		return status, ErrBadID
	}
	tx, err := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return status, err
	}
	defer tx.Rollback()
	status.Projects = []NotifyProjectStatus{}
	status.Failed = []FailedDelivery{}
	rows, err := tx.QueryContext(ctx, `SELECT p.id,COUNT(CASE WHEN d.state='pending' THEN 1 END),COUNT(CASE WHEN d.state='sent' THEN 1 END),COUNT(CASE WHEN d.state='failed' THEN 1 END) FROM projects p LEFT JOIN notify_delivery d ON d.project_id=p.id WHERE (?='' OR p.id=?) GROUP BY p.id ORDER BY p.id`, project, project)
	if err != nil {
		return status, err
	}
	for rows.Next() {
		var p NotifyProjectStatus
		if err := rows.Scan(&p.ProjectID, &p.Pending, &p.Sent, &p.Failed); err != nil {
			rows.Close()
			return status, err
		}
		status.Projects = append(status.Projects, p)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return status, err
	}
	rows, err = tx.QueryContext(ctx, `SELECT message_id,project_id,agent_id,attempts,last_error_class FROM notify_delivery WHERE state='failed' AND (?='' OR project_id=?) ORDER BY project_id,message_id`, project, project)
	if err != nil {
		return status, err
	}
	for rows.Next() {
		var d FailedDelivery
		if err := rows.Scan(&d.ID, &d.ProjectID, &d.AgentID, &d.Attempts, &d.LastErrorClass); err != nil {
			rows.Close()
			return status, err
		}
		if !validNotifyError(d.LastErrorClass) {
			rows.Close()
			return status, corrupt("invalid notification error class")
		}
		status.Failed = append(status.Failed, d)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return status, err
	}
	return status, tx.Commit()
}
