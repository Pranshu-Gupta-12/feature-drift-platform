"""The demo's sign-in (Task 41, ADR-0034). LOCAL DEMO ONLY.

Waits for Keycloak, sets up the realm with the repository's own
setup_realm.py (as `make dev-keycloak-up` does) and adds one ready-made user.
Safe to run again: an existing realm and an existing user are left as they are.

Environment: that of setup_realm.py, and DEMO_USER_EMAIL, DEMO_USER_PASSWORD.
"""
import os
import time
import urllib.error
import urllib.parse
import urllib.request

import setup_realm as keycloak

WAIT_SECONDS = 300


def wait():
    end = time.monotonic() + WAIT_SECONDS
    while True:
        try:
            with urllib.request.urlopen(keycloak.KC + "/realms/master", timeout=5):
                return
        except (OSError, urllib.error.URLError) as e:
            if time.monotonic() > end:
                raise SystemExit(f"Keycloak did not answer within {WAIT_SECONDS} seconds ({type(e).__name__})") from None
            time.sleep(2)


def demo_user(email, password):
    _, t = keycloak.call("POST", "/realms/master/protocol/openid-connect/token",
                         form={"grant_type": "password", "client_id": "admin-cli", "username": "admin",
                               "password": os.environ["KC_ADMIN_PW"]})
    users = f"/admin/realms/{keycloak.REALM}/users"
    _, found = keycloak.call("GET", f"{users}?exact=true&username={urllib.parse.quote(email)}", token=t["access_token"])
    if found:
        return
    # With both names set Keycloak has nothing to ask at the first sign-in.
    keycloak.call("POST", users, token=t["access_token"], body={
        "username": email, "email": email, "emailVerified": True, "enabled": True,
        "firstName": "Demo", "lastName": "User",
        "credentials": [{"type": "password", "value": password, "temporary": False}]})


if __name__ == "__main__":
    print("Setting up sign-in ...")
    wait()
    keycloak.main()
    demo_user(os.environ["DEMO_USER_EMAIL"], os.environ["DEMO_USER_PASSWORD"])
    print("Sign-in is ready.")
