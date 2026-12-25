package main

// Task 40 (ADR-0039): the operator's commands. They are not part of the
// service: whoever runs the platform starts this binary once, on the server,
// with the database login that runs the migrations. There is no web address
// for them, so no sign-in can reach every workspace.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/feature-drift-platform/packages/audit"
)

var (
	errWorkspaceUsage = errors.New(`usage: rbac-service workspace <command>
  check [workspace ID]     status, people and predictions this month; without an ID, of every workspace
  suspend <workspace ID>   refuse its people and API keys; its data is kept
  resume <workspace ID>    allow them again
Connect with the database login that runs the migrations (POSTGRES_USER, POSTGRES_PASSWORD).`)
	errNoWorkspace    = errors.New("there is no workspace with this ID")
	errWorkspaceLogin = errors.New("this database login cannot see every workspace; use the one that runs the migrations (POSTGRES_USER)")
)

const workspaceTimeout = 30 * time.Second

// workspaceCommand checks the arguments, connects and runs one command.
func workspaceCommand(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 || len(args) > 2 || (len(args) == 2 && !isValidUUID(args[1])) {
		return errWorkspaceUsage
	}
	id := ""
	if len(args) == 2 {
		id = args[1]
	}
	switch args[0] {
	case "check":
	case "suspend", "resume":
		if id == "" {
			return errWorkspaceUsage
		}
	default:
		return errWorkspaceUsage
	}
	ctx, cancel := context.WithTimeout(ctx, workspaceTimeout)
	defer cancel()
	pool, err := newPool(ctx, dbConfigFromEnv())
	if err != nil {
		return err
	}
	defer pool.Close()
	return runWorkspace(ctx, pool, args[0], id, out)
}

func runWorkspace(ctx context.Context, pool *pgxpool.Pool, command, id string, out io.Writer) error {
	id = strings.ToLower(id) // as PostgreSQL and the activity log write it
	var restricted bool
	if err := pool.QueryRow(ctx, `SELECT row_security_active('tenants')`).Scan(&restricted); err != nil {
		return fmt.Errorf("read the workspaces: %s", safeError(err))
	}
	if restricted {
		return errWorkspaceLogin
	}
	switch command {
	case "suspend":
		return setWorkspaceStatus(ctx, pool, id, "suspended", out)
	case "resume":
		return setWorkspaceStatus(ctx, pool, id, "active", out)
	default:
		return checkWorkspaces(ctx, pool, id, out)
	}
}

// checkWorkspaces prints one workspace, or every one when id is empty. The
// name is quoted: a person typed it, and it must not control the terminal.
func checkWorkspaces(ctx context.Context, pool *pgxpool.Pool, id string, out io.Writer) error {
	rows, err := pool.Query(ctx, `
		SELECT t.id::text, t.status, t.name,
		       (SELECT count(*) FROM users u WHERE u.tenant_id = t.id AND u.sso_subject IS NOT NULL),
		       coalesce((SELECT c.predictions_ingested FROM usage_counters c
		                  WHERE c.tenant_id = t.id AND c.period = to_char(now() AT TIME ZONE 'UTC', 'YYYY-MM')), 0)
		  FROM tenants t
		 WHERE $1 = '' OR t.id = nullif($1, '')::uuid
		 ORDER BY t.created_at, t.id`, id)
	if err != nil {
		return fmt.Errorf("read the workspaces: %s", safeError(err))
	}
	defer rows.Close()
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	found := 0
	for ; rows.Next(); found++ {
		var tenant, status, name string
		var people, predictions int64
		if err := rows.Scan(&tenant, &status, &name, &people, &predictions); err != nil {
			return fmt.Errorf("read the workspaces: %s", safeError(err))
		}
		if found == 0 {
			fmt.Fprintln(w, "ID\tSTATUS\tPEOPLE\tPREDICTIONS THIS MONTH\tNAME")
		}
		fmt.Fprintf(w, "%s\t%s\t%d\t%d\t%q\n", tenant, status, people, predictions, name)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read the workspaces: %s", safeError(err))
	}
	if found == 0 && id != "" {
		return errNoWorkspace
	}
	return w.Flush()
}

// setWorkspaceStatus changes the status and writes the activity log entry in
// one transaction. The services see the change within 30 seconds
// (authmiddleware.RequireActiveTenant).
func setWorkspaceStatus(ctx context.Context, pool *pgxpool.Pool, id, status string, out io.Writer) error {
	action, summary, done := "tenant.suspended", "Workspace suspended", "is suspended. Its people and API keys are refused within about 30 seconds; its data is kept."
	if status == "active" {
		action, summary, done = "tenant.resumed", "Workspace resumed", "is active. Its people and API keys are allowed again within about 30 seconds."
	}
	var name, before string
	err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT name, status FROM tenants WHERE id = $1::uuid FOR UPDATE`, id).Scan(&name, &before); err != nil {
			return err
		}
		if before == status {
			return nil
		}
		if _, err := tx.Exec(ctx, `UPDATE tenants SET status = $2 WHERE id = $1::uuid`, id, status); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, id); err != nil {
			return err
		}
		_, err := audit.NewRecorder().Record(ctx, tx, audit.NewSystemPrincipal(id, "workspace-command"), audit.Event{
			Action: action, ResourceType: "tenant", ResourceID: id, Summary: summary,
			Before: []byte(`{"status":"` + before + `"}`), After: []byte(`{"status":"` + status + `"}`),
		})
		return err
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return errNoWorkspace
	case err != nil:
		return fmt.Errorf("the workspace was not changed: %s", safeError(err))
	case before == status:
		done = "is already " + status + "; nothing was changed."
	}
	_, err = fmt.Fprintf(out, "Workspace %q %s\n", name, done)
	return err
}
