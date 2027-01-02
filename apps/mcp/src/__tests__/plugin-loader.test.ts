import { createHash } from "node:crypto";
import { afterEach, describe, expect, it, vi } from "vitest";
import { loadPlugins } from "../plugin-loader.js";
import type { PacaConfig } from "../types/index.js";

const source = `export default {
	tools: [{ name: "one_tool", inputSchema: { type: "object" } }],
	handleToolCall: async () => ({ content: [] }),
};`;
const sha256 = createHash("sha256").update(source).digest("hex");

/** Serves one plugin whose list entry has `listed` and whose module is `served`. */
async function toolsOf(listed: object, served = source) {
	vi.spyOn(console, "error").mockImplementation(() => {});
	const fetched = vi.fn(async (input: URL | string) =>
		String(input).endsWith("/api/v1/plugins")
			? Response.json({
					success: true,
					data: {
						plugins: [
							{
								id: "1",
								name: "com.paca.one",
								version: "1.0.0",
								enabled: true,
								manifest: {
									mcp: { remoteEntryUrl: "/plugins-mcp/com.paca.one/mcp.js" },
								},
								...listed,
							},
						],
					},
				})
			: new Response(served),
	);
	vi.stubGlobal("fetch", fetched);
	const registry = await loadPlugins({
		baseURL: "http://localhost:8080",
		apiKey: "key",
	} as PacaConfig);
	return registry.getAllTools().map((tool) => tool.name);
}

describe("loadPlugins", () => {
	afterEach(() => {
		vi.unstubAllGlobals();
		vi.restoreAllMocks();
	});

	it("loads the module that was installed", async () => {
		expect(await toolsOf({ mcp_sha256: sha256 })).toEqual(["one_tool"]);
	});

	it("does not load a module that differs by one byte", async () => {
		expect(await toolsOf({ mcp_sha256: sha256 }, `${source} `)).toEqual([]);
	});

	it("does not load a module the API gives no hash for", async () => {
		expect(await toolsOf({})).toEqual([]);
	});

	it("does not load a plugin that is off", async () => {
		expect(await toolsOf({ mcp_sha256: sha256, enabled: false })).toEqual([]);
	});
});
