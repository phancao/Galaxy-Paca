"""SPA-19231 — the mint must prove that Paca is calling, or the agent gets no tools.

Identity here is a local HTTP server that applies identity's own rule: a token
for a person is ``unproven`` unless the caller sent its application credential.
"""

from __future__ import annotations

import base64
import json
import logging
import pathlib
import sys
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

import pytest

sys.path.insert(0, str(pathlib.Path(__file__).resolve().parents[1]))

import dock_trigger as dt  # noqa: E402

ACTOR = dt.UserRow("u1", "test.user", "Test User", "test.user@example.test", "sub-1")
APP_SECRET = "app-secret-value"


def b64(obj) -> str:
    return base64.urlsafe_b64encode(json.dumps(obj).encode()).decode().rstrip("=")


def proof_of(token: str) -> str:
    part = token.split(".")[1]
    return json.loads(base64.urlsafe_b64decode(part + "=" * (-len(part) % 4)))["mint_proof"]


@pytest.fixture
def identity():
    seen = []

    class Handler(BaseHTTPRequestHandler):
        def log_message(self, *_a):
            pass

        def do_POST(self):
            body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
            seen.append((dict(self.headers.items()), body))
            proven = (self.headers.get("X-App-ID") == "paca"
                      and self.headers.get("X-Client-Secret") == APP_SECRET)
            claims = {"sub": body["sub"],
                      "mint_proof": "assertion_grant" if proven else "unproven"}
            raw = json.dumps({"access_token": f"{b64({})}.{b64(claims)}.sig"}).encode()
            self.send_response(200)
            self.send_header("Content-Length", str(len(raw)))
            self.end_headers()
            self.wfile.write(raw)

    server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
    threading.Thread(target=server.serve_forever, daemon=True).start()
    yield f"http://127.0.0.1:{server.server_port}", seen
    server.shutdown()
    server.server_close()


@pytest.fixture
def trigger(identity, monkeypatch):
    for name in ("HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy",
                 "GALAXY_APP_ID", "GALAXY_APP_CLIENT_SECRET"):
        monkeypatch.delenv(name, raising=False)
    t = dt.DockTrigger(tenant="t1", valkey_url="redis://x", database_url="postgres://x")
    t.identity_url = identity[0]
    t.service_secret = "shared-secret-value"
    return t


def test_mint_proves_the_app_so_the_token_is_usable_downstream(
    trigger, identity, monkeypatch, caplog
):
    monkeypatch.setenv("GALAXY_APP_ID", " paca ")
    monkeypatch.setenv("GALAXY_APP_CLIENT_SECRET", f" {APP_SECRET}\n")
    with caplog.at_level(logging.DEBUG):
        token = trigger.mint_actor_token(ACTOR)
    assert proof_of(token) == "assertion_grant"
    _headers, body = identity[1][0]
    assert (body["sub"], body["aud"]) == ("sub-1", "agentops")
    assert "UNPROVEN" not in caplog.text
    assert APP_SECRET not in caplog.text


@pytest.mark.parametrize(
    ("app_id", "app_secret"), [("", ""), ("paca", ""), ("", APP_SECRET), ("paca", "  ")]
)
def test_half_a_credential_is_not_sent_and_the_log_says_what_will_happen(
    trigger, identity, monkeypatch, caplog, app_id, app_secret
):
    monkeypatch.setenv("GALAXY_APP_ID", app_id)
    monkeypatch.setenv("GALAXY_APP_CLIENT_SECRET", app_secret)
    with caplog.at_level(logging.DEBUG):
        token = trigger.mint_actor_token(ACTOR)
    headers, _body = identity[1][0]
    assert not {"x-app-id", "x-client-secret"} & {h.lower() for h in headers}
    errors = [r.getMessage() for r in caplog.records if r.levelno == logging.ERROR]
    assert len(errors) == 1 and "UNPROVEN" in errors[0]
    assert token not in caplog.text
    assert APP_SECRET not in caplog.text


def test_a_wrong_app_secret_is_visible_in_the_log(trigger, monkeypatch, caplog):
    monkeypatch.setenv("GALAXY_APP_ID", "paca")
    monkeypatch.setenv("GALAXY_APP_CLIENT_SECRET", "last-week")
    trigger.mint_actor_token(ACTOR)
    assert "UNPROVEN" in caplog.text
    assert "last-week" not in caplog.text


@pytest.mark.parametrize("token", ["opaque", "a.!!.c", f"a.{b64([1])}.c", f"a.{b64({})}.c", ""])
def test_an_unreadable_token_is_not_called_unproven(token):
    assert dt.is_unproven(token) is False
