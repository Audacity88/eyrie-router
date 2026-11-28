package projectstate

import "database/sql"

// V3 adds delivery bookkeeping only. The frozen v1/v2 objects and audit rows
// are never changed by migration or notification delivery.
var notificationSchemaObjects = []schemaObject{
	{"table", "subscription", "subscription", `CREATE TABLE subscription (
 project_id TEXT NOT NULL REFERENCES projects(id),
 agent_id TEXT NOT NULL REFERENCES agents(agent_id),
 sections TEXT NOT NULL,
 wake_ref TEXT NOT NULL,
 created_at INTEGER NOT NULL,
 PRIMARY KEY (project_id, agent_id)
)`},
	{"table", "notify_actor", "notify_actor", `CREATE TABLE notify_actor (
 change_seq INTEGER PRIMARY KEY REFERENCES changes(seq),
 agent_id TEXT NOT NULL
)`},
	{"table", "notify_processed", "notify_processed", `CREATE TABLE notify_processed (
 outbox_id INTEGER PRIMARY KEY REFERENCES outbox(id)
)`},
	{"table", "notify_window", "notify_window", `CREATE TABLE notify_window (
 project_id TEXT NOT NULL REFERENCES projects(id),
 agent_id TEXT NOT NULL REFERENCES agents(agent_id),
 until_at INTEGER NOT NULL,
 trailing_id TEXT NOT NULL DEFAULT '',
 PRIMARY KEY (project_id, agent_id)
)`},
	{"table", "notify_delivery", "notify_delivery", `CREATE TABLE notify_delivery (
 message_id TEXT PRIMARY KEY,
 project_id TEXT NOT NULL REFERENCES projects(id),
 agent_id TEXT NOT NULL REFERENCES agents(agent_id),
 wake_ref TEXT NOT NULL,
 state TEXT NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'sent', 'failed')),
 attempts INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0 AND attempts <= 4),
 next_attempt_at INTEGER NOT NULL,
 lease_token TEXT NOT NULL DEFAULT '',
 lease_until INTEGER NOT NULL DEFAULT 0,
 last_error_class TEXT NOT NULL DEFAULT '',
 created_at INTEGER NOT NULL
)`},
	{"index", "notify_delivery_due", "notify_delivery", `CREATE INDEX notify_delivery_due ON notify_delivery(state, next_attempt_at)`},
	{"table", "notify_delivery_changes", "notify_delivery_changes", `CREATE TABLE notify_delivery_changes (
 message_id TEXT NOT NULL REFERENCES notify_delivery(message_id),
 outbox_id INTEGER NOT NULL REFERENCES outbox(id),
 PRIMARY KEY (message_id, outbox_id)
)`},
	{"table", "notify_failure", "notify_failure", `CREATE TABLE notify_failure (
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 message_id TEXT NOT NULL UNIQUE REFERENCES notify_delivery(message_id)
)`},
}

func validateNotificationContents(tx *sql.Tx) error {
	rows, err := tx.Query(`SELECT project_id, agent_id, sections, wake_ref, created_at FROM subscription`)
	if err != nil {
		return validationError("cannot validate subscriptions", err)
	}
	for rows.Next() {
		if _, err := scanSubscription(rows); err != nil {
			rows.Close()
			return corrupt("invalid subscription")
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return validationError("cannot validate subscriptions", err)
	}
	rows, err = tx.Query(`SELECT message_id, project_id, agent_id, wake_ref, state, attempts, last_error_class FROM notify_delivery`)
	if err != nil {
		return validationError("cannot validate deliveries", err)
	}
	for rows.Next() {
		var id, project, agent, ref, state, class string
		var attempts int
		if err := rows.Scan(&id, &project, &agent, &ref, &state, &attempts, &class); err != nil {
			rows.Close()
			return corrupt("invalid delivery")
		}
		if validateID(id) != nil || validateID(project) != nil || validateID(agent) != nil || ValidateWakeRef(ref) != nil || !validNotifyError(class) || attempts < 0 || attempts > 4 || (state != "pending" && state != "sent" && state != "failed") {
			rows.Close()
			return corrupt("invalid delivery")
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return validationError("cannot validate deliveries", err)
	}

	rows, err = tx.Query(`SELECT a.agent_id FROM notify_actor a JOIN changes c ON c.seq=a.change_seq WHERE c.section='decisions' AND c.actor='eyrie'`)
	if err != nil {
		return validationError("cannot validate notification actors", err)
	}
	for rows.Next() {
		var agent string
		if err := rows.Scan(&agent); err != nil {
			rows.Close()
			return corrupt("invalid notification actor")
		}
		if validateID(agent) != nil {
			rows.Close()
			return corrupt("invalid notification actor")
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return validationError("cannot validate notification actors", err)
	}

	for _, query := range []string{
		`SELECT EXISTS (SELECT 1 FROM notify_delivery WHERE typeof(attempts)<>'integer' OR typeof(next_attempt_at)<>'integer' OR typeof(lease_until)<>'integer' OR typeof(created_at)<>'integer' OR (lease_token='')<>(lease_until=0) OR (attempts=0 AND (state<>'pending' OR lease_token<>'' OR last_error_class<>'')) OR (state<>'pending' AND (attempts=0 OR lease_token<>'' OR lease_until<>0)) OR (state='sent' AND last_error_class<>'') OR (state='failed' AND last_error_class=''))`,
		`SELECT EXISTS (SELECT 1 FROM notify_delivery d WHERE d.state='failed' AND NOT EXISTS(SELECT 1 FROM notify_failure f WHERE f.message_id=d.message_id))`,
		`SELECT EXISTS (SELECT 1 FROM notify_delivery_changes c WHERE NOT EXISTS(SELECT 1 FROM notify_processed p WHERE p.outbox_id=c.outbox_id))`,
		`SELECT EXISTS (SELECT 1 FROM notify_window w JOIN notify_delivery d ON d.message_id=w.trailing_id WHERE d.attempts<>0 OR d.state<>'pending' OR d.next_attempt_at<>w.until_at)`,
		`SELECT EXISTS (SELECT 1 FROM outbox o JOIN notify_processed p ON p.outbox_id=o.id WHERE
 (o.state='pending')<>EXISTS(SELECT 1 FROM notify_delivery_changes c JOIN notify_delivery d USING(message_id) WHERE c.outbox_id=o.id AND d.state='pending')
 OR (o.state='failed' AND NOT EXISTS(SELECT 1 FROM notify_delivery_changes c JOIN notify_delivery d USING(message_id) WHERE c.outbox_id=o.id AND d.state='failed'))
 OR (o.state='sent' AND EXISTS(SELECT 1 FROM notify_delivery_changes c JOIN notify_delivery d USING(message_id) WHERE c.outbox_id=o.id AND d.state='failed')))`,

		`SELECT EXISTS (SELECT 1 FROM notify_actor a JOIN changes c ON c.seq=a.change_seq WHERE c.section<>'decisions' OR c.actor<>'eyrie')`,
		`SELECT EXISTS (SELECT 1 FROM notify_delivery d WHERE NOT EXISTS (SELECT 1 FROM notify_delivery_changes c WHERE c.message_id=d.message_id))`,
		`SELECT EXISTS (SELECT 1 FROM notify_delivery_changes c JOIN notify_delivery d USING(message_id) JOIN outbox o ON o.id=c.outbox_id LEFT JOIN notify_actor a ON a.change_seq=o.change_seq WHERE d.project_id<>o.project_id OR d.agent_id=COALESCE(a.agent_id,o.actor))`,
		`SELECT EXISTS (SELECT 1 FROM notify_failure f JOIN notify_delivery d USING(message_id) WHERE d.state<>'failed')`,
		`SELECT EXISTS (SELECT 1 FROM notify_window w WHERE w.trailing_id<>'' AND NOT EXISTS (SELECT 1 FROM notify_delivery d WHERE d.message_id=w.trailing_id AND d.project_id=w.project_id AND d.agent_id=w.agent_id))`,
	} {
		var bad bool
		if err := tx.QueryRow(query).Scan(&bad); err != nil {
			return validationError("cannot validate notification links", err)
		}
		if bad {
			return corrupt("invalid notification links")
		}
	}
	return nil
}
