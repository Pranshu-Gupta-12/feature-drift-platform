// Package audittest provides test support for services that produce audit
// events through packages/audit.
package audittest

import (
	"context"
	"fmt"
	"sync"

	"github.com/jackc/pgx/v5"

	"github.com/feature-drift-platform/packages/audit"
)

// Call is one recorded audit.Record invocation.
type Call struct {
	Principal audit.Principal
	Event     audit.Event
}

// FakeRecorder implements audit.Writer in memory. It never touches the
// transaction. It applies every check the real Recorder makes before SQL
// (audit.ValidateEvent: principal, registered action, field allowlist,
// credential scan, sizes), so producers' unit tests reject exactly what
// production rejects. Set Err to make every Record call fail.
type FakeRecorder struct {
	mu    sync.Mutex
	calls []Call
	Err   error
	n     int
}

var _ audit.Writer = (*FakeRecorder)(nil)

// Record stores a valid call (unless Err is set) and returns a synthetic id.
func (f *FakeRecorder) Record(_ context.Context, _ pgx.Tx, p audit.Principal, e audit.Event) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Err != nil {
		return "", f.Err
	}
	if err := audit.ValidateEvent(p, e); err != nil {
		return "", err
	}
	f.n++
	f.calls = append(f.calls, Call{Principal: p, Event: e})
	return fmt.Sprintf("00000000-0000-4000-8000-%012d", f.n), nil
}

// Calls returns a copy of the recorded calls.
func (f *FakeRecorder) Calls() []Call {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Call(nil), f.calls...)
}

// Reset forgets recorded calls.
func (f *FakeRecorder) Reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = nil
}
