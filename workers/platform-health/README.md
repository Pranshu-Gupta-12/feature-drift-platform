# workers/platform-health

**Status:** Task 42 ([ADR-0040](../../docs/architecture/ADR-0040-health-page.md)). Checks
that the platform is working, for the operator's Health page, and e-mails the operator
when it is not.

Every 15 seconds it asks:

- **the queue** which programs are connected, how many records each has not confirmed
  and how long the oldest has waited. It reads the topics without a consumer group, so
  nothing changes for the programs. Of a prediction it keeps the workspace and the time;
- **the database**, as `fddp_health` (migration `0043`: no table privilege, two
  functions), how long the oldest waiting job of each kind has waited, and the names of
  the workspaces.

| Warning | After |
|---|---|
| "… is not running." | 2 minutes |
| "The message queue does not answer.", "The database does not answer." | 1 minute |
| "Drift results are more than 10 minutes late for …" | 10 minutes of waiting |
| "… is more than 10 minutes behind.", "… has been waiting for more than 10 minutes." | 10 minutes of waiting |

A warning is e-mailed once when it begins and once when it is solved. A number that is
missing solves nothing. The points of the page's two graphs (5 minutes each, 24 hours)
are kept in memory and begin again after a restart. Run one copy; a second would send
every e-mail twice.

## Interface

`GET /internal/v1/health` with `Authorization: Bearer <INTERNAL_TOKEN>`, for the API
gateway only; never open this port to the public. `503` before the first check.

## Configuration

| Variable | Default | Meaning |
|---|---|---|
| `POSTGRES_HOST` / `_PORT` / `_DB` / `_USER` / `_PASSWORD` | `localhost` / `5432` / `fddp` / `fddp_health` / — | its own login |
| `KAFKA_BOOTSTRAP_SERVERS` | `localhost:9092` | the queue |
| `HEALTH_REQUIRED_PROGRAMS` | `drift-stream,archive,alert-engine,notification-router,notification-dispatch` | consumer groups that must run; the others are shown once the queue knows them |
| `INTERNAL_TOKEN` | — | required, at least 32 characters; the gateway's `HEALTH_TOKEN` |
| `LISTEN_ADDR` | `:8080` | where it answers |
| `OPERATOR_EMAILS` | — (no e-mail) | who gets the warnings, separated by commas; use the same list as the gateway |
| `SITE_URL` | — | required with `OPERATOR_EMAILS`: the link in the e-mails |
| `SMTP_*` | — | required with `OPERATOR_EMAILS`; as in [`packages/notification-delivery`](../../packages/notification-delivery/README.md) |

## Tests

```bash
go test ./...                                # the queue is an in-memory one
POSTGRES_HOST=localhost go test ./...        # also the login and its functions, on a migrated database
```
