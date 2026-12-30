package store

import (
	"context"
	"time"
)

// Lease tries to become the only runner of a background job that runs once in
// every interval. The holder may renew its own lease; anyone may take over a
// lease that has run out.
func (db *DB) Lease(ctx context.Context, job, holder string, every, ttl time.Duration) (bool, error) {
	now := time.Now()
	n, err := db.Exec(ctx, `
		INSERT INTO jobs (name, holder, lease_until, last_run_at, last_error) VALUES (?, ?, ?, 0, '')
		ON CONFLICT (name) DO UPDATE SET holder = excluded.holder, lease_until = excluded.lease_until
		WHERE (jobs.holder = excluded.holder OR jobs.lease_until < ?) AND jobs.last_run_at <= ?`,
		job, holder, now.Add(ttl).UnixMilli(), now.UnixMilli(), now.Add(-every).UnixMilli())
	return n == 1, err
}

// EndLease gives the job back and records how the run went. A job that failed
// may run again at once, without waiting for its interval.
func (db *DB) EndLease(ctx context.Context, job, holder string, runErr error) error {
	msg := ""
	if runErr != nil {
		msg = runErr.Error()
	}
	_, err := db.Exec(ctx, `
		UPDATE jobs SET lease_until = 0, last_error = ?, last_run_at = CASE WHEN ? THEN ? ELSE last_run_at END
		WHERE name = ? AND holder = ?`,
		msg, runErr == nil, time.Now().UnixMilli(), job, holder)
	return err
}
