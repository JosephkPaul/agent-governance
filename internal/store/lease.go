package store

import (
	"context"
	"time"
)

// Lease tries to become the only runner of a background job. The holder may
// renew its own lease; anyone may take over a lease that has run out.
func (db *DB) Lease(ctx context.Context, job, holder string, ttl time.Duration) (bool, error) {
	now := time.Now()
	n, err := db.Exec(ctx, `
		INSERT INTO jobs (name, holder, lease_until, last_run_at, last_error) VALUES (?, ?, ?, 0, '')
		ON CONFLICT (name) DO UPDATE SET holder = excluded.holder, lease_until = excluded.lease_until
		WHERE jobs.holder = excluded.holder OR jobs.lease_until < ?`,
		job, holder, now.Add(ttl).UnixMilli(), now.UnixMilli())
	return n == 1, err
}

// EndLease gives the job back and records how the run went.
func (db *DB) EndLease(ctx context.Context, job, holder string, runErr error) error {
	msg := ""
	if runErr != nil {
		msg = runErr.Error()
	}
	_, err := db.Exec(ctx, `UPDATE jobs SET lease_until = 0, last_run_at = ?, last_error = ? WHERE name = ? AND holder = ?`,
		time.Now().UnixMilli(), msg, job, holder)
	return err
}
