package store

import "context"

// Control is the state that every gateway process follows.
type Control struct {
	Version      int64  `db:"version" json:"version"`
	Halted       bool   `db:"halted" json:"halted"`
	HaltedBy     string `db:"halted_by" json:"halted_by,omitzero"`
	HaltedReason string `db:"halted_reason" json:"halted_reason,omitzero"`
	HaltedAt     Time   `db:"halted_at" json:"halted_at,omitzero"`
}

// GetControl reads the control row.
func GetControl(ctx context.Context, q Queryer) (Control, error) {
	return Get[Control](ctx, q, `SELECT version, halted, halted_by, halted_reason, halted_at FROM control WHERE id = 1`)
}

// Bump tells every gateway process to reload agents, policies, models, and
// tools. Call it in the transaction that changes any of them.
func Bump(ctx context.Context, tx *Tx) error {
	_, err := tx.Exec(ctx, `UPDATE control SET version = version + 1 WHERE id = 1`)
	return err
}

// SetHalt sets or lifts the emergency stop.
func SetHalt(ctx context.Context, tx *Tx, halted bool, by, reason string) error {
	_, err := tx.Exec(ctx, `UPDATE control SET version = version + 1, halted = ?, halted_by = ?, halted_reason = ?, halted_at = ? WHERE id = 1`,
		halted, by, reason, Now())
	return err
}
