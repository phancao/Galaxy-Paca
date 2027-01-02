"""SPA-19048 — a token mint that fails for now must not lose the trigger.

Identity and AgentOps are one local HTTP server here, so the real httpx calls,
headers and stream parsing run; only Valkey, Postgres and the clock are faked.

    uv run --with pytest,redis,"psycopg[binary]",httpx \
        pytest deploy/galaxy/notify-bridge/tests -q
"""

from __future__ import annotations

import json
import logging
import pathlib
import sys
import threading
from datetime import datetime, timedelta, timezone
from email.utils import format_datetime
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

import pytest

sys.path.insert(0, str(pathlib.Path(__file__).resolve().parents[1]))

import dock_trigger as dt  # noqa: E402
from main import STREAM_ASSIGNMENTS, TYPE_TASK_ASSIGNED, TaskInfo  # noqa: E402

SECRET = "shared-secret-value"
TOKEN = "actor-token-value"
JOB = dt.TriggerJob(
    kind="assigned",
    actor=dt.UserRow("u1", "test.user", "Test User", "test.user@example.test", "sub-1"),
    agent_username="galaxy-tasks-agent",
    task=TaskInfo(task_id="t1", project_id="p1", title="Việc thử", number=7,
                  project_name="Dự án thử", prefix="GXP"),
)
OK = (200, {}, {"access_token": TOKEN})
LIMITED = (429, {"Retry-After": "7"}, {"detail": {"error": "rate_limited", "code": "RATE_LIMITED"}})
FORBIDDEN = (403, {}, {"detail": {"error": "act_as_tenant_not_member", "hint": "do not log me"}})


class _Valkey:
    def __init__(self):
        self.acked = []

    def xack(self, _stream, _group, entry_id):
        if entry_id in self.acked:
            return 0
        self.acked.append(entry_id)
        return 1


class _Services:
    """Scripted identity mint + an AgentOps that counts chat runs."""

    def __init__(self):
        self.mint_answers = []
        self.mints = 0
        self.runs = []
        outer = self

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, *_a):
                pass

            def _send(self, status, headers, body, ctype="application/json"):
                raw = body if isinstance(body, bytes) else json.dumps(body).encode()
                self.send_response(status)
                for k, v in {"Content-Type": ctype, "Content-Length": str(len(raw)),
                             **headers}.items():
                    self.send_header(k, v)
                self.end_headers()
                self.wfile.write(raw)

            def do_GET(self):
                self._send(200, {}, {"id": "assistant-1"})

            def do_POST(self):
                self.rfile.read(int(self.headers.get("Content-Length", 0)))
                if self.path == "/internal/mint-service-token":
                    outer.mints += 1
                    self._send(*outer.mint_answers.pop(0))
                else:
                    outer.runs.append(self.headers.get("Authorization"))
                    self._send(200, {}, b'event: message_chunk\ndata: {"agent": '
                               b'"reporter", "content": "xong"}\n\n', "text/event-stream")

        self.server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self.url = f"http://127.0.0.1:{self.server.server_port}"
        threading.Thread(target=self.server.serve_forever, daemon=True).start()


@pytest.fixture
def services():
    s = _Services()
    yield s
    s.server.shutdown()
    s.server.server_close()


@pytest.fixture
def trigger(services, monkeypatch):
    for name in ("HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy"):
        monkeypatch.delenv(name, raising=False)
    t = dt.DockTrigger(tenant="t1", valkey_url="redis://x", database_url="postgres://x")
    t.identity_url = t.agentops_url = services.url
    t.service_secret = SECRET
    t._paca = _Valkey()
    t.job_from_assignment = lambda _payload: JOB
    t.waits = []
    monkeypatch.setattr(t, "wait_or_stop", t.waits.append)
    return t


def deliver(t, entry_id="1-0"):
    t.handle_entry(STREAM_ASSIGNMENTS, entry_id,
                   {"type": TYPE_TASK_ASSIGNED, "payload": json.dumps({"task_id": "t1"})})


def test_rate_limited_then_ok_runs_the_agent_exactly_once(trigger, services):
    services.mint_answers = [LIMITED, OK]
    deliver(trigger)
    assert services.mints == 2
    assert services.runs == [f"Bearer {TOKEN}"]
    assert trigger.waits == [7.0]  # Retry-After, not the default wait
    assert trigger._paca.acked == ["1-0"]


def test_entry_is_not_acked_while_the_mint_is_being_retried(trigger, services):
    services.mint_answers = [LIMITED, OK]
    acked_during_wait = []
    trigger.wait_or_stop = lambda _s: acked_during_wait.append(list(trigger._paca.acked))
    deliver(trigger)
    assert acked_during_wait == [[]]


def test_server_error_without_retry_after_backs_off(trigger, services):
    services.mint_answers = [(503, {}, {}), (502, {}, b"<html>bad gateway</html>"), OK]
    deliver(trigger)
    assert trigger.waits == [5.0, 10.0]
    assert len(services.runs) == 1


def test_network_error_is_retried(trigger, services):
    services.mint_answers = [OK]
    trigger.identity_url = "http://127.0.0.1:1"  # nothing listens there

    def recover(seconds):
        trigger.waits.append(seconds)
        trigger.identity_url = services.url

    trigger.wait_or_stop = recover
    deliver(trigger)
    assert trigger.waits == [5.0]
    assert len(services.runs) == 1


@pytest.mark.parametrize("status", [400, 401, 403])
def test_real_refusal_is_dropped_without_retry(trigger, services, caplog, status):
    services.mint_answers = [(status, *FORBIDDEN[1:])]
    with caplog.at_level(logging.INFO):
        deliver(trigger)
    assert services.mints == 1 and services.runs == [] and trigger.waits == []
    assert trigger._paca.acked == ["1-0"]
    errors = [r.getMessage() for r in caplog.records if r.levelno == logging.ERROR]
    assert len(errors) == 1
    assert f"HTTP {status} act_as_tenant_not_member" in errors[0]
    assert "GXP-7" in errors[0]


def test_gives_up_after_the_last_attempt_with_one_error_line(trigger, services, caplog):
    services.mint_answers = [LIMITED] * dt.MINT_ATTEMPTS
    with caplog.at_level(logging.INFO):
        deliver(trigger)
    assert services.mints == dt.MINT_ATTEMPTS and services.runs == []
    assert len(trigger.waits) == dt.MINT_ATTEMPTS - 1
    assert trigger._paca.acked == ["1-0"]
    errors = [r.getMessage() for r in caplog.records if r.levelno == logging.ERROR]
    assert len(errors) == 1
    assert "RATE_LIMITED" in errors[0] and f"{dt.MINT_ATTEMPTS} attempts" in errors[0]


def test_logs_carry_no_secret_or_token(trigger, services, caplog):
    services.mint_answers = [LIMITED, FORBIDDEN]
    with caplog.at_level(logging.DEBUG, logger="dock-trigger"):
        deliver(trigger)
        services.mint_answers = [OK]
        deliver(trigger, "2-0")
    assert SECRET not in caplog.text and TOKEN not in caplog.text
    assert "do not log me" not in caplog.text


def test_stop_during_the_wait_leaves_the_entry_pending(trigger, services):
    services.mint_answers = [LIMITED, OK]

    def stop(_seconds):
        raise dt.MintInterrupted()

    trigger.wait_or_stop = stop
    deliver(trigger)
    assert trigger._paca.acked == [] and services.runs == []
    # Next start: the same entry comes back from the pending sweep.
    trigger.wait_or_stop = trigger.waits.append
    deliver(trigger)
    assert trigger._paca.acked == ["1-0"] and len(services.runs) == 1


def test_entry_already_acked_by_another_worker_is_not_run(trigger, services):
    services.mint_answers = [OK]
    trigger._paca.acked = ["1-0"]
    deliver(trigger)
    assert services.runs == []


def test_start_takes_over_only_recent_entries_of_other_consumers(trigger, monkeypatch):
    monkeypatch.setattr(dt.time, "time", lambda: 2000.0)
    ranges, claimed = [], []

    def xpending_range(stream, _group, first, last, _count):
        ranges.append((first, last))
        return [
            {"message_id": "1999000-0", "consumer": "old-container"},
            {"message_id": "1999500-0", "consumer": trigger.consumer},
        ] if stream == STREAM_ASSIGNMENTS else []

    trigger._paca.xpending_range = xpending_range
    trigger._paca.xclaim = lambda *a: claimed.append(a)
    trigger.claim_left_pending()
    assert ranges == [("1100000-0", "+")] * 2  # 2000 s - 15 min
    assert claimed == [
        (STREAM_ASSIGNMENTS, dt.CONSUMER_GROUP, trigger.consumer, 0, ["1999000-0"])
    ]


def test_failed_take_over_does_not_stop_the_worker(trigger):
    def down(*_a):
        raise ConnectionError("valkey down")

    trigger._paca.xpending_range = down
    trigger.claim_left_pending()


def test_missing_service_secret_is_a_refusal(trigger, services, caplog):
    trigger.service_secret = ""
    deliver(trigger)
    assert services.mints == 0 and trigger.waits == []
    assert "GALAXY_INTERNAL_SERVICE_SECRET unset" in caplog.text


@pytest.mark.parametrize("body", [{}, [], b"not json"])
def test_ok_answer_without_a_token_does_not_break_the_loop(trigger, services, body):
    services.mint_answers = [(200, {}, body)]
    deliver(trigger)
    assert services.runs == [] and trigger._paca.acked == ["1-0"]


def test_wait_keeps_the_heartbeat_fresh_and_honours_stop(monkeypatch):
    t = dt.DockTrigger(tenant="t1", valkey_url="redis://x", database_url="postgres://x")
    now = [1000.0]
    naps = []

    def nap(seconds):
        naps.append(seconds)
        now[0] += seconds
        assert t.last_beat >= now[0] - 1.5

    monkeypatch.setattr(dt.time, "monotonic", lambda: now[0])
    monkeypatch.setattr(dt.time, "sleep", nap)
    t.wait_or_stop(60.0)
    assert sum(naps) == pytest.approx(60.0)
    t.stopping = True
    with pytest.raises(dt.MintInterrupted):
        t.wait_or_stop(60.0)


def test_parse_retry_after():
    assert dt.parse_retry_after("30") == 30.0
    soon = datetime.now(timezone.utc) + timedelta(seconds=40)
    assert 35 < dt.parse_retry_after(format_datetime(soon, usegmt=True)) <= 40
    past = datetime.now(timezone.utc) - timedelta(seconds=40)
    assert dt.parse_retry_after(format_datetime(past, usegmt=True)) == 0.0
    for unreadable in (None, "", "soon", "-5", "1.5"):
        assert dt.parse_retry_after(unreadable) is None


def test_mint_wait_is_bounded_both_ways():
    assert dt.mint_wait_s(1, 86400.0) == dt.MINT_WAIT_MAX_S
    assert dt.mint_wait_s(1, 0.0) == 1.0  # never a tight loop
    assert [dt.mint_wait_s(n, None) for n in range(1, 6)] == [5, 10, 20, 40, 60]
