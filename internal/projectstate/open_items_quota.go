package projectstate

import (
	"context"
	"database/sql"
	"strings"
	"time"
)

// A non-owner may retain at most eight appended items and 4 KiB of rendered
// lines per project, including newlines. Six agents at their byte caps leave
// 8 KiB of the section for others. Owners can replace the body without quotas.
const (
	MaxOpenItemsPerAgent     = 8
	MaxOpenItemBytesPerAgent = 4 * 1024
)

func checkOpenItemQuota(ctx context.Context, tx *sql.Tx, agentID, projectID, body, added string) error {
	var owner bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM owners WHERE project_id = ? AND target = 'open_items' AND agent_id = ?)`, projectID, agentID).Scan(&owner); err != nil {
		return err
	}
	if owner {
		return nil
	}
	count, size := 1, len(added)+1
	// Attribution is already persisted in the body. Appended text has all
	// punctuation escaped and cannot forge this unescaped suffix. Only owners
	// can replace or remove these lines, which also releases retained usage.
	for _, line := range strings.Split(body, "\n") {
		if !strings.HasPrefix(line, "- [") || !strings.HasSuffix(line, ")") {
			continue
		}
		marker := " (" + agentID + ", "
		i := strings.LastIndex(line, marker)
		if i < 0 {
			continue
		}
		if _, err := time.Parse("2006-01-02", line[i+len(marker):len(line)-1]); err != nil {
			continue
		}
		count++
		size += len(line) + 1
	}
	if count > MaxOpenItemsPerAgent || size > MaxOpenItemBytesPerAgent {
		return ErrQuota
	}
	return nil
}
