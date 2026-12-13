import { Alert, AlertDescription, AlertTitle } from "@/components/ui/alert";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { ModelSelector } from "@/components/ui/modelSelector";
import { getErrorMessage, useAppDispatch } from "@/lib/store";
import {
	providersApi,
	type QwenWorkModelProbeResult,
	type QwenWorkWasmStatus,
	useGetProviderAccountQuery,
	useProviderAccountActionMutation,
	useRefreshProviderModelsMutation,
	useUpdateProviderMutation,
} from "@/lib/store/apis/providersApi";
import type { LocalAccountConfig, ModelProvider } from "@/lib/types/config";
import { qwenWorkImportTokenSchema, qwenWorkSettingsSchema } from "@/lib/types/schemas";
import { zodResolver } from "@hookform/resolvers/zod";
import { Check, Copy, ExternalLink, RefreshCw, ShieldAlert, ShieldCheck } from "lucide-react";
import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { useForm } from "react-hook-form";
import { z } from "zod";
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
import { buildProviderUpdatePayload } from "./utils";

type QwenWorkSettings = z.infer<typeof qwenWorkSettingsSchema>;
type QwenWorkImportValues = z.infer<typeof qwenWorkImportTokenSchema>;

const POLL_INTERVAL_MS = 2000;

export default function QwenWorkAccount({ provider, canUpdate }: { provider: ModelProvider; canUpdate: boolean }) {
	const {
		data,
		error: statusError,
		refetch,
	} = useGetProviderAccountQuery(provider.name, { pollingInterval: 2000, skipPollingIfUnfocused: true });
	const dispatch = useAppDispatch();
	const [refreshModels, { isLoading: isRefreshingModels }] = useRefreshProviderModelsMutation();
	const [action, { isLoading: isActionLoading }] = useProviderAccountActionMutation();
	const [updateProvider, { isLoading: isSavingSettings }] = useUpdateProviderMutation();

	const [model, setModel] = useState("");
	const [error, setError] = useState("");
	const [activeOp, setActiveOp] = useState<string | null>(null);
	const [copiedUrl, setCopiedUrl] = useState(false);

	// PKCE login modal state
	const [loginOpen, setLoginOpen] = useState(false);
	const [loginSession, setLoginSession] = useState<{
		session_id: string;
		url: string;
		expires_in?: number;
		expires_at_ms?: number;
	} | null>(null);
	const [loginPollState, setLoginPollState] = useState<string>("");
	const [loginWarning, setLoginWarning] = useState("");
	const [loginError, setLoginError] = useState("");
	const [loginRemainingSec, setLoginRemainingSec] = useState<number>(0);
	const pollInFlightRef = useRef(false);
	const pollFailuresRef = useRef(0);

	// Manual token import modal state
	const [importOpen, setImportOpen] = useState(false);
	const [importError, setImportError] = useState("");

	// One-shot WASM check override result & latest probe results
	const [wasmCheckOverride, setWasmCheckOverride] = useState<QwenWorkWasmStatus | null>(null);
	const [probeResults, setProbeResults] = useState<QwenWorkModelProbeResult[] | null>(null);

	const creditsRequestedFor = useRef<string | null>(null);

	const settingsForm = useForm<QwenWorkSettings>({
		resolver: zodResolver(qwenWorkSettingsSchema),
		defaultValues: {
			wasm_path: provider.local_account_config?.wasm_path ?? "",
			origin: provider.local_account_config?.origin ?? "",
			client_version: provider.local_account_config?.client_version ?? "",
			release_version: provider.local_account_config?.release_version ?? "",
			wasm_pool_size: provider.local_account_config?.wasm_pool_size,
			model_cooldown_seconds: provider.local_account_config?.model_cooldown_seconds,
		},
	});

	const importForm = useForm<QwenWorkImportValues>({
		resolver: zodResolver(qwenWorkImportTokenSchema),
		defaultValues: {
			access_token: "",
			refresh_token: "",
			uid: "",
			origin: provider.local_account_config?.origin ?? "",
		},
	});

	useEffect(() => {
		if (!settingsForm.formState.isDirty) {
			settingsForm.reset({
				wasm_path: provider.local_account_config?.wasm_path ?? "",
				origin: provider.local_account_config?.origin ?? "",
				client_version: provider.local_account_config?.client_version ?? "",
				release_version: provider.local_account_config?.release_version ?? "",
				wasm_pool_size: provider.local_account_config?.wasm_pool_size,
				model_cooldown_seconds: provider.local_account_config?.model_cooldown_seconds,
			});
		}
	}, [provider.local_account_config, settingsForm]);

	useEffect(() => {
		if (data?.connected !== undefined) {
			dispatch(providersApi.util.invalidateTags(["Models"]));
		}
	}, [data?.connected, data?.identity, data?.login_state, dispatch]);

	useEffect(() => {
		if (!data?.connected || data.credits) return;
		const key = `${data.identity ?? ""}:${data.expires_at ?? ""}`;
		if (creditsRequestedFor.current === key) return;
		creditsRequestedFor.current = key;
		void action({ provider: provider.name, action: "credits" })
			.unwrap()
			.then(() => refetch())
			.catch(() => {});
	}, [data?.connected, data?.credits, data?.identity, data?.expires_at, action, provider.name, refetch]);

	const pollOnce = useCallback(
		async (sessionId: string, options?: { manual?: boolean }) => {
			if (pollInFlightRef.current) return;
			if (options?.manual) {
				pollFailuresRef.current = 0;
				setLoginError("");
				setLoginWarning("");
				setLoginPollState("pending");
			}
			pollInFlightRef.current = true;
			try {
				const res = await action({
					provider: provider.name,
					action: "login/poll",
					session_id: sessionId,
				}).unwrap();
				pollFailuresRef.current = 0;
				setLoginWarning("");
				setLoginError("");
				const nextStatus = res.status ?? res.account?.login_state ?? "pending";
				setLoginPollState(nextStatus);
				if (nextStatus === "completed" || res.account?.connected) {
					setLoginOpen(false);
					setLoginSession(null);
					setLoginError("");
					setLoginWarning("");
					await refetch();
				}
			} catch (err) {
				pollFailuresRef.current += 1;
				const parsedMessage = getErrorMessage(err);
				const decision = classifyLoginPollError(
					typeof err === "object" && err !== null ? { ...(err as Record<string, unknown>), message: parsedMessage } : parsedMessage,
					pollFailuresRef.current,
				);
				if (decision.fatal) {
					setLoginWarning("");
					setLoginError(decision.message || parsedMessage);
					setLoginPollState("failed");
				} else {
					setLoginWarning(`Temporary poll failure (${pollFailuresRef.current}/5), retrying: ${decision.message || parsedMessage}`);
				}
			} finally {
				pollInFlightRef.current = false;
			}
		},
		[action, provider.name, refetch],
	);

	useEffect(() => {
		if (!loginOpen || !loginSession?.session_id) return;
		if (loginError || loginPollState === "completed" || loginPollState === "failed") return;
		const timer = window.setInterval(() => {
			void pollOnce(loginSession.session_id);
		}, POLL_INTERVAL_MS);
		return () => {
			window.clearInterval(timer);
		};
	}, [loginOpen, loginSession?.session_id, loginError, loginPollState, pollOnce]);

	useEffect(() => {
		if (!loginOpen || !loginSession?.session_id || !loginSession.expires_at_ms) return;
		if (loginError || loginPollState === "completed" || loginPollState === "failed") return;
		const expiresAtMs = loginSession.expires_at_ms;
		const updateCountdown = () => {
			const rem = Math.max(0, Math.ceil((expiresAtMs - Date.now()) / 1000));
			setLoginRemainingSec(rem);
			if (rem <= 0) {
				setLoginWarning("");
				setLoginError("Authorization session timed out. Click Start again to generate a new link.");
				setLoginPollState("failed");
			}
		};
		updateCountdown();
		const timer = window.setInterval(updateCountdown, 1000);
		return () => {
			window.clearInterval(timer);
		};
	}, [loginOpen, loginSession?.session_id, loginSession?.expires_at_ms, loginError, loginPollState]);

	const startLoginFlow = async () => {
		setError("");
		setLoginError("");
		setLoginWarning("");
		pollFailuresRef.current = 0;
		setLoginPollState("starting");
		setLoginSession(null);
		setLoginRemainingSec(0);
		setCopiedUrl(false);
		setLoginOpen(true);
		setActiveOp("login");
		try {
			const originVal = settingsForm.getValues("origin")?.trim();
			const res = await action({
				provider: provider.name,
				action: "login",
				...(originVal ? { origin: originVal } : {}),
			}).unwrap();
			if (res.session_id && res.url) {
				const expiresInSec = typeof res.expires_in === "number" && res.expires_in > 0 ? res.expires_in : 300;
				setLoginSession({
					session_id: res.session_id,
					url: res.url,
					expires_in: res.expires_in,
					expires_at_ms: Date.now() + expiresInSec * 1000,
				});
				setLoginRemainingSec(expiresInSec);
				setLoginPollState("pending");
			} else {
				setLoginError("Server did not return a QwenWork login URL or session ID.");
				setLoginPollState("failed");
			}
		} catch (err) {
			setLoginError(getErrorMessage(err));
			setLoginPollState("failed");
		} finally {
			setActiveOp(null);
		}
	};

	const runSimpleAction = async (
		operation: "disconnect" | "credits" | "checkin" | "models/probe" | "fingerprint/rotate" | "wasm/check",
	) => {
		setError("");
		setActiveOp(operation);
		try {
			if (operation === "wasm/check") {
				const overridePath = settingsForm.getValues("wasm_path").trim();
				const res = await action({
					provider: provider.name,
					action: "wasm/check",
					...(overridePath ? { wasm_path: overridePath } : {}),
				}).unwrap();
				if (res.status) {
					setWasmCheckOverride({
						status: res.status,
						path: res.path,
						sha256: res.sha256,
						client_version: res.client_version,
						release_version: res.release_version,
						version_source: res.version_source,
						pool_size: res.pool_size,
						compile_ms: res.compile_ms,
						error: res.error,
						missing_imports: res.missing_imports,
						unexpected_imports: res.unexpected_imports,
						missing_exports: res.missing_exports,
						signature_mismatches: res.signature_mismatches,
					});
				}
				await refetch();
				return;
			}

			if (operation === "models/probe") {
				const res = await action({
					provider: provider.name,
					action: "models/probe",
				}).unwrap();
				if (Array.isArray(res.results)) {
					setProbeResults(res.results);
				}
				await refetch();
				return;
			}

			await action({ provider: provider.name, action: operation }).unwrap();
			if (operation === "disconnect") {
				setLoginSession(null);
				setLoginOpen(false);
				setProbeResults(null);
				setWasmCheckOverride(null);
				creditsRequestedFor.current = null;
			}
			await refetch();
		} catch (err) {
			setError(getErrorMessage(err));
		} finally {
			setActiveOp(null);
		}
	};

	const handleImportSubmit = importForm.handleSubmit(async (values) => {
		setImportError("");
		setActiveOp("import");
		try {
			await action({
				provider: provider.name,
				action: "import",
				access_token: values.access_token.trim(),
				...(values.refresh_token.trim() ? { refresh_token: values.refresh_token.trim() } : {}),
				...(values.uid.trim() ? { uid: values.uid.trim() } : {}),
				...(values.origin.trim() ? { origin: values.origin.trim() } : {}),
			}).unwrap();
			importForm.reset({
				access_token: "",
				refresh_token: "",
				uid: "",
				origin: settingsForm.getValues("origin") ?? "",
			});
			setImportOpen(false);
			await refetch();
		} catch (err) {
			setImportError(getErrorMessage(err));
		} finally {
			setActiveOp(null);
		}
	});

	const handleSaveSettings = settingsForm.handleSubmit(async (values) => {
		setError("");
		try {
			const localConfig: LocalAccountConfig = {
				...(provider.local_account_config ?? {}),
			};
			localConfig.wasm_path = values.wasm_path.trim();
			localConfig.origin = values.origin.trim();
			localConfig.client_version = values.client_version.trim();
			localConfig.release_version = values.release_version.trim();
			if (values.wasm_pool_size !== undefined) {
				localConfig.wasm_pool_size = values.wasm_pool_size;
			} else {
				delete localConfig.wasm_pool_size;
			}
			if (values.model_cooldown_seconds !== undefined) {
				localConfig.model_cooldown_seconds = values.model_cooldown_seconds;
			} else {
				delete localConfig.model_cooldown_seconds;
			}
			await updateProvider(buildProviderUpdatePayload(provider, { local_account_config: localConfig })).unwrap();
			setWasmCheckOverride(null);
			await refetch();
		} catch (err) {
			setError(getErrorMessage(err));
		}
	});

	const effectiveWasm = wasmCheckOverride ?? data?.wasm;
	const wasmPresentation = useMemo(() => describeWasmStatus(effectiveWasm), [effectiveWasm]);
	const creditsPresentation = useMemo(() => formatCreditsSummary(data?.credits), [data?.credits]);
	const checkinPresentation = useMemo(() => formatQwenCheckinStatus(data?.checkin), [data?.checkin]);

	const modelHealthRows = useMemo(() => {
		const merged = new Map<string, QwenWorkModelProbeResult>();
		if (data?.model_health) {
			for (const [k, v] of Object.entries(data.model_health)) {
				merged.set(v.model || k, v);
			}
		}
		if (probeResults) {
			for (const item of probeResults) {
				merged.set(item.model, item);
			}
		}
		return Array.from(merged.values());
	}, [data?.model_health, probeResults]);

	const expiresLabel = formatSafeTimestamp(data?.expires_at);
	const abiDiffEntries = [
		{ label: "Missing imports", items: effectiveWasm?.missing_imports },
		{ label: "Unexpected imports", items: effectiveWasm?.unexpected_imports },
		{ label: "Missing exports", items: effectiveWasm?.missing_exports },
		{ label: "Signature mismatches", items: effectiveWasm?.signature_mismatches },
	].filter((entry) => Array.isArray(entry.items) && entry.items.length > 0);

	return (
		<section className="space-y-4 rounded-lg border p-4" data-testid="provider-account-panel">
			<div className="flex flex-wrap items-start justify-between gap-2">
				<div>
					<h2 className="text-lg font-medium">QwenWork account</h2>
					<p className="text-muted-foreground text-sm">
						Authorize your QwenWork account via PKCE browser sign-in or import an existing token, and verify the local WASM signer.
					</p>
				</div>
				{data?.token_encrypted !== undefined && (
					<Badge variant={data.token_encrypted ? "success" : "warning"} data-testid="qwenwork-token-encryption" className="gap-1">
						{data.token_encrypted ? <ShieldCheck className="h-3 w-3" /> : <ShieldAlert className="h-3 w-3" />}
						{data.token_encrypted ? "Encrypted at rest" : "Plaintext storage (0600)"}
					</Badge>
				)}
			</div>

			<p role="status" className="text-sm" data-testid="provider-account-status">
				{data?.connected ? `Connected${data.identity ? ` · ${data.identity}` : ""}` : "Disconnected"}
				{expiresLabel ? ` · Token expires ${expiresLabel}` : ""}
				{data?.login_state === "pending" ? " · Waiting for sign-in" : ""}
			</p>

			<div className="space-y-2">
				<div className="flex items-center justify-between">
					<Label htmlFor="account-model">Available models</Label>
					<Button
						type="button"
						variant="outline"
						size="sm"
						disabled={!canUpdate || !data?.connected || isRefreshingModels}
						data-testid="provider-account-refresh-models"
						onClick={async () => {
							setError("");
							try {
								await refreshModels(provider.name).unwrap();
							} catch (err) {
								setError(getErrorMessage(err));
							}
						}}
					>
						Refresh models
					</Button>
				</div>
				<ModelSelector
					inputId="account-model"
					provider={provider.name}
					value={model}
					onChange={setModel}
					data-testid="provider-account-model"
				/>
			</div>

			<div className="flex flex-wrap gap-2">
				<Button type="button" disabled={!canUpdate || isActionLoading} onClick={startLoginFlow} data-testid="provider-account-connect">
					{data?.connected ? "Reauthorize" : "Sign in with QwenWork"}
				</Button>
				<Button
					type="button"
					variant="outline"
					disabled={!canUpdate || isActionLoading}
					onClick={() => {
						setImportError("");
						setImportOpen(true);
					}}
					data-testid="qwenwork-import-open"
				>
					Import token
				</Button>
				<Button
					type="button"
					variant="outline"
					disabled={!canUpdate || isActionLoading}
					onClick={() => runSimpleAction("disconnect")}
					data-testid="provider-account-disconnect"
				>
					Disconnect
				</Button>
			</div>

			{/* WASM Status & Diagnostics */}
			<div className="space-y-3 rounded-md border p-3" data-testid="qwenwork-wasm-panel">
				<div className="flex flex-wrap items-center justify-between gap-2">
					<div className="flex flex-wrap items-center gap-2">
						<p className="text-sm font-medium">WASM signer</p>
						<Badge variant={wasmPresentation.badgeVariant} data-testid="qwenwork-wasm-status">
							{wasmPresentation.stateLabel}
						</Badge>
						<span className="text-muted-foreground text-xs" data-testid="qwenwork-wasm-version-source">
							{effectiveWasm?.client_version ? `v${effectiveWasm.client_version}` : "No version"}
							{effectiveWasm?.release_version ? ` (${effectiveWasm.release_version})` : ""} · {wasmPresentation.versionSourceLabel}
						</span>
					</div>
					<Button
						type="button"
						variant="outline"
						size="sm"
						disabled={!canUpdate || isActionLoading}
						onClick={() => runSimpleAction("wasm/check")}
						data-testid="qwenwork-wasm-check"
					>
						<RefreshCw className="mr-1 h-3.5 w-3.5" />
						{activeOp === "wasm/check" ? "Checking..." : "Check WASM"}
					</Button>
				</div>

				{effectiveWasm && (
					<div className="text-muted-foreground grid gap-1 text-xs">
						{effectiveWasm.path && (
							<p className="truncate" title={effectiveWasm.path}>
								Path: <code>{effectiveWasm.path}</code>
							</p>
						)}
						<div className="flex flex-wrap gap-x-4 gap-y-1">
							{effectiveWasm.sha256 && (
								<span>
									SHA-256: <code>{effectiveWasm.sha256.slice(0, 12)}</code>
								</span>
							)}
							{typeof effectiveWasm.pool_size === "number" && effectiveWasm.pool_size > 0 && (
								<span>Pool size: {effectiveWasm.pool_size}</span>
							)}
							{typeof effectiveWasm.compile_ms === "number" && effectiveWasm.compile_ms >= 0 && (
								<span>Compile: {effectiveWasm.compile_ms} ms</span>
							)}
						</div>
					</div>
				)}

				{wasmPresentation.guidanceTitle && wasmPresentation.guidanceVariant && (
					<Alert variant={wasmPresentation.guidanceVariant} data-testid="qwenwork-wasm-guidance">
						<AlertTitle>{wasmPresentation.guidanceTitle}</AlertTitle>
						{wasmPresentation.guidanceDescription && <AlertDescription>{wasmPresentation.guidanceDescription}</AlertDescription>}
					</Alert>
				)}

				{abiDiffEntries.length > 0 && (
					<div className="bg-muted/40 space-y-1 rounded border p-2 text-xs" data-testid="qwenwork-wasm-abi-diff">
						{abiDiffEntries.map((entry) => (
							<p key={entry.label}>
								<span className="font-medium">{entry.label}:</span> <code>{entry.items?.join(", ")}</code>
							</p>
						))}
					</div>
				)}
			</div>

			{/* Credits, Wallets & Daily Claim */}
			<div className="space-y-3 rounded-md border p-3" data-testid="provider-account-credits-panel">
				<div className="flex flex-wrap items-center justify-between gap-2">
					<div className="space-y-1">
						<p className="text-sm font-medium">Credits &amp; wallets</p>
						<p
							className={creditsPresentation.isError ? "text-destructive text-sm" : "text-muted-foreground text-sm"}
							data-testid="provider-account-credits"
						>
							{!data?.connected
								? "Connect QwenWork to view credits and wallets."
								: activeOp === "credits" && !data.credits
									? "Loading credits..."
									: creditsPresentation.text}
						</p>
					</div>
					<div className="flex flex-wrap gap-2">
						<Button
							type="button"
							variant="outline"
							size="sm"
							disabled={!canUpdate || !data?.connected || isActionLoading}
							onClick={() => runSimpleAction("credits")}
							data-testid="provider-account-refresh-credits"
						>
							{activeOp === "credits" ? "Refreshing..." : "Refresh credits"}
						</Button>
						<Button
							type="button"
							variant="outline"
							size="sm"
							disabled={!canUpdate || !data?.connected || isActionLoading}
							onClick={() => runSimpleAction("checkin")}
							data-testid="provider-account-checkin"
						>
							{activeOp === "checkin" ? "Claiming..." : "Claim daily credits"}
						</Button>
					</div>
				</div>

				{data?.checkin && (
					<p
						className={checkinPresentation.tone === "error" ? "text-destructive text-xs" : "text-muted-foreground text-xs"}
						data-testid="provider-account-checkin-status"
					>
						{`Daily claim: ${checkinPresentation.label}`}
						{data.checkin.last_date ? ` (${data.checkin.last_date})` : ""}
						{checkinPresentation.detail ? ` · ${checkinPresentation.detail}` : ""}
					</p>
				)}

				{data?.connected && (
					<div className="space-y-1.5" data-testid="qwenwork-wallets-list">
						{Array.isArray(data.wallets) && data.wallets.length > 0 ? (
							data.wallets.map((wallet, idx) => {
								const validity = formatWalletValidity(wallet.valid_from, wallet.valid_to);
								const label = wallet.name?.trim() || wallet.kind?.trim() || wallet.id?.trim() || `Wallet ${idx + 1}`;
								return (
									<div
										key={wallet.id || `${wallet.kind}-${idx}`}
										className="flex flex-wrap items-center justify-between gap-2 rounded border px-2.5 py-1.5 text-xs"
									>
										<div className="flex items-center gap-2">
											<span className="font-medium">{label}</span>
											{wallet.kind && wallet.name && <Badge variant="outline">{wallet.kind}</Badge>}
										</div>
										<div className="text-muted-foreground flex flex-wrap items-center gap-3">
											<span>Balance: {typeof wallet.balance === "number" ? wallet.balance.toLocaleString() : "—"}</span>
											{typeof wallet.frozen === "number" && wallet.frozen > 0 && <span>Frozen: {wallet.frozen.toLocaleString()}</span>}
											<Badge
												variant={
													validity.state === "expired" ? "destructive" : validity.state === "expiring_soon" ? "warning" : "secondary"
												}
											>
												{validity.label}
											</Badge>
										</div>
									</div>
								);
							})
						) : (
							<p className="text-muted-foreground text-xs">No wallet breakdown reported yet.</p>
						)}
					</div>
				)}
			</div>

			{/* Device Fingerprint */}
			<div className="space-y-2 rounded-md border p-3" data-testid="qwenwork-fingerprint-panel">
				<div className="flex flex-wrap items-center justify-between gap-2">
					<div>
						<p className="text-sm font-medium">Device fingerprint</p>
						<p className="text-muted-foreground text-xs" data-testid="qwenwork-fingerprint-summary">
							{data?.fingerprint
								? `ID: ${data.fingerprint.machine_id || "—"} · ${data.fingerprint.platform || data.fingerprint.os || "unknown"} (${data.fingerprint.arch || "?"}) · Rotated ${data.fingerprint.rotated ?? 0}×`
								: "Fingerprint will be generated when an account is connected."}
						</p>
					</div>
					<Button
						type="button"
						variant="outline"
						size="sm"
						disabled={!canUpdate || !data?.connected || isActionLoading}
						onClick={() => runSimpleAction("fingerprint/rotate")}
						data-testid="qwenwork-fingerprint-rotate"
					>
						{activeOp === "fingerprint/rotate" ? "Rotating..." : "Rotate fingerprint"}
					</Button>
				</div>
			</div>

			{/* Model Availability Probe */}
			<div className="space-y-3 rounded-md border p-3" data-testid="qwenwork-model-probe-panel">
				<div className="flex flex-wrap items-center justify-between gap-2">
					<div>
						<p className="text-sm font-medium">Model availability probe</p>
						<p className="text-muted-foreground text-xs">
							Sends a minimal non-streaming probe per tier to distinguish plan restrictions (403) from rate limits (429) and transport
							errors.
						</p>
					</div>
					<Button
						type="button"
						variant="outline"
						size="sm"
						disabled={!canUpdate || !data?.connected || isActionLoading}
						onClick={() => runSimpleAction("models/probe")}
						data-testid="qwenwork-models-probe"
					>
						{activeOp === "models/probe" ? "Probing..." : "Probe models"}
					</Button>
				</div>

				{modelHealthRows.length > 0 ? (
					<div className="space-y-1.5" data-testid="qwenwork-model-probe-results">
						{modelHealthRows.map((row) => {
							const presentation = formatModelProbeStatus(row.status);
							return (
								<div key={row.model} className="flex flex-wrap items-center justify-between gap-2 rounded border px-2.5 py-1.5 text-xs">
									<div className="flex flex-wrap items-center gap-2">
										<code className="font-medium">{row.model}</code>
										<Badge variant={presentation.variant}>{presentation.label}</Badge>
									</div>
									<div className="text-muted-foreground flex flex-wrap items-center gap-2">
										{typeof row.http_status === "number" && row.http_status > 0 && <span>HTTP {row.http_status}</span>}
										{typeof row.latency_ms === "number" && row.latency_ms > 0 && <span>{row.latency_ms} ms</span>}
										{row.message && (
											<span className="max-w-xs truncate" title={row.message}>
												{row.message}
											</span>
										)}
									</div>
								</div>
							);
						})}
					</div>
				) : (
					<p className="text-muted-foreground text-xs">No probe results yet.</p>
				)}
			</div>

			{/* Local Account Settings Form */}
			<form onSubmit={handleSaveSettings} className="space-y-3" data-testid="qwenwork-settings-form">
				<div className="grid gap-3 sm:grid-cols-2">
					<div className="space-y-1 sm:col-span-2">
						<Label htmlFor="qwenwork-wasm-path">WASM path (leave empty for local auto-discovery)</Label>
						<Input
							id="qwenwork-wasm-path"
							placeholder="/Applications/QwenWorkCN.app/Contents/Resources/qoder-auth-wasm/qoder_auth_wasm_bg.wasm"
							{...settingsForm.register("wasm_path")}
							disabled={!canUpdate}
							data-testid="qwenwork-wasm-path"
						/>
						{settingsForm.formState.errors.wasm_path && (
							<p className="text-destructive text-xs">{settingsForm.formState.errors.wasm_path.message}</p>
						)}
					</div>

					<div className="space-y-1">
						<Label htmlFor="qwenwork-origin">Origin (prod, daily, or https://...)</Label>
						<Input
							id="qwenwork-origin"
							placeholder="prod"
							{...settingsForm.register("origin")}
							disabled={!canUpdate}
							data-testid="qwenwork-origin"
						/>
						{settingsForm.formState.errors.origin && (
							<p className="text-destructive text-xs">{settingsForm.formState.errors.origin.message}</p>
						)}
					</div>

					<div className="space-y-1">
						<Label htmlFor="qwenwork-model-cooldown">Model 429 cooldown (seconds)</Label>
						<Input
							id="qwenwork-model-cooldown"
							type="number"
							min={0}
							placeholder="60"
							{...settingsForm.register("model_cooldown_seconds", {
								setValueAs: (value) => (value === "" || value === null || value === undefined ? undefined : Number(value)),
							})}
							disabled={!canUpdate}
							data-testid="qwenwork-model-cooldown"
						/>
						{settingsForm.formState.errors.model_cooldown_seconds && (
							<p className="text-destructive text-xs">{settingsForm.formState.errors.model_cooldown_seconds.message}</p>
						)}
					</div>

					<div className="space-y-1">
						<Label htmlFor="qwenwork-wasm-pool-size">WASM pool size (0 = auto)</Label>
						<Input
							id="qwenwork-wasm-pool-size"
							type="number"
							min={0}
							max={64}
							placeholder="Auto (min(CPU, 8))"
							{...settingsForm.register("wasm_pool_size", {
								setValueAs: (value) => (value === "" || value === null || value === undefined ? undefined : Number(value)),
							})}
							disabled={!canUpdate}
							data-testid="qwenwork-wasm-pool-size"
						/>
						{settingsForm.formState.errors.wasm_pool_size && (
							<p className="text-destructive text-xs">{settingsForm.formState.errors.wasm_pool_size.message}</p>
						)}
					</div>

					<div className="space-y-1">
						<Label htmlFor="qwenwork-client-version">Client version override (optional)</Label>
						<Input
							id="qwenwork-client-version"
							placeholder="2.5.2"
							{...settingsForm.register("client_version")}
							disabled={!canUpdate}
							data-testid="qwenwork-client-version"
						/>
						{settingsForm.formState.errors.client_version && (
							<p className="text-destructive text-xs">{settingsForm.formState.errors.client_version.message}</p>
						)}
					</div>

					<div className="space-y-1 sm:col-span-2">
						<Label htmlFor="qwenwork-release-version">Release version override (optional)</Label>
						<Input
							id="qwenwork-release-version"
							placeholder="2.5.2-26120904"
							{...settingsForm.register("release_version")}
							disabled={!canUpdate}
							data-testid="qwenwork-release-version"
						/>
						{settingsForm.formState.errors.release_version && (
							<p className="text-destructive text-xs">{settingsForm.formState.errors.release_version.message}</p>
						)}
					</div>
				</div>

				<Button type="submit" variant="outline" disabled={!canUpdate || isSavingSettings} data-testid="provider-account-save">
					{isSavingSettings ? "Saving..." : "Save account settings"}
				</Button>
			</form>

			{Boolean(error || data?.error || statusError) && (
				<p role="alert" className="text-destructive text-sm" data-testid="provider-account-error">
					{error || data?.error || getErrorMessage(statusError)}
				</p>
			)}

			{/* PKCE Login Dialog */}
			<Dialog
				open={loginOpen}
				onOpenChange={(open) => {
					setLoginOpen(open);
					if (!open) {
						setLoginError("");
						setLoginWarning("");
					}
				}}
			>
				<DialogContent data-testid="qwenwork-login-dialog">
					<DialogHeader>
						<DialogTitle>Sign in to QwenWork</DialogTitle>
						<DialogDescription>
							Open the authorization URL in your browser and complete sign-in. This window polls automatically for completion.
						</DialogDescription>
					</DialogHeader>
					<div className="space-y-3">
						{loginSession ? (
							<>
								<div className="flex items-center gap-2">
									<a
										href={loginSession.url}
										target="_blank"
										rel="noopener noreferrer"
										className="text-primary inline-flex items-center gap-1 text-sm break-all underline"
										data-testid="provider-account-login-link"
									>
										Open QwenWork authorization
										<ExternalLink className="h-3.5 w-3.5 shrink-0" />
									</a>
									<Button
										type="button"
										variant="outline"
										size="sm"
										aria-label="Copy authorization URL"
										onClick={async () => {
											await navigator.clipboard?.writeText(loginSession.url);
											setCopiedUrl(true);
											window.setTimeout(() => setCopiedUrl(false), 1500);
										}}
									>
										{copiedUrl ? <Check className="h-3.5 w-3.5" /> : <Copy className="h-3.5 w-3.5" />}
									</Button>
								</div>
								<p className="text-muted-foreground text-xs" data-testid="qwenwork-login-status">
									{loginPollState === "pending"
										? `Waiting for authorization in browser... (${formatLoginCountdown(loginRemainingSec)} remaining)`
										: loginPollState
											? `Authorization status: ${loginPollState}`
											: "Polling..."}
								</p>
							</>
						) : !loginError ? (
							<p className="text-muted-foreground text-sm" data-testid="qwenwork-login-status">
								Starting PKCE authorization session...
							</p>
						) : null}

						{loginWarning && !loginError && (
							<p role="status" className="text-xs text-amber-600 dark:text-amber-400" data-testid="qwenwork-login-warning">
								{loginWarning}
							</p>
						)}

						{loginError && (
							<p role="alert" className="text-destructive text-sm" data-testid="qwenwork-login-error">
								{loginError}
							</p>
						)}
					</div>
					<DialogFooter>
						{loginSession && (
							<Button
								type="button"
								variant="outline"
								disabled={isActionLoading || loginRemainingSec <= 0}
								onClick={() => void pollOnce(loginSession.session_id, { manual: true })}
								data-testid="qwenwork-login-poll-now"
							>
								Check status
							</Button>
						)}
						{loginError && (
							<Button type="button" onClick={startLoginFlow} disabled={isActionLoading}>
								Start again
							</Button>
						)}
						<Button type="button" variant="ghost" onClick={() => setLoginOpen(false)}>
							Cancel
						</Button>
					</DialogFooter>
				</DialogContent>
			</Dialog>

			{/* Manual Token Import Dialog */}
			<Dialog open={importOpen} onOpenChange={setImportOpen}>
				<DialogContent data-testid="qwenwork-import-dialog">
					<DialogHeader>
						<DialogTitle>Import QwenWork token</DialogTitle>
						<DialogDescription>
							Paste an existing QwenWork access token. Tokens are validated and stored locally without being echoed in responses.
						</DialogDescription>
					</DialogHeader>
					<form onSubmit={handleImportSubmit} className="space-y-3">
						<div className="space-y-1">
							<Label htmlFor="qwenwork-import-access">Access token</Label>
							<Input
								id="qwenwork-import-access"
								type="password"
								autoComplete="off"
								{...importForm.register("access_token")}
								data-testid="qwenwork-import-access"
							/>
							{importForm.formState.errors.access_token && (
								<p className="text-destructive text-xs">{importForm.formState.errors.access_token.message}</p>
							)}
						</div>
						<div className="space-y-1">
							<Label htmlFor="qwenwork-import-refresh">Refresh token (optional)</Label>
							<Input
								id="qwenwork-import-refresh"
								type="password"
								autoComplete="off"
								{...importForm.register("refresh_token")}
								data-testid="qwenwork-import-refresh"
							/>
							{importForm.formState.errors.refresh_token && (
								<p className="text-destructive text-xs">{importForm.formState.errors.refresh_token.message}</p>
							)}
						</div>
						<div className="grid gap-3 sm:grid-cols-2">
							<div className="space-y-1">
								<Label htmlFor="qwenwork-import-uid">UID (optional)</Label>
								<Input id="qwenwork-import-uid" autoComplete="off" {...importForm.register("uid")} data-testid="qwenwork-import-uid" />
								{importForm.formState.errors.uid && <p className="text-destructive text-xs">{importForm.formState.errors.uid.message}</p>}
							</div>
							<div className="space-y-1">
								<Label htmlFor="qwenwork-import-origin">Origin (optional)</Label>
								<Input
									id="qwenwork-import-origin"
									placeholder="prod"
									autoComplete="off"
									{...importForm.register("origin")}
									data-testid="qwenwork-import-origin"
								/>
								{importForm.formState.errors.origin && (
									<p className="text-destructive text-xs">{importForm.formState.errors.origin.message}</p>
								)}
							</div>
						</div>
						{importError && (
							<p role="alert" className="text-destructive text-sm" data-testid="qwenwork-import-error">
								{importError}
							</p>
						)}
						<DialogFooter>
							<Button type="button" variant="ghost" onClick={() => setImportOpen(false)}>
								Cancel
							</Button>
							<Button type="submit" disabled={!canUpdate || isActionLoading} data-testid="qwenwork-import-submit">
								{activeOp === "import" ? "Importing..." : "Import token"}
							</Button>
						</DialogFooter>
					</form>
				</DialogContent>
			</Dialog>
		</section>
	);
}