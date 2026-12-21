package audit

// NewUUIDv4ForTest exposes the event-id generator to the external
// integration tests (package audit_test).
var NewUUIDv4ForTest = newUUIDv4
