import { Button } from "@/components/ui/button";
import { Label } from "@/components/ui/label";
import { ModelSelector } from "@/components/ui/modelSelector";
import { getErrorMessage, useAppDispatch } from "@/lib/store";
import {
	providersApi,
	useGetProviderAccountQuery,
	useProviderAccountActionMutation,
	useRefreshProviderModelsMutation,
} from "@/lib/store/apis/providersApi";
import type { ModelProvider } from "@/lib/types/config";
import { useEffect, useRef, useState } from "react";

const POLL_INTERVAL_MS = 2500;

export default function DoubaoWorkAccount({ provider, canUpdate }: { provider: ModelProvider; canUpdate: boolean }) {
	const {
		data,
		error: statusError,
		refetch,
	} = useGetProviderAccountQuery(provider.name, { pollingInterval: 5000, skipPollingIfUnfocused: true });
	const dispatch = useAppDispatch();
	const [refreshModels, { isLoading: isRefreshingModels }] = useRefreshProviderModelsMutation();
	const [action, { isLoading }] = useProviderAccountActionMutation();

	const [model, setModel] = useState("");
	const [error, setError] = useState("");
	const [activeOp, setActiveOp] = useState<string | null>(null);
	const [qr, setQr] = useState<{ session_id: string; url: string } | null>(null);
	const [qrState, setQrState] = useState("");
	const [cookie, setCookie] = useState("");
	const pollInFlightRef = useRef(false);
	const creditsRequestedFor = useRef<string | null>(null);

	useEffect(() => {
		if (data?.connected !== undefined) dispatch(providersApi.util.invalidateTags(["Models"]));
	}, [data?.connected, data?.identity, dispatch]);

	useEffect(() => {
		if (!data?.connected || data.credits) return;
		const key = data.identity ?? "";
		if (creditsRequestedFor.current === key) return;
		creditsRequestedFor.current = key;
		void action({ provider: provider.name, action: "credits" })
			.unwrap()
			.then(() => refetch())
			.catch(() => {});
	}, [data?.connected, data?.credits, data?.identity, action, provider.name, refetch]);

	useEffect(() => {
		if (!qr) return;
		const timer = window.setInterval(() => {
			if (pollInFlightRef.current) return;
			pollInFlightRef.current = true;
			void action({ provider: provider.name, action: "login/poll", session_id: qr.session_id })
				.unwrap()
				.then(async (result) => {
					const status = result.status ?? "pending";
					setQrState(status);
					if (status === "completed") {
						setQr(null);
						setQrState("");
						creditsRequestedFor.current = null;
						await refetch();
					} else if (status === "expired" || status === "canceled" || status === "failed") {
						setError(result.error ?? `QR login ${status}; refresh the QR code and scan again.`);
						setQr(null);
						setQrState("");
					}
				})
				.catch((err) => {
					setError(getErrorMessage(err));
					setQr(null);
					setQrState("");
				})
				.finally(() => {
					pollInFlightRef.current = false;
				});
		}, POLL_INTERVAL_MS);
		return () => window.clearInterval(timer);
	}, [qr, action, provider.name, refetch]);

	const run = async (operation: "detect" | "disconnect" | "credits" | "checkin") => {
		setError("");
		setActiveOp(operation);
		try {
			await action({ provider: provider.name, action: operation }).unwrap();
			if (operation === "disconnect") {
				setQr(null);
				setCookie("");
				creditsRequestedFor.current = null;
			}
			await refetch();
		} catch (err) {
			setError(getErrorMessage(err));
		} finally {
			setActiveOp(null);
		}
	};

	const startQrLogin = async () => {
		setError("");
		setActiveOp("login");
		try {
			const result = await action({ provider: provider.name, action: "login" }).unwrap();
			if (result.session_id && result.url) {
				setQr({ session_id: result.session_id, url: result.url });
				setQrState("pending");
			} else {
				setError("QR login did not return a QR code.");
			}
		} catch (err) {
			setError(getErrorMessage(err));
		} finally {
			setActiveOp(null);
		}
	};

	const importCookie = async () => {
		setError("");
		setActiveOp("import");
		try {
			await action({ provider: provider.name, action: "import", cookie: cookie.trim() }).unwrap();
			setCookie("");
			creditsRequestedFor.current = null;
			await refetch();
		} catch (err) {
			setError(getErrorMessage(err));
		} finally {
			setActiveOp(null);
		}
	};

	return (
		<section className="space-y-4 rounded-lg border p-4" data-testid="doubaowork-account-panel">
			<div>
				<h2 className="text-lg font-medium">Doubao Work account</h2>
				<p className="text-muted-foreground text-sm">
					Connect your Doubao Work （豆包工作） account by scanning the QR code with the Doubao app, or paste the Cookie header from a
					signed-in doubao.com browser session. Models and quota depend on your account plan. Requests run one at a time on the account and
					use its work-mode quota.
				</p>
			</div>
			<p role="status" data-testid="doubaowork-account-status">
				{data?.connected ? `Connected${data.identity ? ` · ${data.identity}` : ""}` : "Disconnected"}
				{data?.token_encrypted ? " · Credential encrypted at rest" : ""}
			</p>

			<div className="space-y-2">
				<div className="flex items-center justify-between">
					<Label htmlFor="doubaowork-model">Available models</Label>
					<Button
						variant="outline"
						size="sm"
						disabled={!canUpdate || !data?.connected || isRefreshingModels}
						data-testid="doubaowork-refresh-models"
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
					inputId="doubaowork-model"
					provider={provider.name}
					value={model}
					onChange={setModel}
					data-testid="doubaowork-model"
				/>
			</div>

			<div className="flex flex-wrap gap-2">
				<Button disabled={!canUpdate || isLoading} onClick={startQrLogin} data-testid="doubaowork-qr-login">
					{qr ? "Refresh QR code" : data?.connected ? "Reauthorize with QR code" : "Scan QR code to sign in"}
				</Button>
				<Button variant="outline" disabled={!canUpdate || isLoading} onClick={() => run("detect")} data-testid="doubaowork-detect">
					Detect account
				</Button>
				<Button variant="outline" disabled={!canUpdate || isLoading} onClick={() => run("disconnect")} data-testid="doubaowork-disconnect">
					Disconnect
				</Button>
			</div>

			{qr && (
				<div className="space-y-2" data-testid="doubaowork-qr-panel">
					{/* QR image is a data URI returned by the gateway. */}
					<img src={qr.url} alt="Doubao Work sign-in QR code" width={192} height={192} data-testid="doubaowork-qr-image" />
					<p className="text-muted-foreground text-sm" data-testid="doubaowork-qr-state">
						{qrState === "scanned"
							? "Scanned. Confirm sign-in in the Doubao app."
							: "Scan with the Doubao app and confirm. The code expires in about 3 minutes."}
					</p>
				</div>
			)}

			<div className="space-y-2">
				<Label htmlFor="doubaowork-cookie">Or paste the Cookie header from a signed-in doubao.com session</Label>
				<textarea
					id="doubaowork-cookie"
					className="border-input bg-background flex min-h-20 w-full rounded-md border px-3 py-2 text-sm"
					value={cookie}
					onChange={(e) => setCookie(e.target.value)}
					disabled={!canUpdate}
					autoComplete="off"
					spellCheck={false}
					placeholder="sessionid=...; sessionid_ss=...; ..."
					data-testid="doubaowork-cookie"
				/>
				<Button
					variant="outline"
					disabled={!canUpdate || isLoading || !cookie.trim()}
					onClick={importCookie}
					data-testid="doubaowork-import-cookie"
				>
					{activeOp === "import" ? "Importing..." : "Import cookie"}
				</Button>
				<p className="text-muted-foreground text-xs">
					The cookie is validated against doubao.com, then stored locally (encrypted when a credential cipher is configured). It is never
					shown again.
				</p>
			</div>

			<div className="space-y-3 rounded-md border p-3" data-testid="doubaowork-credits-panel">
				<div className="flex flex-wrap items-center justify-between gap-2">
					<div>
						<p className="text-sm font-medium">Quota &amp; daily check-in</p>
						<p className="text-muted-foreground text-sm" data-testid="doubaowork-credits">
							{!data?.connected
								? "Connect Doubao Work to view remaining quota."
								: data.credits?.error
									? `Quota unavailable: ${data.credits.error}`
									: data.credits
										? `${data.credits.plan ? `${data.credits.plan} · ` : ""}Remaining ${data.credits.remain.toLocaleString()} / ${data.credits.total.toLocaleString()} · Used ${data.credits.used.toLocaleString()}`
										: activeOp === "credits"
											? "Loading quota..."
											: "Quota not loaded yet."}
						</p>
					</div>
					<div className="flex flex-wrap gap-2">
						<Button
							type="button"
							variant="outline"
							size="sm"
							disabled={!canUpdate || !data?.connected || isLoading}
							onClick={() => run("credits")}
							data-testid="doubaowork-refresh-credits"
						>
							{activeOp === "credits" ? "Refreshing..." : "Refresh quota"}
						</Button>
						<Button
							type="button"
							variant="outline"
							size="sm"
							disabled={!canUpdate || !data?.connected || isLoading}
							onClick={() => run("checkin")}
							data-testid="doubaowork-checkin"
						>
							{activeOp === "checkin" ? "Checking..." : "Check-in status"}
						</Button>
					</div>
				</div>
				{data?.doubao_quota && data.doubao_quota.length > 0 && (
					<ul className="space-y-1 text-sm" data-testid="doubaowork-quota-windows">
						{data.doubao_quota.map((window) => (
							<li key={window.name} className="flex flex-wrap justify-between gap-2">
								<span>{window.name}</span>
								<span className="text-muted-foreground">
									{window.display ??
										(window.total !== undefined
											? `${(window.remain ?? 0).toLocaleString()} / ${window.total.toLocaleString()} remaining`
											: "")}
									{window.percent !== undefined ? ` · ${window.percent}% used` : ""}
									{window.ends_at ? ` · resets ${new Date(window.ends_at).toLocaleString()}` : ""}
									{window.note ? ` · ${window.note}` : ""}
								</span>
							</li>
						))}
					</ul>
				)}
				{data?.checkin && (
					<p className="text-muted-foreground text-xs" data-testid="doubaowork-checkin-status">
						{`Daily check-in: ${data.checkin.last_status || "not checked"}`}
						{data.checkin.last_message ? ` · ${data.checkin.last_message}` : ""}
						{" · Read-only here; claim in the Doubao app or on doubao.com."}
					</p>
				)}
			</div>

			{Boolean(error || data?.error || statusError) && (
				<p role="alert" className="text-destructive text-sm" data-testid="doubaowork-error">
					{error || data?.error || getErrorMessage(statusError)}
				</p>
			)}
		</section>
	);
}