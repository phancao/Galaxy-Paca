// End-to-end tests for SCR-VTX-627: a real Socket.IO server (createSocketServer)
// and a real socket.io-client, against a fake services/api whose answers the
// test changes mid-connection — token revoked, member removed, permission
// narrowed, API down.

import { afterEach, describe, expect, test } from "bun:test";
import type { AddressInfo } from "node:net";
import type Redis from "ioredis";
import pino from "pino";
import { io as connectClient, type Socket } from "socket.io-client";
import type { Config } from "./config.ts";
import { parseRevalidateInterval } from "./config.ts";
import { projectRoomName } from "./permissions.ts";
import { createSocketServer, type SocketServer } from "./server.ts";

const PROJECT = "11111111-1111-4111-8111-111111111111";

// ── Fake services/api ────────────────────────────────────────────────────────

type ProjectAnswer = { status: number; perms?: Record<string, boolean> };

interface FakeApi {
	url: string;
	// HTTP status /users/me/global-permissions answers for a token.
	tokenStatus: Map<string, number>;
	// Answer of /projects/:id/members/me/permissions, keyed "token|projectId".
	project: Map<string, ProjectAnswer>;
	stop(): void;
}

function startFakeApi(): FakeApi {
	const tokenStatus = new Map<string, number>();
	const project = new Map<string, ProjectAnswer>();
	const json = (status: number, data: unknown) =>
		new Response(JSON.stringify({ success: status < 300, data }), {
			status,
			headers: { "Content-Type": "application/json" },
		});
	const server = Bun.serve({
		port: 0,
		fetch(req) {
			const token = (req.headers.get("authorization") ?? "").replace(
				/^Bearer /,
				"",
			);
			const path = new URL(req.url).pathname;
			if (path === "/api/v1/users/me/global-permissions") {
				const status = tokenStatus.get(token) ?? 401;
				return json(status, { permissions: [] });
			}
			const m = path.match(
				/^\/api\/v1\/projects\/([^/]+)\/members\/me\/permissions$/,
			);
			if (m) {
				const answer = project.get(`${token}|${m[1]}`) ?? { status: 404 };
				return json(answer.status, { permissions: answer.perms ?? {} });
			}
			return json(404, null);
		},
	});
	return {
		url: `http://127.0.0.1:${server.port}`,
		tokenStatus,
		project,
		stop: () => server.stop(true),
	};
}

// ── Helpers ──────────────────────────────────────────────────────────────────

function b64url(obj: unknown): string {
	return Buffer.from(JSON.stringify(obj)).toString("base64url");
}

let tokenSeq = 0;
// makeToken returns an unsigned JWT-shaped string. The realtime service never
// checks the signature (the API does), so the fake API decides validity.
function makeToken(tenant: string, expInSeconds?: number): string {
	tokenSeq++;
	const payload: Record<string, unknown> = {
		sub: `user-${tokenSeq}`,
		username: `user${tokenSeq}`,
		role: "member",
		tenant,
		jti: `t${tokenSeq}`,
	};
	if (expInSeconds !== undefined) {
		payload.exp = Math.floor(Date.now() / 1000) + expInSeconds;
	}
	return `${b64url({ alg: "HS256", typ: "JWT" })}.${b64url(payload)}.sig`;
}

// In-memory stand-in for the Valkey session client (set/get/del only).
function fakeRedis(): Redis {
	const store = new Map<string, string>();
	return {
		set: async (k: string, v: string) => {
			store.set(k, v);
			return "OK";
		},
		get: async (k: string) => store.get(k) ?? null,
		del: async (...keys: string[]) => {
			for (const k of keys) store.delete(k);
			return keys.length;
		},
		mget: async (...keys: string[]) => keys.map((k) => store.get(k) ?? null),
	} as unknown as Redis;
}

const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));

async function waitFor(
	cond: () => boolean,
	timeoutMs: number,
	what: string,
): Promise<void> {
	const deadline = Date.now() + timeoutMs;
	while (!cond()) {
		if (Date.now() > deadline) throw new Error(`timed out waiting for ${what}`);
		await sleep(10);
	}
}

interface Harness {
	api: FakeApi;
	server: SocketServer;
	port: number;
	clients: Socket[];
}

let harness: Harness | null = null;

async function start(revalidateIntervalMs: number): Promise<Harness> {
	const api = startFakeApi();
	const config: Config = {
		port: 0,
		apiUrl: api.url,
		valkey: { url: "redis://unused", tenants: [] },
		cors: { origins: [] },
		logLevel: "silent",
		revalidateIntervalMs,
	};
	const server = createSocketServer(
		config,
		fakeRedis(),
		pino({ level: "silent" }),
	);
	await new Promise<void>((r) => server.httpServer.listen(0, r));
	const port = (server.httpServer.address() as AddressInfo).port;
	harness = { api, server, port, clients: [] };
	return harness;
}

afterEach(async () => {
	if (!harness) return;
	for (const c of harness.clients) c.disconnect();
	harness.server.io.disconnectSockets(true);
	harness.server.io.close();
	harness.server.httpServer.closeAllConnections();
	harness.api.stop();
	harness = null;
});

// connect opens a client and resolves once the server accepted it.
async function connect(
	h: Harness,
	token: string,
	opts: { reconnection?: boolean } = {},
): Promise<{ client: Socket; events: unknown[]; disconnects: string[] }> {
	const client = connectClient(`http://127.0.0.1:${h.port}`, {
		auth: { token },
		transports: ["websocket"],
		reconnection: opts.reconnection ?? false,
		reconnectionDelay: 50,
		reconnectionDelayMax: 50,
		forceNew: true,
	});
	h.clients.push(client);
	const events: unknown[] = [];
	const disconnects: string[] = [];
	client.on("event", (e) => events.push(e));
	client.on("disconnect", (reason) => disconnects.push(reason));
	await new Promise<void>((resolve, reject) => {
		client.once("connect", () => resolve());
		client.once("connect_error", (err) => reject(err));
	});
	return { client, events, disconnects };
}

// serverSocketOf finds the server-side socket of a client.
function serverSocketOf(h: Harness, client: Socket) {
	const id = client.id;
	if (!id) throw new Error("client has no id");
	const s = h.server.io.of("/").sockets.get(id);
	if (!s) throw new Error("server socket not found");
	return s;
}

async function join(h: Harness, client: Socket, room: string): Promise<void> {
	client.emit("join", { projectId: PROJECT });
	await waitFor(
		() => serverSocketOf(h, client).rooms.has(room),
		2000,
		`join of ${room}`,
	);
}

// emitAndCollect sends one event to a room and gives it time to arrive.
async function emitAndCollect(h: Harness, room: string, tag: string) {
	h.server.io
		.to(room)
		.emit("event", { type: "task.updated", payload: { tag } });
	await sleep(150);
}

function tags(events: unknown[]): string[] {
	return events.map(
		(e) => (e as { payload: { tag: string } }).payload.tag as string,
	);
}

const tasksRoom = (tenant: string) => projectRoomName(tenant, PROJECT, "tasks");
const workflowsRoom = (tenant: string) =>
	projectRoomName(tenant, PROJECT, "workflows");

// ── Tests ────────────────────────────────────────────────────────────────────

describe("realtime session lifetime (SCR-VTX-627)", () => {
	test("a tenant-A token never receives tenant B's project events", async () => {
		const h = await start(60_000);
		const token = makeToken("a", 600);
		h.api.tokenStatus.set(token, 200);
		h.api.project.set(`${token}|${PROJECT}`, {
			status: 200,
			perms: { "tasks.read": true },
		});
		const { client, events } = await connect(h, token);
		await join(h, client, tasksRoom("a"));

		await emitAndCollect(h, tasksRoom("b"), "tenant-b");
		await emitAndCollect(h, tasksRoom("a"), "tenant-a");

		expect(tags(events)).toEqual(["tenant-a"]);
		expect(serverSocketOf(h, client).rooms.has(tasksRoom("b"))).toBe(false);
	});

	test("the socket is disconnected when its token expires", async () => {
		// Long re-check interval: only the expiry timer can cut this socket.
		const h = await start(60_000);
		const token = makeToken("a", 2);
		h.api.tokenStatus.set(token, 200);
		const { client, disconnects } = await connect(h, token);
		expect(client.connected).toBe(true);

		await waitFor(() => disconnects.length > 0, 4000, "expiry disconnect");
		expect(disconnects).toEqual(["io server disconnect"]);
	});

	test("a token that is already expired is refused at the handshake", async () => {
		const h = await start(60_000);
		const token = makeToken("a", -5);
		h.api.tokenStatus.set(token, 200); // even if the API still accepts it
		await expect(connect(h, token)).rejects.toThrow("invalid or expired token");
	});

	test("a revoked token is disconnected at the next re-check", async () => {
		const h = await start(100);
		const token = makeToken("a", 600);
		h.api.tokenStatus.set(token, 200);
		const { disconnects } = await connect(h, token);

		h.api.tokenStatus.set(token, 401);
		await waitFor(() => disconnects.length > 0, 2000, "revocation disconnect");
		expect(disconnects).toEqual(["io server disconnect"]);
	});

	test("a member removed from the project stops receiving its events", async () => {
		const h = await start(100);
		const token = makeToken("a", 600);
		h.api.tokenStatus.set(token, 200);
		h.api.project.set(`${token}|${PROJECT}`, {
			status: 200,
			perms: { "tasks.read": true, "workflows.read": true },
		});
		const { client, events } = await connect(h, token);
		await join(h, client, tasksRoom("a"));
		await emitAndCollect(h, tasksRoom("a"), "before");

		h.api.project.set(`${token}|${PROJECT}`, { status: 404 });
		const sock = serverSocketOf(h, client);
		await waitFor(
			() => !sock.rooms.has(tasksRoom("a")),
			2000,
			"removal from tasks room",
		);
		await emitAndCollect(h, tasksRoom("a"), "after");

		expect(tags(events)).toEqual(["before"]);
		expect(sock.rooms.has(workflowsRoom("a"))).toBe(false);
		expect(sock.data.projects.has(PROJECT)).toBe(false);
		// Losing a project is not losing the session.
		expect(client.connected).toBe(true);
	});

	test("a 403 on the project also removes the socket from its rooms", async () => {
		const h = await start(100);
		const token = makeToken("a", 600);
		h.api.tokenStatus.set(token, 200);
		h.api.project.set(`${token}|${PROJECT}`, {
			status: 200,
			perms: { "tasks.read": true },
		});
		const { client } = await connect(h, token);
		await join(h, client, tasksRoom("a"));

		h.api.project.set(`${token}|${PROJECT}`, { status: 403 });
		const sock = serverSocketOf(h, client);
		await waitFor(() => !sock.rooms.has(tasksRoom("a")), 2000, "403 removal");
	});

	test("losing one namespace permission leaves only that room", async () => {
		const h = await start(100);
		const token = makeToken("a", 600);
		h.api.tokenStatus.set(token, 200);
		h.api.project.set(`${token}|${PROJECT}`, {
			status: 200,
			perms: { "tasks.read": true, "workflows.read": true },
		});
		const { client } = await connect(h, token);
		await join(h, client, workflowsRoom("a"));
		const sock = serverSocketOf(h, client);
		expect(sock.rooms.has(tasksRoom("a"))).toBe(true);

		h.api.project.set(`${token}|${PROJECT}`, {
			status: 200,
			perms: { "tasks.read": true },
		});
		await waitFor(
			() => !sock.rooms.has(workflowsRoom("a")),
			2000,
			"removal from workflows room",
		);
		expect(sock.rooms.has(tasksRoom("a"))).toBe(true);
		expect(sock.data.projects.has(PROJECT)).toBe(true);
	});

	test("re-emitting join after removal drops the rooms still held", async () => {
		// No periodic re-check in this window — the join itself must prune.
		const h = await start(60_000);
		const token = makeToken("a", 600);
		h.api.tokenStatus.set(token, 200);
		h.api.project.set(`${token}|${PROJECT}`, {
			status: 200,
			perms: { "tasks.read": true },
		});
		const { client } = await connect(h, token);
		await join(h, client, tasksRoom("a"));
		const sock = serverSocketOf(h, client);

		h.api.project.set(`${token}|${PROJECT}`, { status: 404 });
		client.emit("join", { projectId: PROJECT });
		await waitFor(
			() => !sock.rooms.has(tasksRoom("a")),
			2000,
			"join-time removal",
		);
	});

	test("an unreachable API keeps the socket and its rooms", async () => {
		const h = await start(100);
		const token = makeToken("a", 600);
		h.api.tokenStatus.set(token, 200);
		h.api.project.set(`${token}|${PROJECT}`, {
			status: 200,
			perms: { "tasks.read": true },
		});
		const { client, disconnects } = await connect(h, token);
		await join(h, client, tasksRoom("a"));

		h.api.tokenStatus.set(token, 503);
		h.api.project.set(`${token}|${PROJECT}`, { status: 503 });
		await sleep(450);

		expect(disconnects).toEqual([]);
		expect(serverSocketOf(h, client).rooms.has(tasksRoom("a"))).toBe(true);
	});

	test("a reconnect neither restores project rooms nor replays missed events", async () => {
		const h = await start(60_000);
		const token = makeToken("a", 600);
		h.api.tokenStatus.set(token, 200);
		h.api.project.set(`${token}|${PROJECT}`, {
			status: 200,
			perms: { "tasks.read": true },
		});
		const { client, events } = await connect(h, token, { reconnection: true });
		await join(h, client, tasksRoom("a"));
		// One delivered event gives the client an offset — what a client sends
		// to ask for recovery of everything after it.
		await emitAndCollect(h, tasksRoom("a"), "before");
		const firstId = client.id;

		// Removed from the project, then the network drops.
		h.api.project.set(`${token}|${PROJECT}`, { status: 404 });
		client.io.engine.close();
		await waitFor(() => !client.connected, 2000, "client drop");
		await waitFor(
			() => h.server.io.of("/").sockets.size === 0,
			2000,
			"server-side drop",
		);
		await emitAndCollect(h, tasksRoom("a"), "while-away");

		await waitFor(() => client.connected, 3000, "reconnect");
		await sleep(150);

		expect(client.recovered).toBeFalsy();
		expect(client.id).not.toBe(firstId);
		expect(tags(events)).toEqual(["before"]);
		expect(serverSocketOf(h, client).rooms.has(tasksRoom("a"))).toBe(false);
	});
});

describe("parseRevalidateInterval", () => {
	test("defaults to 60 s", () => {
		expect(parseRevalidateInterval(undefined)).toBe(60_000);
		expect(parseRevalidateInterval("")).toBe(60_000);
	});
	test("clamps to a 5 s floor", () => {
		expect(parseRevalidateInterval("100")).toBe(5_000);
		expect(parseRevalidateInterval("30000")).toBe(30_000);
	});
	test("rejects garbage instead of silently disabling the check", () => {
		expect(() => parseRevalidateInterval("0")).toThrow();
		expect(() => parseRevalidateInterval("-1")).toThrow();
		expect(() => parseRevalidateInterval("soon")).toThrow();
	});
});
