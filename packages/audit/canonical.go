package audit

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"unicode/utf8"
)

// canonicalPayload builds the stored payload {"after":…,"before":…}
// (absent sides omitted) with a stable byte representation: object keys
// sorted, numbers kept exactly as written, no HTML escaping, no trailing
// newline. The same logical payload therefore always yields the same bytes
// and the same SHA-256 (guarantee G-3 / AUD-03).
func canonicalPayload(before, after map[string]any) ([]byte, string, error) {
	doc := map[string]any{}
	if before != nil {
		doc["before"] = before
	}
	if after != nil {
		doc["after"] = after
	}

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(doc); err != nil {
		return nil, "", invalid("payload cannot be encoded")
	}
	out := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	if len(out) > MaxPayloadBytes {
		return nil, "", invalid("payload exceeds %d bytes", MaxPayloadBytes)
	}
	sum := sha256.Sum256(out)
	return out, hex.EncodeToString(sum[:]), nil
}

// decodeObject requires raw to be valid UTF-8 (encoding/json would
// otherwise silently replace invalid bytes with U+FFFD) and a single JSON
// object. Field-level checks (allowlist, credential scan) are in schema.go.
func decodeObject(raw []byte, side string) (map[string]any, error) {
	if len(raw) > MaxPayloadBytes {
		return nil, invalid("%s exceeds %d bytes", side, MaxPayloadBytes)
	}
	if !utf8.Valid(raw) {
		return nil, invalid("%s is not valid UTF-8", side)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, invalid("%s is not valid JSON", side)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, invalid("%s must be a single JSON object", side)
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return nil, invalid("%s must be a JSON object", side)
	}
	return obj, nil
}
