"""Set up the FDDP Keycloak realm (Task 34, ADR-0024; ADR-0014 client settings).

Used by `make dev-keycloak-up` for local development and by the accounts-e2e
CI step, so CI checks the very setup a developer runs. Standard library only.
Idempotent: an existing realm is left as it is.

The realm:
  * sign-up on (e-mail is the username), e-mail verification on or off
    (VERIFY_EMAIL), the dashboard's look (login theme "fddp");
  * the gateway's confidential client "fddp-dashboard": authorization code
    with PKCE S256 required, refresh-token rotation, redirect
    <ORIGIN>/auth/callback, the API audience "fddp-api", tenant_id and role
    claims from user attributes (ADR-0014 L3);
  * tenant_id and role are admin-only (unmanaged attributes ADMIN_EDIT):
    people can neither see nor change them;
  * the accounts client "fddp-accounts": client credentials only, its
    service account may view and manage users and nothing else (the RBAC
    service sets tenant_id and role, ADR-0024 U2); it gets Keycloak's
    built-in client scope "kc-admin-api" as a default scope, because from
    Keycloak 26.8.2 the Admin REST API accepts only tokens that carry it (an
    audience check; it adds no role); this step also runs on an existing realm;
  * SMTP to SMTP_HOST:SMTP_PORT when SMTP_HOST is set (Mailpit locally).

Environment: KC (base URL), KC_ADMIN_PW (user "admin"), REALM, ORIGIN,
DASHBOARD_SECRET, ACCOUNTS_SECRET, VERIFY_EMAIL (true/false),
ACCESS_TOKEN_LIFESPAN (seconds, default 300), LOGIN_THEME (default fddp),
SMTP_HOST, SMTP_PORT. Secrets are never printed.
"""
import json
import os
import sys
import urllib.error
import urllib.parse
import urllib.request

KC = os.environ["KC"].rstrip("/")
REALM = os.environ.get("REALM", "fddp")
ORIGIN = os.environ["ORIGIN"].rstrip("/")


def call(method, path, body=None, token=None, form=None, ok404=False):
    data, headers = None, {}
    if form is not None:
        data, headers["Content-Type"] = urllib.parse.urlencode(form).encode(), "application/x-www-form-urlencoded"
    elif body is not None:
        data, headers["Content-Type"] = json.dumps(body).encode(), "application/json"
    if token:
        headers["Authorization"] = "Bearer " + token
    req = urllib.request.Request(KC + path, data=data, headers=headers, method=method)
    try:
        with urllib.request.urlopen(req, timeout=30) as r:
            raw = r.read()
            return r.status, (json.loads(raw) if raw else None)
    except urllib.error.HTTPError as e:
        if ok404 and e.code == 404:
            return 404, None
        raise SystemExit(f"Keycloak {method} {path.split('?')[0]}: HTTP {e.code}")


def attr_mapper(name):
    return {"name": name, "protocol": "openid-connect", "protocolMapper": "oidc-usermodel-attribute-mapper",
            "consentRequired": False,
            "config": {"user.attribute": name, "claim.name": name, "jsonType.label": "String", "id.token.claim": "true",
                       "access.token.claim": "true", "userinfo.token.claim": "true", "introspection.token.claim": "true",
                       "multivalued": "false", "aggregate.attrs": "false"}}


def main():
    _, t = call("POST", "/realms/master/protocol/openid-connect/token",
                form={"grant_type": "password", "client_id": "admin-cli", "username": "admin",
                      "password": os.environ["KC_ADMIN_PW"]})
    tok = t["access_token"]
    status, _ = call("GET", f"/admin/realms/{REALM}", token=tok, ok404=True)
    if status == 200:
        print(f"OK realm {REALM} exists; left unchanged")
        admin_api_scope(tok)
        return
    realm = {
        "realm": REALM, "enabled": True, "sslRequired": "none" if ORIGIN.startswith("http://") else "external",
        "registrationAllowed": True, "registrationEmailAsUsername": True, "loginWithEmailAllowed": True,
        "duplicateEmailsAllowed": False, "resetPasswordAllowed": True, "rememberMe": False,
        "verifyEmail": os.environ.get("VERIFY_EMAIL", "true") == "true",
        "loginTheme": os.environ.get("LOGIN_THEME", "fddp"),
        "accessTokenLifespan": int(os.environ.get("ACCESS_TOKEN_LIFESPAN", "300")),
        "revokeRefreshToken": True, "refreshTokenMaxReuse": 0,
        "ssoSessionIdleTimeout": 1800, "ssoSessionMaxLifespan": 43200,
        "bruteForceProtected": True,
        "clients": [
            {
                "clientId": "fddp-dashboard", "name": "FDDP dashboard (API Gateway)", "enabled": True,
                "protocol": "openid-connect", "publicClient": False, "clientAuthenticatorType": "client-secret",
                "secret": os.environ["DASHBOARD_SECRET"], "standardFlowEnabled": True, "implicitFlowEnabled": False,
                "directAccessGrantsEnabled": False, "serviceAccountsEnabled": False,
                "redirectUris": [ORIGIN + "/auth/callback"], "webOrigins": [],
                "attributes": {"pkce.code.challenge.method": "S256", "post.logout.redirect.uris": ORIGIN + "/"},
                "protocolMappers": [
                    attr_mapper("tenant_id"), attr_mapper("role"),
                    {"name": "api-audience", "protocol": "openid-connect", "protocolMapper": "oidc-audience-mapper",
                     "consentRequired": False,
                     "config": {"included.custom.audience": "fddp-api", "id.token.claim": "false",
                                "access.token.claim": "true", "introspection.token.claim": "true"}},
                ],
            },
            {
                "clientId": "fddp-accounts", "name": "FDDP accounts (RBAC service)", "enabled": True,
                "protocol": "openid-connect", "publicClient": False, "clientAuthenticatorType": "client-secret",
                "secret": os.environ["ACCOUNTS_SECRET"], "standardFlowEnabled": False, "implicitFlowEnabled": False,
                "directAccessGrantsEnabled": False, "serviceAccountsEnabled": True, "redirectUris": [],
            },
        ],
    }
    if os.environ.get("SMTP_HOST"):
        realm["smtpServer"] = {"host": os.environ["SMTP_HOST"], "port": os.environ.get("SMTP_PORT", "1025"),
                               "from": "no-reply@fddp.localhost", "fromDisplayName": "Feature drift (local)"}
    call("POST", "/admin/realms", token=tok, body=realm)
    print(f"OK realm {REALM}: sign-up on, e-mail verification {realm['verifyEmail']}, theme {realm['loginTheme']}")

    # tenant_id and role: admin-only (people can neither see nor change them).
    _, profile = call("GET", f"/admin/realms/{REALM}/users/profile", token=tok)
    profile["unmanagedAttributePolicy"] = "ADMIN_EDIT"
    call("PUT", f"/admin/realms/{REALM}/users/profile", token=tok, body=profile)
    print("OK user profile: unmanaged attributes admin-only")

    # The accounts client's service account: view-users and manage-users only.
    _, acc = call("GET", f"/admin/realms/{REALM}/clients?clientId=fddp-accounts", token=tok)
    _, sa = call("GET", f"/admin/realms/{REALM}/clients/{acc[0]['id']}/service-account-user", token=tok)
    _, rm = call("GET", f"/admin/realms/{REALM}/clients?clientId=realm-management", token=tok)
    roles = []
    for name in ("view-users", "manage-users"):
        _, r = call("GET", f"/admin/realms/{REALM}/clients/{rm[0]['id']}/roles/{name}", token=tok)
        roles.append(r)
    call("POST", f"/admin/realms/{REALM}/users/{sa['id']}/role-mappings/clients/{rm[0]['id']}", token=tok, body=roles)
    _, got = call("GET", f"/admin/realms/{REALM}/users/{sa['id']}/role-mappings/clients/{rm[0]['id']}", token=tok)
    if sorted(r["name"] for r in got) != ["manage-users", "view-users"]:
        raise SystemExit("the accounts service account does not hold exactly view-users and manage-users")
    print("OK client fddp-accounts: service account with view-users and manage-users only")
    admin_api_scope(tok)


def admin_api_scope(tok):
    """Keycloak 26.8.2+: the Admin REST API checks the token's audience and accepts only tokens with the
    built-in client scope kc-admin-api (it adds the realm's Admin API URL as audience; no role). Make it a
    default scope of fddp-accounts so its client-credentials tokens carry it (run #56: 401 without it)."""
    _, scopes = call("GET", f"/admin/realms/{REALM}/client-scopes", token=tok)
    sc = [x for x in scopes if x.get("name") == "kc-admin-api"]
    if not sc:
        raise SystemExit(f"realm {REALM} has no client scope kc-admin-api (Keycloak 26.8.2 or later creates it)")
    _, acc = call("GET", f"/admin/realms/{REALM}/clients?clientId=fddp-accounts", token=tok)
    cid = acc[0]["id"]
    call("PUT", f"/admin/realms/{REALM}/clients/{cid}/default-client-scopes/{sc[0]['id']}", token=tok)
    _, got = call("GET", f"/admin/realms/{REALM}/clients/{cid}/default-client-scopes", token=tok)
    if "kc-admin-api" not in [x.get("name") for x in got]:
        raise SystemExit("fddp-accounts does not have the default client scope kc-admin-api")
    print("OK client fddp-accounts: default client scope kc-admin-api (Admin REST API audience)")


if __name__ == "__main__":
    try:
        main()
    except KeyError as e:
        sys.exit(f"missing environment variable {e}")
