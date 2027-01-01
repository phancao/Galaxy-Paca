// Session guard — keeps an open socket honest after the handshake
// (SCR-VTX-627, CWE-613).
//
// The auth middleware checks the token once, and "join" checks project
// permission once. Without this module a socket that passed both kept
// receiving events for as long as the connection stayed up: after its token
// expired, after the user was deactivated, after they were removed from the
// project. The guard closes that gap in two ways:
//
//   1. Expiry timer — the socket is disconnected when the token's exp passes.
//      The web client then re-authenticates (refresh cookie) and reconnects
//      with a fresh token, so a live session keeps its realtime feed while a
//      dead one does not.
//   2. Periodic re-check — every revalidateIntervalMs the socket re-presents
//      its token to the API and re-reads its permission for each project it
//      joined. 401/403 on the token, 404 for its account (deleted or
//      disabled), or an answer naming another user or tenant than the
//      handshake did, disconnects; 403/404 on a project, or a namespace
//      permission that is gone, removes the socket from those rooms.
//      A transient failure (API unreachable, 5xx) keeps the socket until the
//      next check — the expiry timer still bounds it.

import type { Logger } from "pino";
import type { Socket } from "socket.io";
import {
	ApiStatusError,
	fetchProjectPermissions,
	verifyTokenWithAPI,
} from "./api-client.ts";
import {
	type EventNamespace,
	hasProjectPermission,
	NAMESPACE_PERMISSIONS,
	projectRoomName,
} from "./permissions.ts";

// setTimeout fires immediately for delays above this (signed 32-bit ms).
// Tokens that live longer are left to the periodic re-check.
const MAX_TIMER_MS = 2 ** 31 - 1;

export interface SessionGuardOptions {
	apiUrl: string;
	revalidateIntervalMs: number;
	logger: Logger;
}

export interface SessionGuard {
	// revalidate runs one re-check now (the interval calls it too).
	revalidate(): Promise<void>;
	stop(): void;
}

// syncProjectRooms places the socket into exactly the namespace rooms that
// perms allow for projectId and takes it out of the others. perms === null
// (not a member) leaves every room of the project. Returns the namespaces the
// socket is in afterwards.
export function syncProjectRooms(
	socket: Socket,
	projectId: string,
	perms: Record<string, boolean> | null,
): string[] {
	const joined: string[] = [];
	for (const [ns, requiredPerm] of Object.entries(NAMESPACE_PERMISSIONS)) {
		const room = projectRoomName(
			socket.data.tenant,
			projectId,
			ns as EventNamespace,
		);
		if (perms && hasProjectPermission(perms, requiredPerm)) {
			socket.join(room);
			joined.push(ns);
		} else {
			socket.leave(room);
		}
	}
	if (joined.length > 0) socket.data.projects.add(projectId);
	else socket.data.projects.delete(projectId);
	return joined;
}

// pruneProjectRooms is the re-check's half of syncProjectRooms: it only ever
// removes. Re-joining is the client's business (it emits "join"), so a check
// that raced with a "leave" can never put the socket back.
function pruneProjectRooms(
	socket: Socket,
	projectId: string,
	perms: Record<string, boolean> | null,
): string[] {
	const removed: string[] = [];
	let remaining = 0;
	for (const [ns, requiredPerm] of Object.entries(NAMESPACE_PERMISSIONS)) {
		const room = projectRoomName(
			socket.data.tenant,
			projectId,
			ns as EventNamespace,
		);
		if (!socket.rooms.has(room)) continue;
		if (perms && hasProjectPermission(perms, requiredPerm)) {
			remaining++;
		} else {
			socket.leave(room);
			removed.push(ns);
		}
	}
	if (remaining === 0) socket.data.projects.delete(projectId);
	return removed;
}

function isStatus(err: unknown, ...statuses: number[]): err is ApiStatusError {
	return err instanceof ApiStatusError && statuses.includes(err.status);
}

export function startSessionGuard(
	socket: Socket,
	opts: SessionGuardOptions,
): SessionGuard {
	const { logger } = opts;
	const { userId, tenant } = socket.data;
	let stopped = false;
	let running = false;
	let expiryTimer: ReturnType<typeof setTimeout> | undefined;

	function stop(): void {
		stopped = true;
		if (expiryTimer !== undefined) clearTimeout(expiryTimer);
		clearInterval(interval);
	}

	function kick(reason: string): void {
		if (stopped) return;
		logger.info(
			{ tenant, userId, socketId: socket.id, reason },
			"disconnecting socket: session no longer valid",
		);
		stop();
		socket.disconnect(true);
	}

	async function revalidate(): Promise<void> {
		if (stopped || running) return;
		running = true;
		try {
			try {
				const now = await verifyTokenWithAPI(opts.apiUrl, socket.data.rawToken);
				if (now.userId !== userId || now.tenant !== tenant) {
					kick("token now belongs to another user or tenant");
					return;
				}
			} catch (err) {
				if (isStatus(err, 401, 403, 404)) {
					kick(`token rejected: HTTP ${err.status}`);
					return;
				}
				logger.warn(
					{ tenant, userId, socketId: socket.id, err },
					"session re-check failed; keeping socket until the next check",
				);
				return;
			}

			for (const projectId of [...socket.data.projects]) {
				if (stopped) return;
				let perms: Record<string, boolean> | null;
				try {
					perms = await fetchProjectPermissions(
						opts.apiUrl,
						socket.data.rawToken,
						projectId,
					);
				} catch (err) {
					if (isStatus(err, 401)) {
						kick("token rejected: HTTP 401");
						return;
					}
					if (isStatus(err, 403)) {
						perms = null;
					} else {
						logger.warn(
							{ tenant, userId, projectId, err },
							"project re-check failed; keeping rooms until the next check",
						);
						continue;
					}
				}
				if (stopped) return;
				// The client may have left while the API call was in flight.
				if (!socket.data.projects.has(projectId)) continue;
				const removed = pruneProjectRooms(socket, projectId, perms);
				if (removed.length > 0) {
					logger.info(
						{ tenant, userId, projectId, removed },
						"removed socket from project rooms: permission revoked",
					);
				}
			}
		} finally {
			running = false;
		}
	}

	const interval = setInterval(() => {
		void revalidate();
	}, opts.revalidateIntervalMs);

	const expiresAt = socket.data.expiresAt;
	if (expiresAt !== null) {
		const delay = expiresAt - Date.now();
		if (delay <= MAX_TIMER_MS) {
			expiryTimer = setTimeout(() => kick("token expired"), Math.max(0, delay));
		}
	}

	return { revalidate, stop };
}
