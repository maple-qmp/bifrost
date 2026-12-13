import { describe, expect, it } from "vitest";
import {
	isValidLocalAccountOrigin,
	localAccountSettingsSchema,
	MAX_LOCAL_ACCOUNT_WASM_POOL_SIZE,
	qwenWorkImportTokenSchema,
	qwenWorkSettingsSchema,
} from "./schemas";

describe("localAccount Zod schemas", () => {
	describe("isValidLocalAccountOrigin", () => {
		it("accepts empty, prod, daily, and clean https URLs", () => {
			expect(isValidLocalAccountOrigin("")).toBe(true);
			expect(isValidLocalAccountOrigin("prod")).toBe(true);
			expect(isValidLocalAccountOrigin("daily")).toBe(true);
			expect(isValidLocalAccountOrigin("https://gateway.qwenwork.cn")).toBe(true);
			expect(isValidLocalAccountOrigin("https://daily-gateway.qwenwork.cn:8443")).toBe(true);
		});

		it("rejects http, userinfo, query, fragment, and control characters", () => {
			expect(isValidLocalAccountOrigin("http://gateway.qwenwork.cn")).toBe(false);
			expect(isValidLocalAccountOrigin("https://user:pass@gateway.qwenwork.cn")).toBe(false);
			expect(isValidLocalAccountOrigin("https://gateway.qwenwork.cn?foo=bar")).toBe(false);
			expect(isValidLocalAccountOrigin("https://gateway.qwenwork.cn#frag")).toBe(false);
			expect(isValidLocalAccountOrigin("https://gateway.qwenwork.cn\n")).toBe(false);
			expect(isValidLocalAccountOrigin("not-a-url")).toBe(false);
		});
	});

	describe("localAccountSettingsSchema", () => {
		it("accepts existing CodeBuddy settings without QwenWork fields", () => {
			const parsed = localAccountSettingsSchema.safeParse({
				credential_file: "/tmp/codebuddy.info",
				prompt_compat: true,
				auto_checkin: false,
				checkin_time: "09:00",
			});
			expect(parsed.success).toBe(true);
		});

		it("rejects control characters in wasm_path and out-of-range wasm_pool_size", () => {
			expect(
				localAccountSettingsSchema.safeParse({
					credential_file: "",
					prompt_compat: true,
					auto_checkin: false,
					checkin_time: "",
					wasm_path: "/tmp/bad\n.wasm",
				}).success,
			).toBe(false);

			expect(
				localAccountSettingsSchema.safeParse({
					credential_file: "",
					prompt_compat: true,
					auto_checkin: false,
					checkin_time: "",
					wasm_pool_size: MAX_LOCAL_ACCOUNT_WASM_POOL_SIZE + 1,
				}).success,
			).toBe(false);
		});
	});

	describe("qwenWorkSettingsSchema", () => {
		it("accepts valid defaults and bounded numeric inputs", () => {
			const parsed = qwenWorkSettingsSchema.safeParse({
				wasm_path: "/Applications/QwenWorkCN.app/Contents/Resources/qoder-auth-wasm/qoder_auth_wasm_bg.wasm",
				origin: "prod",
				client_version: "2.5.2",
				release_version: "2.5.2-26120904",
				wasm_pool_size: 4,
				model_cooldown_seconds: 60,
			});
			expect(parsed.success).toBe(true);
		});

		it("treats omitted numeric fields as undefined", () => {
			const parsed = qwenWorkSettingsSchema.parse({
				wasm_path: "",
				origin: "",
				client_version: "",
				release_version: "",
			});
			expect(parsed.wasm_pool_size).toBeUndefined();
			expect(parsed.model_cooldown_seconds).toBeUndefined();
		});

		it("rejects negative or fractional cooldown and invalid origin", () => {
			expect(
				qwenWorkSettingsSchema.safeParse({
					wasm_path: "",
					origin: "http://gateway.qwenwork.cn",
					client_version: "",
					release_version: "",
					model_cooldown_seconds: 60,
				}).success,
			).toBe(false);

			expect(
				qwenWorkSettingsSchema.safeParse({
					wasm_path: "",
					origin: "prod",
					client_version: "",
					release_version: "",
					model_cooldown_seconds: -5,
				}).success,
			).toBe(false);

			expect(
				qwenWorkSettingsSchema.safeParse({
					wasm_path: "",
					origin: "prod",
					client_version: "",
					release_version: "",
					model_cooldown_seconds: 1.5,
				}).success,
			).toBe(false);
		});
	});

	describe("qwenWorkImportTokenSchema", () => {
		it("requires non-whitespace access_token and rejects control characters", () => {
			expect(
				qwenWorkImportTokenSchema.safeParse({
					access_token: "   ",
					refresh_token: "",
					uid: "",
					origin: "",
				}).success,
			).toBe(false);

			expect(
				qwenWorkImportTokenSchema.safeParse({
					access_token: "tok\nline2",
					refresh_token: "",
					uid: "",
					origin: "",
				}).success,
			).toBe(false);

			expect(
				qwenWorkImportTokenSchema.safeParse({
					access_token: "eyJ-valid-token",
					refresh_token: "ory_rt_valid",
					uid: "u-123",
					origin: "daily",
				}).success,
			).toBe(true);
		});
	});
});