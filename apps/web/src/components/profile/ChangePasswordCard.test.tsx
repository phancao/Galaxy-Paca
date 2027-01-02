import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, describe, expect, it, vi } from "vitest";

const mocks = vi.hoisted(() => ({
	navigate: vi.fn(),
	changeMyPassword: vi.fn(),
}));

vi.mock("@tanstack/react-router", () => ({
	useRouter: () => ({ navigate: mocks.navigate }),
}));
vi.mock("@/lib/auth-api", () => ({
	changeMyPassword: mocks.changeMyPassword,
}));

import { ChangePasswordCard } from "./ChangePasswordCard";

async function submit() {
	const queryClient = new QueryClient();
	queryClient.setQueryData(["auth", "me"], { username: "alice" });
	render(
		<QueryClientProvider client={queryClient}>
			<ChangePasswordCard mustChange={false} />
		</QueryClientProvider>,
	);
	const user = userEvent.setup();
	await user.type(screen.getByLabelText(/current password/i), "password-1");
	await user.type(screen.getByLabelText(/^new password$/i), "password-2");
	await user.type(screen.getByLabelText(/confirm/i), "password-2");
	await user.click(screen.getByRole("button"));
	return queryClient;
}

describe("ChangePasswordCard", () => {
	beforeEach(() => vi.clearAllMocks());

	it("goes to the sign-in page once the password is changed", async () => {
		mocks.changeMyPassword.mockResolvedValue(undefined);
		const queryClient = await submit();
		await waitFor(() =>
			expect(mocks.navigate).toHaveBeenCalledWith({ to: "/" }),
		);
		// A remembered user would send the sign-in page back to the app.
		expect(queryClient.getQueryData(["auth", "me"])).toBeUndefined();
	});

	it("stays when the change is refused", async () => {
		mocks.changeMyPassword.mockRejectedValue(new Error("refused"));
		const queryClient = await submit();
		expect(await screen.findByText("refused")).toBeTruthy();
		expect(mocks.navigate).not.toHaveBeenCalled();
		expect(queryClient.getQueryData(["auth", "me"])).toBeDefined();
	});
});
