/**
 * ADR-178 P3 (SPA-11799) — keep the chat dock's token fresh while the page
 * stays open.
 *
 * The portal's /dock-sso relay now hands this app a NARROW dock token
 * (aud = AgentOps + notify, ≤ 60 minutes, dies with the portal session)
 * instead of the 8-hour session token. Paca is a SPA: a person can keep one
 * tab open for hours without a page load, and the dock used to ask for a
 * token only when it mounted — so it died mid-session.
 *
 * The portal refuses to be framed (frame-ancestors 'self'), so there is no
 * silent refresh: a re-relay is a top-level round trip. To never pull a
 * person away from unsaved work, the round trip runs only while the tab is
 * HIDDEN — browsers already reload background tabs on their own. While the
 * tab is visible we only mark the token as due and wait for the next hide.
 *
 * Triggers: a 60 s clock (token within REFRESH_AHEAD_MS of expiry), the
 * dock's `galaxy:dock-unauthorized` event and the tab becoming visible again
 * (both re-check `/api/identity/auth/me`, at most once per VERIFY_MIN_GAP_MS:
 * a 401 there drops the token and hides the dock). Only a page that has had
 * a token is watched.
 */

export const TOKEN_KEY = "auth_token";
export const REFRESH_AHEAD_MS = 5 * 60 * 1000;
export const WATCH_INTERVAL_MS = 60 * 1000;
export const VERIFY_MIN_GAP_MS = 30 * 1000;
export const DOCK_UNAUTHORIZED_EVENT = "galaxy:dock-unauthorized";
export const AUTH_ME_URL = "/api/identity/auth/me";

function readToken(): string {
	try {
		return window.localStorage.getItem(TOKEN_KEY) ?? "";
	} catch {
		return "";
	}
}

function expMs(token: string): number | null {
	try {
		const part = token.split(".")[1];
		if (!part) {
			return null;
		}
		const p = JSON.parse(atob(part.replace(/-/g, "+").replace(/_/g, "/"))) as {
			exp?: unknown;
		};
		return typeof p.exp === "number" ? p.exp * 1000 : Number.POSITIVE_INFINITY;
	} catch {
		return null;
	}
}

/** Token missing, unreadable, or within REFRESH_AHEAD_MS of its `exp`. */
export function tokenNeedsRefresh(token: string, now = Date.now()): boolean {
	if (!token) {
		return true;
	}
	const exp = expMs(token);
	return exp === null || exp < now + REFRESH_AHEAD_MS;
}

/**
 * Start watching. `relay` performs the top-level round trip through the
 * portal (it keeps its own loop guard). Returns a cleanup function.
 */
export function watchDockTokenInPage(relay: () => void): () => void {
	let due = false;
	let hadToken = !!readToken();
	let lastVerifyAt = 0;

	const hidden = () => document.visibilityState === "hidden";

	const request = () => {
		if (hidden()) {
			due = false;
			relay();
			return;
		}
		due = true;
	};

	const check = () => {
		if (readToken()) {
			hadToken = true;
		}
		if (!hadToken) {
			return;
		}
		if (due || tokenNeedsRefresh(readToken())) {
			request();
		}
	};

	const verify = () => {
		const token = readToken();
		if (!token || Date.now() - lastVerifyAt < VERIFY_MIN_GAP_MS) {
			return;
		}
		lastVerifyAt = Date.now();
		void fetch(AUTH_ME_URL, {
			headers: { Authorization: `Bearer ${token}` },
			credentials: "omit",
		})
			.then((r) => {
				if (r.status !== 401) {
					return;
				}
				try {
					if (window.localStorage.getItem(TOKEN_KEY) === token) {
						window.localStorage.removeItem(TOKEN_KEY);
					}
				} catch {
					/* ignore */
				}
				window.dispatchEvent(new Event("galaxy:auth-changed"));
				request();
			})
			.catch(() => {
				/* network error: do not conclude the session died */
			});
	};

	const onVisibility = () => {
		if (hidden()) {
			check();
		} else {
			verify();
		}
	};

	window.addEventListener(DOCK_UNAUTHORIZED_EVENT, verify);
	document.addEventListener("visibilitychange", onVisibility);
	const timer = window.setInterval(check, WATCH_INTERVAL_MS);
	return () => {
		window.removeEventListener(DOCK_UNAUTHORIZED_EVENT, verify);
		document.removeEventListener("visibilitychange", onVisibility);
		window.clearInterval(timer);
	};
}
