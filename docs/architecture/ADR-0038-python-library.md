# ADR-0038: Python library

**Status:** **Accepted** (owner, 2026-12-25, T46-01); Task 46 is **complete**
(owner, 2026-12-25, T46-12). Evidence: run #76 (672 rows, 0 FAIL). The owner approved the list of functions and the build on
2026-12-25 ("Yes, build it"); scope note `FDDP_Next\PYTHON_LIBRARY_SCOPE.md`
(L1–L11).
**Date:** 2026-12-25
**Scope:** `sdks/python-sdk` (new code), `apps/web-dashboard` (an example on the
Settings page), `python.yml`. No service, contract, migration, permission, worker or
topic changes.
**Related:** EDD FR-13, §22, §26; ADR-0017 (answers sent later), ADR-0028 (batch
upload), ADR-0037 (API keys).

## Context

FR-13 asks for a small client library, Python first, so that a company does not have
to write its own code to send predictions. Until now `sdks/python-sdk` was empty, and
the Settings page showed a `curl` command only.

## Decision

**P1 — what it covers:** sending one prediction, sending its correct answer (with it
or later) and uploading a file. It uses the five operations an API key with the
permission "Send data" may call, and nothing else.

**P2 — standard library only.** It runs inside the customer's own model service, so
it adds no dependency that could conflict there. It needs Python 3.11 or newer.

**P3 — the key** comes from the environment variable `FDDP_API_KEY` only; there is no
parameter for it, so it does not end up in code. No error, log line or `repr` holds
it. It is sent over `https://` only, or to the same computer, and never to the file
store.

**P4 — trying again.** After 429, 502, 503, 504 or a broken connection, a request is
sent again for up to 30 seconds, after the time the site asks for or a growing, partly
random one. The service gives each prediction its id, so if only the answer was lost,
the prediction is counted twice. An answer may therefore take 35 seconds, more than
the 30 the gateway allows, and a connection the site has closed is noticed before it
is used.

**P5 — in the background:** four threads and at most 10,000 waiting predictions or
100 MB. The caller never waits and never gets an exception: a problem is logged and is
in the returned future. When too many wait, new ones are refused. Closing the client
or ending the program sends what still waits, and gives up when the site stays away.

**P6 — async** runs the same code in threads of its own. A second implementation of
HTTP on `asyncio` would need a dependency or much more code.

**P7 — plain messages.** The services' field errors are turned into sentences such as
"amount must be a number, not text". The services alone decide what is valid; the
library checks beforehand only what cannot be sent as JSON.

**P8 — installed from the repository,** not from PyPI, which needs an account in the
owner's name. The name `fddp` is not reserved there: the documents never say
`pip install fddp`.

## Limits

- Not in the library: reading results, adding models, a proxy server's settings.
- Node and Go libraries are not built.
- A process that is killed loses what was waiting in the background.

## Verification

Checklist `Task_46_Python_library.md`: the library's tests against a small web server,
and in the demo an installed copy that sends through the real gateway, reaches its
speed limit, and uploads a file.
