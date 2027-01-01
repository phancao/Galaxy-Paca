import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, describe, expect, it, vi } from "vitest";

const api = vi.hoisted(() => ({ updateUser: vi.fn() }));

vi.mock("@/lib/admin-api", async () => ({
	...(await vi.importActual<typeof import("@/lib/admin-api")>(
		"@/lib/admin-api",
	)),
	updateUser: api.updateUser,
}));

import { globalRolesQueryOptions, type User } from "@/lib/admin-api";
import { authConfigQueryOptions } from "@/lib/auth-api";
import { UserFormDialog } from "./UserFormDialog";

const linkedUser: User = {
	id: "u1",
	username: "alice",
	full_name: "Alice Smith",
	role: "USER",
	must_change_password: false,
	created_at: "2026-01-15T00:00:00.000Z",
	email: "alice@vortex.test",
	oidc_sub: "sub-alice",
};

function renderDialog(identityManaged: boolean | undefined, user?: User) {
	const client = new QueryClient({
		defaultOptions: {
			queries: { staleTime: Number.POSITIVE_INFINITY, retry: false },
		},
	});
	client.setQueryData(globalRolesQueryOptions.queryKey, []);
	client.setQueryData(authConfigQueryOptions.queryKey, {
		oidc_enabled: true,
		oidc_button_label: "",
		local_login_enabled: false,
		dock_enabled: false,
		dock_src: "",
		portal_origin: "",
		identity_managed_by_directory: identityManaged,
	});
	render(
		<QueryClientProvider client={client}>
			<UserFormDialog user={user} open={true} onOpenChange={vi.fn()} />
		</QueryClientProvider>,
	);
}

// SPA-18928: where Vortex owns the two fields they are shown, not edited.
describe("UserFormDialog — identity fields", () => {
	beforeEach(() => {
		vi.clearAllMocks();
		api.updateUser.mockResolvedValue(linkedUser);
	});

	it("shows email and Vortex ID read-only and says where to change them", async () => {
		renderDialog(true, linkedUser);

		const email = screen.getByLabelText("Email");
		const vortexId = screen.getByLabelText("Vortex ID");
		expect(email).toHaveValue("alice@vortex.test");
		expect(vortexId).toHaveValue("sub-alice");
		for (const field of [email, vortexId]) {
			expect(field).toHaveAttribute("readonly");
			expect(field).toHaveAccessibleDescription(/change them in vortex admin/i);
		}

		await userEvent.type(email, "x");
		expect(email).toHaveValue("alice@vortex.test");
	});

	it("never sends the two fields when saving", async () => {
		renderDialog(true, linkedUser);

		await userEvent.click(
			screen.getByRole("button", { name: /save changes/i }),
		);

		await waitFor(() => expect(api.updateUser).toHaveBeenCalledTimes(1));
		expect(api.updateUser).toHaveBeenCalledWith("u1", {
			full_name: "Alice Smith",
			role: "USER",
		});
	});

	it("says so when an account is not linked yet", () => {
		renderDialog(true, {
			...linkedUser,
			email: undefined,
			oidc_sub: undefined,
		});

		expect(screen.getAllByPlaceholderText("Not linked yet")).toHaveLength(2);
	});

	it("explains a refusal from the API", async () => {
		api.updateUser.mockRejectedValue({
			response: {
				data: { error_code: "USER_IDENTITY_MANAGED_BY_DIRECTORY" },
			},
		});
		renderDialog(undefined, linkedUser);

		await userEvent.click(
			screen.getByRole("button", { name: /save changes/i }),
		);

		expect(
			await screen.findByText(/change them in vortex admin/i),
		).toBeInTheDocument();
	});

	it.each([
		false,
		undefined,
	])("keeps the form as it was without Vortex (%s)", (managed) => {
		renderDialog(managed, linkedUser);

		expect(screen.queryByLabelText("Email")).not.toBeInTheDocument();
		expect(screen.queryByLabelText("Vortex ID")).not.toBeInTheDocument();
	});
});
