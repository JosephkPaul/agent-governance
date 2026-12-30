package policy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/JosephkPaul/agent-governance/internal/audit"
	"github.com/JosephkPaul/agent-governance/internal/store"
)

// Version is a stored policy text.
type Version struct {
	Version   int64      `db:"version" json:"version"`
	Source    string     `db:"source" json:"source"`
	Hash      string     `db:"hash" json:"hash"`
	Note      string     `db:"note" json:"note"`
	Active    bool       `db:"active" json:"active"`
	CreatedBy string     `db:"created_by" json:"created_by"`
	CreatedAt store.Time `db:"created_at" json:"created_at"`
}

func hash(source string) string {
	sum := sha256.Sum256([]byte(source))
	return hex.EncodeToString(sum[:])
}

// EnsureDefault installs the default policy in an empty database.
func EnsureDefault(ctx context.Context, db *store.DB) error {
	var n int
	if err := store.Scalar(ctx, db, &n, `SELECT COUNT(*) FROM policy_sets`); err != nil || n > 0 {
		return err
	}
	_, err := Activate(ctx, db, "system", Default, "Default policy", nil)
	return err
}

// Active loads and compiles the policy in force.
func Active(ctx context.Context, db *store.DB) (*Set, error) {
	v, err := store.Get[Version](ctx, db, `SELECT * FROM policy_sets WHERE active = TRUE`)
	if err != nil {
		return nil, fmt.Errorf("policy: load: %w", err)
	}
	s, err := Compile(v.Source)
	if err != nil {
		return nil, err
	}
	s.Version = v.Version
	return s, nil
}

// Versions lists every policy text, newest first.
func Versions(ctx context.Context, db *store.DB) ([]Version, error) {
	return store.Select[Version](ctx, db, `SELECT * FROM policy_sets ORDER BY version DESC`)
}

// Activate stores a policy text as a new version and puts it into force. It
// refuses a text that does not compile or does not fit the current tools.
func Activate(ctx context.Context, db *store.DB, actor, source, note string, tools []*Tool) (Version, error) {
	set, err := Compile(source)
	if err != nil {
		return Version{}, err
	}
	if problems := set.Check(tools); len(problems) > 0 {
		return Version{}, fmt.Errorf("%w: %w", ErrInvalid, errors.Join(problems...))
	}
	v := Version{Source: source, Hash: set.Hash, Note: note, Active: true, CreatedBy: actor, CreatedAt: store.Now()}
	err = db.Tx(ctx, func(tx *store.Tx) error {
		// Bumping first takes the lock that keeps version numbers unique.
		if err := store.Bump(ctx, tx); err != nil {
			return err
		}
		if err := store.Scalar(ctx, tx, &v.Version, `SELECT COALESCE(MAX(version), 0) + 1 FROM policy_sets`); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE policy_sets SET active = FALSE WHERE active = TRUE`); err != nil {
			return err
		}
		if err := store.Insert(ctx, tx, "policy_sets", v); err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Event{Kind: "policy.activate", Actor: actor, Resource: fmt.Sprintf("policy:%d", v.Version), Detail: map[string]any{"hash": v.Hash, "note": note}})
	})
	return v, err
}
