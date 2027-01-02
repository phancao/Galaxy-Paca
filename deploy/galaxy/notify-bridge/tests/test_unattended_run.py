"""SPA-19283 — the run must say that an agent is acting, and a paused run is not "ok".

AgentOps held the assistant's result comment for a confirmation card, because the
token looked like a person's own turn; the worker then logged "agent run ok".
Identity and AgentOps are one local HTTP server here.
"""

from __future__ import annotations

import json
import logging
import pathlib
import sys
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

import pytest

sys.path.insert(0, str(pathlib.Path(__file__).resolve().parents[1]))

import dock_trigger as dt  # noqa: E402
from main import TaskInfo  # noqa: E402

JOB = dt.TriggerJob(
    kind="assigned",
    actor=dt.UserRow("u1", "test.user", "Test User", "test.user@example.test", "sub-1"),
    agent_username="galaxy-tasks-agent",
    task=TaskInfo(task_id="t1", project_id="p1", title="Việc thử", number=7,
                  project_name="Dự án thử", prefix="GXP"),
)
REPLY = 'event: message_chunk\ndata: {"agent": "reporter", "content": "xong"}\n\n'
PAUSE = "event: interrupt\ndata: " + json.dumps({
    "content": "nội dung bình luận riêng",
    "confirmation": {"tool_label": "Thao tác ghi: paca_comment_add",
                     "args": {"text": "nội dung bình luận riêng"}},
}) + "\n\n"


@pytest.fixture
def services():
    state = {"mints": [], "stream": REPLY, "mint_status": 200}

    class Handler(BaseHTTPRequestHandler):
        def log_message(self, *_a):
            pass

        def _send(self, status, raw):
            self.send_response(status)
            self.send_header("Content-Length", str(len(raw)))
            self.end_headers()
            self.wfile.write(raw)

        def do_GET(self):
            self._send(200, b'{"id": "assistant-1"}')

        def do_POST(self):
            body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
            if self.path == "/internal/mint-service-token":
                state["mints"].append(body)
                answer = ({"access_token": "opaque"} if state["mint_status"] == 200
                          else {"detail": {"error": "actor_not_permitted"}})
                self._send(state["mint_status"], json.dumps(answer).encode())
            else:
                self._send(200, state["stream"].encode())

    server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
    threading.Thread(target=server.serve_forever, daemon=True).start()
    state["url"] = f"http://127.0.0.1:{server.server_port}"
    yield state
    server.shutdown()
    server.server_close()


@pytest.fixture
def trigger(services, monkeypatch):
    for name in ("HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy"):
        monkeypatch.delenv(name, raising=False)
    monkeypatch.setenv("GALAXY_APP_ID", "paca")
    monkeypatch.setenv("GALAXY_APP_CLIENT_SECRET", "app-secret-value")
    t = dt.DockTrigger(tenant="t1", valkey_url="redis://x", database_url="postgres://x")
    t.identity_url = t.agentops_url = services["url"]
    t.service_secret = "shared-secret-value"
    return t


def errors(caplog):
    return [r.getMessage() for r in caplog.records if r.levelno == logging.ERROR]


def test_the_token_is_for_the_person_and_names_the_agent(trigger, services):
    trigger.mint_actor_token(JOB.actor)
    (body,) = services["mints"]
    assert body["sub"] == "sub-1"
    assert body["act_sub"] == "agent:paca-dock-trigger"


def test_without_the_app_credential_no_agent_is_named(trigger, services, monkeypatch):
    monkeypatch.delenv("GALAXY_APP_CLIENT_SECRET")
    trigger.mint_actor_token(JOB.actor)
    assert "act_sub" not in services["mints"][0]


def test_an_identity_that_refuses_the_agent_name_is_named_in_the_log(trigger, services, caplog):
    services["mint_status"] = 403
    assert trigger.obtain_actor_token(JOB) is None
    assert len(services["mints"]) == 1
    assert "actor_not_permitted" in errors(caplog)[0]


def test_a_finished_run_is_ok(trigger, caplog):
    with caplog.at_level(logging.INFO):
        trigger.run_agent(JOB, "token")
    assert "agent run ok" in caplog.text and "reply_chars=4" in caplog.text
    assert errors(caplog) == []


@pytest.mark.parametrize(("stream", "why"), [
    (PAUSE, "paused for a confirmation nobody can give: Thao tác ghi: paca_comment_add"),
    ("event: interrupt\ndata: not json\n\n", "paused for a confirmation nobody can give"),
    ('event: error\ndata: {"error": "RUN_TIMEOUT", "message": "m"}\n\n' + REPLY,
     "AgentOps error RUN_TIMEOUT"),
])
def test_a_run_that_stopped_early_is_an_error_not_ok(trigger, services, caplog, stream, why):
    services["stream"] = stream
    with caplog.at_level(logging.INFO):
        trigger.run_agent(JOB, "token")
    (line,) = errors(caplog)
    assert line.endswith(why)
    assert "agent run ok" not in caplog.text and "agent run failed: kind=assigned" in caplog.text
    assert "nội dung bình luận riêng" not in caplog.text
