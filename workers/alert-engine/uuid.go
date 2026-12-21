package main

import (
	"crypto/sha1" //nolint:gosec // RFC 4122 §4.3 name-based UUIDs are defined over SHA-1; not used for security.
	"fmt"
	"regexp"
)

// alertEventNamespace is the RFC 4122 namespace of alert-event ids
// (alerts.triggered). It is a fixed, randomly generated constant; changing
// it would change every event id and break consumer deduplication.
var alertEventNamespace = [16]byte{0x6f, 0x3b, 0x0e, 0x5a, 0x9c, 0x2d, 0x4e, 0x71, 0xa8, 0x05, 0x3c, 0x9e, 0x41, 0xd2, 0x7b, 0x16}

var uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

func isUUID(s string) bool { return uuidPattern.MatchString(s) }

// uuidV5 returns the RFC 4122 version-5 (SHA-1, name-based) UUID of name in
// namespace ns, in lowercase canonical form. Deterministic: the same inputs
// always give the same id.
func uuidV5(ns [16]byte, name string) string {
	h := sha1.New() //nolint:gosec
	h.Write(ns[:])
	h.Write([]byte(name))
	var b [16]byte
	copy(b[:], h.Sum(nil))
	b[6] = b[6]&0x0f | 0x50
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
