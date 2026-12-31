package repository

import (
	"context"
	"fmt"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

func (r *opsRepository) InsertCodexAPISafetyBuffering(ctx context.Context, entry service.CodexAPISafetyBuffering) error {
	if r == nil || r.db == nil {
		return fmt.Errorf("nil ops repository")
	}
	_, err := r.db.ExecContext(ctx, `
INSERT INTO codex_api_safety_buffering (account_id, model, transport, faster_model, expected, dropped, request_id)
VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		entry.AccountID, entry.Model, entry.Transport, entry.FasterModel, entry.Expected, entry.Dropped, entry.RequestID)
	return err
}
