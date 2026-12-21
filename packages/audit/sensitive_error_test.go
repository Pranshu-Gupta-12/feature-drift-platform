package audit

import (
	"errors"
	"testing"
)

// r7: credential-like tenant data is reported as ErrSensitiveContent (and
// still as ErrInvalidEvent), so services can answer 400; other invalid
// events are not ErrSensitiveContent.
func TestValidateEvent_SensitiveContentIsDistinguishable(t *testing.T) {
	p := Principal{TenantID: "11111111-1111-4111-8111-111111111111", Subject: "user-1", AuthMethod: "oidc"}
	const id = "22222222-2222-4222-8222-222222222222"
	sensitive := Event{Action: "model.created", ResourceType: "model", ResourceID: id, Summary: "Model created",
		After: []byte(`{"id":"` + id + `","tenant_id":"11111111-1111-4111-8111-111111111111","name":"m","description":"db password=hunter2"}`)}
	err := ValidateEvent(p, sensitive)
	if !errors.Is(err, ErrSensitiveContent) || !errors.Is(err, ErrInvalidEvent) {
		t.Fatalf("credential-like description: err = %v, want ErrSensitiveContent and ErrInvalidEvent", err)
	}

	unregistered := Event{Action: "model.exploded", ResourceType: "model", ResourceID: id, Summary: "x",
		After: []byte(`{"id":"` + id + `"}`)}
	err = ValidateEvent(p, unregistered)
	if !errors.Is(err, ErrInvalidEvent) || errors.Is(err, ErrSensitiveContent) {
		t.Fatalf("unregistered action: err = %v, want ErrInvalidEvent only", err)
	}
}
