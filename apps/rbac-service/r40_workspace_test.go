package main

// Task 40 (ADR-0039): the operator's workspace commands, without a database.

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
)

func TestR40_WrongUseIsRefusedBeforeConnecting(t *testing.T) {
	t.Setenv("POSTGRES_HOST", "db.invalid")
	const id = "0fdd9de0-0000-4000-8000-000000000001"
	for _, args := range [][]string{
		{}, {"delete", id}, {"suspend"}, {"resume"}, {"suspend", id, id}, {"check", id, "x"}, {"suspend", "My workspace"}, {"check", "%"},
	} {
		var out bytes.Buffer
		err := workspaceCommand(context.Background(), args, &out)
		if !errors.Is(err, errWorkspaceUsage) || out.Len() != 0 {
			t.Errorf("%q: %v, printed %q", args, err, out.String())
		}
	}
	if u := errWorkspaceUsage.Error(); !strings.Contains(u, "check [workspace ID]") || !strings.Contains(u, "suspend <workspace ID>") || !strings.Contains(u, "resume <workspace ID>") {
		t.Errorf("usage does not name the commands: %s", u)
	}
}
