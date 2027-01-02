import { describe, expect, it } from "vitest";
import {
	ApiErrorCode,
	getApiErrorCode,
	isMembershipUnavailable,
} from "./api-error";

describe("getApiErrorCode", () => {
	it("returns known API error code", () => {
		const error = {
			response: {
				data: {
					error_code: ApiErrorCode.InvalidCredentials,
				},
			},
		};

		expect(getApiErrorCode(error)).toBe(ApiErrorCode.InvalidCredentials);
	});

	it("returns null when no error_code exists", () => {
		const error = {
			response: {
				data: {},
			},
		};

		expect(getApiErrorCode(error)).toBeNull();
	});

	it("returns null for unknown error codes", () => {
		const error = {
			response: {
				data: {
					error_code: "SOMETHING_ELSE",
				},
			},
		};

		expect(getApiErrorCode(error)).toBeNull();
	});
});

describe("isMembershipUnavailable", () => {
	it("is true only for the 503 that asks for a retry", () => {
		const failure = (status: number, error_code: string) => ({
			response: { status, data: { error_code } },
		});
		expect(
			isMembershipUnavailable(failure(503, "AUTH_MEMBERSHIP_UNAVAILABLE")),
		).toBe(true);
		expect(
			isMembershipUnavailable(failure(503, "AUTH_SESSION_CHECK_UNAVAILABLE")),
		).toBe(true);
		expect(isMembershipUnavailable(failure(401, "AUTH_TOKEN_INVALID"))).toBe(
			false,
		);
		expect(isMembershipUnavailable(failure(503, "WIKI_UNAVAILABLE"))).toBe(
			false,
		);
		expect(isMembershipUnavailable(new Error("network"))).toBe(false);
	});
});
