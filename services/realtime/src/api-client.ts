// API client used by the realtime service to delegate authentication and
// permission lookups to services/api.
//
// The realtime service never verifies JWTs locally — the API is the single
// source of truth. If the API rejects the token (expired, revoked, malformed)
// the socket connection is refused or the operation is rejected.

import { decodeUnverified } from "./auth.ts";

export interface AuthResult {
	userId: string;
	username: string;
	role: string;
	// tenant is the tenant the API authenticated the caller in. Empty only in
	// a deployment without SSO, whose single tenant has no name.
	tenant: string;
	globalPermissions: string[];
	// expiresAt is the token's exp claim in epoch milliseconds, or null when
	// the token carries none. The socket is cut when it passes.
	expiresAt: number | null;
}

// ApiStatusError carries the HTTP status of a rejected API call so callers
// can tell "the API said no" (401/403/404) apart from "the API is unreachable".
export class ApiStatusError extends Error {
	readonly status: number;
	constructor(status: number, message: string) {
		super(message);
		this.name = "ApiStatusError";
		this.status = status;
	}
}

// All API responses are wrapped in a standard success envelope:
// { success: true, data: <T> }
interface ApiEnvelope<T> {
	success: boolean;
	data: T;
}

interface GlobalPermissionsData {
	permissions: string[];
	user_id: string;
	username: string;
	role: string;
	tenant: string;
}

interface ProjectPermissionsData {
	permissions: Record<string, boolean>;
}

// verifyTokenWithAPI calls GET /api/v1/users/me/global-permissions using the
// supplied access token. A successful 200 response proves the token is valid,
// and its body says WHO the API authenticated, in WHICH tenant, with which
// global permissions. The user and the tenant come from that one answer and
// never from the token: only the API knows which claims it went by (SPA-18220).
export async function verifyTokenWithAPI(
	apiUrl: string,
	token: string,
): Promise<AuthResult> {
	const res = await fetch(`${apiUrl}/api/v1/users/me/global-permissions`, {
		headers: { Authorization: `Bearer ${token}` },
		signal: AbortSignal.timeout(8_000),
	});

	if (!res.ok) {
		throw new ApiStatusError(
			res.status,
			`API auth rejected token: HTTP ${res.status}`,
		);
	}

	const { data } = (await res.json()) as ApiEnvelope<
		Partial<GlobalPermissionsData>
	>;
	if (!data?.user_id || typeof data.tenant !== "string") {
		// An API older than this service. Guessing from the token instead is
		// exactly what must not happen, so the socket waits for the new one.
		throw new Error("API answer does not name the caller and the tenant");
	}

	// exp is the one thing still read from the token: seconds since the epoch
	// (RFC 7519), and it can only end the socket sooner. Anything else counts
	// as absent; the periodic re-check catches the token once the API starts
	// rejecting it.
	const exp = decodeUnverified(token)?.exp;

	return {
		userId: data.user_id,
		username: data.username ?? "",
		role: data.role ?? "",
		tenant: data.tenant,
		globalPermissions: Array.isArray(data.permissions) ? data.permissions : [],
		expiresAt:
			typeof exp === "number" && Number.isFinite(exp) ? exp * 1000 : null,
	};
}

// fetchProjectPermissions calls GET /api/v1/projects/:projectId/members/me/permissions
// to retrieve the authenticated user's effective permission map for a project.
// Returns null when the user is not a member of that project (API returns 404).
export async function fetchProjectPermissions(
	apiUrl: string,
	token: string,
	projectId: string,
): Promise<Record<string, boolean> | null> {
	const res = await fetch(
		`${apiUrl}/api/v1/projects/${encodeURIComponent(projectId)}/members/me/permissions`,
		{
			headers: { Authorization: `Bearer ${token}` },
			signal: AbortSignal.timeout(8_000),
		},
	);

	if (res.status === 404) return null; // not a project member
	if (!res.ok) {
		throw new ApiStatusError(
			res.status,
			`API project permissions failed: HTTP ${res.status}`,
		);
	}

	const envelope = (await res.json()) as ApiEnvelope<ProjectPermissionsData>;
	return envelope.data?.permissions ?? {};
}
