import { describe, expect, it } from "vitest";
import {
	classifyLoginPollError,
	describeWasmStatus,
	formatCreditsSummary,
	formatLoginCountdown,
	formatModelProbeStatus,
	formatQwenCheckinStatus,
	formatSafeTimestamp,
	formatWalletValidity,
} from "./qwenworkAccount.utils";

describe("qwenworkAccount.utils", () => {
	describe("describeWasmStatus", () => {
		it("does not report version mismatch when version_source is fallback", () => {
			const res = describeWasmStatus({
				status: "ready",
				client_version: "2.5.1",
				release_version: "2.5.1-1",
				version_source: "fallback",
			});
			expect(res.hasConfirmedVersionMismatch).toBe(false);
			expect(res.isFallbackVersion).toBe(true);
			expect(res.badgeVariant).toBe("success");
			expect(res.guidanceVariant).toBe("info");
			expect(res.versionSourceLabel).toBe("Fallback default");
		});

		it("warns on version mismatch when version_source is asar or config", () => {
			const asarRes = describeWasmStatus({
				status: "ready",
				client_version: "2.6.0",
				version_source: "asar",
			});
			expect(asarRes.hasConfirmedVersionMismatch).toBe(true);
			expect(asarRes.badgeVariant).toBe("warning");
			expect(asarRes.guidanceVariant).toBe("warning");
			expect(asarRes.guidanceTitle).toContain("2.6.0");

			const configRes = describeWasmStatus({
				status: "ready",
				client_version: "2.6.0",
				version_source: "config",
			});
			expect(configRes.hasConfirmedVersionMismatch).toBe(true);
			expect(configRes.versionSourceLabel).toBe("Configured override");
		});

		it("distinguishes real version vs fallback on abi_mismatch", () => {
			const realAbi = describeWasmStatus({
				status: "abi_mismatch",
				client_version: "2.6.0",
				version_source: "asar",
				missing_exports: ["qodercontext_new"],
			});
			expect(realAbi.badgeVariant).toBe("destructive");
			expect(realAbi.guidanceDescription).toContain("Detected client version 2.6.0");
			expect(realAbi.guidanceDescription).toContain("Detected from app.asar");

			const fallbackAbi = describeWasmStatus({
				status: "abi_mismatch",
				client_version: "2.5.2",
				version_source: "fallback",
			});
			expect(fallbackAbi.badgeVariant).toBe("destructive");
			expect(fallbackAbi.guidanceDescription).toContain("fallback default, not a detected app version");
		});

		it("handles unknown wasm status neutrally", () => {
			const res = describeWasmStatus({ status: "warming_up" });
			expect(res.badgeVariant).toBe("secondary");
			expect(res.stateLabel).toBe("Status: warming_up");
		});
	});

	describe("formatQwenCheckinStatus", () => {
		it("treats unsupported as neutral and never as token failure", () => {
			const res = formatQwenCheckinStatus({
				unsupported: true,
				last_status: "unsupported",
				last_message: "当前环境不支持每日免费积分领取",
				status_code: 404,
			});
			expect(res.tone).toBe("neutral");
			expect(res.label).toBe("Unsupported in current environment");
			expect(res.detail).toContain("当前环境不支持");
		});

		it("handles unknown checkin status neutrally", () => {
			const res = formatQwenCheckinStatus({ last_status: "pending_review" });
			expect(res.tone).toBe("neutral");
			expect(res.label).toBe("Status: pending_review");
		});
	});

	describe("formatModelProbeStatus", () => {
		it("maps known probe statuses and tolerates unknown ones", () => {
			expect(formatModelProbeStatus("available")).toEqual({ variant: "success", label: "Available" });
			expect(formatModelProbeStatus("plan_restricted")).toEqual({ variant: "warning", label: "Plan restricted (403)" });
			expect(formatModelProbeStatus("rate_limited")).toEqual({ variant: "warning", label: "Rate limited (429)" });
			expect(formatModelProbeStatus("auth_expired")).toEqual({ variant: "destructive", label: "Auth expired (401)" });
			expect(formatModelProbeStatus("transport_error")).toEqual({ variant: "destructive", label: "Transport error" });
			expect(formatModelProbeStatus("queued_upstream")).toEqual({ variant: "secondary", label: "queued_upstream" });
			expect(formatModelProbeStatus(undefined)).toEqual({ variant: "secondary", label: "Unknown" });
		});
	});

	describe("formatCreditsSummary, formatWalletValidity, formatSafeTimestamp", () => {
		it("formats partial credits without crashing", () => {
			const partial = formatCreditsSummary({ plan: "Pro" } as never);
			expect(partial.isError).toBe(false);
			expect(partial.text).toContain("Plan Pro");

			const emptyObj = formatCreditsSummary({} as never);
			expect(emptyObj.text).toContain("no balance details returned");
		});

		it("classifies wallet expiry states cleanly", () => {
			const now = 1_700_000_000_000;
			expect(formatWalletValidity(undefined, undefined, now)).toEqual({ label: "Validity unknown", state: "unknown" });
			expect(formatWalletValidity(undefined, now - 1000, now).state).toBe("expired");
			expect(formatWalletValidity(undefined, now + 2 * 24 * 60 * 60 * 1000, now).state).toBe("expiring_soon");
			expect(formatWalletValidity(undefined, now + 30 * 24 * 60 * 60 * 1000, now).state).toBe("active");
		});

		it("handles zero or invalid timestamps safely", () => {
			expect(formatSafeTimestamp(0)).toBe("");
			expect(formatSafeTimestamp(undefined)).toBe("");
			expect(formatSafeTimestamp(Number.NaN)).toBe("");
			expect(formatSafeTimestamp(1_700_000_000)).not.toBe("");
		});
	});

	describe("classifyLoginPollError and formatLoginCountdown", () => {
		it("tolerates transient errors below threshold and stops on terminal or threshold errors", () => {
			expect(classifyLoginPollError({ status: 502, message: "bad gateway" }, 1)).toEqual({
				fatal: false,
				message: "bad gateway",
			});
			expect(classifyLoginPollError({ status: 400, message: "qwenwork login poll request failed" }, 4)).toEqual({
				fatal: false,
				message: "qwenwork login poll request failed",
			});
			expect(classifyLoginPollError({ status: 400, message: "qwenwork login poll request failed" }, 5)).toEqual({
				fatal: true,
				message: "qwenwork login poll request failed",
			});
			expect(classifyLoginPollError({ status: 401, message: "unauthorized" }, 1)).toEqual({
				fatal: true,
				message: "unauthorized",
			});
			expect(classifyLoginPollError("QwenWork login session expired; start login again", 1)).toEqual({
				fatal: true,
				message: "QwenWork login session expired; start login again",
			});
			expect(classifyLoginPollError({ status: 400, message: "qwenwork login code_challenge_method mismatch" }, 1)).toEqual({
				fatal: true,
				message: "qwenwork login code_challenge_method mismatch",
			});
			expect(classifyLoginPollError({ status: 400, message: "login session was replaced or cancelled" }, 1)).toEqual({
				fatal: true,
				message: "login session was replaced or cancelled",
			});
		});

		it("formats countdown seconds cleanly", () => {
			expect(formatLoginCountdown(300)).toBe("5:00");
			expect(formatLoginCountdown(65)).toBe("1:05");
			expect(formatLoginCountdown(-3)).toBe("0:00");
		});
	});
});