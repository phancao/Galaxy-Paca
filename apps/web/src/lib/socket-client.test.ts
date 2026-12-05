import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

// Build a minimal mock socket that tracks calls.
function createMockSocket() {
	return {
		connected: false,
		active: false,
		connect: vi.fn(),
		disconnect: vi.fn(),
		emit: vi.fn(),
		on: vi.fn(),
		off: vi.fn(),
	};
}

const { mockSocketFactory, mockSocket } = vi.hoisted(() => {
	const socket = createMockSocket();
	return {
		mockSocketFactory: vi.fn(() => socket),
		mockSocket: socket,
	};
});

vi.mock("socket.io-client", () => ({
	io: mockSocketFactory,
}));

const { mockApiGet } = vi.hoisted(() => ({ mockApiGet: vi.fn() }));

vi.mock("./api-client", () => ({
	apiClient: { instance: { get: mockApiGet } },
}));

// Import after mocking so the module-level `io` call uses our mock.
import {
	connectSocket,
	disconnectSocket,
	getSocket,
	joinProject,
	leaveProject,
} from "./socket-client";

describe("socket-client", () => {
	beforeEach(() => {
		// Reset mock state before each test.
		vi.clearAllMocks();
		mockSocket.connected = false;
		// Ensure internal singleton is cleared between tests.
		disconnectSocket();
	});

	afterEach(() => {
		disconnectSocket();
	});

	describe("connectSocket", () => {
		it("creates a new socket on first call", () => {
			const socket = connectSocket();

			expect(mockSocketFactory).toHaveBeenCalledTimes(1);
			expect(socket).toBe(mockSocket);
		});

		it("reuses the existing socket when already connected", () => {
			mockSocket.connected = true;

			connectSocket();
			const second = connectSocket();

			expect(mockSocketFactory).toHaveBeenCalledTimes(1);
			expect(second).toBe(mockSocket);
		});

		it("calls connect() on an existing disconnected socket instead of creating a new one", () => {
			// First call creates the socket.
			connectSocket();
			expect(mockSocketFactory).toHaveBeenCalledTimes(1);

			// Simulate disconnected state (connected = false, socket exists).
			mockSocket.connected = false;

			// Second call should reuse and call connect().
			connectSocket();
			expect(mockSocketFactory).toHaveBeenCalledTimes(1);
			expect(mockSocket.connect).toHaveBeenCalledTimes(1);
		});
	});

	describe("disconnectSocket", () => {
		it("disconnects and nullifies the socket", () => {
			connectSocket();
			disconnectSocket();

			expect(mockSocket.disconnect).toHaveBeenCalledTimes(1);
			expect(getSocket()).toBeNull();
		});

		it("is a no-op when no socket exists", () => {
			// Should not throw.
			expect(() => disconnectSocket()).not.toThrow();
		});
	});

	describe("getSocket", () => {
		it("returns null when no socket is created", () => {
			expect(getSocket()).toBeNull();
		});

		it("returns the current socket after connecting", () => {
			connectSocket();
			expect(getSocket()).toBe(mockSocket);
		});
	});

	describe("joinProject", () => {
		it("emits a join event with the projectId", () => {
			connectSocket();
			joinProject("proj-123");

			expect(mockSocket.emit).toHaveBeenCalledWith("join", {
				projectId: "proj-123",
			});
		});

		it("is a no-op when no socket is connected", () => {
			// No connectSocket() call — socket is null.
			joinProject("proj-123");
			expect(mockSocket.emit).not.toHaveBeenCalled();
		});
	});

	// SCR-VTX-627: the server cuts sockets whose token expired or was rejected.
	describe("re-authentication after the server ends the session", () => {
		// handler returns the listener the client registered for an event.
		function handler(event: string): (...args: unknown[]) => void {
			const call = mockSocket.on.mock.calls.findLast(
				([name]) => name === event,
			);
			if (!call) throw new Error(`no ${event} handler registered`);
			return call[1] as (...args: unknown[]) => void;
		}

		beforeEach(() => {
			vi.useFakeTimers();
			mockSocket.active = false;
		});

		afterEach(() => {
			vi.useRealTimers();
		});

		it("refreshes the session and reconnects after a server disconnect", async () => {
			mockApiGet.mockResolvedValue({ status: 200 });
			connectSocket();

			handler("disconnect")("io server disconnect");
			expect(mockApiGet).not.toHaveBeenCalled();
			await vi.advanceTimersByTimeAsync(1_000);

			expect(mockApiGet).toHaveBeenCalledWith("/users/me/global-permissions");
			expect(mockSocket.connect).toHaveBeenCalledTimes(1);
		});

		it("does nothing for disconnects Socket.IO already retries or the user asked for", async () => {
			connectSocket();

			handler("disconnect")("transport close");
			handler("disconnect")("io client disconnect");
			await vi.advanceTimersByTimeAsync(120_000);

			expect(mockApiGet).not.toHaveBeenCalled();
			expect(mockSocket.connect).not.toHaveBeenCalled();
		});

		it("re-authenticates when the handshake is refused and Socket.IO gave up", async () => {
			mockApiGet.mockResolvedValue({ status: 200 });
			connectSocket();

			mockSocket.active = true; // still retrying on its own
			handler("connect_error")(new Error("xhr poll error"));
			await vi.advanceTimersByTimeAsync(5_000);
			expect(mockApiGet).not.toHaveBeenCalled();

			mockSocket.active = false; // refused by the server's auth middleware
			handler("connect_error")(new Error("invalid or expired token"));
			await vi.advanceTimersByTimeAsync(1_000);
			expect(mockApiGet).toHaveBeenCalledTimes(1);
			expect(mockSocket.connect).toHaveBeenCalledTimes(1);
		});

		it("stops when the session is really over", async () => {
			mockApiGet.mockRejectedValue({ response: { status: 401 } });
			connectSocket();

			handler("disconnect")("io server disconnect");
			await vi.advanceTimersByTimeAsync(120_000);

			expect(mockApiGet).toHaveBeenCalledTimes(1);
			expect(mockSocket.connect).not.toHaveBeenCalled();
		});

		it("backs off and retries when the API is unreachable", async () => {
			mockApiGet
				.mockRejectedValueOnce(new Error("Network Error"))
				.mockResolvedValueOnce({ status: 200 });
			connectSocket();

			handler("disconnect")("io server disconnect");
			await vi.advanceTimersByTimeAsync(1_000);
			expect(mockApiGet).toHaveBeenCalledTimes(1);
			await vi.advanceTimersByTimeAsync(1_999);
			expect(mockApiGet).toHaveBeenCalledTimes(1);
			await vi.advanceTimersByTimeAsync(1);
			expect(mockApiGet).toHaveBeenCalledTimes(2);
			expect(mockSocket.connect).toHaveBeenCalledTimes(1);
		});

		it("logout cancels a pending re-authentication", async () => {
			connectSocket();

			handler("disconnect")("io server disconnect");
			disconnectSocket();
			await vi.advanceTimersByTimeAsync(120_000);

			expect(mockApiGet).not.toHaveBeenCalled();
			expect(mockSocket.connect).not.toHaveBeenCalled();
		});
	});

	describe("leaveProject", () => {
		it("emits a leave event with the projectId", () => {
			connectSocket();
			leaveProject("proj-123");

			expect(mockSocket.emit).toHaveBeenCalledWith("leave", {
				projectId: "proj-123",
			});
		});

		it("is a no-op when no socket is connected", () => {
			leaveProject("proj-123");
			expect(mockSocket.emit).not.toHaveBeenCalled();
		});
	});
});
