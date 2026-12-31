// Package store opens the database and offers small helpers that keep the SQL
// in the domain packages portable between SQLite and PostgreSQL.
//
// The portable subset is: ? placeholders, TEXT, BIGINT, DOUBLE PRECISION and
// BOOLEAN columns, times as Unix milliseconds, JSON as TEXT, and
// INSERT ... ON CONFLICT for upserts.
package store

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	_ "modernc.org/sqlite" // registers the "sqlite" driver
)

// ErrNotFound is returned by Get when no row matches.
var ErrNotFound = errors.New("not found")

//go:embed migrations/*.sql
var migrationFiles embed.FS

// Queryer is implemented by both DB and Tx.
type Queryer interface {
	Exec(ctx context.Context, query string, args ...any) (int64, error)
	query(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// DB is a database handle. SQLite uses one writer connection and a separate
// read pool, because it allows a single writer at a time; PostgreSQL uses one
// pool for both.
type DB struct {
	write, read *sql.DB
	postgres    bool
}

// Open connects to a "sqlite:<path>" or "postgres://..." URL and applies any
// pending migrations.
func Open(ctx context.Context, rawURL string) (*DB, error) {
	db, err := connect(rawURL)
	if err != nil {
		return nil, err
	}
	if err := db.write.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("connect to database: %w", err)
	}
	if err := db.migrate(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

func connect(rawURL string) (*DB, error) {
	if path, ok := strings.CutPrefix(rawURL, "sqlite:"); ok {
		return openSQLite(path)
	}
	if strings.HasPrefix(rawURL, "postgres://") || strings.HasPrefix(rawURL, "postgresql://") {
		pool, err := sql.Open("pgx", rawURL)
		if err != nil {
			return nil, fmt.Errorf("open postgres: %w", err)
		}
		pool.SetMaxOpenConns(20)
		pool.SetMaxIdleConns(10)
		pool.SetConnMaxLifetime(30 * time.Minute)
		return &DB{write: pool, read: pool, postgres: true}, nil
	}
	return nil, errors.New(`database url must start with "sqlite:" or "postgres://"`)
}

func openSQLite(path string) (*DB, error) {
	if path == "" || strings.Contains(path, ":memory:") {
		return nil, errors.New("sqlite needs a file path, for example sqlite:./data/agentgov.db")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create database directory: %w", err)
	}
	// SQLite itself would let every account of this machine read the file.
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	name := url.URL{Path: filepath.ToSlash(path)}
	pragmas := url.Values{"_pragma": {
		// FULL keeps the audit log complete through a power failure.
		"busy_timeout(5000)", "journal_mode(WAL)", "synchronous(FULL)", "foreign_keys(1)", "temp_store(MEMORY)",
	}}
	open := func(extra string, conns int) (*sql.DB, error) {
		pool, err := sql.Open("sqlite", "file:"+name.EscapedPath()+"?"+pragmas.Encode()+extra)
		if err != nil {
			return nil, fmt.Errorf("open sqlite: %w", err)
		}
		pool.SetMaxOpenConns(conns)
		pool.SetMaxIdleConns(conns)
		return pool, nil
	}
	w, err := open("&_txlock=immediate", 1)
	if err != nil {
		return nil, err
	}
	r, err := open("", 8)
	if err != nil {
		_ = w.Close()
		return nil, err
	}
	return &DB{write: w, read: r}, nil
}

// Close releases every connection.
func (db *DB) Close() error {
	if db.postgres {
		return db.write.Close()
	}
	return errors.Join(db.read.Close(), db.write.Close())
}

// Ping reports whether the database answers.
func (db *DB) Ping(ctx context.Context) error { return db.read.PingContext(ctx) }

// Kind names the database engine.
func (db *DB) Kind() string {
	if db.postgres {
		return "postgresql"
	}
	return "sqlite"
}

// Exec runs a statement and returns the number of affected rows.
func (db *DB) Exec(ctx context.Context, query string, args ...any) (int64, error) {
	return affected(db.write.ExecContext(ctx, db.rebind(query), clean(args)...))
}

func (db *DB) query(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return db.read.QueryContext(ctx, db.rebind(query), clean(args)...)
}

// Tx is a running transaction.
type Tx struct {
	tx *sql.Tx
	db *DB
}

// Exec runs a statement and returns the number of affected rows.
func (t *Tx) Exec(ctx context.Context, query string, args ...any) (int64, error) {
	return affected(t.tx.ExecContext(ctx, t.db.rebind(query), clean(args)...))
}

func (t *Tx) query(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return t.tx.QueryContext(ctx, t.db.rebind(query), clean(args)...)
}

// clean makes text from outside fit to be stored and shown: PostgreSQL refuses
// zero bytes, and it refuses what is not UTF-8, as JSON does.
func clean(args []any) []any {
	copied := false
	for i, a := range args {
		s, ok := a.(string)
		if !ok || utf8.ValidString(s) && strings.IndexByte(s, 0) < 0 {
			continue
		}
		if !copied {
			args, copied = slices.Clone(args), true
		}
		args[i] = strings.ToValidUTF8(strings.ReplaceAll(s, "\x00", ""), "\uFFFD")
	}
	return args
}

// Change runs fn in a transaction like Tx, but never two of them at a time. So
// fn can rely on what it has read until it writes. Everything that people
// decide goes through here: agents, models, servers, tools, rules, accounts.
func (db *DB) Change(ctx context.Context, fn func(*Tx) error) error {
	return db.Tx(ctx, func(tx *Tx) error {
		if err := tx.lock(ctx, changeLock); err != nil {
			return err
		}
		return fn(tx)
	})
}

// Advisory locks of the platform on PostgreSQL.
const (
	migrationLock = 7238412
	changeLock    = 7238413
)

// lock waits until no other transaction holds a lock. SQLite has only one
// writer at a time anyway.
func (t *Tx) lock(ctx context.Context, id int64) error {
	if !t.db.postgres {
		return nil
	}
	_, err := t.Exec(ctx, `SELECT pg_advisory_xact_lock(?)`, id)
	return err
}

// Tx runs fn in a transaction and commits when fn returns nil. On PostgreSQL
// others can change what fn has read before it writes.
func (db *DB) Tx(ctx context.Context, fn func(*Tx) error) error {
	tx, err := db.write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // a no-op after a successful commit
	if err := fn(&Tx{tx: tx, db: db}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

func affected(res sql.Result, err error) (int64, error) {
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// rebind turns ? placeholders into $1, $2, ... for PostgreSQL. Question marks
// inside quoted literals are left alone.
func (db *DB) rebind(query string) string {
	if !db.postgres || !strings.Contains(query, "?") {
		return query
	}
	var b strings.Builder
	b.Grow(len(query) + 16)
	n, quoted := 0, false
	for _, c := range query {
		switch {
		case c == '\'':
			quoted = !quoted
			b.WriteRune(c)
		case c == '?' && !quoted:
			n++
			fmt.Fprintf(&b, "$%d", n)
		default:
			b.WriteRune(c)
		}
	}
	return b.String()
}

// migrate applies the embedded migrations in file order, each in its own
// transaction. On PostgreSQL an advisory lock keeps replicas that start
// together from applying the same file twice. A program that is older than the
// database does not start, because it could damage what it does not know.
func (db *DB) migrate(ctx context.Context) error {
	if _, err := db.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (name TEXT PRIMARY KEY, applied_at BIGINT NOT NULL)`); err != nil {
		return fmt.Errorf("create migration table: %w", err)
	}
	names, err := fs.Glob(migrationFiles, "migrations/*.sql")
	if err != nil {
		return err
	}
	sort.Strings(names)
	var last string
	if err := Scalar(ctx, db, &last, `SELECT COALESCE(MAX(name), '') FROM schema_migrations`); err != nil {
		return err
	}
	if last > names[len(names)-1] {
		return fmt.Errorf("a newer version of the platform has changed this database (%s); use that version, or restore a backup", last)
	}
	for _, name := range names {
		body, err := migrationFiles.ReadFile(name)
		if err != nil {
			return err
		}
		err = db.Tx(ctx, func(tx *Tx) error {
			if err := tx.lock(ctx, migrationLock); err != nil {
				return err
			}
			var seen int
			if err := Scalar(ctx, tx, &seen, `SELECT COUNT(*) FROM schema_migrations WHERE name = ?`, name); err != nil || seen > 0 {
				return err
			}
			for _, stmt := range statements(string(body)) {
				if _, err := tx.Exec(ctx, stmt); err != nil {
					line, _, _ := strings.Cut(stmt, "\n")
					return fmt.Errorf("%w in %q", err, line)
				}
			}
			_, err := tx.Exec(ctx, `INSERT INTO schema_migrations (name, applied_at) VALUES (?, ?)`, name, time.Now().UnixMilli())
			return err
		})
		if err != nil {
			return fmt.Errorf("migration %s: %w", name, err)
		}
	}
	return nil
}

var commentRE = regexp.MustCompile(`(?m)^\s*--.*$`)

// statements splits a migration file. Statements end with a semicolon at the
// end of a line, and comments stand on their own lines.
func statements(file string) []string {
	var out []string
	for stmt := range strings.SplitSeq(commentRE.ReplaceAllString(file, ""), ";\n") {
		if stmt = strings.TrimSpace(stmt); stmt != "" {
			out = append(out, stmt)
		}
	}
	return out
}
