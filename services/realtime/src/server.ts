// HTTP + Socket.IO server.
//
// Authentication flow
// -------------------
// Every Socket.IO connection must present a valid access JWT.  The auth
// middleware resolves the token from two locations in order:
//   1. socket.handshake.auth.token  — preferred for programmatic clients.
//   2. Cookie header "access_token" — automatically sent by browsers that
//      already have an active API session.
// A handshake whose two tokens name two different tenants is refused.
//
// The token is NOT verified locally.  Instead the middleware calls
// GET /api/v1/users/me/global-permissions on services/api.  A successful 200
// response proves the token is valid and says who the caller is, in which
// tenant, with which global permissions — the socket's user and tenant come
// from that answer, never from the token.  On any non-200 response, or for a
// tenant this service has no event feed for, the connection is refused.
//
// Session data (userId, username, role, globalPermissions, projectPermissions)
// is stored in Valkey for auditing and recovery purposes.
//
// Room management
// ---------------
// Events are routed through three namespace-scoped rooms per project:
//
//   project:<projectId>:tasks      — all task.* events
//   project:<projectId>:workflows  — all workflow.* graph events
//
// When a client emits "join" with { projectId }, the server fetches the user's
// project permissions via the API, then joins only the namespace rooms the user
// is permitted to see.  The Pub/Sub subscriber routes events directly to the
// correct room — no per-message permission checks are needed.
//
// A "leave" event removes the socket from all namespace rooms for that project.
//
// After the handshake
// -------------------
// The checks above run once. session-guard.ts keeps them true for the life of
// the connection: the socket is disconnected when its token expires or the API
// starts rejecting it, and leaves a project's rooms once the user loses
// permission there (SCR-VTX-627). Connection state recovery is deliberately
// OFF: Socket.IO restores the old rooms and replays missed packets before any
// middleware runs, so a recovered socket would receive project events no
// permission check had looked at. Clients re-emit "join" on every connect.
//
// Client-side example (using socket.io-client):
//
//   const socket = io("http://localhost", {
//     path: "/ws/socket.io",          // Caddy strips the /ws prefix
//     withCredentials: true,          // send access_token cookie automatically
//   });
//   socket.emit("join", { projectId: "<uuid>" });
//   socket.on("event", ({ type, payload }) => { ... });

import { createServer } from "node:http";
import type Redis from "ioredis";
import type { Logger } from "pino";
import { Server } from "socket.io";
import {
	ApiStatusError,
	fetchProjectPermissions,
	verifyTokenWithAPI,
} from "./api-client.ts";
import { handshakeToken } from "./auth.ts";
import type { Config } from "./config.ts";
import {
	type EventNamespace,
	NAMESPACE_PERMISSIONS,
	projectRoomName,
	userNotificationRoom,
} from "./permissions.ts";
import {
	deleteSession,
	type Session,
	saveSession,
	setProjectPermissions,
} from "./session.ts";
import { startSessionGuard, syncProjectRooms } from "./session-guard.ts";

// Augment Socket.IO's socket data type.
declare module "socket.io" {
	interface SocketData {
		userId: string;
		tenant: string;
		username: string;
		// rawToken is kept in memory only (never persisted) so the socket can
		// re-call the API when joining a project room.
		rawToken: string;
		// expiresAt is the token's exp in epoch ms (null when it has none).
		expiresAt: number | null;
		// projects the socket currently holds at least one room of; the
		// session guard re-checks permission for each of them.
		projects: Set<string>;
	}
}

export interface SocketServer {
	httpServer: ReturnType<typeof createServer>;
	io: Server;
}

export function createSocketServer(
	config: Config,
	sessionRedis: Redis,
	logger: Logger,
): SocketServer {
	const httpServer = createServer((req, res) => {
		if (req.url === "/healthz" && req.method === "GET") {
			res.writeHead(200, { "Content-Type": "application/json" });
			res.end(JSON.stringify({ status: "ok" }));
			return;
		}
		res.writeHead(404);
		res.end();
	});

	const io = new Server(httpServer, {
		cors: {
			origin: config.cors.origins,
			credentials: true,
		},
		// No connectionStateRecovery — see "After the handshake" above.
	});

	const servedTenants = new Set(config.valkey.tenants.map((t) => t.tenant));

	// ── Auth middleware ────────────────────────────────────────────────────────

	io.use(async (socket, next) => {
		let token: string | undefined;
		try {
			token = handshakeToken(
				socket.handshake.auth?.token,
				socket.handshake.headers.cookie,
			);
		} catch (err) {
			logger.warn({ socketId: socket.id, err }, "socket auth refused");
			return next(new Error("conflicting tenants"));
		}

		if (!token) {
			return next(new Error("missing authentication"));
		}

		try {
			const authResult = await verifyTokenWithAPI(config.apiUrl, token);
			if (authResult.expiresAt !== null && authResult.expiresAt <= Date.now()) {
				// The API and this process disagree about the clock; ours wins
				// because ours is the one that would have to cut the socket.
				throw new Error("token already expired");
			}
			if (!servedTenants.has(authResult.tenant)) {
				// The API serves this tenant and we do not: PACA_TENANTS differs
				// between the two. Say so rather than hold a socket that would
				// never receive an event.
				logger.error(
					{ socketId: socket.id, tenant: authResult.tenant },
					"socket auth refused: no event feed for this tenant",
				);
				return next(new Error("tenant not served"));
			}

			// Persist the session in Valkey for auditing and recovery purposes.
			const session: Session = {
				userId: authResult.userId,
				username: authResult.username,
				role: authResult.role,
				globalPermissions: authResult.globalPermissions,
				projectPermissions: {},
			};
			await saveSession(sessionRedis, socket.id, session);

			// Keep token and identity in in-memory socket data for later use
			// (e.g. project join calls).  The raw token is NEVER written to Valkey.
			socket.data.userId = authResult.userId;
			socket.data.username = authResult.username;
			socket.data.tenant = authResult.tenant;
			socket.data.rawToken = token;
			socket.data.expiresAt = authResult.expiresAt;
			socket.data.projects = new Set();

			next();
		} catch (err) {
			logger.warn({ socketId: socket.id, err }, "socket auth failed");
			next(new Error("invalid or expired token"));
		}
	});

	// ── Connection lifecycle ───────────────────────────────────────────────────

	io.on("connection", (socket) => {
		const { userId, username, tenant } = socket.data;
		logger.info(
			{ tenant, userId, username, socketId: socket.id },
			"client connected",
		);

		// Auto-join the user's personal notification room so notification.* events
		// can be delivered without an explicit join from the client.
		const notifRoom = userNotificationRoom(tenant, userId);
		socket.join(notifRoom);
		logger.debug(
			{ tenant, userId, room: notifRoom },
			"joined user notification room",
		);

		const guard = startSessionGuard(socket, {
			apiUrl: config.apiUrl,
			revalidateIntervalMs: config.revalidateIntervalMs,
			logger,
		});

		// Join namespace-scoped rooms for a project.  Fetches project permissions
		// and places the socket in exactly the rooms the user may see now —
		// joining the permitted ones and leaving any it held from an earlier
		// join that are no longer permitted:
		//   project:<projectId>:tasks      (if user has tasks.read)
		//   project:<projectId>:workflows  (if user has workflows.read)
		socket.on("join", async (data: { projectId?: string }) => {
			const projectId = data?.projectId;
			if (!projectId || typeof projectId !== "string") return;

			try {
				let perms: Record<string, boolean> | null;
				try {
					perms = await fetchProjectPermissions(
						config.apiUrl,
						socket.data.rawToken,
						projectId,
					);
				} catch (err) {
					if (!(err instanceof ApiStatusError && err.status === 403)) {
						throw err;
					}
					perms = null;
				}
				if (!socket.connected) return;

				if (perms === null) {
					// Not a member (any more) — drop whatever rooms it still held.
					syncProjectRooms(socket, projectId, null);
					logger.debug(
						{ userId, projectId },
						"join rejected: not a project member",
					);
					return;
				}

				await setProjectPermissions(sessionRedis, socket.id, projectId, perms);
				// A socket that left while we awaited must not be put into rooms.
				if (!socket.connected) return;

				const joinedNamespaces = syncProjectRooms(socket, projectId, perms);
				logger.debug(
					{ userId, projectId, joinedNamespaces },
					"joined project rooms",
				);
			} catch (err) {
				logger.warn({ userId, projectId, err }, "project join failed");
			}
		});

		// Leave all namespace rooms for a project.
		socket.on("leave", (data: { projectId?: string }) => {
			const projectId = data?.projectId;
			if (!projectId || typeof projectId !== "string") return;
			for (const ns of Object.keys(NAMESPACE_PERMISSIONS)) {
				socket.leave(projectRoomName(tenant, projectId, ns as EventNamespace));
			}
			socket.data.projects.delete(projectId);
			logger.debug({ userId, projectId }, "left project rooms");
		});

		socket.on("disconnect", async (reason) => {
			guard.stop();
			logger.info(
				{ userId, socketId: socket.id, reason },
				"client disconnected",
			);
			try {
				await deleteSession(sessionRedis, socket.id);
			} catch (err) {
				logger.warn(
					{ userId, socketId: socket.id, reason, err },
					"failed to delete session on disconnect",
				);
			}
		});
	});

	return { httpServer, io };
}
