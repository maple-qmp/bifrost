import type { CodeBuddyCheckinStatus, CodeBuddyCredits, QwenWorkWasmStatus } from "@/lib/store/apis/providersApi";

export const SUPPORTED_QWENWORK_CLIENT_VERSION = "2.5.2";

export type WasmBadgeVariant = "success" | "warning" | "destructive" | "secondary";

export interface WasmStatusPresentation {
	stateLabel: string;
	badgeVariant: WasmBadgeVariant;
	versionSourceLabel: string;
	isFallbackVersion: boolean;
	hasConfirmedVersionMismatch: boolean;
	guidanceTitle: string | null;
	guidanceDescription: string | null;
	guidanceVariant: "info" | "warning" | "destructive" | null;
}

export function formatVersionSourceLabel(source?: string): string {
	switch (source) {
		case "asar":
			return "Detected from app.asar";
		case "config":
			return "Configured override";
		case "fallback":
			return "Fallback default";
		default:
			return source ? `Source: ${source}` : "Version source unavailable";
	}
}

export function describeWasmStatus(wasm?: QwenWorkWasmStatus): WasmStatusPresentation {
	if (!wasm) {
		return {
			stateLabel: "Unavailable",
			badgeVariant: "secondary",
			versionSourceLabel: "Version source unavailable",
			isFallbackVersion: false,
			hasConfirmedVersionMismatch: false,
			guidanceTitle: null,
			guidanceDescription: null,
			guidanceVariant: null,
		};
	}

	const versionSourceLabel = formatVersionSourceLabel(wasm.version_source);
	const hasRealVersion = wasm.version_source === "asar" || wasm.version_source === "config";
	const isFallbackVersion = wasm.version_source === "fallback" || (!wasm.version_source && Boolean(wasm.client_version));
	const clientVersion = wasm.client_version?.trim() ?? "";
	const hasConfirmedVersionMismatch = Boolean(
		hasRealVersion && clientVersion !== "" && clientVersion !== SUPPORTED_QWENWORK_CLIENT_VERSION,
	);

	switch (wasm.status) {
		case "ready": {
			if (hasConfirmedVersionMismatch) {
				return {
					stateLabel: "Ready (version mismatch)",
					badgeVariant: "warning",
					versionSourceLabel,
					isFallbackVersion: false,
					hasConfirmedVersionMismatch: true,
					guidanceTitle: `Detected client version ${clientVersion} differs from ${SUPPORTED_QWENWORK_CLIENT_VERSION}`,
					guidanceDescription: `${versionSourceLabel}. Requests remain enabled because the ABI passed preflight checks; if signing fails upstream, verify wasm_path or override client_version / release_version below.`,
					guidanceVariant: "warning",
				};
			}
			if (isFallbackVersion) {
				return {
					stateLabel: "Ready",
					badgeVariant: "success",
					versionSourceLabel,
					isFallbackVersion: true,
					hasConfirmedVersionMismatch: false,
					guidanceTitle: "Using fallback client version defaults",
					guidanceDescription: `Local app.asar metadata was unavailable, so fallback defaults (${clientVersion || SUPPORTED_QWENWORK_CLIENT_VERSION}) are shown. This is not a version mismatch.`,
					guidanceVariant: "info",
				};
			}
			return {
				stateLabel: "Ready",
				badgeVariant: "success",
				versionSourceLabel,
				isFallbackVersion: false,
				hasConfirmedVersionMismatch: false,
				guidanceTitle: null,
				guidanceDescription: null,
				guidanceVariant: null,
			};
		}
		case "missing":
			return {
				stateLabel: "Missing",
				badgeVariant: "warning",
				versionSourceLabel,
				isFallbackVersion,
				hasConfirmedVersionMismatch,
				guidanceTitle: "QwenWork WASM module was not found",
				guidanceDescription:
					wasm.error ||
					"Install QwenWorkCN locally for automatic discovery, or configure wasm_path below (or QWENWORK_WASM_PATH) and click Check WASM.",
				guidanceVariant: "warning",
			};
		case "abi_mismatch": {
			const desc = hasConfirmedVersionMismatch
				? `Detected client version ${clientVersion} (${versionSourceLabel}) does not match the ${SUPPORTED_QWENWORK_CLIENT_VERSION} WASM ABI. Point wasm_path to a compatible QwenWorkCN ${SUPPORTED_QWENWORK_CLIENT_VERSION} qoder_auth_wasm_bg.wasm file.`
				: hasRealVersion && clientVersion
					? `WASM imports/exports failed ABI preflight under ${clientVersion} (${versionSourceLabel}). Point wasm_path to a compatible qoder_auth_wasm_bg.wasm file.`
					: `WASM imports/exports failed ABI preflight against the expected ${SUPPORTED_QWENWORK_CLIENT_VERSION} ABI (displayed version ${clientVersion || SUPPORTED_QWENWORK_CLIENT_VERSION} is a fallback default, not a detected app version). Verify wasm_path points to a valid qoder_auth_wasm_bg.wasm file.`;
			return {
				stateLabel: "ABI mismatch",
				badgeVariant: "destructive",
				versionSourceLabel,
				isFallbackVersion,
				hasConfirmedVersionMismatch,
				guidanceTitle: "WASM ABI mismatch detected",
				guidanceDescription: desc,
				guidanceVariant: "destructive",
			};
		}
		case "error":
			return {
				stateLabel: "Error",
				badgeVariant: "destructive",
				versionSourceLabel,
				isFallbackVersion,
				hasConfirmedVersionMismatch,
				guidanceTitle: "Failed to initialize QwenWork WASM",
				guidanceDescription: wasm.error || "Check that wasm_path points to a readable qoder_auth_wasm_bg.wasm binary and click Check WASM.",
				guidanceVariant: "destructive",
			};
		default:
			return {
				stateLabel: wasm.status ? `Status: ${wasm.status}` : "Unknown",
				badgeVariant: "secondary",
				versionSourceLabel,
				isFallbackVersion,
				hasConfirmedVersionMismatch,
				guidanceTitle: wasm.error ? "WASM status notice" : null,
				guidanceDescription: wasm.error ?? null,
				guidanceVariant: wasm.error ? "info" : null,
			};
	}
}

export interface CheckinPresentation {
	tone: "success" | "neutral" | "error";
	label: string;
	detail: string;
}

export function formatQwenCheckinStatus(checkin?: CodeBuddyCheckinStatus): CheckinPresentation {
	if (!checkin) {
		return { tone: "neutral", label: "Not run yet", detail: "" };
	}
	if (checkin.unsupported || checkin.last_status === "unsupported") {
		return {
			tone: "neutral",
			label: "Unsupported in current environment",
			detail:
				checkin.last_message?.trim() || "Daily free credit claim is not supported on this endpoint; your account token remains valid.",
		};
	}
	switch (checkin.last_status) {
		case "checked_in":
			return { tone: "success", label: "Claimed today", detail: checkin.last_message?.trim() || "" };
		case "already_checked_in":
			return { tone: "neutral", label: "Already claimed today", detail: checkin.last_message?.trim() || "" };
		case "failed":
			return { tone: "error", label: "Claim failed", detail: checkin.last_message?.trim() || "" };
		default:
			return {
				tone: "neutral",
				label: checkin.last_status ? `Status: ${checkin.last_status}` : "Not run yet",
				detail: checkin.last_message?.trim() || "",
			};
	}
}

export interface ProbeStatusPresentation {
	variant: "success" | "warning" | "destructive" | "secondary";
	label: string;
}

export function formatModelProbeStatus(status?: string): ProbeStatusPresentation {
	switch (status) {
		case "available":
			return { variant: "success", label: "Available" };
		case "plan_restricted":
			return { variant: "warning", label: "Plan restricted (403)" };
		case "rate_limited":
			return { variant: "warning", label: "Rate limited (429)" };
		case "auth_expired":
			return { variant: "destructive", label: "Auth expired (401)" };
		case "wasm_unavailable":
			return { variant: "destructive", label: "WASM unavailable" };
		case "transport_error":
			return { variant: "destructive", label: "Transport error" };
		default:
			return { variant: "secondary", label: status?.trim() ? status.trim() : "Unknown" };
	}
}

export function normalizeEpochMs(ts?: number): number | null {
	if (typeof ts !== "number" || !Number.isFinite(ts) || ts <= 0) {
		return null;
	}
	return ts < 1e11 ? Math.trunc(ts * 1000) : Math.trunc(ts);
}

export function formatSafeTimestamp(ts?: number): string {
	const ms = normalizeEpochMs(ts);
	if (ms === null) {
		return "";
	}
	return new Date(ms).toLocaleString();
}

export function formatCreditsSummary(credits?: CodeBuddyCredits): { text: string; isError: boolean } {
	if (!credits) {
		return { text: "Credits not loaded yet.", isError: false };
	}
	if (credits.error) {
		return { text: `Credits unavailable: ${credits.error}`, isError: true };
	}
	const parts: string[] = [];
	if (credits.plan?.trim()) {
		parts.push(`Plan ${credits.plan.trim()}`);
	}
	if (credits.unlimited) {
		parts.push(`Unlimited${credits.enterprise ? " · Enterprise" : ""}`);
		if (typeof credits.used === "number" && Number.isFinite(credits.used)) {
			parts.push(`Used ${credits.used.toLocaleString()}`);
		}
		return { text: parts.join(" · "), isError: false };
	}
	const hasRemain = typeof credits.remain === "number" && Number.isFinite(credits.remain);
	const hasTotal = typeof credits.total === "number" && Number.isFinite(credits.total);
	if (hasRemain && hasTotal) {
		parts.push(`Remaining ${credits.remain.toLocaleString()} / ${credits.total.toLocaleString()}`);
	} else if (hasRemain) {
		parts.push(`Remaining ${credits.remain.toLocaleString()}`);
	} else if (hasTotal) {
		parts.push(`Total ${credits.total.toLocaleString()}`);
	}
	if (typeof credits.used === "number" && Number.isFinite(credits.used)) {
		parts.push(`Used ${credits.used.toLocaleString()}`);
	}
	if (typeof credits.frozen === "number" && Number.isFinite(credits.frozen) && credits.frozen > 0) {
		parts.push(`Frozen ${credits.frozen.toLocaleString()}`);
	}
	if (typeof credits.expiring === "number" && Number.isFinite(credits.expiring) && credits.expiring > 0) {
		parts.push(`${credits.expiring.toLocaleString()} expiring soon${credits.earliest_exp ? ` (${credits.earliest_exp})` : ""}`);
	} else if (credits.earliest_exp) {
		parts.push(`Expires ${credits.earliest_exp}`);
	}
	if (parts.length === 0) {
		return { text: "Credits loaded (no balance details returned).", isError: false };
	}
	return { text: parts.join(" · "), isError: false };
}

export function formatWalletValidity(
	validFrom?: number,
	validTo?: number,
	nowMs: number = Date.now(),
): { label: string; state: "active" | "expiring_soon" | "expired" | "unknown" } {
	const toMs = normalizeEpochMs(validTo);
	const fromMs = normalizeEpochMs(validFrom);
	if (toMs === null && fromMs === null) {
		return { label: "Validity unknown", state: "unknown" };
	}
	if (toMs !== null) {
		const formattedTo = new Date(toMs).toLocaleDateString();
		if (toMs <= nowMs) {
			return { label: `Expired ${formattedTo}`, state: "expired" };
		}
		if (toMs - nowMs <= 7 * 24 * 60 * 60 * 1000) {
			return { label: `Expires ${formattedTo}`, state: "expiring_soon" };
		}
		return { label: `Valid until ${formattedTo}`, state: "active" };
	}
	return { label: `From ${new Date(fromMs as number).toLocaleDateString()}`, state: "active" };
}

export const DEFAULT_MAX_CONSECUTIVE_POLL_FAILURES = 5;

export interface LoginPollErrorDecision {
	fatal: boolean;
	message: string;
}

function extractPollErrorMessage(err: unknown): string {
	if (typeof err === "string") return err;
	if (err && typeof err === "object") {
		const record = err as Record<string, unknown>;
		if (typeof record.data === "object" && record.data !== null) {
			const data = record.data as Record<string, unknown>;
			if (typeof data.error === "object" && data.error !== null) {
				const nested = data.error as Record<string, unknown>;
				if (typeof nested.message === "string" && nested.message.trim()) return nested.message;
			}
			if (typeof data.message === "string" && data.message.trim()) return data.message;
		}
		if (typeof record.message === "string" && record.message.trim()) return record.message;
	}
	return "Login status check failed.";
}

export function classifyLoginPollError(
	err: unknown,
	consecutiveFailures: number,
	maxFailures: number = DEFAULT_MAX_CONSECUTIVE_POLL_FAILURES,
): LoginPollErrorDecision {
	const message = extractPollErrorMessage(err);
	const status =
		err && typeof err === "object" && typeof (err as { status?: unknown }).status === "number"
			? ((err as { status: number }).status ?? 0)
			: 0;
	const lower = message.toLowerCase();
	const isSessionTerminal =
		lower.includes("expired") ||
		lower.includes("no matching qwenwork login session") ||
		lower.includes("nonce mismatch") ||
		(lower.includes("challenge") && lower.includes("mismatch")) ||
		lower.includes("replaced or cancelled") ||
		status === 401 ||
		status === 403;

	if (isSessionTerminal || consecutiveFailures >= maxFailures) {
		return { fatal: true, message };
	}
	return { fatal: false, message };
}

export function formatLoginCountdown(remainingSeconds: number): string {
	const clamped = Math.max(0, Math.floor(remainingSeconds));
	const minutes = Math.floor(clamped / 60);
	const seconds = clamped % 60;
	return `${minutes}:${String(seconds).padStart(2, "0")}`;
}