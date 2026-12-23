package main

import (
	"net/http"
	"testing"
	"time"
)

// Without "to", an export ends at the moment of the request, not at the start
// of its second: an entry the owner can already see in the list belongs to it.
func TestR36_ExportEndsNow(t *testing.T) {
	e := newR36(t)
	e.now = time.Date(2026, 12, 23, 14, 55, 15, 900_000_000, time.UTC)
	entry := e.now.Add(-300 * time.Millisecond)
	if w := e.do(t, http.MethodPost, "/v1/export/audit-log", r36TenantA+":owner", "{}"); w.Code != http.StatusAccepted {
		t.Fatalf("export: %d %s", w.Code, w.Body.String())
	}
	f := e.repo.created[0]
	if f.To == nil || !entry.Before(*f.To) || f.To.After(e.now) {
		t.Fatalf("to = %v, want the moment of the request %v", f.To, e.now)
	}
	if f.From == nil || !f.From.Equal(f.To.Add(-defaultExportRange)) {
		t.Fatalf("from = %v", f.From)
	}
}
