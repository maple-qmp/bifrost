import { configureStore } from "@reduxjs/toolkit";
import { afterEach, describe, expect, it, vi } from "vitest";

import { baseApi } from "./baseApi";
import { providersApi } from "./providersApi";

// The API base is relative in a browser; a request built outside one needs a host.
vi.mock("@/lib/utils/port", async (importOriginal) => ({
	...(await importOriginal<typeof import("@/lib/utils/port")>()),
	getApiBaseUrl: () => "http://gateway.test/api",
}));

function setup() {
	const requested: string[] = [];
	vi.stubGlobal(
		"fetch",
		vi.fn(async (input: Request) => {
			requested.push(`${input.method} ${input.url}`);
			const isListing = new URL(input.url).pathname.endsWith("/models");
			const body = isListing ? { models: [], total: 0 } : { id: "key-1", name: "Key", models: ["*"] };
			return new Response(JSON.stringify(body), { status: 200, headers: { "Content-Type": "application/json" } });
		}),
	);
	const store = configureStore({
		reducer: { [baseApi.reducerPath]: baseApi.reducer },
		middleware: (getDefault) => getDefault({ serializableCheck: false }).concat(baseApi.middleware),
	});
	return { store, listings: () => requested.filter((r) => r.startsWith("GET") && r.includes("/models?")) };
}

describe("getModels", () => {
	afterEach(() => {
		vi.unstubAllGlobals();
	});

	it("asks for aliases only when told to", async () => {
		const { store, listings } = setup();
		await store.dispatch(providersApi.endpoints.getModels.initiate({ provider: "openai", unfiltered: true }));
		await store.dispatch(providersApi.endpoints.getModels.initiate({ provider: "openai", unfiltered: true, includeAliases: true }));
		expect(listings().map((l) => l.includes("include_aliases=true"))).toEqual([false, true]);
	});

	it.each([
		["creating", () => providersApi.endpoints.createProviderKey.initiate({ provider: "openai", key: {} as never })],
		["updating", () => providersApi.endpoints.updateProviderKey.initiate({ provider: "openai", keyId: "key-1", key: {} as never })],
		["deleting", () => providersApi.endpoints.deleteProviderKey.initiate({ provider: "openai", keyId: "key-1" })],
	])("refetches listings after %s a key, whose aliases they carry", async (_, mutation) => {
		const { store, listings } = setup();
		await store.dispatch(providersApi.endpoints.getModels.initiate({ provider: "openai", unfiltered: true, includeAliases: true }));
		expect(listings()).toHaveLength(1);

		await store.dispatch(mutation() as ReturnType<typeof providersApi.endpoints.deleteProviderKey.initiate>);
		await vi.waitFor(() => expect(listings()).toHaveLength(2));
	});
});

describe("providerAccountAction", () => {
	afterEach(() => {
		vi.unstubAllGlobals();
	});

	it("dispatches QwenWork account actions with expected URLs, methods, and bodies", async () => {
		const calls: { method: string; url: string; body: string }[] = [];
		vi.stubGlobal(
			"fetch",
			vi.fn(async (input: Request) => {
				const bodyText = input.method === "GET" || input.method === "DELETE" ? "" : await input.clone().text();
				calls.push({ method: input.method, url: input.url, body: bodyText });
				const pathname = new URL(input.url).pathname;
				if (pathname.endsWith("/account/login/poll")) {
					return new Response(JSON.stringify({ status: "pending", account: { connected: false } }), {
						status: 200,
						headers: { "Content-Type": "application/json" },
					});
				}
				return new Response(JSON.stringify({ connected: true }), {
					status: 200,
					headers: { "Content-Type": "application/json" },
				});
			}),
		);

		const store = configureStore({
			reducer: { [baseApi.reducerPath]: baseApi.reducer },
			middleware: (getDefault) => getDefault({ serializableCheck: false }).concat(baseApi.middleware),
		});

		await store.dispatch(providersApi.endpoints.providerAccountAction.initiate({ provider: "qwenwork", action: "login", origin: "prod" }));
		await store.dispatch(
			providersApi.endpoints.providerAccountAction.initiate({ provider: "qwenwork", action: "login/poll", session_id: "sess-1" }),
		);
		await store.dispatch(
			providersApi.endpoints.providerAccountAction.initiate({
				provider: "qwenwork",
				action: "import",
				access_token: "tok-1",
				refresh_token: "rt-1",
			}),
		);
		await store.dispatch(
			providersApi.endpoints.providerAccountAction.initiate({ provider: "qwenwork", action: "models/probe", models: ["flash"] }),
		);
		await store.dispatch(providersApi.endpoints.providerAccountAction.initiate({ provider: "qwenwork", action: "fingerprint/rotate" }));
		await store.dispatch(
			providersApi.endpoints.providerAccountAction.initiate({ provider: "qwenwork", action: "wasm/check", wasm_path: "/tmp/a.wasm" }),
		);
		await store.dispatch(providersApi.endpoints.providerAccountAction.initiate({ provider: "qwenwork", action: "disconnect" }));

		expect(calls.map((c) => `${c.method} ${new URL(c.url).pathname}`)).toEqual([
			"POST /api/providers/qwenwork/account/login",
			"POST /api/providers/qwenwork/account/login/poll",
			"POST /api/providers/qwenwork/account/import",
			"POST /api/providers/qwenwork/account/models/probe",
			"POST /api/providers/qwenwork/account/fingerprint/rotate",
			"POST /api/providers/qwenwork/account/wasm/check",
			"DELETE /api/providers/qwenwork/account",
		]);
		expect(JSON.parse(calls[0].body)).toEqual({ origin: "prod" });
		expect(JSON.parse(calls[1].body)).toEqual({ session_id: "sess-1" });
		expect(JSON.parse(calls[2].body)).toEqual({ access_token: "tok-1", refresh_token: "rt-1" });
		expect(JSON.parse(calls[3].body)).toEqual({ models: ["flash"] });
		expect(calls[4].body).toBe("");
		expect(JSON.parse(calls[5].body)).toEqual({ wasm_path: "/tmp/a.wasm" });
		expect(calls[6].body).toBe("");
	});

	it("invalidates Models only when login/poll completes", async () => {
		let pollStatus = "pending";
		let modelGets = 0;
		vi.stubGlobal(
			"fetch",
			vi.fn(async (input: Request) => {
				const pathname = new URL(input.url).pathname;
				if (pathname.endsWith("/models")) {
					modelGets += 1;
					return new Response(JSON.stringify({ models: [], total: 0 }), {
						status: 200,
						headers: { "Content-Type": "application/json" },
					});
				}
				if (pathname.endsWith("/account/login/poll")) {
					return new Response(JSON.stringify({ status: pollStatus, account: { connected: pollStatus === "completed" } }), {
						status: 200,
						headers: { "Content-Type": "application/json" },
					});
				}
				return new Response(JSON.stringify({ connected: true }), {
					status: 200,
					headers: { "Content-Type": "application/json" },
				});
			}),
		);

		const store = configureStore({
			reducer: { [baseApi.reducerPath]: baseApi.reducer },
			middleware: (getDefault) => getDefault({ serializableCheck: false }).concat(baseApi.middleware),
		});

		await store.dispatch(providersApi.endpoints.getModels.initiate({ provider: "qwenwork", unfiltered: true }));
		expect(modelGets).toBe(1);

		await store.dispatch(
			providersApi.endpoints.providerAccountAction.initiate({ provider: "qwenwork", action: "login/poll", session_id: "s1" }),
		);
		await new Promise((r) => setTimeout(r, 20));
		expect(modelGets).toBe(1);

		pollStatus = "completed";
		await store.dispatch(
			providersApi.endpoints.providerAccountAction.initiate({ provider: "qwenwork", action: "login/poll", session_id: "s1" }),
		);
		await vi.waitFor(() => expect(modelGets).toBe(2));
	});
});