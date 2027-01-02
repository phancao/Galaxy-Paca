import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { fireEvent, render, screen } from "@testing-library/react";
import { AxiosError, type AxiosResponse } from "axios";
import { beforeEach, describe, expect, it, vi } from "vitest";

const installMarketplacePlugin = vi.fn();

vi.mock("react-i18next", () => ({
	useTranslation: () => ({ t: (key: string) => key }),
}));
vi.mock("@/lib/plugin-api", () => ({
	installMarketplacePlugin: () => installMarketplacePlugin(),
	uninstallPlugin: vi.fn(),
	upgradePlugin: vi.fn(),
	pluginsQueryOptions: { queryKey: ["plugins"], queryFn: async () => [] },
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

function refusal(code: string) {
	return new AxiosError("refused", undefined, undefined, undefined, {
		status: 403,
		data: { success: false, error_code: code, error: "refused" },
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

	it("shows no message before anything failed", async () => {
		installMarketplacePlugin.mockResolvedValue({});
		await install();
		expect(screen.queryByRole("alert")).toBeNull();
	});
});
