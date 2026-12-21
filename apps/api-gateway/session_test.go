package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func testKey(t *testing.T) string {
	t.Helper()
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(b)
}

func TestKeyring_Parse(t *testing.T) {
	k1, k2 := testKey(t), testKey(t)
	for _, bad := range []string{
		"", " , ", "k1", "k1:" + base64.StdEncoding.EncodeToString([]byte("short")), "bad kid!:" + k1,
		"k1:" + k1 + ",k1:" + k2, "k1:not-base64",
	} {
		if _, err := parseKeyring(bad); err == nil {
			t.Errorf("parseKeyring(%q): want an error", bad)
		}
	}
	k, err := parseKeyring("new:" + k2 + ", old:" + k1)
	if err != nil {
		t.Fatal(err)
	}
	if k.active != "new" || len(k.aeads) != 2 {
		t.Fatalf("active %q, %d keys", k.active, len(k.aeads))
	}
}

// Sealed blobs open only with the same purpose (AAD), are tamper-evident,
// and an old key still opens after a new key becomes active (rotation).
func TestKeyring_SealOpenRotate(t *testing.T) {
	oldKey, newKey := testKey(t), testKey(t)
	old, _ := parseKeyring("old:" + oldKey)
	sealed, err := old.seal([]byte("refresh-token-secret"), []byte("aad-1"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(sealed, "refresh-token-secret") || !strings.HasPrefix(sealed, "old.") {
		t.Fatalf("sealed form %q", sealed)
	}
	if pt, err := old.open(sealed, []byte("aad-1")); err != nil || string(pt) != "refresh-token-secret" {
		t.Fatalf("open: %q %v", pt, err)
	}
	if _, err := old.open(sealed, []byte("aad-2")); err == nil {
		t.Error("opened with another AAD")
	}
	raw := []byte(sealed)
	raw[len(raw)-3] ^= 0x01
	if _, err := old.open(string(raw), []byte("aad-1")); err == nil {
		t.Error("opened a tampered blob")
	}
	rotated, _ := parseKeyring("new:" + newKey + ",old:" + oldKey)
	if pt, err := rotated.open(sealed, []byte("aad-1")); err != nil || string(pt) != "refresh-token-secret" {
		t.Fatalf("old blob after rotation: %v", err)
	}
	if s2, _ := rotated.seal([]byte("x"), nil); !strings.HasPrefix(s2, "new.") {
		t.Errorf("rotated keyring seals with %q", s2)
	}
	onlyNew, _ := parseKeyring("new:" + newKey)
	if _, err := onlyNew.open(sealed, []byte("aad-1")); err == nil {
		t.Error("opened with a keyring that lacks the key")
	}
}

type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *testClock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *testClock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newTestStore(t *testing.T, idle, absolute time.Duration) (*sessionStore, *miniredis.Miniredis, *testClock) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { rdb.Close() })
	keys, err := parseKeyring("k1:" + testKey(t))
	if err != nil {
		t.Fatal(err)
	}
	clock := &testClock{t: time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)}
	return &sessionStore{rdb: rdb, keys: keys, idle: idle, absolute: absolute, now: clock.now}, mr, clock
}

// Redis holds only a hash of the session ID and sealed data: neither the
// cookie value nor any token appears in Redis.
func TestSessionStore_CreateLoadAndAtRest(t *testing.T) {
	s, mr, clock := newTestStore(t, 30*time.Minute, 12*time.Hour)
	ctx := context.Background()
	d := sessionData{Subject: "u1", TenantID: testTenant, Role: "viewer", Access: "ACCESS-TOKEN-1", Refresh: "REFRESH-TOKEN-1", IDToken: "ID-TOKEN-1", AccessExp: clock.now().Add(5 * time.Minute), Created: clock.now()}
	id, err := s.create(ctx, d)
	if err != nil {
		t.Fatal(err)
	}
	if !sessionIDForm.MatchString(id) {
		t.Fatalf("session ID %q is not 32 random bytes in base64url", id)
	}
	got, err := s.load(ctx, id)
	if err != nil || got.Access != "ACCESS-TOKEN-1" || got.Refresh != "REFRESH-TOKEN-1" || got.Role != "viewer" {
		t.Fatalf("load: %+v %v", got, err)
	}
	keys := mr.Keys()
	if len(keys) != 1 || keys[0] != sessionRedisKey(id) || strings.Contains(keys[0], id) {
		t.Fatalf("redis keys %v", keys)
	}
	if ttl := mr.TTL(keys[0]); ttl != 12*time.Hour {
		t.Errorf("redis TTL %v, want the absolute limit", ttl)
	}
	dump := mr.Dump()
	for _, secret := range []string{id, "ACCESS-TOKEN-1", "REFRESH-TOKEN-1", "ID-TOKEN-1", testTenant} {
		if strings.Contains(dump, secret) {
			t.Errorf("redis holds %q in clear", secret)
		}
	}
	if _, err := s.load(ctx, "not-a-session-id"); !errors.Is(err, errNoSession) {
		t.Errorf("malformed ID: %v", err)
	}
	other, _ := randomToken()
	if _, err := s.load(ctx, other); !errors.Is(err, errNoSession) {
		t.Errorf("unknown ID: %v", err)
	}
}

// Idle timeout (30 min since the last request) and absolute timeout (12 h
// since sign-in), owner decision L4; an expired session is deleted.
func TestSessionStore_IdleAndAbsoluteExpiry(t *testing.T) {
	ctx := context.Background()
	s, mr, clock := newTestStore(t, 30*time.Minute, 12*time.Hour)
	id, _ := s.create(ctx, sessionData{Subject: "u1", Created: clock.now()})
	// Active use keeps it alive past several idle periods...
	for i := 0; i < 5; i++ {
		clock.add(20 * time.Minute)
		if _, err := s.load(ctx, id); err != nil {
			t.Fatalf("active session ended after %d steps: %v", i, err)
		}
	}
	// ...but 31 idle minutes end it.
	clock.add(31 * time.Minute)
	if _, err := s.load(ctx, id); !errors.Is(err, errNoSession) {
		t.Fatalf("idle session: %v", err)
	}
	if len(mr.Keys()) != 0 {
		t.Errorf("idle session not deleted: %v", mr.Keys())
	}

	id2, _ := s.create(ctx, sessionData{Subject: "u2", Created: clock.now()})
	for elapsed := time.Duration(0); elapsed < 12*time.Hour-25*time.Minute; elapsed += 25 * time.Minute {
		clock.add(25 * time.Minute)
		if _, err := s.load(ctx, id2); err != nil {
			t.Fatalf("session ended at %v: %v", elapsed, err)
		}
	}
	clock.add(30 * time.Minute) // now past 12 h since creation, within the idle limit
	if _, err := s.load(ctx, id2); !errors.Is(err, errNoSession) {
		t.Fatalf("session past the absolute limit: %v", err)
	}
}

func TestSessionStore_SaveDeleteAndLock(t *testing.T) {
	ctx := context.Background()
	s, _, clock := newTestStore(t, time.Hour, 2*time.Hour)
	id, _ := s.create(ctx, sessionData{Subject: "u1", Access: "a1", Created: clock.now()})
	if err := s.save(ctx, id, sessionData{Subject: "u1", Access: "a2", Created: clock.now()}); err != nil {
		t.Fatal(err)
	}
	if d, _ := s.load(ctx, id); d.Access != "a2" {
		t.Fatalf("after save: %q", d.Access)
	}

	tok, ok, err := s.lock(ctx, id)
	if err != nil || !ok {
		t.Fatalf("first lock: %v %v", ok, err)
	}
	if _, ok2, _ := s.lock(ctx, id); ok2 {
		t.Fatal("second lock taken while the first is held")
	}
	s.unlock(ctx, id, "someone-else")
	if _, ok3, _ := s.lock(ctx, id); ok3 {
		t.Fatal("a non-holder released the lock")
	}
	s.unlock(ctx, id, tok)
	if tok4, ok4, _ := s.lock(ctx, id); !ok4 {
		t.Fatal("lock not released by its holder")
	} else {
		s.unlock(ctx, id, tok4)
	}

	if err := s.delete(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := s.load(ctx, id); !errors.Is(err, errNoSession) {
		t.Fatalf("after delete: %v", err)
	}
	if err := s.save(ctx, id, sessionData{}); !errors.Is(err, errNoSession) {
		t.Fatalf("save after delete must not recreate the session: %v", err)
	}
}
