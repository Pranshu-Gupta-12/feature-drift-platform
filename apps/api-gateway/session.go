package main

// Server-side browser sessions (Task 24, ADR-0014; owner decisions L1, L4).
//
// The browser holds only an opaque, random session ID in an HttpOnly cookie.
// The tokens live here, in Redis, sealed with AES-256-GCM under a key from
// the environment (SESSION_KEYS, with key IDs so keys can be rotated). Redis
// is keyed by the SHA-256 of the session ID, so a copy of Redis's data holds
// no usable cookie value. A session ends after an idle period or at an
// absolute limit, whichever comes first.

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	sessionCookieName = "__Host-fddp_session"
	loginCookieName   = "__Host-fddp_login"

	sessionKeyPrefix = "gw:sess:"
	sessionLockPfx   = "gw:sesslock:"
	// sessionTouchEvery limits Redis writes for the idle clock: the last-seen
	// time is rewritten at most this often (well below any idle timeout).
	sessionTouchEvery = 15 * time.Second
	// sessionLockTTL bounds one refresh (a token-endpoint round trip).
	sessionLockTTL = 10 * time.Second
)

var (
	errNoSession  = errors.New("api-gateway: no valid session")
	sessionIDForm = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`) // 32 random bytes, base64url
	keyIDForm     = regexp.MustCompile(`^[A-Za-z0-9_-]{1,32}$`)
)

// keyring seals with the active key and opens with any listed key.
type keyring struct {
	active string
	aeads  map[string]cipher.AEAD
}

// parseKeyring reads "kid:base64key[,kid:base64key...]"; the first entry is
// the active (sealing) key. Every key is 32 bytes (AES-256).
func parseKeyring(spec string) (*keyring, error) {
	k := &keyring{aeads: map[string]cipher.AEAD{}}
	for _, part := range strings.Split(spec, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		kid, b64, ok := strings.Cut(part, ":")
		if !ok || !keyIDForm.MatchString(kid) {
			return nil, fmt.Errorf("SESSION_KEYS: each entry is kid:base64key with a kid of 1-32 [A-Za-z0-9_-]")
		}
		if _, dup := k.aeads[kid]; dup {
			return nil, fmt.Errorf("SESSION_KEYS: key id %q listed twice", kid)
		}
		raw, err := base64.StdEncoding.DecodeString(b64)
		if err != nil || len(raw) != 32 {
			return nil, fmt.Errorf("SESSION_KEYS: key %q must be 32 bytes, base64", kid)
		}
		block, err := aes.NewCipher(raw)
		if err != nil {
			return nil, err
		}
		aead, err := cipher.NewGCM(block)
		if err != nil {
			return nil, err
		}
		k.aeads[kid] = aead
		if k.active == "" {
			k.active = kid
		}
	}
	if k.active == "" {
		return nil, fmt.Errorf("SESSION_KEYS: at least one key is required")
	}
	return k, nil
}

// seal returns "<kid>.<base64url(nonce|ciphertext)>"; aad binds the blob to
// its use (a session's Redis key, or the sign-in cookie).
func (k *keyring) seal(plaintext, aad []byte) (string, error) {
	aead := k.aeads[k.active]
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	out := aead.Seal(nonce, nonce, plaintext, aad)
	return k.active + "." + base64.RawURLEncoding.EncodeToString(out), nil
}

func (k *keyring) open(sealed string, aad []byte) ([]byte, error) {
	kid, b64, ok := strings.Cut(sealed, ".")
	aead, known := k.aeads[kid]
	if !ok || !known {
		return nil, errNoSession
	}
	raw, err := base64.RawURLEncoding.DecodeString(b64)
	if err != nil || len(raw) < aead.NonceSize() {
		return nil, errNoSession
	}
	pt, err := aead.Open(nil, raw[:aead.NonceSize()], raw[aead.NonceSize():], aad)
	if err != nil {
		return nil, errNoSession
	}
	return pt, nil
}

// randomToken is 32 random bytes, base64url (43 characters).
func randomToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// sessionData is what a session holds; all of it is sealed at rest.
type sessionData struct {
	Subject   string    `json:"sub"`
	TenantID  string    `json:"tenant_id"`
	Role      string    `json:"role"`
	Email     string    `json:"email,omitempty"` // verified at sign-in (Task 42)
	Access    string    `json:"access"`
	Refresh   string    `json:"refresh"`
	IDToken   string    `json:"id_token"`
	AccessExp time.Time `json:"access_exp"`
	Created   time.Time `json:"created"`
}

// sessionStore keeps sessions in Redis: one hash per session (fields
// "data", the sealed sessionData, and "seen", the last-seen Unix time),
// expiring at the absolute limit.
type sessionStore struct {
	rdb      redis.UniversalClient
	keys     *keyring
	idle     time.Duration
	absolute time.Duration
	now      func() time.Time
}

func sessionRedisKey(id string) string {
	h := sha256.Sum256([]byte(id))
	return sessionKeyPrefix + hex.EncodeToString(h[:])
}

func sessionLockKey(id string) string {
	h := sha256.Sum256([]byte(id))
	return sessionLockPfx + hex.EncodeToString(h[:])
}

// create stores d under a new random ID and returns the ID (the cookie value).
func (s *sessionStore) create(ctx context.Context, d sessionData) (string, error) {
	id, err := randomToken()
	if err != nil {
		return "", err
	}
	key := sessionRedisKey(id)
	blob, err := s.sealData(key, d)
	if err != nil {
		return "", err
	}
	pipe := s.rdb.TxPipeline()
	pipe.HSet(ctx, key, "data", blob, "seen", strconv.FormatInt(s.now().Unix(), 10))
	pipe.Expire(ctx, key, s.absolute)
	if _, err := pipe.Exec(ctx); err != nil {
		return "", err
	}
	return id, nil
}

// load returns the session for id, or errNoSession when it is unknown,
// idle too long or past its absolute limit (an expired session is deleted).
// It refreshes the idle clock.
func (s *sessionStore) load(ctx context.Context, id string) (*sessionData, error) {
	if !sessionIDForm.MatchString(id) {
		return nil, errNoSession
	}
	key := sessionRedisKey(id)
	vals, err := s.rdb.HGetAll(ctx, key).Result()
	if err != nil {
		return nil, err
	}
	if len(vals) == 0 {
		return nil, errNoSession
	}
	now := s.now()
	seen, err := strconv.ParseInt(vals["seen"], 10, 64)
	if err != nil || now.Sub(time.Unix(seen, 0)) > s.idle {
		_ = s.rdb.Del(ctx, key).Err()
		return nil, errNoSession
	}
	pt, err := s.keys.open(vals["data"], []byte(key))
	if err != nil {
		_ = s.rdb.Del(ctx, key).Err()
		return nil, errNoSession
	}
	var d sessionData
	if err := json.Unmarshal(pt, &d); err != nil {
		return nil, errNoSession
	}
	if !now.Before(d.Created.Add(s.absolute)) {
		_ = s.rdb.Del(ctx, key).Err()
		return nil, errNoSession
	}
	if now.Sub(time.Unix(seen, 0)) >= sessionTouchEvery {
		// Only if the session still exists (a parallel sign-out may have
		// deleted it): never resurrect a hash without its data.
		_ = touchScript.Run(ctx, s.rdb, []string{key}, strconv.FormatInt(now.Unix(), 10)).Err()
	}
	return &d, nil
}

// save replaces the data of an existing session (after a refresh); the
// absolute expiry of the Redis key is unchanged.
func (s *sessionStore) save(ctx context.Context, id string, d sessionData) error {
	key := sessionRedisKey(id)
	blob, err := s.sealData(key, d)
	if err != nil {
		return err
	}
	n, err := s.rdb.Exists(ctx, key).Result()
	if err != nil {
		return err
	}
	if n == 0 {
		return errNoSession
	}
	return s.rdb.HSet(ctx, key, "data", blob).Err()
}

func (s *sessionStore) delete(ctx context.Context, id string) error {
	if !sessionIDForm.MatchString(id) {
		return nil
	}
	return s.rdb.Del(ctx, sessionRedisKey(id)).Err()
}

func (s *sessionStore) sealData(key string, d sessionData) (string, error) {
	pt, err := json.Marshal(d)
	if err != nil {
		return "", err
	}
	return s.keys.seal(pt, []byte(key))
}

// lock takes the per-session refresh lock; only its holder (token) can
// release it. One refresh per session at a time (owner decision L4): with
// refresh-token rotation, a second refresh with the old token would make
// the provider end the session.
func (s *sessionStore) lock(ctx context.Context, id string) (string, bool, error) {
	token, err := randomToken()
	if err != nil {
		return "", false, err
	}
	ok, err := s.rdb.SetNX(ctx, sessionLockKey(id), token, sessionLockTTL).Result()
	return token, ok, err
}

var touchScript = redis.NewScript(`if redis.call("EXISTS", KEYS[1]) == 1 then return redis.call("HSET", KEYS[1], "seen", ARGV[1]) end return 0`)

var unlockScript = redis.NewScript(`if redis.call("GET", KEYS[1]) == ARGV[1] then return redis.call("DEL", KEYS[1]) end return 0`)

func (s *sessionStore) unlock(ctx context.Context, id, token string) {
	_ = unlockScript.Run(ctx, s.rdb, []string{sessionLockKey(id)}, token).Err()
}
