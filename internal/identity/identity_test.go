package identity

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/JosephkPaul/agent-governance/internal/secrets"
	"github.com/JosephkPaul/agent-governance/internal/store"
	"github.com/JosephkPaul/agent-governance/internal/store/storetest"
)

const password = "correct horse battery"

func newPeople(t *testing.T, db *store.DB) *People {
	t.Helper()
	keys, err := secrets.New(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	return NewPeople(db, keys)
}

func TestLoginAndSession(t *testing.T) {
	storetest.Each(t, func(t *testing.T, db *store.DB) {
		p, ctx := newPeople(t, db), t.Context()
		u, err := p.Create(ctx, "system", " Dana@Example.com ", "Dana", password, Admin)
		if err != nil || u.Email != "dana@example.com" {
			t.Fatalf("got %+v, %v", u, err)
		}
		for _, bad := range [][2]string{{"dana@example.com", "wrong"}, {"nobody@example.com", password}} {
			if _, _, err := p.Login(ctx, bad[0], bad[1]); !errors.Is(err, ErrCredentials) {
				t.Errorf("login %v: got %v", bad, err)
			}
		}
		_, cookie, err := p.Login(ctx, "DANA@example.com", password)
		if err != nil {
			t.Fatal(err)
		}
		got, cred, err := p.Authenticate(ctx, cookie)
		if err != nil || got.ID != u.ID {
			t.Fatalf("got %+v, %v", got, err)
		}
		if _, _, err := p.Authenticate(ctx, cookie+"x"); !errors.Is(err, ErrCredentials) {
			t.Errorf("a changed secret must fail, got %v", err)
		}
		if err := p.Revoke(ctx, got, cred.ID); err != nil {
			t.Fatal(err)
		}
		if _, _, err := p.Authenticate(ctx, cookie); !errors.Is(err, ErrCredentials) {
			t.Errorf("a revoked session must fail, got %v", err)
		}
	})
}

func TestAccessChangesSignOutAndKeepAnAdmin(t *testing.T) {
	p, ctx := newPeople(t, storetest.Open(t)), t.Context()
	admin, err := p.Create(ctx, "system", "a@example.com", "A", password, Admin)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.SetAccess(ctx, "user:a", admin.ID, Viewer, false); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("got %v, want ErrLastAdmin", err)
	}
	other, err := p.Create(ctx, "user:a", "b@example.com", "B", password, Operator)
	if err != nil {
		t.Fatal(err)
	}
	_, token, err := p.IssueToken(ctx, other, "ci", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.SetAccess(ctx, "user:a", other.ID, Operator, true); err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.Authenticate(ctx, token); !errors.Is(err, ErrCredentials) {
		t.Fatalf("tokens of a disabled user must stop working, got %v", err)
	}
}

// Two administrators who remove each other at the same moment must not leave
// the platform without one.
func TestOneAdministratorStays(t *testing.T) {
	storetest.Each(t, func(t *testing.T, db *store.DB) {
		p, ctx := newPeople(t, db), t.Context()
		var admins []User
		for _, email := range []string{"a@example.com", "b@example.com"} {
			u, err := p.Create(ctx, "test", email, "", password, Admin)
			if err != nil {
				t.Fatal(err)
			}
			admins = append(admins, u)
		}
		var refused atomic.Int32
		var wg sync.WaitGroup
		for _, u := range admins {
			wg.Go(func() {
				if err := p.SetAccess(ctx, "test", u.ID, Viewer, false); errors.Is(err, ErrLastAdmin) {
					refused.Add(1)
				} else if err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		if refused.Load() != 1 {
			t.Errorf("%d of 2 changes were refused, want 1", refused.Load())
		}
	})
}

func TestRoles(t *testing.T) {
	if !Admin.Includes(Viewer) || Operator.Includes(Approver) || Role("root").Includes(Viewer) {
		t.Fatal("roles must include exactly the roles below them")
	}
}

func TestTokens(t *testing.T) {
	keys, err := secrets.New(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	tokens := NewTokens(keys.TokenKey(), "https://gw.example.com")
	raw, err := tokens.Issue("agt_1", "agk_1", "user@example.com")
	if err != nil {
		t.Fatal(err)
	}
	c, err := tokens.Verify(raw)
	if err != nil || c.Subject != "agt_1" || c.KeyID != "agk_1" || c.OnBehalfOf != "user@example.com" {
		t.Fatalf("got %+v, %v", c, err)
	}
	if _, err := NewTokens(keys.TokenKey(), "https://other.example.com").Verify(raw); err == nil {
		t.Error("a token for another gateway must be refused")
	}
	unsigned, err := jwt.NewWithClaims(jwt.SigningMethodNone, c).SignedString(jwt.UnsafeAllowNoneSignatureType)
	if err != nil {
		t.Fatal(err)
	}
	c.ExpiresAt = jwt.NewNumericDate(time.Now().Add(-time.Minute))
	expired, err := jwt.NewWithClaims(jwt.SigningMethodEdDSA, c).SignedString(keys.TokenKey())
	if err != nil {
		t.Fatal(err)
	}
	for name, bad := range map[string]string{"unsigned": unsigned, "expired": expired, "garbage": "a.b.c"} {
		if _, err := tokens.Verify(bad); err == nil {
			t.Errorf("%s token must be refused", name)
		}
	}
}
