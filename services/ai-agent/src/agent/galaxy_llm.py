"""Per-conversation act_as tokens for the Vortex platform AI proxy (ADR-038 T3).

When ``GALAXY_AI_ROLE`` is set, every conversation's LLM traffic goes through
identity's ``/ai/v1`` under that AI role, authenticated with a short-lived
RS256 service token that names the TRIGGERING USER in a signed ``act_as``
claim. The proxy's ``ai_usage_logs`` then attributes cost per user instead of
lumping everything under one service subject — the same contract PM uses
(``pm_service/utils/attribution.py`` + ``routers/ai_service.py``):

* Token: ``POST {identity}/internal/mint-service-token`` with header
  ``X-Service-Secret: <platform INTERNAL_SERVICE_SECRET>``. Identity signs
  RS256 with its OIDC key; the fleet verifies via JWKS. There is deliberately
  NO HS256 self-mint fallback here — Paca does not hold the fleet JWT_SECRET
  and must never grow a copy (ADR-038 T3: no raw per-agent keys, no shared
  signing secrets in the fork). If the mint fails, the conversation fails.
* Claims: ``sub``/``email``/``name`` identify the service;
  ``act_as`` = triggering user (email preferred over UUID — a wall of hex
  identifies nobody on a dashboard, per the PM pattern);
  ``act_as_agent`` = the AI role (surfaces as ``agent_id`` in usage logs).
  ``act_as_tenant`` = the company whose database this is.
* Work no person asked for names nobody. It says which background job it is in
  the ``X-Vortex-Background-Job`` header of every AI call, and the company in
  ``usage_tenant`` (ADR-190 D12, SPA-18891). See ``resolve_caller``.
* When we do not know who asked, the call says neither. Identity counts it as
  unnamed, and refuses it once its switch names this service. It is never
  passed off as a background job.
* TTL: identity clamps ``ttl_seconds`` to 30..900. We ask for the max (900s)
  because the token is serialized into the sandbox once per conversation
  start (the OpenHands SDK sends the agent spec — LLM config included — to
  the agent-server, which makes the LLM calls itself). Conversations that
  run past 15 minutes will start getting 401s from the proxy; the runtime
  surfaces that as a failed conversation. Known trade-off, documented in
  deploy/galaxy/README.md.

The principal is resolved from ``TriggerMessage.actor_member_id`` — the
project member who assigned the task / wrote the @mention / sent the chat
message — via ``project_members`` → ``users`` (same read-only join the
galaxy notify-bridge uses). A person who is no member of the project (an
administrator assigning a task) comes as ``actor_user_id`` alone.

A SECOND token is minted per conversation for the built-in Paca MCP server
(``mint_paca_mcp_token``): same mint endpoint and signing key, but
``aud=paca-api`` and ``act_as`` = the triggering user's Vortex OIDC sub
(NOT email — Paca's galaxy_bearer resolves principals via ``users.oidc_sub``).
It is delivered into the sandbox as ``PACA_MCP_TOKEN`` with
``PACA_AUTH_MODE=bearer`` (see builder.build_mcp_config), replacing the
legacy X-API-Key/X-Agent-ID header pair the API rejects by design.
"""

from __future__ import annotations

import logging
import os
import re
from dataclasses import dataclass, field

import httpx

from ..config import settings
from ..core.db import get_pool

logger = logging.getLogger(__name__)

# Read-only principal lookup (mirrors deploy/galaxy/notify-bridge SQL_MEMBER).
# Only a current member is named: a removed membership gives no row. LEFT
# JOIN: an agent member has no users row worth naming; a deleted or disabled
# user resolves to NULLs. Either way the claim is honestly omitted.
_SQL_ACTOR = """
SELECT (pm.member_type = 'agent') AS is_agent,
       COALESCE(u.is_service, FALSE) AS is_service,
       u.email,
       u.oidc_sub,
       public.paca_db_tenant() AS tenant
FROM project_members pm
LEFT JOIN users u ON u.id = pm.user_id AND u.deleted_at IS NULL
WHERE pm.id = $1::uuid AND pm.deleted_at IS NULL
"""

# The actor of an assignment who is no member of the project.
_SQL_USER = """
SELECT FALSE AS is_agent,
       u.is_service,
       u.email,
       u.oidc_sub,
       public.paca_db_tenant() AS tenant
FROM users u
WHERE u.id = $1::uuid AND u.deleted_at IS NULL
"""

_SQL_TENANT = "SELECT public.paca_db_tenant() AS tenant"

# userdom.SystemActorUserID of the api: the workflow engine, and agents calling
# with the shared agent key. Never a person.
SYSTEM_ACTOR_USER_ID = "00000000-0000-0000-0000-000000000002"

# database.NamelessTenant of the api: a deployment without SSO has no company.
_NAMELESS_TENANT = "_"

# Identity lets a declared job pass only when an operator listed it as
# "paca/<job>". Renaming one means changing that list first.
BACKGROUND_JOB_HEADER = "X-Vortex-Background-Job"
JOB_AUTOMATED_ASSIGNMENT = "automated-assignment"
JOB_AGENT_REQUEST = "agent-request"


@dataclass(frozen=True)
class Caller:
    """For whom a conversation calls AI: a person, or a background job.

    Neither is set when we do not know who asked.
    """

    act_as: str | None = None
    tenant: str | None = None
    job: str | None = None


@dataclass(frozen=True)
class LLMCredentials:
    """What every AI call of one conversation carries."""

    token: str = field(repr=False)
    headers: dict[str, str] = field(default_factory=dict)


# Identity clamps to 30..900 — ask for the ceiling (see module docstring).
_TOKEN_TTL_SECONDS = 900

# The identity mint endpoint's hard TTL ceiling (C2 hardening: a leaked
# INTERNAL_SERVICE_SECRET can only mint tokens capped at 15 minutes —
# identity_service/api/internal.py: ``ttl = max(30, min(ttl, 900))``).
# Requests above it are silently clamped, so we cap explicitly instead of
# pretending a longer token was granted.
_IDENTITY_MAX_TTL_SECONDS = 900


async def _fetch_row(sql: str, *args: str):
    """One row, or None when there is none or the lookup errors.

    Attribution must never take a conversation down; the token mint itself is
    the fail-closed step.
    """
    try:
        pool = await get_pool()
        return await pool.fetchrow(sql, *args)
    except Exception as exc:
        logger.warning("act_as lookup failed for %s — proceeding unattributed: %s", args, exc)
        return None


def _tenant_of(row) -> str | None:
    tenant = row["tenant"] if row is not None else None
    return tenant if tenant != _NAMELESS_TENANT else None


async def resolve_caller(actor_member_id: str | None, actor_user_id: str | None = None) -> Caller:
    """The person, or the background job, this conversation calls AI for.

    Only an actor known to be a machine makes a background job: the system
    actor, an agent member, a service account. A person we cannot place (row
    gone, no Vortex link, lookup error) stays unnamed.
    """
    row = None
    if actor_member_id:
        row = await _fetch_row(_SQL_ACTOR, actor_member_id)
    elif actor_user_id == SYSTEM_ACTOR_USER_ID:
        row = await _fetch_row(_SQL_TENANT)
        return Caller(tenant=_tenant_of(row), job=JOB_AUTOMATED_ASSIGNMENT)
    elif actor_user_id:
        row = await _fetch_row(_SQL_USER, actor_user_id)
    if row is not None:
        if row["is_agent"] or row["is_service"]:
            return Caller(tenant=_tenant_of(row), job=JOB_AGENT_REQUEST)
        # Email over UUID, matching PM (`bind_user(actor=email or user_id)`).
        if act_as := row["email"] or row["oidc_sub"]:
            return Caller(act_as=act_as, tenant=_tenant_of(row))
    logger.warning(
        "AI calls of this conversation name nobody: actor member=%s user=%s is no person "
        "with a Vortex account and no known machine",
        actor_member_id or "(none)",
        actor_user_id or "(none)",
    )
    return Caller()


async def resolve_mcp_act_as_sub(actor_member_id: str | None) -> str | None:
    """The signed ``act_as`` value for this conversation's Paca MCP token.

    STRICTLY the user's Vortex OIDC sub: Paca's galaxy_bearer middleware
    resolves principals via ``users.oidc_sub`` (populated at SSO login), so
    an email would never match.  No fallback — a trigger user who has never
    signed in via SSO yields None, the token is minted without ``act_as``,
    its service subject resolves to no local user, and the API fails closed
    (401 → the MCP server exposes zero tools with a clear error).  Agents
    must be triggered by SSO users for tool write-backs — documented in
    deploy/galaxy/README.md.
    """
    row = await _fetch_row(_SQL_ACTOR, actor_member_id) if actor_member_id else None
    if row is None or row["is_agent"]:
        return None
    return row["oidc_sub"] or None


def _mint_base_url() -> str:
    if settings.galaxy_identity_url.strip():
        return settings.galaxy_identity_url.strip().rstrip("/")
    base = settings.galaxy_ai_proxy_url.strip().rstrip("/")
    return base.removesuffix("/ai/v1")


_DEFAULT_SERVICE_NAME = "paca-ai-agent"
_UNSAFE_NAME_CHARS = re.compile(r"[^A-Za-z0-9._:@/+=-]")


def _caller_headers() -> dict[str, str]:
    """``X-Service-Name`` for Identity's ``[internal-caller]`` log line (SPA-8542).

    ``GALAXY_SERVICE_NAME`` (read at call time, trimmed) or "paca-ai-agent";
    chars outside ``[A-Za-z0-9._:@/+=-]`` become "-", cut to 64.
    Self-declared, for logs only — not proof; any holder of the secret can send any name.
    """
    name = os.getenv("GALAXY_SERVICE_NAME", "").strip() or _DEFAULT_SERVICE_NAME
    return {"X-Service-Name": _UNSAFE_NAME_CHARS.sub("-", name)[:64]}


def _mint_headers(service_secret: str) -> dict[str, str]:
    """Headers for the mint: the shared secret, plus Paca's app credential
    (X-App-ID + X-Client-Secret) when BOTH halves are configured (SPA-1891).

    With the app credential identity knows the caller IS Paca (keyed
    ``app:<id>``), not merely some holder of the fleet secret. Half a
    credential is treated as none — the mint stays shared-secret only, as it
    always was. Secrets never reach the log.
    """
    headers = {
        "X-Service-Secret": service_secret,
        "Content-Type": "application/json",
        **_caller_headers(),
    }
    app_id = settings.galaxy_app_id.strip()
    app_secret = settings.galaxy_app_client_secret.strip()
    if app_id and app_secret:
        headers["X-App-ID"] = app_id
        headers["X-Client-Secret"] = app_secret
    elif app_id or app_secret:
        logger.warning(
            "Only one of GALAXY_APP_ID / GALAXY_APP_CLIENT_SECRET is set — "
            "minting without app authentication (shared secret only)."
        )
    return headers


async def _mint_service_token(caller: Caller, aud: str, ttl_seconds: int) -> str:
    """Mint an RS256 platform token via identity's /internal/mint-service-token.

    Shared by the LLM token (aud=galaxy-ai) and the Paca MCP bearer token
    (aud=paca-api).  Raises RuntimeError (→ conversation FAILED with a clear
    message) when the mint endpoint is unreachable or refuses — fail closed,
    never fall back to an unattributed or self-signed credential.
    """
    secret = settings.galaxy_internal_service_secret.strip()
    if not secret:
        # config.py fail-fasts on this at startup; guard again for direct calls.
        raise RuntimeError(
            "GALAXY_INTERNAL_SERVICE_SECRET is empty — cannot mint a platform "
            "AI proxy token (GALAXY_AI_ROLE is set)."
        )
    extra: dict[str, str] = {
        "email": settings.galaxy_service_subject,
        "name": "Paca AI Agent",
        # Billed as this agent in ai_usage_logs.agent_id; recorded as the
        # acting agent by Paca's galaxy_bearer (attribution only — grants
        # nothing beyond the act_as principal's permissions).
        "act_as_agent": settings.galaxy_ai_role,
    }
    if caller.act_as:
        extra["act_as"] = caller.act_as
        if caller.tenant:
            extra["act_as_tenant"] = caller.tenant
    elif caller.job and caller.tenant:
        # Identity signs act_as_tenant only beside a person. A job names the
        # company in usage_tenant, which Identity keeps only for an app that
        # proved itself (GALAXY_APP_ID) and is in MINT_USAGE_TENANT_CLIENTS.
        extra["usage_tenant"] = caller.tenant
    url = f"{_mint_base_url()}/internal/mint-service-token"
    try:
        async with httpx.AsyncClient(timeout=10.0) as client:
            resp = await client.post(
                url,
                headers=_mint_headers(secret),
                json={
                    "sub": settings.galaxy_service_subject,
                    "aud": aud,
                    "roles": [],
                    "ttl_seconds": ttl_seconds,
                    "extra": extra,
                },
            )
    except httpx.HTTPError as exc:
        raise RuntimeError(
            f"Platform AI token mint unreachable at {url} — is ai-agent on "
            f"galaxy_network and identity up? ({exc})"
        ) from exc
    if resp.status_code != 200:
        raise RuntimeError(
            f"Platform AI token mint refused (HTTP {resp.status_code}) — check "
            "GALAXY_INTERNAL_SERVICE_SECRET matches the platform "
            "INTERNAL_SERVICE_SECRET."
        )
    token = resp.json().get("access_token")
    if not token:
        raise RuntimeError("Platform AI token mint returned no access_token.")
    logger.info(
        "Minted platform token (role=%s, aud=%s, act_as=%s, tenant=%s, job=%s, ttl=%ss)",
        settings.galaxy_ai_role,
        aud,
        caller.act_as or "(service)",
        caller.tenant or "-",
        caller.job or "-",
        ttl_seconds,
    )
    return token


async def mint_llm_token(caller: Caller) -> str:
    """Mint the RS256 bearer token this conversation's LLM calls will carry."""
    return await _mint_service_token(caller, aud="galaxy-ai", ttl_seconds=_TOKEN_TTL_SECONDS)


def _mcp_token_ttl_seconds() -> int:
    """TTL to request for the Paca MCP bearer token.

    Ideal: the conversation timeout plus a 10-minute buffer, so the token
    outlives any single turn.  Reality: identity clamps every service-token
    TTL to _IDENTITY_MAX_TTL_SECONDS (a deliberate platform C2 bound), so we
    cap explicitly — asking for more would be silently shortened anyway.
    Consequence: MCP write-backs in conversations that run past ~15 minutes
    fail with a clear non-retrying 401 error (same trade-off as the LLM
    token, documented in deploy/galaxy/README.md).
    """
    ideal = settings.conversation_timeout_seconds + 600
    return min(ideal, _IDENTITY_MAX_TTL_SECONDS)


async def mint_paca_mcp_token(act_as_sub: str | None) -> str:
    """Mint the RS256 bearer the sandboxed Paca MCP server presents to the API.

    ``act_as_sub`` must be the triggering user's Vortex OIDC sub (see
    resolve_mcp_act_as_sub) — Paca resolves principals via users.oidc_sub.
    """
    return await _mint_service_token(
        Caller(act_as=act_as_sub), aud="paca-api", ttl_seconds=_mcp_token_ttl_seconds()
    )


async def galaxy_llm_credentials(
    actor_member_id: str | None, actor_user_id: str | None = None
) -> LLMCredentials | None:
    """The per-conversation LLM token and headers for galaxy mode, or None when off."""
    if not settings.galaxy_ai_role.strip():
        return None
    caller = await resolve_caller(actor_member_id, actor_user_id)
    return LLMCredentials(
        token=await mint_llm_token(caller),
        headers={BACKGROUND_JOB_HEADER: caller.job} if caller.job else {},
    )


async def galaxy_mcp_bearer_token(actor_member_id: str | None) -> str | None:
    """The per-conversation Paca MCP bearer token for galaxy mode, or None when off.

    In galaxy mode the built-in Paca MCP server runs with PACA_AUTH_MODE=bearer
    and this token instead of the legacy X-API-Key/X-Agent-ID pair (which the
    API rejects by design, AGENT_HEADER_IMPERSONATION=disabled).  The token is
    minted even when the actor has no Vortex sub — the API then fails closed
    and the MCP server surfaces a clear zero-tools error rather than silently
    impersonating anyone.
    """
    if not settings.galaxy_ai_role.strip():
        return None
    act_as_sub = await resolve_mcp_act_as_sub(actor_member_id)
    if not act_as_sub:
        logger.warning(
            "Paca MCP bearer: trigger member %s has no Vortex oidc_sub — the "
            "MCP token will carry no act_as and Paca will refuse tool calls "
            "(fail closed; agents must be triggered by SSO users).",
            actor_member_id or "(none)",
        )
    return await mint_paca_mcp_token(act_as_sub)
