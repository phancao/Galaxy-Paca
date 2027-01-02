#!/usr/bin/env python3
"""galaxy-dock-trigger — Paca events → ChatDock agent runs (ADR-038).

Sibling of the notify-bridge (same image, own compose service + consumer
group ``galaxy-dock-agent``): when a task is ASSIGNED to a designated agent
principal (a plain Paca service user, e.g. ``galaxy-tasks-agent``) or that
principal is @MENTIONED in a comment, run the platform ChatDock agent
(AgentOps assistant ``app_id=paca``) on behalf of the ASSIGNER/MENTIONER
and let it work the task via the ``paca_*`` MCP tools — replacing the
retired in-app OpenHands agent (ADR-037 doctrine: agent surface = ChatDock).

Identity model (galaxy-agent-identity): the run is attributed to the HUMAN
who triggered it. We mint a short-lived RS256 user token via identity
``/internal/mint-service-token`` with ``sub = <actor's users.oidc_sub>``
(their Vortex UUID) and call AgentOps ``/api/chat/stream`` with it — the
runtime then lifts that sub as ``act_as`` for every paca-mcp tool call, so
Paca sees the actor, never a service account. Actors without ``oidc_sub``
(never logged in via Vortex) are skipped with a warning: there is no lawful
identity to act as. The token also names the agent that is acting
(``act.sub = agent:paca-dock-trigger``, SPA-19283): AgentOps then knows nobody
is watching, runs the writes Paca declares safe for that case (the result
comment) and refuses the others, instead of waiting for a confirmation card.

Loop guards: events actored by a trigger principal itself are ignored
(assignment by the agent, comments the agent authored — including its own
result comment, which is attributed to the human actor but never mentions
the agent, see the prompt contract below).

Delivery semantics: the agent RUN is AT-MOST-ONCE per stream entry. The
entry is acked BEFORE the run is dispatched — a crash mid-run loses that
trigger (the human can re-assign/re-mention), which is strictly better than a
retry storm double-commenting on the task.

The token mint comes before the ack, because it changes nothing on the task
and is safe to repeat (SPA-19048). When identity answers 429 or 5xx, or cannot
be reached, the entry stays pending while the mint is retried: after
``Retry-After`` when given, else a doubling wait, each wait capped at
MINT_WAIT_MAX_S and at most MINT_ATTEMPTS tries. A stop during that wait leaves
the entry pending; the next start takes it over (``claim_left_pending``), and
only the consumer whose ack removes the entry starts the run. Any other answer
(401, 403, ...) is a real refusal: dropped at once, reason logged.

Environment (on top of the notify-bridge ones — PACA_VALKEY_URL,
PACA_DATABASE_URL, PACA_PUBLIC_URL, LOG_LEVEL):
  DOCK_TRIGGER_ENABLED           default "false" — anything else idles.
  DOCK_AGENT_TRIGGER_USERNAMES   default "galaxy-tasks-agent" (comma-sep,
                                 matched case-insensitively on users.username).
  AGENTOPS_URL                   default http://agentops-backend:8090
                                 (reachable via agentops-redis-net).
  GALAXY_IDENTITY_URL            default http://vortex-identity:8086
                                 (needs galaxy_network).
  GALAXY_INTERNAL_SERVICE_SECRET REQUIRED — authenticates the token mint.
  GALAXY_APP_ID                  Paca's own Application at identity, sent with
  GALAXY_APP_CLIENT_SECRET       the mint (SPA-19231). Needed for the agent to
                                 have any tool: the shared secret alone does
                                 not prove a right to act for the actor, and
                                 identity then refuses AgentOps the tokens for
                                 the Paca and Wiki MCP servers. The app must
                                 also be in identity's
                                 MINT_USER_ASSERTION_CLIENTS, pinned to
                                 ``agentops``. Both or neither.
  DOCK_TRIGGER_TIMEOUT_S         default 300 — wall clock per agent run.

Never logs secrets or tokens; identity comes from Paca's signed stream/DB
rows and the identity-service mint, not from anything client-supplied.
"""

from __future__ import annotations

import base64
import json
import logging
import os
import re
import signal
import socket
import threading
import time
import uuid as uuidlib
from dataclasses import dataclass
from datetime import datetime, timezone
from email.utils import parsedate_to_datetime
from typing import Any, Optional

import main as bridge_lib
from main import (
    STREAM_ASSIGNMENTS,
    STREAM_PLUGIN_EVENTS,
    TYPE_COMMENT_ADDED,
    TYPE_TASK_ASSIGNED,
    TaskInfo,
    extract_team_mention_ids,
    extract_text_from_blocks,
    extract_username_mentions,
    is_uuid,
    parse_stream_entry,
)

log = logging.getLogger("dock-trigger")

CONSUMER_GROUP = "galaxy-dock-agent"

#: The agent this worker runs, as identity knows it. Identity lets the Paca
#: application name exactly this one (OWN_AGENT_ACTORS in its mint_subject.py).
AGENT_ACTOR = "agent:paca-dock-trigger"

DEFAULT_SERVICE_NAME = "paca-dock-trigger"
_UNSAFE_NAME_CHARS = re.compile(r"[^A-Za-z0-9._:@/+=-]")


def caller_headers() -> dict[str, str]:
    """``X-Service-Name`` for Identity's ``[internal-caller]`` log line (SPA-8542).

    ``GALAXY_SERVICE_NAME`` (read at call time, trimmed) or
    "paca-dock-trigger"; chars outside ``[A-Za-z0-9._:@/+=-]`` become "-",
    cut to 64. Self-declared, for logs only — not proof of who is calling.
    """
    name = os.getenv("GALAXY_SERVICE_NAME", "").strip() or DEFAULT_SERVICE_NAME
    return {"X-Service-Name": _UNSAFE_NAME_CHARS.sub("-", name)[:64]}


def app_credential_headers() -> dict[str, str]:
    """``X-App-ID`` + ``X-Client-Secret``: proof to identity that Paca is
    calling, same variables as ai-agent's mint (SPA-1891). Half a credential
    counts as none."""
    app_id = os.getenv("GALAXY_APP_ID", "").strip()
    app_secret = os.getenv("GALAXY_APP_CLIENT_SECRET", "").strip()
    if not (app_id and app_secret):
        return {}
    return {"X-App-ID": app_id, "X-Client-Secret": app_secret}


def is_unproven(token: str) -> bool:
    """True when identity marked the token ``mint_proof=unproven``. Read only
    to log it; the signature is not checked and nothing is granted on it."""
    try:
        part = token.split(".")[1]
        claims = json.loads(base64.urlsafe_b64decode(part + "=" * (-len(part) % 4)))
    except (IndexError, ValueError):
        return False
    return isinstance(claims, dict) and claims.get("mint_proof") == "unproven"


SQL_USER = """
SELECT u.id::text, COALESCE(u.username, ''), COALESCE(u.full_name, ''),
       u.email, u.oidc_sub
FROM users u
WHERE u.id = %s::uuid AND u.deleted_at IS NULL
"""

COMMENT_SNIPPET_MAX = 600

# Identity counts token issues per minute, so one capped wait always reaches
# the next window. Without Retry-After: 5+10+20+40+60 s, enough to outlast an
# identity restart.
MINT_ATTEMPTS = 6
MINT_WAIT_BASE_S = 5.0
MINT_WAIT_MAX_S = 60.0
MINT_REASON_MAX = 200

# Entries another consumer left unacked are taken over at start only when this
# recent: an older one would surprise the person who has long moved on.
CLAIM_MAX_AGE_S = 900.0


class MintUnavailable(Exception):
    """Identity could not answer for now (429, 5xx, network) — worth retrying."""

    def __init__(self, reason: str, retry_after_s: Optional[float] = None) -> None:
        super().__init__(reason)
        self.retry_after_s = retry_after_s


class MintRefused(Exception):
    """Identity said no, or cannot be asked at all — retrying changes nothing."""


class MintInterrupted(Exception):
    """The worker is stopping while it waits to retry the mint."""


def parse_retry_after(value: Optional[str]) -> Optional[float]:
    """Seconds to wait from a ``Retry-After`` header (delta-seconds or an HTTP
    date); None when absent or unreadable."""
    text = (value or "").strip()
    if re.fullmatch(r"[0-9]{1,9}", text):
        return float(text)
    try:
        when = parsedate_to_datetime(text)
    except (TypeError, ValueError):
        return None
    if when.tzinfo is None:
        when = when.replace(tzinfo=timezone.utc)
    return max(0.0, (when - datetime.now(timezone.utc)).total_seconds())


def mint_wait_s(attempt: int, retry_after_s: Optional[float]) -> float:
    """Wait after failed try number ``attempt`` (1-based)."""
    if retry_after_s is None:
        retry_after_s = MINT_WAIT_BASE_S * 2 ** (attempt - 1)
    return min(max(retry_after_s, 1.0), MINT_WAIT_MAX_S)


def stream_problem(event: str, raw: str) -> str:
    """Why a chat turn stopped early, for the log. Names the held tool or the
    error code only: the rest of the event is task content."""
    try:
        data = json.loads(raw)
    except ValueError:
        data = None
    data = data if isinstance(data, dict) else {}
    if event == "error":
        return f"AgentOps error {str(data.get('error') or 'unknown')[:80]}"
    card = data.get("confirmation")
    label = card.get("tool_label") if isinstance(card, dict) else None
    return ("paused for a confirmation nobody can give"
            + (f": {str(label)[:120]}" if label else ""))


def refusal_reason(response: Any) -> str:
    """``HTTP 403 act_as_tenant_not_member`` — identity's own error code, on
    one line and cut short; the rest of the body is not logged."""
    try:
        body = response.json()
    except ValueError:
        body = None
    detail = body.get("detail", body) if isinstance(body, dict) else None
    if isinstance(detail, dict):
        detail = detail.get("code") or detail.get("error")
    reason = " ".join(detail.split()) if isinstance(detail, str) else ""
    return f"HTTP {response.status_code} {reason[:MINT_REASON_MAX]}".strip()


@dataclass(frozen=True)
class UserRow:
    user_id: str
    username: str
    full_name: str
    email: Optional[str]
    oidc_sub: Optional[str]


@dataclass(frozen=True)
class TriggerJob:
    """One agent run to dispatch: who acts, on which task, why."""

    kind: str                 # "assigned" | "mentioned"
    actor: UserRow            # the human the run acts as
    agent_username: str       # which trigger principal was targeted
    task: TaskInfo
    comment_text: str = ""    # mention flows carry the triggering comment


def build_prompt(job: TriggerJob, base_url: str) -> str:
    """The instruction the ChatDock agent receives. VN-first, explicit ids
    (labels must be self-contained — the run has no other context), and a
    hard contract: work via paca_* tools, ALWAYS end with a result comment,
    never mention the agent account (loop guard)."""
    t = job.task
    link = bridge_lib.task_deeplink(base_url, t.project_id, t.task_id)
    head = (
        f"[Kích hoạt tự động từ Galaxy Tasks] Task {t.human_ref} "
        f"“{t.title}” trong project “{t.project_name}” "
        f"(project_id={t.project_id}, task_id={t.task_id}, {link})"
    )
    if job.kind == "assigned":
        why = (
            f"{head} vừa được {job.actor.full_name or job.actor.username} giao "
            f"cho tài khoản agent “{job.agent_username}”."
        )
        ask = (
            "Hãy xử lý task này thay người giao: đọc chi tiết task bằng "
            "paca_task_get (kèm description và tiêu chí trong đó), làm phần "
            "việc phân tích/lập kế hoạch/triển khai mà task yêu cầu ở mức "
            "làm được bằng tool paca_* (đọc dữ liệu project, sprint, task "
            "liên quan khi cần)."
        )
    else:
        snippet = (job.comment_text or "").strip()
        if len(snippet) > COMMENT_SNIPPET_MAX:
            snippet = snippet[:COMMENT_SNIPPET_MAX] + "…"
        why = (
            f"{head}: {job.actor.full_name or job.actor.username} vừa nhắc đến "
            f"tài khoản agent “{job.agent_username}” trong một bình "
            f"luận: “{snippet}”"
        )
        ask = (
            "Hãy trả lời đúng yêu cầu trong bình luận đó thay người nhắc: đọc "
            "chi tiết task bằng paca_task_get và các bình luận trước bằng "
            "paca_comments_list để đủ ngữ cảnh, rồi thực hiện phần việc được "
            "nhờ bằng tool paca_*."
        )
    tail = (
        "BẮT BUỘC kết thúc bằng MỘT bình luận kết quả lên chính task này qua "
        f"paca_comment_add (project_id={t.project_id}, task_id={t.task_id}): "
        "tóm tắt việc đã làm/kết luận, ngắn gọn, tiếng Việt. Trong bình luận "
        f"KHÔNG nhắc “@{job.agent_username}” (tránh kích hoạt lặp). "
        "Đây là luồng tự động không có người chờ chat — không hỏi lại; nếu "
        "thiếu thông tin thì ghi rõ trong bình luận là cần bổ sung gì."
    )
    return f"{why}\n\n{ask}\n\n{tail}"


class DockTrigger(bridge_lib.Bridge):
    """Reuses the Bridge's lazy connections/resolvers; own group + handling."""

    def __init__(
        self, tenant: str = "", valkey_url: str = "", database_url: str = ""
    ) -> None:
        super().__init__(
            tenant=tenant, valkey_url=valkey_url, database_url=database_url
        )
        host = socket.gethostname() or str(uuidlib.uuid4())
        # Per tenant, for the same reason as the bridge: two readers sharing a
        # consumer name look like one consumer resuming, and would inherit
        # each other's pending ids on a database where those ids mean nothing.
        self.consumer = f"{CONSUMER_GROUP}.{host}" + (f".{tenant}" if tenant else "")
        self.trigger_usernames = {
            u.strip().lower()
            for u in os.getenv("DOCK_AGENT_TRIGGER_USERNAMES", "galaxy-tasks-agent").split(",")
            if u.strip()
        }
        self.agentops_url = os.getenv(
            "AGENTOPS_URL", "http://agentops-backend:8090"
        ).rstrip("/")
        self.identity_url = os.getenv(
            "GALAXY_IDENTITY_URL", "http://vortex-identity:8086"
        ).rstrip("/")
        self.service_secret = os.getenv("GALAXY_INTERNAL_SERVICE_SECRET", "")
        self.run_timeout_s = float(os.getenv("DOCK_TRIGGER_TIMEOUT_S", "300"))
        # Một lần đọc luồng agent được chờ tới run_timeout_s (httpx read), nên
        # nhịp chỉ coi là cũ sau quãng ấy cộng biên kết nối/tra cứu.
        self.stale_after_s = max(bridge_lib.HEARTBEAT_STALE_S, self.run_timeout_s + 60.0)

    # -- lookups --------------------------------------------------------------

    def resolve_user(self, user_id: str) -> Optional[UserRow]:
        row = self._query_one(SQL_USER, user_id)
        if row is None:
            return None
        uid, username, full_name, email, oidc_sub = row
        return UserRow(uid, username or "", full_name or "", email, oidc_sub)

    def _is_trigger_username(self, username: str) -> bool:
        return (username or "").strip().lower() in self.trigger_usernames

    # -- event → job mapping --------------------------------------------------

    def job_from_assignment(self, payload: dict[str, Any]) -> Optional[TriggerJob]:
        member_id = payload.get("new_assignee_member_id")
        task_id = payload.get("task_id")
        actor_user_id = payload.get("actor_user_id")
        if not (is_uuid(member_id) and is_uuid(task_id) and is_uuid(actor_user_id)):
            return None
        member = self.resolve_member(str(member_id))
        if member is None or member.is_agent or not member.user_id:
            return None
        if not self._is_trigger_username(member.username):
            return None
        actor = self.resolve_user(str(actor_user_id))
        if actor is None:
            log.debug("assignment skipped: actor %s not found", actor_user_id)
            return None
        if self._is_trigger_username(actor.username):
            log.debug("assignment skipped: actor IS a trigger principal (loop guard)")
            return None
        if not actor.oidc_sub:
            log.warning(
                "assignment to %s skipped: actor %s has no oidc_sub — "
                "cannot act on their behalf",
                member.username, actor.username,
            )
            return None
        task = self.resolve_task(str(task_id))
        if task is None:
            return None
        return TriggerJob("assigned", actor, member.username, task)

    def job_from_comment(self, payload: dict[str, Any]) -> Optional[TriggerJob]:
        task_id = payload.get("task_id")
        project_id = payload.get("project_id")
        content = payload.get("content")
        if not (is_uuid(task_id) and is_uuid(project_id)) or not isinstance(content, str):
            return None
        if payload.get("actor_agent_id"):
            return None  # in-app agent comment — never a human trigger
        actor_member_id = payload.get("actor_id")
        if not is_uuid(actor_member_id):
            return None
        actor_member = self.resolve_member(str(actor_member_id))
        if actor_member is None or not actor_member.user_id:
            return None
        if self._is_trigger_username(actor_member.username):
            log.debug("comment skipped: authored by a trigger principal (loop guard)")
            return None

        users = {u.user_id: u for u in self.list_project_users(str(project_id))}
        mentioned_username: Optional[str] = None
        structured_ids = extract_team_mention_ids(content)
        if structured_ids:
            for mid in structured_ids:
                u = users.get(mid)
                if u is not None and self._is_trigger_username(u.username):
                    mentioned_username = u.username
                    break
        if mentioned_username is None:
            text = extract_text_from_blocks(content)
            handles = {h.lower() for h in extract_username_mentions(text)}
            hit = handles & self.trigger_usernames
            if hit:
                wanted = sorted(hit)[0]
                match = next(
                    (u for u in users.values() if u.username.lower() == wanted), None
                )
                # The principal must actually be a member of the project —
                # otherwise the agent could not read the task it is asked about.
                mentioned_username = match.username if match else None
        if mentioned_username is None:
            return None

        actor = self.resolve_user(str(actor_member.user_id))
        if actor is None:
            return None
        if not actor.oidc_sub:
            log.warning(
                "mention of %s skipped: actor %s has no oidc_sub — "
                "cannot act on their behalf",
                mentioned_username, actor.username,
            )
            return None
        task = self.resolve_task(str(task_id))
        if task is None:
            return None
        return TriggerJob(
            "mentioned", actor, mentioned_username, task,
            comment_text=extract_text_from_blocks(content),
        )

    # -- AgentOps dispatch ----------------------------------------------------

    def mint_actor_token(self, actor: UserRow) -> str:
        """RS256 user token for the actor via identity mint (TTL capped 900s).
        sub = the actor's Vortex UUID so the AgentOps runtime lifts it as
        act_as for every paca-mcp call. No `type: service` claim — the token
        represents the human, and the runtime refuses to act-as service subs.

        One try. Raises MintUnavailable (worth retrying) or MintRefused.
        """
        if not self.service_secret:
            raise MintRefused("GALAXY_INTERNAL_SERVICE_SECRET unset")
        import httpx

        extra: dict[str, Any] = {}
        if actor.email:
            extra["email"] = actor.email
        if actor.full_name or actor.username:
            extra["name"] = actor.full_name or actor.username
        body: dict[str, Any] = {"sub": actor.oidc_sub, "aud": "agentops",
                                "ttl_seconds": 900, "extra": extra}
        app_headers = app_credential_headers()
        if app_headers:  # identity refuses an agent name from an unproven caller
            body["act_sub"] = AGENT_ACTOR
        try:
            r = httpx.post(
                f"{self.identity_url}/internal/mint-service-token",
                headers={"X-Service-Secret": self.service_secret,
                         "Content-Type": "application/json",
                         **caller_headers(), **app_headers},
                json=body,
                timeout=10.0,
            )
        except httpx.TransportError as exc:
            raise MintUnavailable(f"identity unreachable: {type(exc).__name__}") from exc
        except Exception as exc:  # noqa: BLE001 — e.g. a malformed identity URL
            raise MintRefused(f"mint request not sent: {type(exc).__name__}") from exc
        if r.status_code == 429 or r.status_code >= 500:
            raise MintUnavailable(
                refusal_reason(r), parse_retry_after(r.headers.get("Retry-After"))
            )
        if r.status_code != 200:
            raise MintRefused(refusal_reason(r))
        try:
            token = r.json().get("access_token")
        except (ValueError, AttributeError):
            token = None
        if not token:
            raise MintRefused("HTTP 200 without access_token")
        if is_unproven(token):
            log.error(
                "identity issued an UNPROVEN token: the agent may run without "
                "any Paca tool. Check GALAXY_APP_ID / GALAXY_APP_CLIENT_SECRET "
                "here and MINT_USER_ASSERTION_CLIENTS at identity"
            )
        return token

    def wait_or_stop(self, seconds: float) -> None:
        """Sleep while keeping the heartbeat fresh; MintInterrupted on stop."""
        deadline = time.monotonic() + seconds
        while True:
            if self.stopping:
                raise MintInterrupted()
            self.beat()
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                return
            time.sleep(min(remaining, 1.0))

    def obtain_actor_token(self, job: TriggerJob) -> Optional[str]:
        """Mint with bounded retries. None = give up on this trigger (logged
        at ERROR); MintInterrupted = stopping, the entry must stay pending."""
        what = f"{job.kind} {job.task.human_ref} by {job.actor.username}"
        for attempt in range(1, MINT_ATTEMPTS + 1):
            self.beat()
            try:
                return self.mint_actor_token(job.actor)
            except MintRefused as exc:
                log.error("trigger dropped (%s): token mint refused: %s", what, exc)
                return None
            except MintUnavailable as exc:
                if attempt == MINT_ATTEMPTS:
                    log.error(
                        "trigger dropped (%s): token mint still failing after "
                        "%d attempts: %s", what, attempt, exc,
                    )
                    return None
                wait_s = mint_wait_s(attempt, exc.retry_after_s)
                log.warning(
                    "trigger kept (%s): token mint attempt %d/%d failed: %s — "
                    "retrying in %.0fs", what, attempt, MINT_ATTEMPTS, exc, wait_s,
                )
                self.wait_or_stop(wait_s)
        return None

    def run_agent(self, job: TriggerJob, token: str) -> None:
        """Resolve the paca assistant, stream one chat turn, log the outcome.
        Mirrors the Teams-bot glue (agentops routers/teams_bot.py)."""
        import httpx

        headers = {"Authorization": f"Bearer {token}",
                   "Content-Type": "application/json"}
        # Stable thread per task+actor: re-assignments/mentions of the same
        # task by the same person continue one conversation (context carries).
        thread_id = str(uuidlib.uuid5(
            uuidlib.NAMESPACE_URL,
            f"paca-dock-trigger:{job.task.task_id}:{job.actor.oidc_sub}",
        ))
        started = time.monotonic()
        outcome, reply_len, problem = "error", 0, ""
        try:
            with httpx.Client(timeout=httpx.Timeout(30.0, read=self.run_timeout_s)) as client:
                assistant_id = None
                r = client.get(
                    f"{self.agentops_url}/api/assistants/by-app/paca", headers=headers
                )
                if r.status_code == 200:
                    assistant_id = (r.json() or {}).get("id")
                if not assistant_id:
                    log.error("paca assistant lookup failed: HTTP %d", r.status_code)
                    return
                payload = {
                    "messages": [{"role": "user", "content": build_prompt(job, self.public_url)}],
                    "thread_id": thread_id,
                    "assistant_id": assistant_id,
                    "app_context": {"app_id": "paca", "source": "dock-trigger",
                                    "task_id": job.task.task_id},
                }
                parts: list[str] = []
                deadline = time.monotonic() + self.run_timeout_s
                with client.stream(
                    "POST", f"{self.agentops_url}/api/chat/stream",
                    headers=headers, json=payload,
                ) as resp:
                    ev = None
                    for line in resp.iter_lines():
                        self.beat()
                        if time.monotonic() > deadline:
                            outcome = "timeout"
                            break
                        if line.startswith("event:"):
                            ev = line[6:].strip()
                        elif line.startswith("data:") and ev in ("interrupt", "error"):
                            problem = problem or stream_problem(ev, line[5:])
                        elif line.startswith("data:") and ev in ("message_chunk", "message"):
                            raw = line[5:].strip()
                            if not raw:
                                continue
                            try:
                                j = json.loads(raw)
                            except ValueError:
                                continue
                            if j.get("agent") == "reporter" and isinstance(j.get("content"), str):
                                parts.append(j["content"])
                    else:
                        outcome = "failed" if problem else "ok"
                reply_len = len("".join(parts).strip())
        except Exception as exc:  # noqa: BLE001 — log, never crash the loop
            log.error(
                "agent run failed (%s %s by %s): %s",
                job.kind, job.task.human_ref, job.actor.username, exc,
            )
            return
        if problem:
            log.error("agent run did not finish (%s %s by %s): %s", job.kind,
                      job.task.human_ref, job.actor.username, problem)
        log.info(
            "agent run %s: kind=%s task=%s actor=%s agent_user=%s "
            "reply_chars=%d elapsed=%.0fs",
            outcome, job.kind, job.task.human_ref, job.actor.username,
            job.agent_username, reply_len, time.monotonic() - started,
        )

    # -- stream plumbing (own consumer group) ---------------------------------

    def ensure_groups(self) -> None:
        import redis

        for stream in (STREAM_ASSIGNMENTS, STREAM_PLUGIN_EVENTS):
            try:
                self.paca().xgroup_create(stream, CONSUMER_GROUP, id="$", mkstream=True)
                log.info("created consumer group %s on %s", CONSUMER_GROUP, stream)
            except redis.ResponseError as exc:
                if "BUSYGROUP" not in str(exc):
                    raise
        self.claim_left_pending()

    def claim_left_pending(self) -> None:
        """Take over entries a stopped worker left unacked. The consumer name
        follows the container hostname, which changes with every deploy, so the
        pending sweep alone would never see them. Best effort."""
        # Entry ids start with their creation time in ms. Bounding the range
        # itself keeps old leftovers from using up READ_COUNT.
        oldest = f"{int((time.time() - CLAIM_MAX_AGE_S) * 1000)}-0"
        for stream in (STREAM_ASSIGNMENTS, STREAM_PLUGIN_EVENTS):
            try:
                ids = [
                    e["message_id"]
                    for e in self.paca().xpending_range(
                        stream, CONSUMER_GROUP, oldest, "+", bridge_lib.READ_COUNT
                    )
                    if e["consumer"] != self.consumer
                ]
                if ids:
                    self.paca().xclaim(stream, CONSUMER_GROUP, self.consumer, 0, ids)
                    log.info("%s: took over %d unacked entrie(s)", stream, len(ids))
            except Exception as exc:  # noqa: BLE001 — must not stop new events
                log.warning("%s: taking over unacked entries failed: %s", stream, exc)

    def handle_entry(self, stream: str, entry_id: str, fields: dict[str, Any]) -> None:
        try:
            etype, payload = parse_stream_entry(fields)
        except ValueError as exc:
            log.warning("%s %s: unparseable entry (%s) — acked", stream, entry_id, exc)
            self.paca().xack(stream, CONSUMER_GROUP, entry_id)
            return

        job: Optional[TriggerJob] = None
        if stream == STREAM_ASSIGNMENTS and etype == TYPE_TASK_ASSIGNED:
            job = self.job_from_assignment(payload)
        elif stream == STREAM_PLUGIN_EVENTS and etype == TYPE_COMMENT_ADDED:
            job = self.job_from_comment(payload)

        if job is None:
            self.paca().xack(stream, CONSUMER_GROUP, entry_id)
            return
        log.info(
            "trigger: kind=%s task=%s (%s) actor=%s agent_user=%s",
            job.kind, job.task.human_ref, job.task.title[:60],
            job.actor.username, job.agent_username,
        )
        try:
            token = self.obtain_actor_token(job)
        except MintInterrupted:
            log.warning(
                "%s %s: stopping while waiting for a token — left pending",
                stream, entry_id,
            )
            return
        # At-most-once run: ack BEFORE dispatch (see module docstring). An ack
        # that removed nothing means another worker already handled the entry.
        if not self.paca().xack(stream, CONSUMER_GROUP, entry_id):
            log.warning("%s %s: already handled elsewhere — no run", stream, entry_id)
            return
        if token:
            self.run_agent(job, token)

    def drain(self, start_id: str) -> int:
        resp = self.paca().xreadgroup(
            CONSUMER_GROUP,
            self.consumer,
            {STREAM_ASSIGNMENTS: start_id, STREAM_PLUGIN_EVENTS: start_id},
            count=bridge_lib.READ_COUNT,
            block=bridge_lib.READ_BLOCK_MS if start_id == ">" else None,
        )
        handled = 0
        for stream, entries in resp or []:
            for entry_id, fields in entries:
                if self.stopping:
                    return handled
                self.beat()
                self.handle_entry(stream, entry_id, fields)
                handled += 1
        return handled


def main() -> int:
    logging.basicConfig(
        level=os.getenv("LOG_LEVEL", "INFO").upper(),
        # Threads are named after their tenant, so %(threadName)s is what
        # tells eight otherwise identical lines apart.
        format="%(asctime)s %(levelname)s %(name)s [%(threadName)s] %(message)s",
    )
    triggers = [
        DockTrigger(tenant=code, valkey_url=valkey, database_url=db)
        for code, valkey, db in bridge_lib.tenant_connections()
    ]

    def _stop(signum: int, _frame: Any) -> None:
        log.info("signal %d — stopping", signum)
        for t in triggers:
            t.stopping = True

    signal.signal(signal.SIGTERM, _stop)
    signal.signal(signal.SIGINT, _stop)

    if os.getenv("DOCK_TRIGGER_ENABLED", "false").strip().lower() != "true":
        log.info("DOCK_TRIGGER_ENABLED != true — dock-trigger idle")
        while not triggers[0].stopping:
            bridge_lib.touch_heartbeat()
            time.sleep(5)
        return 0
    if not triggers[0].public_url:
        log.error(
            "PACA_PUBLIC_URL is not set — refusing to start: the agent prompt "
            "would carry no task link (set it to this estate's tasks.<domain> origin)"
        )
        return 1

    log.info(
        "starting: tenants=%s streams=%s,%s group=%s agentops=%s trigger_usernames=%s",
        [t.tenant or "(default)" for t in triggers],
        STREAM_ASSIGNMENTS, STREAM_PLUGIN_EVENTS, CONSUMER_GROUP,
        triggers[0].agentops_url, sorted(triggers[0].trigger_usernames),
    )
    bridge_lib.start_heartbeat(triggers)
    if len(triggers) == 1:
        # Runs on the main thread, so name it too — otherwise the one
        # tenant's lines would read "MainThread" while the many-tenant
        # case reads its code.
        threading.current_thread().name = (
            f"dock-{triggers[0].tenant or 'default'}"
        )
        triggers[0].run()
        return 0

    threads = []
    for t in triggers:
        th = threading.Thread(
            target=_run_guarded, args=(t,), name=f"dock-{t.tenant or 'default'}",
            daemon=True,
        )
        th.start()
        threads.append(th)
    for th in threads:
        while th.is_alive():
            th.join(timeout=1.0)
    return 0


def _run_guarded(trigger: "DockTrigger") -> None:
    try:
        trigger.run()
    except Exception:  # noqa: BLE001 — one tenant failing must not silence the rest
        log.exception("dock-trigger for tenant %r stopped", trigger.tenant or "default")


if __name__ == "__main__":
    raise SystemExit(main())
