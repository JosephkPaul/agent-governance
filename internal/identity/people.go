// Package identity authenticates the people who govern agents and issues the
// short-lived access tokens that agents use.
package identity

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"net/mail"
	"slices"
	"strings"
	"time"

	"golang.org/x/crypto/argon2"

	"github.com/JosephkPaul/agent-governance/internal/audit"
	"github.com/JosephkPaul/agent-governance/internal/ids"
	"github.com/JosephkPaul/agent-governance/internal/secrets"
	"github.com/JosephkPaul/agent-governance/internal/store"
)

// Role is what a person may do. Each role includes the ones before it.
type Role string

// Roles, from least to most powerful.
const (
	Viewer   Role = "viewer"   // read everything
	Operator Role = "operator" // register agents, issue keys, stop agents
	Approver Role = "approver" // decide approvals
	Admin    Role = "admin"    // policies, budgets, servers, people, lifting stops
)

var roles = []Role{Viewer, Operator, Approver, Admin}

// Includes reports whether r may do what least requires.
func (r Role) Includes(least Role) bool {
	return slices.Contains(roles, r) && slices.Index(roles, r) >= slices.Index(roles, least)
}

// Errors that callers turn into client errors.
var (
	ErrCredentials = errors.New("the email address or password is wrong")
	ErrInvalid     = errors.New("invalid input")
	ErrLastAdmin   = errors.New("the last administrator cannot be removed")
)

const (
	sessionLifetime = 12 * time.Hour
	minPassword     = 12
	kindSession     = "session"
	kindToken       = "token"
)

// User is a person with access to the dashboard.
type User struct {
	ID           string     `db:"id" json:"id"`
	Email        string     `db:"email" json:"email"`
	Name         string     `db:"name" json:"name"`
	Role         Role       `db:"role" json:"role"`
	PasswordHash string     `db:"password_hash" json:"-"`
	Disabled     bool       `db:"disabled" json:"disabled"`
	CreatedAt    store.Time `db:"created_at" json:"created_at"`
	LastLoginAt  store.Time `db:"last_login_at" json:"last_login_at,omitzero"`
}

// Actor names the user in audit events.
func (u *User) Actor() string { return "user:" + u.Email }

// Credential is a browser session or a personal API token.
type Credential struct {
	ID         string     `db:"id" json:"id"`
	UserID     string     `db:"user_id" json:"-"`
	Kind       string     `db:"kind" json:"-"`
	Name       string     `db:"name" json:"name"`
	Hash       string     `db:"hash" json:"-"`
	CreatedAt  store.Time `db:"created_at" json:"created_at"`
	ExpiresAt  store.Time `db:"expires_at" json:"expires_at"`
	LastUsedAt store.Time `db:"last_used_at" json:"last_used_at,omitzero"`
}

// People manages user accounts.
type People struct {
	db   *store.DB
	keys *secrets.Keyring
}

// NewPeople returns the account manager.
func NewPeople(db *store.DB, keys *secrets.Keyring) *People { return &People{db, keys} }

// Count returns the number of accounts.
func (p *People) Count(ctx context.Context) (int, error) {
	var n int
	err := store.Scalar(ctx, p.db, &n, `SELECT COUNT(*) FROM users`)
	return n, err
}

// List returns every account.
func (p *People) List(ctx context.Context) ([]User, error) {
	return store.Select[User](ctx, p.db, `SELECT * FROM users ORDER BY email`)
}

// Create adds an account.
func (p *People) Create(ctx context.Context, actor, email, name, password string, role Role) (User, error) {
	addr, err := mail.ParseAddress(strings.ToLower(strings.TrimSpace(email)))
	if err != nil {
		return User{}, fmt.Errorf("%w: enter a valid email address", ErrInvalid)
	}
	if !slices.Contains(roles, role) {
		return User{}, fmt.Errorf("%w: unknown role %q", ErrInvalid, role)
	}
	if len(password) < minPassword || len(password) > 1024 {
		return User{}, fmt.Errorf("%w: the password needs at least %d characters", ErrInvalid, minPassword)
	}
	u := User{ID: ids.New("usr"), Email: addr.Address, Name: strings.TrimSpace(name), Role: role, PasswordHash: hashPassword(password), CreatedAt: store.Now()}
	err = p.db.Change(ctx, func(tx *store.Tx) error {
		var taken int
		if err := store.Scalar(ctx, tx, &taken, `SELECT COUNT(*) FROM users WHERE email = ?`, u.Email); err != nil {
			return err
		}
		if taken > 0 {
			return fmt.Errorf("%w: this email address already has an account", ErrInvalid)
		}
		if err := store.Insert(ctx, tx, "users", u); err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Event{Kind: "user.create", Actor: actor, Resource: u.Actor(), Detail: map[string]any{"role": role}})
	})
	return u, err
}

// SetAccess changes the role of an account and whether it is disabled. Doing
// so signs the person out everywhere.
func (p *People) SetAccess(ctx context.Context, actor, id string, role Role, disabled bool) error {
	if !slices.Contains(roles, role) {
		return fmt.Errorf("%w: unknown role %q", ErrInvalid, role)
	}
	return p.db.Change(ctx, func(tx *store.Tx) error {
		u, err := store.Get[User](ctx, tx, `SELECT * FROM users WHERE id = ?`, id)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE users SET role = ?, disabled = ? WHERE id = ?`, string(role), disabled, id); err != nil {
			return err
		}
		var admins int
		if err := store.Scalar(ctx, tx, &admins, `SELECT COUNT(*) FROM users WHERE role = ? AND disabled = FALSE`, string(Admin)); err != nil {
			return err
		}
		if admins == 0 {
			return ErrLastAdmin
		}
		if _, err := tx.Exec(ctx, `DELETE FROM user_credentials WHERE user_id = ?`, id); err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Event{Kind: "user.access", Actor: actor, Resource: u.Actor(), Detail: map[string]any{"role": role, "disabled": disabled}})
	})
}

// SetPassword changes a password and signs the person out everywhere.
func (p *People) SetPassword(ctx context.Context, actor, id, password string) error {
	if len(password) < minPassword || len(password) > 1024 {
		return fmt.Errorf("%w: the password needs at least %d characters", ErrInvalid, minPassword)
	}
	hash := hashPassword(password)
	return p.db.Change(ctx, func(tx *store.Tx) error {
		u, err := store.Get[User](ctx, tx, `SELECT * FROM users WHERE id = ?`, id)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE users SET password_hash = ? WHERE id = ?`, hash, id); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM user_credentials WHERE user_id = ? AND kind = ?`, id, kindSession); err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Event{Kind: "user.password", Actor: actor, Resource: u.Actor()})
	})
}

// Login checks a password and starts a browser session.
func (p *People) Login(ctx context.Context, email, password string) (User, string, error) {
	u, err := store.Get[User](ctx, p.db, `SELECT * FROM users WHERE email = ?`, strings.ToLower(strings.TrimSpace(email)))
	if errors.Is(err, store.ErrNotFound) {
		// Spend the same time as for a real account, so that response times
		// do not tell which addresses exist.
		checkPassword(password, dummyHash)
		return User{}, "", ErrCredentials
	}
	if err != nil {
		return User{}, "", err
	}
	if !checkPassword(password, u.PasswordHash) || u.Disabled {
		err := p.db.Tx(ctx, func(tx *store.Tx) error {
			return audit.Write(ctx, tx, audit.Event{Kind: "user.login", Actor: u.Actor(), Resource: u.Actor(), Decision: audit.Deny})
		})
		return User{}, "", errors.Join(ErrCredentials, err)
	}
	_, plain, err := p.issue(ctx, u, kindSession, "browser", sessionLifetime, "user.login")
	return u, plain, err
}

// IssueToken creates a personal API token with the rights of its owner.
func (p *People) IssueToken(ctx context.Context, u User, name string, lifetime time.Duration) (Credential, string, error) {
	if name = strings.TrimSpace(name); name == "" || lifetime <= 0 || lifetime > 366*24*time.Hour {
		return Credential{}, "", fmt.Errorf("%w: a token needs a name and a lifetime of at most a year", ErrInvalid)
	}
	return p.issue(ctx, u, kindToken, name, lifetime, "user.token.issue")
}

func (p *People) issue(ctx context.Context, u User, kind, name string, lifetime time.Duration, event string) (Credential, string, error) {
	secret, now := ids.Secret(32), store.Now()
	c := Credential{ID: ids.New("agu"), UserID: u.ID, Kind: kind, Name: name, Hash: p.keys.HashSecret(secret), CreatedAt: now, ExpiresAt: store.At(now.Add(lifetime))}
	err := p.db.Tx(ctx, func(tx *store.Tx) error {
		if err := store.Insert(ctx, tx, "user_credentials", c); err != nil {
			return err
		}
		if kind == kindSession {
			if _, err := tx.Exec(ctx, `UPDATE users SET last_login_at = ? WHERE id = ?`, now, u.ID); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `DELETE FROM user_credentials WHERE expires_at < ?`, now); err != nil {
				return err
			}
		}
		return audit.Write(ctx, tx, audit.Event{Kind: event, Actor: u.Actor(), Resource: u.Actor(), Decision: audit.Allow, Detail: map[string]any{"credential": c.ID, "name": name}})
	})
	return c, c.ID + "_" + secret, err
}

// Authenticate returns the person behind a session cookie or API token.
func (p *People) Authenticate(ctx context.Context, plain string) (User, Credential, error) {
	id, secret, ok := ids.Split(plain)
	if !ok {
		return User{}, Credential{}, ErrCredentials
	}
	c, err := store.Get[Credential](ctx, p.db, `SELECT * FROM user_credentials WHERE id = ?`, id)
	if errors.Is(err, store.ErrNotFound) {
		return User{}, Credential{}, ErrCredentials
	}
	if err != nil {
		return User{}, Credential{}, err
	}
	now := store.Now()
	if !p.keys.CheckSecret(secret, c.Hash) || now.After(c.ExpiresAt.Time) {
		return User{}, Credential{}, ErrCredentials
	}
	u, err := store.Get[User](ctx, p.db, `SELECT * FROM users WHERE id = ?`, c.UserID)
	if err != nil || u.Disabled {
		return User{}, Credential{}, ErrCredentials
	}
	if now.Sub(c.LastUsedAt.Time) > time.Minute {
		if _, err := p.db.Exec(ctx, `UPDATE user_credentials SET last_used_at = ? WHERE id = ?`, now, c.ID); err != nil {
			return User{}, Credential{}, err
		}
	}
	return u, c, nil
}

// Tokens lists the API tokens of a user.
func (p *People) Tokens(ctx context.Context, userID string) ([]Credential, error) {
	return store.Select[Credential](ctx, p.db, `SELECT * FROM user_credentials WHERE user_id = ? AND kind = ? ORDER BY created_at DESC`, userID, kindToken)
}

// Revoke ends a session or token of a user.
func (p *People) Revoke(ctx context.Context, u User, id string) error {
	return p.db.Tx(ctx, func(tx *store.Tx) error {
		n, err := tx.Exec(ctx, `DELETE FROM user_credentials WHERE id = ? AND user_id = ?`, id, u.ID)
		if err != nil {
			return err
		}
		if n == 0 {
			return store.ErrNotFound
		}
		return audit.Write(ctx, tx, audit.Event{Kind: "user.credential.revoke", Actor: u.Actor(), Resource: u.Actor(), Detail: map[string]any{"credential": id}})
	})
}

// Argon2id parameters recommended by OWASP: 19 MiB, two passes, one lane.
const (
	argonMemory = 19 * 1024
	argonTime   = 2
	argonSalt   = 16
	argonKey    = 32
)

// hashing limits how many passwords are hashed at the same time, so that many
// attempts to sign in cannot use up the memory.
var hashing = make(chan struct{}, 4)

func argon(password string, salt []byte, passes, memory, length uint32) []byte {
	hashing <- struct{}{}
	defer func() { <-hashing }()
	return argon2.IDKey([]byte(password), salt, passes, memory, 1, length)
}

var dummyHash = hashPassword("a password that no account has")

func hashPassword(password string) string {
	salt := make([]byte, argonSalt)
	if _, err := rand.Read(salt); err != nil {
		panic("identity: no entropy: " + err.Error())
	}
	key := argon(password, salt, argonTime, argonMemory, argonKey)
	enc := base64.RawStdEncoding
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=1$%s$%s", argon2.Version, argonMemory, argonTime, enc.EncodeToString(salt), enc.EncodeToString(key))
}

func checkPassword(password, encoded string) bool {
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 {
		return false
	}
	var memory, passes uint32
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=1", &memory, &passes); err != nil {
		return false
	}
	salt, err1 := base64.RawStdEncoding.DecodeString(parts[4])
	want, err2 := base64.RawStdEncoding.DecodeString(parts[5])
	if err1 != nil || err2 != nil || len(want) == 0 {
		return false
	}
	got := argon(password, salt, passes, memory, uint32(len(want))) //nolint:gosec // the length is 32
	return subtle.ConstantTimeCompare(got, want) == 1
}
