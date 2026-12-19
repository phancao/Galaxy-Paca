// SCR-PACA-001 (SPA-14325, Bugbase 5221e2c3): the Socket.IO stack answers the
// engine.io handshake, polling and websocket upgrade BEFORE the io.use auth
// middleware runs, so a DoS in these packages needs no token. This test pins
// the versions that close the published advisories; it reads what is really
// installed (what the image ships), not what package.json asks for.

import { describe, expect, test } from "bun:test";
import { readFileSync } from "node:fs";
import { createRequire } from "node:module";
import { dirname, join } from "node:path";

// Lowest version that carries every fix. Raise a floor when a new advisory
// lands; never lower one.
const FLOORS: {
	pkg: string;
	from: string;
	floor: string;
	advisories: string;
}[] = [
	{
		pkg: "engine.io",
		from: "socket.io",
		floor: "6.6.13",
		advisories:
			"GHSA-gr94-w7qr-f4j3, GHSA-r635-g3xr-vw7x (6.6.7), GHSA-2gc4-cqfq-p2gv (6.6.10), GHSA-v775-f652-7rv6 (6.6.12), GHSA-c8pq-854x-25q2 (6.6.13)",
	},
	{
		pkg: "socket.io-parser",
		from: "socket.io",
		floor: "4.2.7",
		advisories: "GHSA-2m8v-j782-fhvr",
	},
	{
		pkg: "ws",
		from: "engine.io",
		floor: "8.23.0",
		advisories:
			"GHSA-58qx-3vcg-4xpx (8.20.1), GHSA-96hv-2xvq-fx4p (8.21.0), GHSA-37g9-w4hg-h9qr (8.23.0)",
	},
	{
		pkg: "ws",
		from: "socket.io-adapter",
		floor: "8.23.0",
		advisories: "same ws advisories, adapter copy",
	},
];

// Directory of `pkg` as seen from inside `parentDir` (node resolution, so a
// nested copy such as engine.io/node_modules/ws wins over the top-level one).
function packageDir(pkg: string, parentDir: string): string {
	const req = createRequire(join(parentDir, "package.json"));
	return dirname(req.resolve(`${pkg}/package.json`));
}

function installedVersion(pkg: string, parentDir: string): string {
	const dir = packageDir(pkg, parentDir);
	return JSON.parse(readFileSync(join(dir, "package.json"), "utf8")).version;
}

function parts(v: string): number[] {
	const core = v.split("-", 1)[0] ?? "";
	return core.split(".").map(Number);
}

function compare(a: string, b: string): number {
	const pa = parts(a);
	const pb = parts(b);
	for (let i = 0; i < 3; i++) {
		const d = (pa[i] ?? 0) - (pb[i] ?? 0);
		if (d !== 0) return d;
	}
	return 0;
}

describe("Socket.IO server stack carries the DoS fixes (SCR-PACA-001)", () => {
	const root = join(import.meta.dir, "..");
	const socketIoDir = packageDir("socket.io", root);
	const parents: Record<string, string> = {
		"socket.io": socketIoDir,
		"engine.io": packageDir("engine.io", socketIoDir),
		"socket.io-adapter": packageDir("socket.io-adapter", socketIoDir),
	};

	for (const { pkg, from, floor, advisories } of FLOORS) {
		test(`${from} → ${pkg} >= ${floor} (${advisories})`, () => {
			const parentDir = parents[from];
			if (!parentDir) throw new Error(`no parent package ${from}`);
			const version = installedVersion(pkg, parentDir);
			expect(
				compare(version, floor),
				`${from} resolves ${pkg}@${version}, below ${floor}`,
			).toBeGreaterThanOrEqual(0);
		});
	}

	test("version compare is numeric, not lexical", () => {
		expect(compare("6.6.13", "6.6.7")).toBeGreaterThan(0);
		expect(compare("8.18.3", "8.23.0")).toBeLessThan(0);
		expect(compare("4.2.7", "4.2.7")).toBe(0);
	});
});
