"""Every AI call says for whom it is made (ADR-190 D12, SPA-18891).

One HTTP server stands in for identity. Its mint returns the claims it was
asked for as the token, and its /ai/v1 records the Authorization and job header
of each call. So these tests read what really left the process: from the
trigger, through run_conversation, the LLM as it is serialized into the
sandbox, and the SDK's own HTTP client.
"""

from __future__ import annotations

import asyncio
import base64
import json
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from unittest.mock import AsyncMock, MagicMock

import pytest
from openhands.sdk import LLM
from openhands.sdk.llm import Message, TextContent

from src.agent import builder, executor, galaxy_llm
from src.core.streams import TriggerMessage
from src.models.agent import AgentConfig

MEMBER_ID = "11111111-1111-1111-1111-111111111111"
USER_ID = "22222222-2222-2222-2222-222222222222"
SYSTEM_USER_ID = "00000000-0000-0000-0000-000000000002"
ALICE = {
    "is_agent": False,
    "is_service": False,
    "email": "alice@example.com",
    "oidc_sub": "sub-alice",
    "tenant": "acme",
}


class _Platform(ThreadingHTTPServer):
    def __init__(self) -> None:
        super().__init__(("127.0.0.1", 0), _Handler)
        self.ai_calls: list[dict] = []
        self.url = f"http://127.0.0.1:{self.server_address[1]}"


class _Handler(BaseHTTPRequestHandler):
    server: _Platform

    def log_message(self, format: str, *args: object) -> None:  # noqa: A002
        pass

    def do_POST(self) -> None:
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        if self.path == "/internal/mint-service-token":
            claims = {"sub": body["sub"], "aud": body["aud"], **body["extra"]}
            token = base64.urlsafe_b64encode(json.dumps(claims).encode()).decode()
            return self._send("application/json", json.dumps({"access_token": token}))
        assert self.path == "/ai/v1/chat/completions"
        token = self.headers["Authorization"].removeprefix("Bearer ")
        self.server.ai_calls.append(
            {
                "claims": json.loads(base64.urlsafe_b64decode(token)),
                "job": self.headers.get("X-Vortex-Background-Job"),
            }
        )
        chunk = {
            "id": "c",
            "object": "chat.completion.chunk",
            "created": 1,
            "model": "paca-ai",
            "choices": [
                {
                    "index": 0,
                    "delta": {"role": "assistant", "content": "ok"},
                    "finish_reason": "stop",
                }
            ],
        }
        return self._send("text/event-stream", f"data: {json.dumps(chunk)}\n\ndata: [DONE]\n\n")

    def _send(self, content_type: str, text: str) -> None:
        self.send_response(200)
        self.send_header("Content-Type", content_type)
        self.send_header("Content-Length", str(len(text.encode())))
        self.end_headers()
        self.wfile.write(text.encode())


@pytest.fixture
def platform(monkeypatch):
    server = _Platform()
    threading.Thread(target=server.serve_forever, daemon=True).start()
    for name, value in {
        "galaxy_ai_role": "paca-ai",
        "galaxy_ai_proxy_url": f"{server.url}/ai/v1",
        "galaxy_identity_url": "",
        "galaxy_internal_service_secret": "platform-secret",
        "galaxy_service_subject": "paca-service@galaxy.internal.nexus",
        "galaxy_app_id": "",
        "galaxy_app_client_secret": "",
    }.items():
        monkeypatch.setattr(galaxy_llm.settings, name, value)
    yield server
    server.shutdown()
    server.server_close()


def _trigger(**fields: str) -> TriggerMessage:
    return TriggerMessage.from_stream_entry(
        "1-0",
        {
            "trigger_type": "task_assigned",
            "conversation_id": "conv-1",
            "agent_id": "agent-1",
            "project_id": "project-1",
            **fields,
        },
    )


async def _ai_call_of(platform: _Platform, monkeypatch, trigger: TriggerMessage, rows: dict):
    """Run the conversation up to its agent, then call AI as the sandbox would.

    ``rows`` maps the id a lookup asks for to its row; () is the lookup of the
    company alone.
    """

    async def fetchrow(_sql, *args):
        row = rows.get(args[0] if args else ())
        if isinstance(row, Exception):
            raise row
        return row

    pool = MagicMock(fetchrow=fetchrow)
    monkeypatch.setattr(galaxy_llm, "get_pool", AsyncMock(return_value=pool))
    repository = MagicMock(
        get_next_event_index=AsyncMock(return_value=0),
        get_seen_event_ids=AsyncMock(return_value=set()),
        update_conversation_status=AsyncMock(),
    )
    monkeypatch.setattr(executor, "conversation_repository", repository)
    monkeypatch.setattr(executor, "stream_store", MagicMock(publish_realtime=AsyncMock()))
    monkeypatch.setattr(executor, "start_sandbox", MagicMock())
    monkeypatch.setattr(executor, "stop_sandbox", MagicMock())
    agent = MagicMock(side_effect=RuntimeError("far enough"))
    monkeypatch.setattr(executor, "Agent", agent)

    config = AgentConfig(
        agent_id="agent-1",
        project_id="project-1",
        llm_provider="openai",
        llm_model="m",
        llm_api_key_secret_ref="",
        llm_base_url="",
        system_prompt="",
        max_iterations=1,
    )
    await executor.run_conversation(trigger, config)
    agent.assert_called_once()

    sent = agent.call_args.kwargs["llm"].model_dump(mode="json", context={"expose_secrets": True})
    llm = LLM.model_validate(sent)
    message = Message(role="user", content=[TextContent(text="hi")])
    await asyncio.to_thread(llm.completion, [message], on_token=lambda _chunk: None)
    [call] = platform.ai_calls
    assert call["claims"]["sub"] == "paca-service@galaxy.internal.nexus"
    return call


async def test_a_member_is_named_with_their_company(platform, monkeypatch):
    trigger = _trigger(actor_member_id=MEMBER_ID, actor_user_id=USER_ID)
    call = await _ai_call_of(platform, monkeypatch, trigger, {MEMBER_ID: ALICE})
    assert call["claims"]["act_as"] == "alice@example.com"
    assert call["claims"]["act_as_tenant"] == "acme"
    assert call["job"] is None


async def test_a_person_outside_the_project_is_named_too(platform, monkeypatch):
    # An administrator assigns a task in a project they are no member of.
    call = await _ai_call_of(
        platform, monkeypatch, _trigger(actor_user_id=USER_ID), {USER_ID: ALICE}
    )
    assert call["claims"]["act_as"] == "alice@example.com"
    assert call["claims"]["act_as_tenant"] == "acme"
    assert call["job"] is None


async def test_an_automated_assignment_is_a_declared_job(platform, monkeypatch):
    trigger = _trigger(actor_user_id=SYSTEM_USER_ID)
    call = await _ai_call_of(platform, monkeypatch, trigger, {(): {"tenant": "acme"}})
    assert call["job"] == "automated-assignment"
    assert call["claims"]["usage_tenant"] == "acme"
    assert "act_as" not in call["claims"]
    assert "act_as_tenant" not in call["claims"]


@pytest.mark.parametrize("machine", ["is_agent", "is_service"])
async def test_a_request_of_an_agent_is_a_declared_job(platform, monkeypatch, machine):
    # Whatever links a machine's account carries, they are no person's.
    row = {**ALICE, machine: True}
    trigger = _trigger(actor_member_id=MEMBER_ID)
    call = await _ai_call_of(platform, monkeypatch, trigger, {MEMBER_ID: row})
    assert call["job"] == "agent-request"
    assert call["claims"]["usage_tenant"] == "acme"
    assert "act_as" not in call["claims"]


@pytest.mark.parametrize(
    ("fields", "rows"),
    [
        pytest.param({}, {}, id="nobody in the trigger"),
        pytest.param({"actor_member_id": MEMBER_ID}, {}, id="member gone"),
        pytest.param(
            {"actor_member_id": MEMBER_ID},
            {MEMBER_ID: {**ALICE, "email": None, "oidc_sub": None}},
            id="no Vortex account",
        ),
        pytest.param(
            {"actor_member_id": MEMBER_ID}, {MEMBER_ID: RuntimeError("down")}, id="lookup error"
        ),
    ],
)
async def test_an_unknown_actor_is_never_passed_off_as_a_job(platform, monkeypatch, fields, rows):
    call = await _ai_call_of(platform, monkeypatch, _trigger(**fields), rows)
    assert call["job"] is None
    assert not {"act_as", "act_as_tenant", "usage_tenant"} & call["claims"].keys()


async def test_a_deployment_without_a_company_names_none(platform, monkeypatch):
    row = {**ALICE, "tenant": "_"}
    trigger = _trigger(actor_member_id=MEMBER_ID)
    call = await _ai_call_of(platform, monkeypatch, trigger, {MEMBER_ID: row})
    assert call["claims"]["act_as"] == "alice@example.com"
    assert "act_as_tenant" not in call["claims"]


def test_the_token_is_in_no_repr():
    assert "s3cret" not in repr(galaxy_llm.LLMCredentials(token="s3cret"))


def test_build_llm_sends_no_header_for_a_person(platform):
    config = MagicMock(llm_provider="openai", llm_base_url="", agent_id="a")
    llm = builder.build_llm(config, galaxy_llm.LLMCredentials(token="t"))
    assert llm.extra_headers is None
