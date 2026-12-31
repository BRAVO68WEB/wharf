package auth

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"sync"
	"time"

	"github.com/BRAVO68WEB/wharf/internal/bcrypt"
	"github.com/BRAVO68WEB/wharf/internal/db"
)

const (
	// verifiedCredentialTTL is how long a successful /token verification may
	// skip bcrypt. A hit still re-reads the user and, for an access token,
	// the token row, so revoke and password changes take effect on the next
	// request. The TTL bounds how long a cached success can skip the CPU
	// cost, and how large the map can grow.
	verifiedCredentialTTL = 45 * time.Second

	// bcryptMaxInFlight caps concurrent bcrypt work. Cost 10 saturates a
	// core; an unbounded burst of uncached /token calls (CI retries) queues
	// behind this many comparisons instead of pegging the machine.
	bcryptMaxInFlight = 4
)

// verifiedCreds is the process-wide cache. Dashboard revoke and token
// rotation call InvalidateUserCredentials without holding the token handler.
var verifiedCreds = newCredCache(verifiedCredentialTTL, bcryptMaxInFlight)

// InvalidateUserCredentials drops every cached verification for username.
// Call it when that account's password changes or an access token is
// revoked or rotated. A missed call still cannot accept a revoked token or
// a replaced password: hits recheck the password hash and the token row.
func InvalidateUserCredentials(username string) {
	if username == "" {
		return
	}
	verifiedCreds.invalidate(username)
}

type credKind uint8

const (
	credPassword credKind = iota + 1
	credToken
)

type credHit struct {
	username     string
	userID       int64
	passwordHash string
	tokenHash    string
	kind         credKind
	expires      time.Time
}

func (h credHit) matches(user db.User) bool {
	return h.userID == user.ID && h.username == user.Username && h.passwordHash == user.PasswordHash
}

type credCache struct {
	mu      sync.Mutex
	ttl     time.Duration
	now     func() time.Time
	compare func(hashedPassword, password []byte) error
	sem     chan struct{}
	entries map[[32]byte]credHit
	byUser  map[string]map[[32]byte]struct{}
}

func newCredCache(ttl time.Duration, slots int) *credCache {
	if slots < 1 {
		slots = 1
	}
	if ttl <= 0 {
		ttl = verifiedCredentialTTL
	}
	return &credCache{
		ttl:     ttl,
		now:     time.Now,
		compare: bcrypt.CompareHashAndPassword,
		sem:     make(chan struct{}, slots),
		entries: make(map[[32]byte]credHit),
		byUser:  make(map[string]map[[32]byte]struct{}),
	}
}

// credentialKey is a one-way name for a username and secret. The secret is
// not stored. A length prefix keeps ("ab","c") distinct from ("a","bc").
func credentialKey(username, secret string) [32]byte {
	h := sha256.New()
	var n [8]byte
	binary.BigEndian.PutUint64(n[:], uint64(len(username)))
	_, _ = h.Write(n[:])
	_, _ = h.Write([]byte(username))
	binary.BigEndian.PutUint64(n[:], uint64(len(secret)))
	_, _ = h.Write(n[:])
	_, _ = h.Write([]byte(secret))
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

func (c *credCache) get(key [32]byte) (credHit, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	hit, ok := c.entries[key]
	if !ok {
		return credHit{}, false
	}
	if !c.now().Before(hit.expires) {
		c.deleteLocked(key, hit.username)
		return credHit{}, false
	}
	return hit, true
}

func (c *credCache) store(key [32]byte, hit credHit) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sweepLocked()
	if prev, ok := c.entries[key]; ok {
		c.unlinkLocked(prev.username, key)
	}
	hit.expires = c.now().Add(c.ttl)
	c.entries[key] = hit
	set := c.byUser[hit.username]
	if set == nil {
		set = make(map[[32]byte]struct{})
		c.byUser[hit.username] = set
	}
	set[key] = struct{}{}
}

func (c *credCache) delete(key [32]byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	hit, ok := c.entries[key]
	if !ok {
		return
	}
	c.deleteLocked(key, hit.username)
}

func (c *credCache) invalidate(username string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for key := range c.byUser[username] {
		delete(c.entries, key)
	}
	delete(c.byUser, username)
}

func (c *credCache) deleteLocked(key [32]byte, username string) {
	delete(c.entries, key)
	c.unlinkLocked(username, key)
}

func (c *credCache) unlinkLocked(username string, key [32]byte) {
	set := c.byUser[username]
	delete(set, key)
	if len(set) == 0 {
		delete(c.byUser, username)
	}
}

func (c *credCache) sweepLocked() {
	if len(c.entries) < 128 {
		return
	}
	now := c.now()
	for key, hit := range c.entries {
		if !now.Before(hit.expires) {
			c.deleteLocked(key, hit.username)
		}
	}
}

// compareHash runs bcrypt while holding one of the cache's slots. A canceled
// context does not take a slot. The check against ctx.Err happens before the
// select so a free slot and an already-canceled context cannot race into bcrypt.
func (c *credCache) compareHash(ctx context.Context, hashed, password []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case c.sem <- struct{}{}:
		defer func() { <-c.sem }()
	case <-ctx.Done():
		return ctx.Err()
	}
	return c.compare(hashed, password)
}
