import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import {
	AUTH_ME_URL,
	DOCK_UNAUTHORIZED_EVENT,
	TOKEN_KEY,
	tokenNeedsRefresh,
	VERIFY_MIN_GAP_MS,
	WATCH_INTERVAL_MS,
	watchDockTokenInPage,
} from "./dock-token-watch";

function b64url(o: unknown): string {
	return btoa(JSON.stringify(o))
		.replace(/\+/g, "-")
		.replace(/\//g, "_")
		.replace(/=+$/, "");
}

function jwt(expInSeconds: number): string {
	const exp = Math.floor(Date.now() / 1000) + expInSeconds;
	return `${b64url({ alg: "RS256" })}.${b64url({ sub: "u-1", token_type: "dock", exp })}.sig`;
}

let visibility: "visible" | "hidden" = "visible";

function setVisibility(v: "visible" | "hidden") {
	visibility = v;
	document.dispatchEvent(new Event("visibilitychange"));
}

const flush = () => new Promise((r) => setTimeout(r, 0));

describe("tokenNeedsRefresh", () => {
	it("missing, unreadable or within 5 minutes of exp: yes", () => {
		expect(tokenNeedsRefresh("")).toBe(true);
		expect(tokenNeedsRefresh("not-a-jwt")).toBe(true);
		expect(tokenNeedsRefresh(jwt(4 * 60))).toBe(true);
		expect(tokenNeedsRefresh(jwt(-60))).toBe(true);
	});
	it("far from exp, or no exp at all: no", () => {
		expect(tokenNeedsRefresh(jwt(50 * 60))).toBe(false);
		expect(tokenNeedsRefresh(`${b64url({})}.${b64url({ sub: "u" })}.s`)).toBe(
			false,
		);
	});
});

describe("watchDockTokenInPage (ADR-178 P3, SPA-11799)", () => {
	let stop: (() => void) | undefined;
	let fetchMock: ReturnType<typeof vi.fn>;

	beforeEach(() => {
		vi.useFakeTimers({ toFake: ["setInterval", "clearInterval", "Date"] });
		visibility = "visible";
		Object.defineProperty(document, "visibilityState", {
			configurable: true,
			get: () => visibility,
		});
		localStorage.clear();
		fetchMock = vi.fn(() => Promise.resolve({ status: 200 }));
		vi.stubGlobal("fetch", fetchMock);
	});

	afterEach(() => {
		stop?.();
		stop = undefined;
		vi.useRealTimers();
		vi.unstubAllGlobals();
	});

	it("token far from expiry: the clock ticks and hiding the tab goes nowhere", () => {
		localStorage.setItem(TOKEN_KEY, jwt(50 * 60));
		const relay = vi.fn();
		stop = watchDockTokenInPage(relay);
		vi.advanceTimersByTime(WATCH_INTERVAL_MS);
		setVisibility("hidden");
		expect(relay).not.toHaveBeenCalled();
	});

	it("token near expiry while the tab is VISIBLE: no navigation; relay on the next hide", () => {
		localStorage.setItem(TOKEN_KEY, jwt(50 * 60));
		const relay = vi.fn();
		stop = watchDockTokenInPage(relay);
		localStorage.setItem(TOKEN_KEY, jwt(3 * 60));
		vi.advanceTimersByTime(WATCH_INTERVAL_MS);
		expect(relay).not.toHaveBeenCalled();
		setVisibility("hidden");
		expect(relay).toHaveBeenCalledTimes(1);
	});

	it("clock fires while the tab is already hidden: relay at once", () => {
		localStorage.setItem(TOKEN_KEY, jwt(50 * 60));
		const relay = vi.fn();
		stop = watchDockTokenInPage(relay);
		visibility = "hidden";
		localStorage.setItem(TOKEN_KEY, jwt(2 * 60));
		vi.advanceTimersByTime(WATCH_INTERVAL_MS);
		expect(relay).toHaveBeenCalledTimes(1);
	});

	it("dock reports 401 and /auth/me confirms: drop the token, tell the dock, wait for hide", async () => {
		localStorage.setItem(TOKEN_KEY, jwt(50 * 60));
		fetchMock.mockImplementation(() => Promise.resolve({ status: 401 }));
		const relay = vi.fn();
		const changed = vi.fn();
		window.addEventListener("galaxy:auth-changed", changed);
		stop = watchDockTokenInPage(relay);
		window.dispatchEvent(new Event(DOCK_UNAUTHORIZED_EVENT));
		await flush();
		window.removeEventListener("galaxy:auth-changed", changed);

		expect(fetchMock).toHaveBeenCalledTimes(1);
		expect(fetchMock.mock.calls[0][0]).toBe(AUTH_ME_URL);
		expect(localStorage.getItem(TOKEN_KEY)).toBeNull();
		expect(changed).toHaveBeenCalledTimes(1);
		expect(relay).not.toHaveBeenCalled();
		setVisibility("hidden");
		expect(relay).toHaveBeenCalledTimes(1);
	});

	it("/auth/me says alive, or the network fails: keep the token, go nowhere", async () => {
		for (const answer of [
			() => Promise.resolve({ status: 200 }),
			() => Promise.resolve({ status: 503 }),
			() => Promise.reject(new Error("offline")),
		]) {
			localStorage.setItem(TOKEN_KEY, jwt(50 * 60));
			fetchMock.mockImplementation(answer);
			const relay = vi.fn();
			const s = watchDockTokenInPage(relay);
			window.dispatchEvent(new Event(DOCK_UNAUTHORIZED_EVENT));
			await flush();
			setVisibility("hidden");
			setVisibility("visible");
			s();
			expect(localStorage.getItem(TOKEN_KEY)).not.toBeNull();
			expect(relay).not.toHaveBeenCalled();
		}
	});

	it("a burst of 401 reports asks /auth/me at most once per 30 s", async () => {
		localStorage.setItem(TOKEN_KEY, jwt(50 * 60));
		stop = watchDockTokenInPage(vi.fn());
		for (let i = 0; i < 3; i++) {
			window.dispatchEvent(new Event(DOCK_UNAUTHORIZED_EVENT));
		}
		await flush();
		expect(fetchMock).toHaveBeenCalledTimes(1);
		vi.advanceTimersByTime(VERIFY_MIN_GAP_MS + 1);
		window.dispatchEvent(new Event(DOCK_UNAUTHORIZED_EVENT));
		expect(fetchMock).toHaveBeenCalledTimes(2);
	});

	it("tab becomes visible again: re-check /auth/me", () => {
		localStorage.setItem(TOKEN_KEY, jwt(50 * 60));
		stop = watchDockTokenInPage(vi.fn());
		setVisibility("hidden");
		setVisibility("visible");
		expect(fetchMock).toHaveBeenCalledTimes(1);
	});

	it("a page that never had a token is left alone", () => {
		const relay = vi.fn();
		stop = watchDockTokenInPage(relay);
		vi.advanceTimersByTime(WATCH_INTERVAL_MS);
		setVisibility("hidden");
		expect(relay).not.toHaveBeenCalled();
	});

	it("cleanup stops the clock and the listeners", () => {
		localStorage.setItem(TOKEN_KEY, jwt(2 * 60));
		const relay = vi.fn();
		watchDockTokenInPage(relay)();
		visibility = "hidden";
		vi.advanceTimersByTime(WATCH_INTERVAL_MS);
		setVisibility("hidden");
		expect(relay).not.toHaveBeenCalled();
	});
});
