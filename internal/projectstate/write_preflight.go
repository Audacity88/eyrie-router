package projectstate

import (
	"context"
	"database/sql"
)

// CheckWrite rejects ineligible replacements and reverts before bridge write
// admission, without waiting for SQLite's writer lock. This is only a preflight:
// PutSection and Revert repeat these checks inside their write transaction.
func (g *Guard) CheckWrite(ctx context.Context, agentID, projectID, target, actor string) (err error) {
	defer func() { err = readError(err) }()
	tx, err := g.store.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := requireAgent(ctx, tx, agentID); err != nil {
		return err
	}
	return authorizeWrite(ctx, tx, agentID, projectID, target, actor)
}
