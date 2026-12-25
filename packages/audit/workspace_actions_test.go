package audit

// Task 40 (ADR-0039): the operator suspends and resumes a workspace.

import "testing"

func TestAUD02_Task40ActionsCarryTheStatusOnly(t *testing.T) {
	for _, name := range []string{"tenant.suspended", "tenant.resumed"} {
		expectAccepted(t, name, validEvents()[name])
		named := validEvents()[name]
		named.After = []byte(`{"status":"active","name":"My workspace"}`)
		expectRejected(t, name+" with another field", named)
		half := validEvents()[name]
		half.Before = nil
		expectRejected(t, name+" without the old status", half)
	}
}
