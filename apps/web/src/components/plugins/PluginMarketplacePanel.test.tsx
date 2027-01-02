import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { AxiosError, type AxiosResponse } from "axios";
import { beforeEach, describe, expect, it, vi } from "vitest";

const installMarketplacePlugin = vi.fn();
const listInstalled = vi.fn();

vi.mock("react-i18next", () => ({
	useTranslation: () => ({ t: (key: string) => key }),
}));
vi.mock("@/lib/plugin-api", () => ({
	installMarketplacePlugin: (payload: unknown) =>
		installMarketplacePlugin(payload),
	uninstallPlugin: vi.fn(),
	upgradePlugin: vi.fn(),
	pluginsQueryOptions: {
		queryKey: ["plugins"],
		queryFn: () => listInstalled(),
	},
	marketplacePluginsQueryOptions: {
		queryKey: ["plugins", "marketplace"],
		queryFn: async () => [
			{
				name: "com.paca.one",
				display_name: "One",
				description: "",
				version: "1.0.0",
				artifacts: {},
			},
		],
	},
}));

import { PluginMarketplacePanel } from "./PluginMarketplacePanel";

function refusal(code: string, details?: unknown) {
	return new AxiosError("refused", undefined, undefined, undefined, {
		status: 403,
		data: { success: false, error_code: code, error: "refused", details },
	} as AxiosResponse);
}

async function install() {
	render(
		<QueryClientProvider client={new QueryClient()}>
			<PluginMarketplacePanel />
		</QueryClientProvider>,
	);
	fireEvent.click(
		await screen.findByRole("button", { name: /marketplace\.card\.install/ }),
	);
}

describe("PluginMarketplacePanel", () => {
	beforeEach(() => {
		installMarketplacePlugin.mockReset();
		listInstalled.mockReset().mockResolvedValue([]);
	});

	it("says that the platform manages plugins when it refuses an install", async () => {
		installMarketplacePlugin.mockRejectedValue(
			refusal("PLUGIN_MANAGED_BY_PLATFORM"),
		);
		await install();
		expect((await screen.findByRole("alert")).textContent).toBe(
			"marketplace.managedByPlatform",
		);
	});

	it("says that an install failed for another reason", async () => {
		installMarketplacePlugin.mockRejectedValue(refusal("INTERNAL_ERROR"));
		await install();
		expect((await screen.findByRole("alert")).textContent).toBe(
			"marketplace.actionFailed",
		);
	});

	it("shows the hosts to approve and installs once they are", async () => {
		installMarketplacePlugin
			.mockRejectedValueOnce(
				refusal("PLUGIN_OUTBOUND_NOT_APPROVED", {
					outbound_domains: ["api.example.test", "*"],
				}),
			)
			.mockResolvedValue({});
		await install();
		const question = await screen.findByRole("alert");
		expect(question.textContent).toContain("api.example.test");
		expect(question.textContent).toContain("marketplace.anyDomain");
		expect(installMarketplacePlugin).toHaveBeenCalledTimes(1);

		fireEvent.click(
			screen.getByRole("button", { name: "marketplace.approveDomains" }),
		);
		await waitFor(() => expect(screen.queryByRole("alert")).toBeNull());
		expect(installMarketplacePlugin).toHaveBeenLastCalledWith({
			name: "com.paca.one",
			enabled: true,
			approved_outbound_domains: ["api.example.test", "*"],
		});
	});

	it("tells the administrator which plugin is off and why", async () => {
		listInstalled.mockResolvedValue([
			{ id: "1", name: "com.paca.two", enabled: false, load_error: "two: why" },
			{ id: "2", name: "com.paca.three", enabled: false },
		]);
		installMarketplacePlugin.mockResolvedValue({});
		await install();
		const message = await screen.findByRole("alert");
		expect(message.textContent).toBe("marketplace.notLoadedtwo: why");
	});

	it("shows no message before anything failed", async () => {
		installMarketplacePlugin.mockResolvedValue({});
		await install();
		expect(screen.queryByRole("alert")).toBeNull();
	});
});
