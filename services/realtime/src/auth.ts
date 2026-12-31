// Auth token extraction helpers.
//
// JWT verification is fully delegated to services/api — the realtime service
// never checks signatures locally.  These helpers only extract the raw token
// string from the Socket.IO handshake so it can be forwarded to the API.

// extractTokenFromCookieHeader pulls the access_token value out of a raw
// Cookie header string (e.g. "access_token=eyJ...; other=val").
// Returns undefined when the cookie is absent.
export function extractTokenFromCookieHeader(
	cookieHeader: string | undefined,
): string | undefined {
	if (!cookieHeader) return undefined;
	const match = cookieHeader.match(/(?:^|;\s*)access_token=([^;]+)/);
	return match?.[1];
}

// decodeUnverified reads a JWT payload without checking who signed it.
// Returns null for anything that is not a readable JWT.
export function decodeUnverified(
	token: string,
): Record<string, unknown> | null {
	const parts = token.split(".");
	if (parts.length !== 3 || !parts[1]) return null;
	try {
		const payload: unknown = JSON.parse(
			Buffer.from(parts[1], "base64url").toString("utf8"),
		);
		return payload && typeof payload === "object"
			? (payload as Record<string, unknown>)
			: null;
	} catch {
		return null;
	}
}

// claimedTenant is the tenant a token says it acts in: act_as_tenant, else
// tenant — the rule services/api applies. Nobody has verified it, so it is
// only good for REFUSING a handshake; the tenant of a socket always comes from
// the API's answer.
export function claimedTenant(token: string): string {
	const payload = decodeUnverified(token);
	for (const key of ["act_as_tenant", "tenant"]) {
		const value = payload?.[key];
		if (typeof value === "string" && value.trim()) {
			return value.trim().toLowerCase();
		}
	}
	return "";
}

// handshakeToken picks the ONE token a handshake authenticates with: the
// explicit auth payload, else the browser's cookie. A handshake whose two
// tokens name two different tenants belongs to neither and throws.
export function handshakeToken(
	authToken: unknown,
	cookieHeader: string | undefined,
): string | undefined {
	// Clients can send any JSON value; only a non-empty string is a token.
	const explicit =
		typeof authToken === "string" && authToken ? authToken : undefined;
	const cookie = extractTokenFromCookieHeader(cookieHeader);
	if (explicit && cookie) {
		const a = claimedTenant(explicit);
		const b = claimedTenant(cookie);
		if (a && b && a !== b) {
			throw new Error("handshake carries tokens of two different tenants");
		}
	}
	return explicit ?? cookie;
}
