package delivery

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/base64"
	"errors"
	"regexp"
	"strings"
)

// Secret handling (OD-8, approved scope §8.2).
//
// Configured-key encryption is an INTERIM measure until a KMS or secrets
// manager exists (EDD §28). Keys come from the runtime environment
// (NOTIFICATION_SECRET_KEYS, NOTIFICATION_SECRET_ACTIVE_KEY_ID) and are
// never committed to the repository.

// ErrSecretUnavailable: an unknown key id or a failed decryption. Callers
// fail closed (never send, never fall back).
var ErrSecretUnavailable = errors.New("delivery: secret unavailable")

// ErrKeyring: the keyring configuration is missing or malformed. The
// message never contains key material.
var ErrKeyring = errors.New("delivery: invalid notification secret keyring configuration")

const (
	sealVersion   = 0x01
	codeVersion   = 0x01
	secretPrefix  = "whsec_"
	aadPrefix     = "fddp/notification-channel-secret/v1|"
	codeKeyDomain = "fddp/verification-code/v1"
	// VerificationCodeLength: 8 base32 characters = 40 bits.
	VerificationCodeLength = 8
)

var keyIDPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// Keyring holds AES-256 keys by id and the active id used for new data.
type Keyring struct {
	keys   map[string][]byte
	active string
}

// ParseKeyring parses "id1:<base64 32 bytes>,id2:<...>" and the active id.
func ParseKeyring(spec, activeID string) (*Keyring, error) {
	k := &Keyring{keys: map[string][]byte{}, active: strings.TrimSpace(activeID)}
	for _, entry := range strings.Split(spec, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		id, enc, ok := strings.Cut(entry, ":")
		if !ok || !keyIDPattern.MatchString(id) {
			return nil, ErrKeyring
		}
		raw, err := base64.StdEncoding.DecodeString(enc)
		if err != nil {
			raw, err = base64.RawURLEncoding.DecodeString(strings.TrimRight(enc, "="))
		}
		if err != nil || len(raw) != 32 {
			return nil, ErrKeyring
		}
		if _, dup := k.keys[id]; dup {
			return nil, ErrKeyring
		}
		k.keys[id] = raw
	}
	if len(k.keys) == 0 || !keyIDPattern.MatchString(k.active) {
		return nil, ErrKeyring
	}
	if _, ok := k.keys[k.active]; !ok {
		return nil, ErrKeyring
	}
	return k, nil
}

// ActiveKeyID returns the id new ciphertext and code hashes use.
func (k *Keyring) ActiveKeyID() string { return k.active }

func aad(tenantID, channelID string) []byte {
	return []byte(aadPrefix + strings.ToLower(tenantID) + "|" + strings.ToLower(channelID))
}

// NewSigningSecret returns a new webhook signing secret: "whsec_" +
// base64url(32 random bytes). The HMAC key is the UTF-8 bytes of the whole
// returned string.
func NewSigningSecret() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return secretPrefix + base64.RawURLEncoding.EncodeToString(b[:]), nil
}

// Seal encrypts plaintext with the active key: 0x01 ‖ nonce(12) ‖
// AES-256-GCM(ciphertext ‖ tag), AAD bound to the tenant and channel.
func (k *Keyring) Seal(tenantID, channelID string, plaintext []byte) (ciphertext []byte, keyID string, err error) {
	gcm, err := newGCM(k.keys[k.active])
	if err != nil {
		return nil, "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, "", err
	}
	out := append([]byte{sealVersion}, nonce...)
	out = gcm.Seal(out, nonce, plaintext, aad(tenantID, channelID))
	return out, k.active, nil
}

// Open decrypts ciphertext produced by Seal for the same tenant and
// channel. Any failure (unknown key id, wrong row, tampering) returns
// ErrSecretUnavailable.
func (k *Keyring) Open(keyID string, ciphertext []byte, tenantID, channelID string) ([]byte, error) {
	key, ok := k.keys[keyID]
	if !ok {
		return nil, ErrSecretUnavailable
	}
	gcm, err := newGCM(key)
	if err != nil {
		return nil, ErrSecretUnavailable
	}
	ns := gcm.NonceSize()
	if len(ciphertext) < 1+ns+gcm.Overhead() || ciphertext[0] != sealVersion {
		return nil, ErrSecretUnavailable
	}
	pt, err := gcm.Open(nil, ciphertext[1:1+ns], ciphertext[1+ns:], aad(tenantID, channelID))
	if err != nil {
		return nil, ErrSecretUnavailable
	}
	return pt, nil
}

func newGCM(key []byte) (cipher.AEAD, error) {
	if len(key) != 32 {
		return nil, ErrSecretUnavailable
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

var codeEncoding = base32.StdEncoding.WithPadding(base32.NoPadding)

// NewVerificationCode returns 8 base32 characters (40 random bits).
func NewVerificationCode() (string, error) {
	var b [5]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return codeEncoding.EncodeToString(b[:]), nil
}

// NormalizeCode upper-cases and removes spaces and hyphens a person may
// type; it returns "" when the result is not a well-formed code.
func NormalizeCode(code string) string {
	c := strings.ToUpper(strings.NewReplacer(" ", "", "-", "").Replace(code))
	if len(c) != VerificationCodeLength {
		return ""
	}
	if _, err := codeEncoding.DecodeString(c); err != nil {
		return ""
	}
	return c
}

func codeKey(key []byte) []byte {
	h := sha256.New()
	h.Write([]byte(codeKeyDomain))
	h.Write(key)
	return h.Sum(nil)
}

func codeMAC(key []byte, tenantID, channelID, code string) []byte {
	m := hmac.New(sha256.New, codeKey(key))
	m.Write([]byte(strings.ToLower(tenantID)))
	m.Write([]byte{0})
	m.Write([]byte(strings.ToLower(channelID)))
	m.Write([]byte{0})
	m.Write([]byte(code))
	return m.Sum(nil)
}

// HashCode returns 0x01 ‖ key_id ‖ 0x00 ‖ HMAC-SHA-256(K_code, tenant ‖
// 0x00 ‖ channel ‖ 0x00 ‖ code), with K_code = SHA-256(domain ‖ key) of
// the active key. code must already be normalized.
func (k *Keyring) HashCode(tenantID, channelID, code string) []byte {
	out := append([]byte{codeVersion}, []byte(k.active)...)
	out = append(out, 0)
	return append(out, codeMAC(k.keys[k.active], tenantID, channelID, code)...)
}

// CheckCode compares a normalized code with a stored hash in constant
// time. An unknown key id or malformed hash never matches.
func (k *Keyring) CheckCode(stored []byte, tenantID, channelID, code string) bool {
	if len(stored) < 3 || stored[0] != codeVersion {
		return false
	}
	sep := -1
	for i := 1; i < len(stored); i++ {
		if stored[i] == 0 {
			sep = i
			break
		}
	}
	if sep < 2 {
		return false
	}
	key, ok := k.keys[string(stored[1:sep])]
	if !ok || code == "" {
		return false
	}
	return hmac.Equal(stored[sep+1:], codeMAC(key, tenantID, channelID, code))
}
