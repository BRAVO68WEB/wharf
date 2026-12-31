package auth

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BRAVO68WEB/wharf/internal/bcrypt"
	"github.com/BRAVO68WEB/wharf/internal/db"
)

func newCredFixture(t *testing.T) (*TokenHandler, *credCache, *atomic.Int32, *sql.DB) {
	t.Helper()
	sqlDB, err := db.OpenAndMigrate(t.Context(), filepath.Join(t.TempDir(), "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	var compares atomic.Int32
	cache := newCredCache(verifiedCredentialTTL, 2)
	cache.compare = func(hashed, password []byte) error {
		compares.Add(1)
		return bcrypt.CompareHashAndPassword(hashed, password)
	}
	h := &TokenHandler{users: db.New(sqlDB), creds: cache}
	return h, cache, &compares, sqlDB
}

func credUser(t *testing.T, q db.Querier, username, password string, service bool) db.User {
	t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	user, err := q.CreateUser(t.Context(), db.CreateUserParams{
		Username:     username,
		PasswordHash: string(hash),
		IsService:    service,
	})
	if err != nil {
		t.Fatal(err)
	}
	return user
}

func TestCheckCredentials_passwordSkipsBcryptUntilInvalidateOrExpiry(t *testing.T) {
	h, cache, compares, _ := newCredFixture(t)
	credUser(t, h.users, "ada", "password-ok", false)
	ctx := t.Context()
	if err := h.checkCredentials(ctx, "ada", "password-ok"); err != nil {
		t.Fatal(err)
	}
	if err := h.checkCredentials(ctx, "ada", "password-ok"); err != nil {
		t.Fatal(err)
	}
	if got := compares.Load(); got != 1 {
		t.Fatalf("bcrypt calls after cached password = %d, want 1", got)
	}
	cache.invalidate("ada")
	if err := h.checkCredentials(ctx, "ada", "password-ok"); err != nil {
		t.Fatal(err)
	}
	if got := compares.Load(); got != 2 {
		t.Fatalf("bcrypt calls after invalidate = %d, want 2", got)
	}

	// Re-store under an injected clock, then step past the TTL.
	now := time.Now()
	cache.now = func() time.Time { return now }
	cache.invalidate("ada")
	if err := h.checkCredentials(ctx, "ada", "password-ok"); err != nil {
		t.Fatal(err)
	}
	now = now.Add(verifiedCredentialTTL + time.Second)
	if err := h.checkCredentials(ctx, "ada", "password-ok"); err != nil {
		t.Fatal(err)
	}
	if got := compares.Load(); got != 4 {
		t.Fatalf("bcrypt calls around TTL = %d, want 4", got)
	}
}

func TestCheckCredentials_passwordChangeDropsCache(t *testing.T) {
	h, _, compares, sqlDB := newCredFixture(t)
	credUser(t, h.users, "ada", "password-ok", false)
	ctx := t.Context()
	if err := h.checkCredentials(ctx, "ada", "password-ok"); err != nil {
		t.Fatal(err)
	}
	next, err := bcrypt.GenerateFromPassword([]byte("rotated-password"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sqlDB.ExecContext(ctx, `UPDATE users SET password_hash = ? WHERE username = ?`, string(next), "ada"); err != nil {
		t.Fatal(err)
	}
	if err := h.checkCredentials(ctx, "ada", "password-ok"); !errors.Is(err, errInvalidCredentials) {
		t.Fatalf("old password after change = %v, want invalid", err)
	}
	if err := h.checkCredentials(ctx, "ada", "rotated-password"); err != nil {
		t.Fatal(err)
	}
	if got := compares.Load(); got < 3 {
		t.Fatalf("bcrypt calls = %d, want the change to miss the cache", got)
	}
}

func TestCheckCredentials_accessTokenSkipsBcryptUntilRevoked(t *testing.T) {
	h, _, compares, _ := newCredFixture(t)
	user := credUser(t, h.users, "ci", "unused-secret-value", true)
	plain, tokenHash, err := NewAccessToken()
	if err != nil {
		t.Fatal(err)
	}
	row, err := h.users.CreateAccessToken(t.Context(), db.CreateAccessTokenParams{
		UserID: user.ID, Name: "default", TokenHash: tokenHash,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if err := h.checkCredentials(ctx, "ci", plain); err != nil {
		t.Fatal(err)
	}
	if err := h.checkCredentials(ctx, "ci", plain); err != nil {
		t.Fatal(err)
	}
	if got := compares.Load(); got != 1 {
		t.Fatalf("bcrypt calls for a cached token = %d, want 1", got)
	}
	n, err := h.users.RevokeAccessToken(ctx, db.RevokeAccessTokenParams{ID: row.ID, UserID: user.ID})
	if err != nil || n != 1 {
		t.Fatalf("revoke = %d, %v", n, err)
	}
	if err := h.checkCredentials(ctx, "ci", plain); !errors.Is(err, errInvalidCredentials) {
		t.Fatalf("revoked token = %v, want invalid", err)
	}
	if got := compares.Load(); got != 1 {
		t.Fatalf("bcrypt calls after revoke = %d, want 1 (db recheck, no bcrypt)", got)
	}
	if err := h.checkCredentials(ctx, "ci", "unused-secret-value"); !errors.Is(err, errInvalidCredentials) {
		t.Fatalf("service password = %v, want invalid", err)
	}
}

func TestCheckCredentials_failuresAreNotCached(t *testing.T) {
	h, _, compares, _ := newCredFixture(t)
	credUser(t, h.users, "ada", "password-ok", false)
	ctx := t.Context()
	for range 2 {
		if err := h.checkCredentials(ctx, "ada", "wrong-password"); !errors.Is(err, errInvalidCredentials) {
			t.Fatal(err)
		}
		if err := h.checkCredentials(ctx, "nobody", "wrong-password"); !errors.Is(err, errInvalidCredentials) {
			t.Fatal(err)
		}
	}
	if got := compares.Load(); got != 4 {
		t.Fatalf("bcrypt calls = %d, want 4 (no negative cache)", got)
	}
}

func TestInvalidateUserCredentials_clearsProcessCache(t *testing.T) {
	key := credentialKey("invalidate-me", "secret")
	verifiedCreds.store(key, credHit{
		username: "invalidate-me", userID: 9, passwordHash: "h", kind: credPassword,
	})
	t.Cleanup(func() { verifiedCreds.invalidate("invalidate-me") })
	InvalidateUserCredentials("invalidate-me")
	if _, ok := verifiedCreds.get(key); ok {
		t.Fatal("process cache still holds the credential")
	}
	InvalidateUserCredentials("")
}

func TestCredCache_compareHashIsBoundedAndCancelable(t *testing.T) {
	cache := newCredCache(time.Second, 1)
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	cache.compare = func(hashed, password []byte) error {
		entered <- struct{}{}
		<-release
		return nil
	}
	go func() { _ = cache.compareHash(context.Background(), []byte("h"), []byte("p")) }()
	<-entered

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- cache.compareHash(ctx, []byte("h"), []byte("p")) }()
	time.Sleep(30 * time.Millisecond)
	select {
	case <-entered:
		t.Fatal("second bcrypt started while the only slot was held")
	default:
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled waiter = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("waiter did not observe cancel")
	}
	close(release)
}
