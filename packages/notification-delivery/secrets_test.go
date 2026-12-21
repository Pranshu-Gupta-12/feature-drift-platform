package delivery

import (
	"bytes"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
)

func key(b byte) string { return base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{b}, 32)) }

const (
	tenantA  = "11111111-1111-4111-8111-111111111111"
	tenantB  = "22222222-2222-4222-8222-222222222222"
	channel1 = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	channel2 = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
)

// NS-58: keyring configuration fails closed and never echoes key material.
func TestParseKeyring(t *testing.T) {
	good, err := ParseKeyring("k1:"+key(1)+", k2:"+key(2), "k2")
	if err != nil || good.ActiveKeyID() != "k2" {
		t.Fatalf("valid keyring: %v", err)
	}
	bad := map[string][2]string{
		"empty":           {"", "k1"},
		"no active":       {"k1:" + key(1), ""},
		"active missing":  {"k1:" + key(1), "k9"},
		"short key":       {"k1:" + base64.StdEncoding.EncodeToString([]byte("short")), "k1"},
		"not base64":      {"k1:%%%%", "k1"},
		"bad id":          {"k 1:" + key(1), "k 1"},
		"duplicate":       {"k1:" + key(1) + ",k1:" + key(2), "k1"},
		"missing colon":   {"k1" + key(1), "k1"},
		"long id":         {strings.Repeat("a", 65) + ":" + key(1), strings.Repeat("a", 65)},
		"active not in s": {"k1:" + key(1), "k2"},
	}
	for name, c := range bad {
		_, err := ParseKeyring(c[0], c[1])
		if !errors.Is(err, ErrKeyring) {
			t.Errorf("%s: %v", name, err)
		}
		if err != nil && strings.Contains(err.Error(), key(1)) {
			t.Errorf("%s: error contains key material", name)
		}
	}
}

// NS-07 / NS-78: sealing round-trips; ciphertext is bound to its tenant
// and channel; unknown keys and tampering fail closed; a non-active listed
// key still decrypts (rotation).
func TestSealOpen(t *testing.T) {
	k1, _ := ParseKeyring("k1:"+key(1), "k1")
	secret, err := NewSigningSecret()
	if err != nil || !strings.HasPrefix(secret, "whsec_") || len(secret) != 6+43 {
		t.Fatalf("secret %q %v", secret, err)
	}
	ct, kid, err := k1.Seal(tenantA, channel1, []byte(secret))
	if err != nil || kid != "k1" || bytes.Contains(ct, []byte(secret)) || ct[0] != 0x01 {
		t.Fatalf("seal: %v", err)
	}
	pt, err := k1.Open(kid, ct, strings.ToUpper(tenantA), channel1)
	if err != nil || string(pt) != secret {
		t.Fatalf("open: %v", err)
	}
	for name, f := range map[string]func() error{
		"other channel": func() error { _, err := k1.Open(kid, ct, tenantA, channel2); return err },
		"other tenant":  func() error { _, err := k1.Open(kid, ct, tenantB, channel1); return err },
		"unknown key":   func() error { _, err := k1.Open("k9", ct, tenantA, channel1); return err },
		"tampered": func() error {
			c := append([]byte(nil), ct...)
			c[len(c)-1] ^= 1
			_, err := k1.Open(kid, c, tenantA, channel1)
			return err
		},
		"truncated": func() error { _, err := k1.Open(kid, ct[:10], tenantA, channel1); return err },
		"bad version": func() error {
			c := append([]byte{0x02}, ct[1:]...)
			_, err := k1.Open(kid, c, tenantA, channel1)
			return err
		},
	} {
		if err := f(); !errors.Is(err, ErrSecretUnavailable) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Rotation: a keyring whose active key is k2 still opens k1 data.
	k2, _ := ParseKeyring("k1:"+key(1)+",k2:"+key(2), "k2")
	if pt, err := k2.Open("k1", ct, tenantA, channel1); err != nil || string(pt) != secret {
		t.Fatalf("rotation: %v", err)
	}
	ct2, kid2, _ := k2.Seal(tenantA, channel1, []byte(secret))
	if kid2 != "k2" {
		t.Fatal("new data must use the active key")
	}
	if _, err := k1.Open(kid2, ct2, tenantA, channel1); !errors.Is(err, ErrSecretUnavailable) {
		t.Fatal("a keyring without k2 must fail closed")
	}
}

// NS-80: codes are 40-bit base32; only a keyed hash is stored; comparison
// is constant time and bound to tenant, channel and key.
func TestVerificationCodes(t *testing.T) {
	k, _ := ParseKeyring("k1:"+key(1), "k1")
	seen := map[string]bool{}
	for i := 0; i < 50; i++ {
		c, err := NewVerificationCode()
		if err != nil || len(c) != VerificationCodeLength || NormalizeCode(c) != c {
			t.Fatalf("code %q %v", c, err)
		}
		seen[c] = true
	}
	if len(seen) < 49 {
		t.Fatal("codes are not random")
	}
	code, _ := NewVerificationCode()
	h := k.HashCode(tenantA, channel1, code)
	if bytes.Contains(h, []byte(code)) || h[0] != 0x01 || len(h) != 1+2+1+32 {
		t.Fatalf("hash layout %x", h)
	}
	if !k.CheckCode(h, tenantA, channel1, code) {
		t.Fatal("matching code rejected")
	}
	if !k.CheckCode(h, tenantA, channel1, NormalizeCode(strings.ToLower(code[:4])+"-"+code[4:])) {
		t.Fatal("normalized input rejected")
	}
	other, _ := NewVerificationCode()
	for name, ok := range map[string]bool{
		"wrong code":     k.CheckCode(h, tenantA, channel1, other),
		"other channel":  k.CheckCode(h, tenantA, channel2, code),
		"other tenant":   k.CheckCode(h, tenantB, channel1, code),
		"empty code":     k.CheckCode(h, tenantA, channel1, ""),
		"malformed hash": k.CheckCode([]byte{1, 2}, tenantA, channel1, code),
	} {
		if ok {
			t.Errorf("%s accepted", name)
		}
	}
	k9, _ := ParseKeyring("k9:"+key(9), "k9")
	if k9.CheckCode(h, tenantA, channel1, code) {
		t.Fatal("unknown key id must never match")
	}
	for _, bad := range []string{"", "ABC", "ABCDEFG1", "ABCDEFGHI", "ABCD!FGH"} {
		if NormalizeCode(bad) != "" {
			t.Errorf("%q normalized", bad)
		}
	}
}

// NS-23 / NS-36: deterministic, distinct identifiers.
func TestDeterministicIDs(t *testing.T) {
	ev := "33333333-3333-4333-8333-333333333333"
	n1 := NotificationID(ev, channel1)
	if !IsUUID(n1) || n1 != NotificationID(strings.ToUpper(ev), channel1) || n1 == NotificationID(ev, channel2) || n1[14] != '5' {
		t.Fatalf("notification id %s", n1)
	}
	e1, e2 := DispatchEventID(n1, 1), DispatchEventID(n1, 2)
	if !IsUUID(e1) || e1 == e2 || e1 != DispatchEventID(strings.ToUpper(n1), 1) || e1 == n1 {
		t.Fatalf("dispatch ids %s %s", e1, e2)
	}
	if string(DispatchRecordKey(tenantA, channel1)) != string(DispatchRecordKey(strings.ToUpper(tenantA), channel1)) ||
		string(DispatchRecordKey(tenantA, channel1)) == string(DispatchRecordKey(tenantA, channel2)) || len(DispatchRecordKey(tenantA, channel1)) != 64 {
		t.Fatal("record key")
	}
}
