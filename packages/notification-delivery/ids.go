package delivery

import (
	"crypto/sha1" //nolint:gosec // RFC 4122 §4.3 name-based UUIDs are defined over SHA-1; not used for security.
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Deterministic identifiers shared by apps/notification-service (router,
// relay) and workers/notification-dispatch-worker (retries), so both
// derive exactly the same ids (approved scope §7.2, §7.3, §9).

// notificationNamespace and dispatchEventNamespace are fixed, randomly
// generated RFC 4122 namespaces; changing either would change every id and
// break idempotency.
var (
	notificationNamespace  = [16]byte{0x2b, 0x8e, 0x47, 0xd1, 0x5c, 0x0a, 0x4f, 0x93, 0xb6, 0x1d, 0x7e, 0x22, 0x9a, 0x64, 0xc3, 0x58}
	dispatchEventNamespace = [16]byte{0x91, 0x3f, 0x0c, 0x6a, 0xe4, 0x75, 0x4b, 0x2d, 0x8f, 0x50, 0x16, 0xab, 0x3e, 0xc7, 0x09, 0xd4}
)

var uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// IsUUID reports whether s is a canonical UUID string.
func IsUUID(s string) bool { return uuidPattern.MatchString(s) }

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

// NotificationID is UUIDv5(alert event id, channel id): the stable
// idempotency key of one delivery across all attempts.
func NotificationID(alertEventID, channelID string) string {
	return uuidV5(notificationNamespace, strings.ToLower(alertEventID)+"|"+strings.ToLower(channelID))
}

// DispatchEventID is UUIDv5(notification id, attempt number): the Kafka
// event id of one attempt, stable across relay retries and different per
// attempt.
func DispatchEventID(notificationID string, attempt int) string {
	return uuidV5(dispatchEventNamespace, strings.ToLower(notificationID)+"|"+strconv.Itoa(attempt))
}

// DispatchRecordKey is the notifications.dispatch partition key: hex
// SHA-256 of lower(tenant) ":" lower(channel), so one channel's attempts
// share a partition.
func DispatchRecordKey(tenantID, channelID string) []byte {
	sum := sha256.Sum256([]byte(strings.ToLower(tenantID) + ":" + strings.ToLower(channelID)))
	return []byte(hex.EncodeToString(sum[:]))
}
