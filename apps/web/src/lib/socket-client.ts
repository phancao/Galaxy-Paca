// Singleton Socket.IO client.
//
// A single socket connection is shared across the whole app.  Consumers call
// `connectSocket()` once (authenticated layout) and `disconnectSocket()` on
// logout.  Project pages call `joinProject` / `leaveProject` to subscribe to
// namespace-scoped rooms.
//
// The realtime service scopes rooms per project:
//   project:<projectId>:tasks  — task.* events
//
// The server places each socket into only the rooms it has permission for, so
// clients always emit join/leave for both namespaces and let the server decide.

import { io, type Socket } from "socket.io-client";
import { apiClient } from "./api-client";

const REALTIME_URL = window.location.origin;

const SOCKET_PATH = "/ws/socket.io";

// The server cuts a socket when its access token expires or is rejected
// (SCR-VTX-627), and refuses a handshake with an expired cookie. Socket.IO
// does not retry either on its own. We re-authenticate with one ordinary API
// call — the api-client interceptor refreshes the access cookie on 401,
// sharing any refresh already in flight — and reconnect with the new cookie.
// If the session is really over the call fails with 401/403 and we stop.
const REAUTH_BASE_DELAY_MS = 1_000;
const REAUTH_MAX_DELAY_MS = 60_000;

let socket: Socket | null = null;
let reauthTimer: ReturnType<typeof setTimeout> | null = null;
let reauthAttempt = 0;

function scheduleReauth(s: Socket): void {
	if (reauthTimer !== null || socket !== s) return;
	const delay = Math.min(
		REAUTH_BASE_DELAY_MS * 2 ** reauthAttempt,
		REAUTH_MAX_DELAY_MS,
	);
	reauthAttempt++;
	reauthTimer = setTimeout(() => {
		reauthTimer = null;
		void reauth(s);
	}, delay);
}

async function reauth(s: Socket): Promise<void> {
	if (socket !== s || s.connected) return;
	try {
		await apiClient.instance.get("/users/me/global-permissions");
	} catch (err) {
		const status = (err as { response?: { status?: number } }).response
			?.status;
		// 401/403: refresh failed or the account is blocked — the app's own
		// error handling takes over. Anything else is transient: try again.
		if (status !== 401 && status !== 403) scheduleReauth(s);
		return;
	}
	if (socket === s && !s.connected) s.connect();
}

function cancelReauth(): void {
	if (reauthTimer !== null) clearTimeout(reauthTimer);
	reauthTimer = null;
	reauthAttempt = 0;
}

/** Connect (or return the existing) socket.  Safe to call multiple times. */
export function connectSocket(): Socket {
	if (socket?.connected) return socket;

	if (socket) {
		socket.connect();
		return socket;
	}

	socket = io(REALTIME_URL, {
		path: SOCKET_PATH,
		// Cookies are sent automatically by the browser (HttpOnly access_token).
		withCredentials: true,
		// Prefer WebSocket; fall back to polling only when necessary.
		transports: ["websocket", "polling"],
		autoConnect: true,
	});

	const s = socket;
	s.on("connect", () => {
		reauthAttempt = 0;
	});
	s.on("disconnect", (reason) => {
		if (reason === "io server disconnect") scheduleReauth(s);
	});
	s.on("connect_error", () => {
		// active === false: the server refused the handshake (bad or expired
		// token) and Socket.IO will not retry by itself.
		if (!s.active) scheduleReauth(s);
	});

	return socket;
}

/** Disconnect and destroy the socket.  Call on logout. */
export function disconnectSocket(): void {
	cancelReauth();
	if (socket) {
		socket.disconnect();
		socket = null;
	}
}

/** Returns the current socket instance, or null if not connected. */
export function getSocket(): Socket | null {
	return socket;
}

/** Ask the server to place this socket into the project's namespace rooms. */
export function joinProject(projectId: string): void {
	socket?.emit("join", { projectId });
}

/** Remove this socket from the project's namespace rooms. */
export function leaveProject(projectId: string): void {
	socket?.emit("leave", { projectId });
}

// ── Typed event payloads ─────────────────────────────────────────────────────

export interface RealtimeEvent {
	type: string;
	payload: Record<string, unknown>;
}
