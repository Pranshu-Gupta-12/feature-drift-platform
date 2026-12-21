package audit

import (
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

var (
	actionPattern   = regexp.MustCompile(`^[a-z][a-z_]*\.[a-z][a-z_]*$`)
	resourcePattern = regexp.MustCompile(`^[a-z][a-z_]*$`)
	uuidPattern     = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	tracePattern    = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)
)

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidEvent, fmt.Sprintf(format, args...))
}

// sensitive is invalid() for credential-like tenant data: the error
// matches both ErrInvalidEvent and ErrSensitiveContent.
func sensitive(format string, args ...any) error {
	return fmt.Errorf("%w: %w: %s", ErrInvalidEvent, ErrSensitiveContent, fmt.Sprintf(format, args...))
}

func cleanText(s string, min, max int) bool {
	return len(s) >= min && len(s) <= max && utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}

func validTraceID(id string) bool { return tracePattern.MatchString(id) }

func validatePrincipal(p Principal) (ActorType, error) {
	if !uuidPattern.MatchString(p.TenantID) {
		return "", invalid("tenant id is not a UUID")
	}
	if !cleanText(p.Subject, 1, MaxSubjectBytes) {
		return "", invalid("subject must be 1-%d bytes of valid UTF-8 without NUL", MaxSubjectBytes)
	}
	switch p.AuthMethod {
	case string(ActorOIDC):
		return ActorOIDC, nil
	case string(ActorAPIKey):
		return ActorAPIKey, nil
	case string(ActorSystem):
		if p.system {
			return ActorSystem, nil
		}
		return "", invalid("system principals must be built with NewSystemPrincipal")
	default:
		return "", invalid("unsupported auth method")
	}
}

// validateEvent checks e and returns the canonical payload bytes and their
// SHA-256 (hex).
func validateEvent(e Event) ([]byte, string, error) {
	if len(e.Action) > MaxActionBytes || !actionPattern.MatchString(e.Action) {
		return nil, "", invalid("action must match <resource>.<verb> in lower case")
	}
	if len(e.ResourceType) > MaxActionBytes || !resourcePattern.MatchString(e.ResourceType) {
		return nil, "", invalid("resource type must be lower-case letters and underscores")
	}
	if !cleanText(e.ResourceID, 1, MaxResourceID) {
		return nil, "", invalid("resource id must be 1-%d bytes of valid UTF-8 without NUL", MaxResourceID)
	}
	if !cleanText(e.Summary, 1, MaxSummaryBytes) {
		return nil, "", invalid("summary must be 1-%d bytes of valid UTF-8 without NUL", MaxSummaryBytes)
	}

	spec, ok := lookupAction(e.ResourceType, e.Action)
	if !ok {
		return nil, "", invalid("action is not registered as an audited action of this resource type")
	}
	if sensitiveText(e.Summary) {
		return nil, "", invalid("summary contains credential-like content")
	}

	verb := e.Action[strings.IndexByte(e.Action, '.')+1:]
	needBefore, needAfter := true, true
	switch {
	case strings.HasSuffix(verb, "created"):
		needBefore = false
	case strings.HasSuffix(verb, "deleted"):
		needAfter = false
	}
	if needBefore != (len(e.Before) > 0) {
		if needBefore {
			return nil, "", invalid("action %q requires Before", e.Action)
		}
		return nil, "", invalid("action %q must not carry Before", e.Action)
	}
	if needAfter != (len(e.After) > 0) {
		if needAfter {
			return nil, "", invalid("action %q requires After", e.Action)
		}
		return nil, "", invalid("action %q must not carry After", e.Action)
	}

	var before, after map[string]any
	var err error
	if needBefore {
		if before, err = decodeObject(e.Before, "Before"); err != nil {
			return nil, "", err
		}
		if err := checkSide(before, spec, "Before", e.Action, e.ResourceID); err != nil {
			return nil, "", err
		}
	}
	if needAfter {
		if after, err = decodeObject(e.After, "After"); err != nil {
			return nil, "", err
		}
		if err := checkSide(after, spec, "After", e.Action, e.ResourceID); err != nil {
			return nil, "", err
		}
	}
	// A change event records the same, non-empty set of fields on both
	// sides: "before" and "after" of exactly what changed.
	if needBefore && needAfter {
		if len(before) == 0 || len(before) != len(after) {
			return nil, "", invalid("Before and After of %s must hold the same non-empty set of fields", e.Action)
		}
		for k := range before {
			if _, ok := after[k]; !ok {
				return nil, "", invalid("Before and After of %s must hold the same non-empty set of fields", e.Action)
			}
		}
	}
	return canonicalPayload(before, after)
}

// ValidateEvent applies every check Record makes before issuing SQL —
// principal, action registration, field allowlist, credential scan, sizes
// — without a database. Test doubles (audittest.FakeRecorder) use it so
// that unit tests of producing services reject exactly what the real
// Recorder rejects.
func ValidateEvent(p Principal, e Event) error {
	if _, err := validatePrincipal(p); err != nil {
		return err
	}
	_, _, err := validateEvent(e)
	return err
}
