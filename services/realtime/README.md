# Realtime Service

Socket.IO server that fans out real-time events to web clients by subscribing
to the `paca.events` Valkey Pub/Sub channel published by `services/api`.

## Responsibilities

- Accept authenticated Socket.IO client connections (JWT via cookie or handshake auth).
- Delegate access-token verification to `services/api` (`GET /api/v1/users/me/global-permissions`) — no local JWT validation.
- Subscribe to the `paca.events` Valkey Pub/Sub channel.
- Route incoming events to namespace-scoped Socket.IO rooms (`project:<projectId>:tasks`, `project:<projectId>:docs`).
- Expose a `/healthz` endpoint for container health checks.

## Stack

| Concern       | Tool                        |
|---------------|-----------------------------|
| Runtime       | [Bun](https://bun.sh) 1.x   |
| Language      | TypeScript (strict)         |
| WebSockets    | [Socket.IO](https://socket.io) 4.x |
| Valkey client | [ioredis](https://github.com/redis/ioredis) 5.x |
| Logging       | [pino](https://getpino.io)  |

## Local development

### Outside Docker (fastest feedback loop)

```sh
# 1. Copy environment file and adjust values if needed.
cp .env.example .env

# 2. Install dependencies.
bun install

# 3. Start with hot-reload (requires Valkey running locally on port 6379).
bun run dev
```

### Via Docker Compose (full stack)

```sh
# From the repo root — starts postgres, valkey, api, web, realtime, and gateway.
docker compose -f deploy/docker-compose.dev.yml up -d
```

The service is reachable through the Caddy gateway at `http://localhost/ws/`.

## Environment variables

| Variable       | Required | Default               | Description                                      |
|----------------|----------|-----------------------|--------------------------------------------------|
| `PORT`         | No       | `3001`                | HTTP port the server listens on.                 |
| `REDIS_URL`    | **Yes**  | —                     | Valkey/Redis connection URL (same as API).       |
| `API_URL`      | **Yes**  | —                     | Internal base URL of `services/api` used for token verification and permissions. |
| `CORS_ORIGINS` | No       | `http://localhost:3000` | Comma-separated allowed origins.               |
| `LOG_LEVEL`    | No       | `info`                | Pino log level (`trace`…`fatal`).                |
| `NODE_ENV`     | No       | `development`         | `production` enables structured JSON logging.    |
| `REALTIME_REVALIDATE_INTERVAL_MS` | No | `60000` | How often each open socket re-presents its token and re-reads its permission for every joined project (floor 5000). |

## Tenant and user of a socket (SPA-18220)

- Both come from the API's answer to the token check, never from the token.
- A handshake with an auth-payload token and a cookie of two different tenants
  is refused (`conflicting tenants`).
- A tenant missing from this service's `PACA_TENANTS` is refused
  (`tenant not served`): no event feed is subscribed for it. Keep the list the
  same as the API's.
- The API must be at least as new as this service. Until it is, handshakes are
  refused and the web client retries.

## Session lifetime (SCR-VTX-627)

The handshake and `join` checks are kept true for the life of the connection
(`src/session-guard.ts`):

- The socket is **disconnected when its token's `exp` passes**; a token that is
  already expired is refused at the handshake.
- Every `REALTIME_REVALIDATE_INTERVAL_MS` the socket re-presents its token and
  re-reads its permission for each joined project. A 401/403 on the token
  disconnects; a 403/404 on a project, or a namespace permission that is gone,
  removes the socket from those rooms. An unreachable API keeps the socket
  until the next check (the expiry timer still bounds it).
- A repeated `join` also leaves rooms that are no longer permitted.
- **Connection state recovery is off**: Socket.IO would restore the old rooms
  and replay missed events before any middleware runs. Clients re-emit `join`
  on every `connect`.

A client cut by the server (`disconnect` reason `io server disconnect`, or a
`connect_error` with `socket.active === false`) should refresh its session and
call `socket.connect()` — `apps/web/src/lib/socket-client.ts` does this.

Run the tests with `bun run test` (a real Socket.IO client against a fake API).

## Client-side connection

```ts
import { io } from "socket.io-client";

const socket = io("http://localhost", {
  path: "/ws/socket.io",   // Caddy strips the /ws prefix
  withCredentials: true,   // sends the access_token cookie automatically
});

// Join a project room to receive scoped events.
socket.emit("join", { projectId: "<uuid>" });

// Listen for API events.
socket.on("event", ({ type, payload }) => {
  console.log(type, payload);
});
```

## Event format

Every event received from Valkey (and re-emitted to Socket.IO clients) follows
the shape published by `services/api`:

```json
{
  "type": "task.comment.added",
  "payload": {
    "id": "...",
    "task_id": "...",
    "project_id": "...",
    "activity_type": "...",
    "content": "...",
    "actor_id": "...",
    "created_at": "...",
    "updated_at": "..."
  }
}
```

Events with a `project_id` field are delivered only to sockets that joined the
corresponding `project:<id>` room.

## Linting & type checking

```sh
bun run lint    # biome check
bun run check   # tsc --noEmit
```
