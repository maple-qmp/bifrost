import { expect, test } from "../../core/fixtures/base.fixture";

// All account operations are mocked: this suite never reads credentials or opens an OAuth grant.
test.describe("Local provider accounts", () => {
 test.use({ skipAutoLogin: true });
 for (const provider of ["chatgpt", "codebuddy"]) {
  test(`${provider} connects, reauthorizes, reports errors and disconnects`, async ({ page }) => {
   let connected = false;
   let loginState = "";
   let fail = false;
   const config = { name: provider, provider_status: "active", network_config: { base_url: "", default_request_timeout_in_seconds: 300, max_retries: 0, retry_backoff_initial: 500, retry_backoff_max: 5000 }, concurrency_and_buffer_size: { concurrency: 10, buffer_size: 10 }, keys: [] };
   await page.route("**/api/providers**", async (route) => {
    const path = new URL(route.request().url()).pathname;
    if (path.endsWith("/account/login")) {
     loginState = "pending";
     await route.fulfill({ json: { session_id: "mock-session", url: "https://auth.openai.com/mock-authorization" } }); return;
    }
    if (path.endsWith("/account/detect") || path.endsWith("/account/callback")) {
     if (fail) { await route.fulfill({ status: 400, json: { is_bifrost_error: false, status_code: 400, error: { message: "Mock authorization failed" } } }); return; }
     if (path.endsWith("/callback")) expect(route.request().postDataJSON()).toEqual({ session_id: "mock-session", url: "http://127.0.0.1:1455/auth/callback?code=mock&state=mock" });
     connected = true; loginState = "completed";
     await route.fulfill({ json: { connected, identity: "mock-account", login_state: loginState } }); return;
    }
    if (path.endsWith("/account")) {
     if (route.request().method() === "DELETE") { connected = false; loginState = ""; }
     await route.fulfill({ json: { connected, identity: connected ? "mock-account" : undefined, login_state: loginState } }); return;
    }
    if (path.endsWith("/keys")) { await route.fulfill({ json: { keys: [], total: 0 } }); return; }
    await route.fulfill({ json: path === "/api/providers" ? { providers: [config], total: 1 } : config });
   });
   await page.goto(`/workspace/providers?provider=${provider}`);
   await expect(page.getByTestId("provider-account-panel")).toBeVisible();
   await expect(page.getByTestId("provider-account-status")).toContainText("Disconnected");
   const connect = async () => {
    await page.getByTestId("provider-account-connect").click();
    if (provider === "chatgpt") {
     await expect(page.getByTestId("provider-account-login-link")).toHaveAttribute("href", "https://auth.openai.com/mock-authorization");
     await page.getByTestId("provider-account-callback").fill("http://127.0.0.1:1455/auth/callback?code=mock&state=mock");
     await page.getByTestId("provider-account-complete").click();
    }
   };
   if(provider === "codebuddy") {
    await page.getByTestId("provider-account-credential-file").fill("/tmp/mock-codebuddy.info");
    await page.getByTestId("provider-account-prompt-compat").click();
    const saved = page.waitForRequest((request) => new URL(request.url()).pathname === "/api/providers/codebuddy" && request.method() === "PUT");
    await page.getByTestId("provider-account-save").click();
    expect((await saved).postDataJSON().local_account_config).toEqual({credential_file:"/tmp/mock-codebuddy.info",prompt_compat:false});
   }
   await connect();
   await expect(page.getByTestId("provider-account-status")).toContainText("Connected");
   await connect();
   await expect(page.getByTestId("provider-account-status")).toContainText("Connected");
   fail = true;
   await connect();
   await expect(page.getByTestId("provider-account-error")).toContainText("Mock authorization failed");
   await page.getByTestId("provider-account-disconnect").click();
   await expect(page.getByTestId("provider-account-status")).toContainText("Disconnected");
  });
 }

 test("codebuddy displays credits, runs manual check-in, and saves auto check-in settings", async ({ page }) => {
  let creditsRemain = 1200;
  let checkinState = { auto_enabled: false, checkin_time: "09:00" } as Record<string, unknown>;
  const config = {
   name: "codebuddy",
   provider_status: "active",
   network_config: { base_url: "", default_request_timeout_in_seconds: 300, max_retries: 0, retry_backoff_initial: 500, retry_backoff_max: 5000 },
   concurrency_and_buffer_size: { concurrency: 10, buffer_size: 10 },
   keys: [],
  };
  await page.route("**/api/providers**", async (route) => {
   const path = new URL(route.request().url()).pathname;
   if (path.endsWith("/account/credits")) {
    await route.fulfill({ json: { connected: true, identity: "cb-user", credits: { remain: creditsRemain, used: 300, total: 1500 }, checkin: checkinState } });
    return;
   }
   if (path.endsWith("/account/checkin")) {
    creditsRemain = 1250;
    checkinState = { ...checkinState, last_date: "2026-11-27", last_status: "checked_in", last_message: "Checked in" };
    await route.fulfill({ json: { connected: true, identity: "cb-user", credits: { remain: creditsRemain, used: 300, total: 1550 }, checkin: checkinState } });
    return;
   }
   if (path.endsWith("/account")) {
    await route.fulfill({ json: { connected: true, identity: "cb-user", credits: { remain: creditsRemain, used: 300, total: 1500 }, checkin: checkinState } });
    return;
   }
   if (path.endsWith("/keys")) {
    await route.fulfill({ json: { keys: [], total: 0 } });
    return;
   }
   await route.fulfill({ json: path === "/api/providers" ? { providers: [config], total: 1 } : config });
  });
  await page.goto("/workspace/providers?provider=codebuddy");
  await expect(page.getByTestId("provider-account-credits")).toContainText("Remaining 1,200 / 1,500");
  await page.getByTestId("provider-account-checkin").click();
  await expect(page.getByTestId("provider-account-credits")).toContainText("Remaining 1,250");
  await expect(page.getByTestId("provider-account-checkin-status")).toContainText("Checked in");

  await page.getByTestId("provider-account-auto-checkin").click();
  await page.getByTestId("provider-account-checkin-time").fill("08:30");
  const saved = page.waitForRequest((request) => new URL(request.url()).pathname === "/api/providers/codebuddy" && request.method() === "PUT");
  await page.getByTestId("provider-account-save").click();
  expect((await saved).postDataJSON().local_account_config).toEqual({
   credential_file: "",
   prompt_compat: true,
   auto_checkin: true,
   checkin_time: "08:30",
  });
 });
});

async function mockWorkspaceShell(page: import("@playwright/test").Page) {
 await page.route("https://getbifrost.ai/**", (route) => route.fulfill({ json: { latest_version: "v1.0.0" } }));
 await page.route("https://*.qwenwork.cn/**", (route) => route.abort());
 await page.route("**/api/**", async (route) => {
  const path = new URL(route.request().url()).pathname;
  if (path === "/api/config") {
   await route.fulfill({
    json: {
     client_config: {},
     framework_config: {},
     is_db_connected: true,
     is_cache_connected: false,
     is_logs_connected: true,
     is_git_available: false,
     disable_onboarding: true,
     metadata: { onboarding_dismissed: true },
    },
   });
   return;
  }
  if (path === "/api/session/is-auth-enabled") {
   await route.fulfill({ json: { is_auth_enabled: false, has_valid_token: true } });
   return;
  }
  if (path === "/api/models" || path === "/api/models/base") {
   await route.fulfill({ json: { models: [], total: 0 } });
   return;
  }
  if (path === "/api/version") {
   await route.fulfill({ json: "v1.0.0-mock" });
   return;
  }
  await route.fulfill({ json: {} });
 });
}

test.describe("QwenWork local provider account", () => {
 test.use({ skipAutoLogin: true });

 const baseConfig = {
  name: "qwenwork",
  provider_status: "active",
  network_config: {
   base_url: "",
   default_request_timeout_in_seconds: 300,
   max_retries: 0,
   retry_backoff_initial: 500,
   retry_backoff_max: 5000,
  },
  concurrency_and_buffer_size: { concurrency: 10, buffer_size: 10 },
  keys: [],
 };

 test("completes PKCE login polling and disconnects without exposing tokens", async ({ page }) => {
  await mockWorkspaceShell(page);
  let connected = false;
  let pollCalls = 0;

  await page.route("**/api/providers**", async (route) => {
   const path = new URL(route.request().url()).pathname;
   if (path.endsWith("/account/login/poll")) {
    pollCalls += 1;
    expect(route.request().postDataJSON()).toEqual({ session_id: "qw-sess-1" });
    if (pollCalls === 1) {
     await route.fulfill({ json: { status: "pending", account: { connected: false, login_state: "pending" } } });
     return;
    }
    connected = true;
    await route.fulfill({
     json: {
      status: "completed",
      account: {
       connected: true,
       identity: "m***@example.com",
       token_encrypted: true,
       wasm: { status: "ready", client_version: "2.5.2", version_source: "asar" },
      },
     },
    });
    return;
   }
   if (path.endsWith("/account/login")) {
    await route.fulfill({
     json: {
      session_id: "qw-sess-1",
      url: "https://gateway.qwenwork.cn/device/selectAccounts?nonce=abc",
      expires_in: 300,
     },
    });
    return;
   }
   if (path.endsWith("/account/credits")) {
    await route.fulfill({ json: { connected, identity: "m***@example.com", credits: { remain: 500, used: 100, total: 600 } } });
    return;
   }
   if (path.endsWith("/account")) {
    if (route.request().method() === "DELETE") {
     connected = false;
    }
    await route.fulfill({
     json: {
      connected,
      identity: connected ? "m***@example.com" : undefined,
      token_encrypted: true,
      wasm: { status: "ready", client_version: "2.5.2", version_source: "asar" },
     },
    });
    return;
   }
   if (path.endsWith("/keys")) {
    await route.fulfill({ json: { keys: [], total: 0 } });
    return;
   }
   await route.fulfill({ json: path === "/api/providers" ? { providers: [baseConfig], total: 1 } : baseConfig });
  });

  await page.goto("/workspace/providers?provider=qwenwork");
  await expect(page.getByTestId("provider-account-panel")).toBeVisible();
  await expect(page.getByTestId("provider-account-status")).toContainText("Disconnected");

  await page.getByTestId("provider-account-connect").click();
  await expect(page.getByTestId("qwenwork-login-dialog")).toBeVisible();
  await expect(page.getByTestId("provider-account-login-link")).toHaveAttribute(
   "href",
   "https://gateway.qwenwork.cn/device/selectAccounts?nonce=abc",
  );

  // First manual poll returns pending; second completes and closes dialog.
  await page.getByTestId("qwenwork-login-poll-now").click();
  await expect(page.getByTestId("qwenwork-login-status")).toContainText("Waiting for authorization");

  await page.getByTestId("qwenwork-login-poll-now").click();
  await expect(page.getByTestId("qwenwork-login-dialog")).toBeHidden();
  await expect(page.getByTestId("provider-account-status")).toContainText("Connected · m***@example.com");
  await expect(page.getByTestId("qwenwork-token-encryption")).toContainText("Encrypted at rest");

  await page.getByTestId("provider-account-disconnect").click();
  await expect(page.getByTestId("provider-account-status")).toContainText("Disconnected");
 });

 test("imports token manually, shows errors, and omits any redeem entry", async ({ page }) => {
  await mockWorkspaceShell(page);
  let connected = false;
  let shouldFailImport = true;

  await page.route("**/api/providers**", async (route) => {
   const path = new URL(route.request().url()).pathname;
   if (path.endsWith("/account/import")) {
    const body = route.request().postDataJSON();
    expect(body.access_token).toBe("mock-access-token");
    if (shouldFailImport) {
     await route.fulfill({
      status: 400,
      json: { is_bifrost_error: false, status_code: 400, error: { message: "Mock token import rejected" } },
     });
     return;
    }
    connected = true;
    await route.fulfill({
     json: {
      connected: true,
      identity: "u-123…7890",
      token_encrypted: false,
      credits: { remain: 300, used: 0, total: 300 },
     },
    });
    return;
   }
   if (path.endsWith("/account")) {
    await route.fulfill({
     json: {
      connected,
      identity: connected ? "u-123…7890" : undefined,
      token_encrypted: false,
      credits: connected ? { remain: 300, used: 0, total: 300 } : undefined,
     },
    });
    return;
   }
   if (path.endsWith("/keys")) {
    await route.fulfill({ json: { keys: [], total: 0 } });
    return;
   }
   await route.fulfill({ json: path === "/api/providers" ? { providers: [baseConfig], total: 1 } : baseConfig });
  });

  await page.goto("/workspace/providers?provider=qwenwork");
  await expect(page.getByTestId("provider-account-panel")).toBeVisible();
  await expect(page.getByText(/redeem/i)).toHaveCount(0);

  await page.getByTestId("qwenwork-import-open").click();
  await expect(page.getByTestId("qwenwork-import-dialog")).toBeVisible();
  await page.getByTestId("qwenwork-import-access").fill("mock-access-token");
  await page.getByTestId("qwenwork-import-refresh").fill("mock-refresh-token");
  await page.getByTestId("qwenwork-import-uid").fill("u-123");
  await page.getByTestId("qwenwork-import-submit").click();
  await expect(page.getByTestId("qwenwork-import-error")).toContainText("Mock token import rejected");

  shouldFailImport = false;
  await page.getByTestId("qwenwork-import-submit").click();
  await expect(page.getByTestId("qwenwork-import-dialog")).toBeHidden();
  await expect(page.getByTestId("provider-account-status")).toContainText("Connected · u-123…7890");
  await expect(page.getByTestId("qwenwork-token-encryption")).toContainText("Plaintext storage");
 });

 test("shows WASM ABI mismatch, distinguishes version_source fallback vs asar, and saves settings", async ({ page }) => {
  await mockWorkspaceShell(page);
  let wasmStatus: Record<string, unknown> = {
   status: "abi_mismatch",
   path: "/Applications/QwenWorkCN.app/Contents/Resources/qoder-auth-wasm/qoder_auth_wasm_bg.wasm",
   sha256: "abcdef1234567890",
   client_version: "2.6.0",
   release_version: "2.6.0-1",
   version_source: "asar",
   missing_exports: ["qodercontext_new"],
   error: "qwenwork WASM ABI mismatch (missing exports: [qodercontext_new])",
  };

  await page.route("**/api/providers**", async (route) => {
   const path = new URL(route.request().url()).pathname;
   if (path.endsWith("/account/wasm/check")) {
    const body = route.request().postDataJSON();
    if (body.wasm_path === "/custom/fallback.wasm") {
     wasmStatus = {
      status: "ready",
      path: "/custom/fallback.wasm",
      sha256: "123456abcdef7890",
      client_version: "2.5.1",
      release_version: "2.5.1-1",
      version_source: "fallback",
      pool_size: 4,
      compile_ms: 18,
     };
     await route.fulfill({ json: wasmStatus });
     return;
    }
    expect(body).toEqual({ wasm_path: "/custom/qoder_auth_wasm_bg.wasm" });
    wasmStatus = {
     status: "ready",
     path: "/custom/qoder_auth_wasm_bg.wasm",
     sha256: "998877abcdef7890",
     client_version: "2.6.0",
     release_version: "2.6.0-1",
     version_source: "asar",
     pool_size: 4,
     compile_ms: 15,
    };
    await route.fulfill({ json: wasmStatus });
    return;
   }
   if (path.endsWith("/account")) {
    await route.fulfill({ json: { connected: false, wasm: wasmStatus } });
    return;
   }
   if (path.endsWith("/keys")) {
    await route.fulfill({ json: { keys: [], total: 0 } });
    return;
   }
   await route.fulfill({ json: path === "/api/providers" ? { providers: [baseConfig], total: 1 } : baseConfig });
  });

  await page.goto("/workspace/providers?provider=qwenwork");
  await expect(page.getByTestId("qwenwork-wasm-status")).toContainText("ABI mismatch");
  await expect(page.getByTestId("qwenwork-wasm-version-source")).toContainText("Detected from app.asar");
  await expect(page.getByTestId("qwenwork-wasm-abi-diff")).toContainText("qodercontext_new");

  // Override path and run wasm/check -> returns ready with fallback source (no false mismatch warning).
  await page.getByTestId("qwenwork-wasm-path").fill("/custom/fallback.wasm");
  await page.getByTestId("qwenwork-wasm-check").click();
  await expect(page.getByTestId("qwenwork-wasm-status")).toHaveText("Ready");
  await expect(page.getByTestId("qwenwork-wasm-version-source")).toContainText("Fallback default");
  await expect(page.getByTestId("qwenwork-wasm-guidance")).toContainText("not a version mismatch");

  // Override path with real app.asar version != 2.5.2 -> warns about confirmed version mismatch.
  await page.getByTestId("qwenwork-wasm-path").fill("/custom/qoder_auth_wasm_bg.wasm");
  await page.getByTestId("qwenwork-wasm-check").click();
  await expect(page.getByTestId("qwenwork-wasm-status")).toContainText("Ready (version mismatch)");
  await expect(page.getByTestId("qwenwork-wasm-version-source")).toContainText("Detected from app.asar");
  await expect(page.getByTestId("qwenwork-wasm-guidance")).toContainText("Detected client version 2.6.0 differs from 2.5.2");

  // Save QwenWork settings via PUT /api/providers/qwenwork.
  await page.getByTestId("qwenwork-origin").fill("daily");
  await page.getByTestId("qwenwork-model-cooldown").fill("45");
  await page.getByTestId("qwenwork-wasm-pool-size").fill("4");
  const saved = page.waitForRequest((request) => new URL(request.url()).pathname === "/api/providers/qwenwork" && request.method() === "PUT");
  await page.getByTestId("provider-account-save").click();
  expect((await saved).postDataJSON().local_account_config).toEqual({
   wasm_path: "/custom/qoder_auth_wasm_bg.wasm",
   origin: "daily",
   client_version: "",
   release_version: "",
   wasm_pool_size: 4,
   model_cooldown_seconds: 45,
  });
 });

 test("renders wallets, handles unsupported daily claim neutrally, rotates fingerprint, and probes models", async ({ page }) => {
  await mockWorkspaceShell(page);
  let rotated = 0;
  let machineId = "aaaaaaaa…1111";
  let checkinState: Record<string, unknown> | undefined;
  let modelHealth: Record<string, unknown> | undefined;

  const accountPayload = () => ({
   connected: true,
   identity: "q***@example.com",
   expires_at: Date.now() + 3600_000,
   credits: { remain: 1200, used: 300, total: 1500, frozen: 50, plan: "Pro" },
   wallets: [
    {
     id: "w-1",
     kind: "subscription",
     name: "Monthly Quota",
     balance: 1000,
     frozen: 50,
     valid_to: Date.now() + 20 * 24 * 60 * 60 * 1000,
    },
    {
     id: "w-2",
     kind: "gift",
     balance: 200,
    },
   ],
   fingerprint: { machine_id: machineId, os: "darwin", arch: "arm64", platform: "Darwin", rotated },
   ...(checkinState ? { checkin: checkinState } : {}),
   ...(modelHealth ? { model_health: modelHealth } : {}),
  });

  await page.route("**/api/providers**", async (route) => {
   const path = new URL(route.request().url()).pathname;
   if (path.endsWith("/account/checkin")) {
    checkinState = {
     last_date: "2026-12-13",
     last_status: "unsupported",
     last_message: "当前环境不支持每日免费积分领取",
     unsupported: true,
     status_code: 404,
    };
    await route.fulfill({ json: accountPayload() });
    return;
   }
   if (path.endsWith("/account/fingerprint/rotate")) {
    rotated += 1;
    machineId = "bbbbbbbb…2222";
    await route.fulfill({ json: accountPayload() });
    return;
   }
   if (path.endsWith("/account/models/probe")) {
    const results = [
     { model: "flash", status: "available", http_status: 200, latency_ms: 85, checked_at: Date.now() },
     { model: "qwen3.8-max", status: "plan_restricted", http_status: 403, message: "Plan does not include tier", checked_at: Date.now() },
     { model: "pro", status: "rate_limited", http_status: 429, message: "Too many requests", checked_at: Date.now() },
     { model: "economy", status: "transport_error", message: "upstream timeout", checked_at: Date.now() },
     { model: "custom-tier", status: "unrecognized_upstream_state", checked_at: Date.now() },
    ];
    modelHealth = Object.fromEntries(results.map((r) => [r.model, r]));
    await route.fulfill({ json: { results, account: accountPayload() } });
    return;
   }
   if (path.endsWith("/account/credits") || path.endsWith("/account")) {
    await route.fulfill({ json: accountPayload() });
    return;
   }
   if (path.endsWith("/keys")) {
    await route.fulfill({ json: { keys: [], total: 0 } });
    return;
   }
   await route.fulfill({ json: path === "/api/providers" ? { providers: [baseConfig], total: 1 } : baseConfig });
  });

  await page.goto("/workspace/providers?provider=qwenwork");
  await expect(page.getByTestId("provider-account-credits")).toContainText("Plan Pro · Remaining 1,200 / 1,500");
  await expect(page.getByTestId("qwenwork-wallets-list")).toContainText("Monthly Quota");
  await expect(page.getByTestId("qwenwork-wallets-list")).toContainText("Validity unknown");

  // Unsupported daily claim stays neutral and does NOT disconnect or show destructive account error.
  await page.getByTestId("provider-account-checkin").click();
  await expect(page.getByTestId("provider-account-checkin-status")).toContainText("Unsupported in current environment");
  await expect(page.getByTestId("provider-account-status")).toContainText("Connected");
  await expect(page.getByTestId("provider-account-error")).toHaveCount(0);

  // Rotate fingerprint.
  await expect(page.getByTestId("qwenwork-fingerprint-summary")).toContainText("aaaaaaaa…1111");
  await page.getByTestId("qwenwork-fingerprint-rotate").click();
  await expect(page.getByTestId("qwenwork-fingerprint-summary")).toContainText("bbbbbbbb…2222");
  await expect(page.getByTestId("qwenwork-fingerprint-summary")).toContainText("Rotated 1×");

  // Probe models.
  await page.getByTestId("qwenwork-models-probe").click();
  const probeResults = page.getByTestId("qwenwork-model-probe-results");
  await expect(probeResults).toContainText("Available");
  await expect(probeResults).toContainText("Plan restricted (403)");
  await expect(probeResults).toContainText("Rate limited (429)");
  await expect(probeResults).toContainText("Transport error");
  await expect(probeResults).toContainText("unrecognized_upstream_state");
 });
});
