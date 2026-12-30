package store

import (
	"context"
	"database/sql/driver"
	"errors"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
)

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
	if _, err := tx.Exec(ctx, `UPDATE control SET version = version + 1 WHERE id = 1`); err != nil {
		return err
	}
	return tx.announce(ctx)
}

// Touch writes without changing anything. It fails when the database can still
// be read but takes nothing in, as with a full disk.
func (db *DB) Touch(ctx context.Context) error {
	_, err := db.Exec(ctx, `UPDATE control SET version = version WHERE id = 1`)
	return err
}

// SetHalt sets or lifts the emergency stop.
func SetHalt(ctx context.Context, tx *Tx, halted bool, by, reason string) error {
	if _, err := tx.Exec(ctx, `UPDATE control SET version = version + 1, halted = ?, halted_by = ?, halted_reason = ?, halted_at = ? WHERE id = 1`,
		halted, by, reason, Now()); err != nil {
		return err
	}
	return tx.announce(ctx)
}

// announce wakes everybody who follows the database once the transaction is
// committed.
func (t *Tx) announce(ctx context.Context) error {
	if !t.db.postgres {
		return nil
	}
	_, err := t.Exec(ctx, `SELECT pg_notify('agentgov_control', current_schema())`)
	return err
}

// Follow sends to wake after every change that Bump or SetHalt has made, in
// this process or another one, until the context or the connection ends. SQLite
// cannot tell, so there it only waits. Installations in other schemas of the
// same database use the same channel, and their changes do not count.
func (db *DB) Follow(ctx context.Context, wake chan<- struct{}) error {
	if !db.postgres {
		<-ctx.Done()
		return ctx.Err()
	}
	conn, err := db.write.Conn(ctx)
	if err != nil {
		return err
	}
	return conn.Raw(func(c any) error {
		pg := c.(*stdlib.Conn).Conn()
		var schema string
		err := pg.QueryRow(ctx, `SELECT current_schema()`).Scan(&schema)
		if err == nil {
			_, err = pg.Exec(ctx, `LISTEN agentgov_control`)
		}
		ours := true // also at the start, for what happened before
		for err == nil {
			if ours {
				select {
				case wake <- struct{}{}:
				default: // it has not looked since the last time
				}
			}
			var n *pgconn.Notification
			if n, err = pg.WaitForNotification(ctx); err == nil {
				ours = n.Payload == schema
			}
		}
		return errors.Join(err, driver.ErrBadConn) // nobody else can use a connection that listens
	})
}

// ErrKey is returned for a database that belongs to another master key.
var ErrKey = errors.New("the database was created with another master key")

// BindKey ties the database to a master key on first use and refuses every
// other key later. Without this check a lost key file would go unnoticed until
// the stored credentials are needed.
func (db *DB) BindKey(ctx context.Context, digest string) error {
	if _, err := db.Exec(ctx, `UPDATE control SET key_check = ? WHERE id = 1 AND key_check = ''`, digest); err != nil {
		return err
	}
	var bound string
	if err := Scalar(ctx, db, &bound, `SELECT key_check FROM control WHERE id = 1`); err != nil {
		return err
	}
	if bound != digest {
		return ErrKey
	}
	return nil
}
