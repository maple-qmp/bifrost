package localaccount

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/require"
)

func TestLocalAccountCodeBuddyDeviceTokenFallbackAndSafety(t *testing.T) {
	root := t.TempDir()
	defaultFile := filepath.Join(root, "codebuddy-device-token")
	require.NoError(t, os.WriteFile(defaultFile, []byte("file-default-token\n"), 0600))
	t.Setenv("CODEBUDDY_DEVICE_TOKEN", "")
	t.Setenv("CODEBUDDY_DEVICE_TOKEN_FILE", "")

	// Default file fallback (tier 3).
	require.Equal(t, "file-default-token", resolveBuddyDeviceToken(root, buddyAuth{}))

	// Explicit env file overrides default file.
	envFile := filepath.Join(t.TempDir(), "custom-dt")
	require.NoError(t, os.WriteFile(envFile, []byte("env-file-token"), 0600))
	t.Setenv("CODEBUDDY_DEVICE_TOKEN_FILE", envFile)
	require.Equal(t, "env-file-token", resolveBuddyDeviceToken(root, buddyAuth{}))

	// Rejects oversized tokens (>4096 bytes) and control characters.
	oversized := strings.Repeat("a", maxBuddyDeviceTokenBytes+1)
	require.NoError(t, os.WriteFile(envFile, []byte(oversized), 0600))
	require.Equal(t, "file-default-token", resolveBuddyDeviceToken(root, buddyAuth{}))
	require.Equal(t, "", sanitizeBuddyDeviceToken("bad\r\ntoken"))

	// Rejects symlinks.
	symPath := filepath.Join(t.TempDir(), "dt-sym")
	require.NoError(t, os.Symlink(defaultFile, symPath))
	require.Equal(t, "", readBuddyDeviceTokenFile(symPath))

	// Real Turing tokens (~1094 bytes) are preserved intact.
	realSized := strings.Repeat("x", 1094)
	require.Equal(t, realSized, sanitizeBuddyDeviceToken(realSized))

	// Env var overrides file (tier 2).
	t.Setenv("CODEBUDDY_DEVICE_TOKEN", "env-token")
	require.Equal(t, "env-token", resolveBuddyDeviceToken(root, buddyAuth{}))

	// Per-account field overrides env (tier 1).
	require.Equal(t, "acct-token", resolveBuddyDeviceToken(root, buddyAuth{DeviceToken: "acct-token"}))
	require.Equal(t, "snake-token", resolveBuddyDeviceToken(root, buddyAuth{DeviceTokenSnake: "snake-token"}))
}

func TestLocalAccountCodeBuddyFullRiskAndConversationHeaders(t *testing.T) {
	t.Setenv("CODEBUDDY_DEVICE_TOKEN", "")
	t.Setenv("CODEBUDDY_DEVICE_TOKEN_FILE", "")
	dataDir := t.TempDir()
	accountsDir := filepath.Join(dataDir, "accounts")
	require.NoError(t, os.MkdirAll(accountsDir, 0700))
	const deviceToken = "turing-dt-secret-test-value"
	require.NoError(t, os.WriteFile(filepath.Join(accountsDir, "codebuddy-device-token"), []byte(deviceToken), 0600))

	credPath := filepath.Join(t.TempDir(), "Tencent-Cloud.coding-copilot.info")
	require.NoError(t, atomicJSON(credPath, map[string]any{
		"auth": map[string]any{
			"accessToken":  "cb-access",
			"refreshToken": "cb-refresh",
			"domain":       "www.codebuddy.cn",
			"expiresAt":    time.Now().Add(time.Hour).UnixMilli(),
		},
		"account": map[string]any{"uid": "user-99"},
	}))

	var capturedHeaders []http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedHeaders = append(capturedHeaders, r.Header.Clone())
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, chatSSE)
	}))
	defer srv.Close()

	p, err := NewProvider(schemas.CodeBuddy, &schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{BaseURL: srv.URL + "/v2"},
		LocalAccountConfig: &schemas.LocalAccountConfig{
			DataDir:        dataDir,
			CredentialFile: credPath,
		},
	}, testLogger{})
	require.NoError(t, err)
	defer p.Close()

	makeReq := func(text string) *schemas.BifrostChatRequest {
		return &schemas.BifrostChatRequest{
			Provider: schemas.CodeBuddy,
			Model:    "deepseek-v4.1-flash",
			Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr(text)}}},
		}
	}

	_, bErr := p.ChatCompletion(testContext(t), schemas.Key{}, makeReq("hello session A"))
	require.Nil(t, bErr)
	_, bErr = p.ChatCompletion(testContext(t), schemas.Key{}, makeReq("hello session A"))
	require.Nil(t, bErr)
	_, bErr = p.ChatCompletion(testContext(t), schemas.Key{}, makeReq("hello session B"))
	require.Nil(t, bErr)

	require.Len(t, capturedHeaders, 3)
	h0 := capturedHeaders[0]
	require.Equal(t, "application/json, text/event-stream", h0.Get("Accept"))
	require.Equal(t, "zh-CN", h0.Get("Accept-Language"))
	require.Equal(t, "XMLHttpRequest", h0.Get("X-Requested-With"))
	require.Equal(t, "1", h0.Get("X-CodeBuddy-Request"))
	require.Equal(t, buddyOriginCN, h0.Get("Origin"))
	require.Equal(t, buddyOriginCN+"/", h0.Get("Referer"))
	require.Equal(t, "CodeBuddy", h0.Get("X-Product"))
	require.Equal(t, "conversation", h0.Get("X-Agent-Purpose"))
	require.Equal(t, "1", h0.Get("X-No-Enterprise-Id"))
	require.Equal(t, deviceToken, h0.Get("X-Device-Token"))
	require.NotEmpty(t, h0.Get("X-Machine-ID"))
	require.NotEmpty(t, h0.Get("X-Session-ID"))
	require.NotEmpty(t, h0.Get("X-Root-Request-ID"))
	require.NotEmpty(t, h0.Get("X-Trace-ID"))

	// Deterministic X-Conversation-ID for same first user message, distinct across different sessions.
	require.Equal(t, h0.Get("X-Conversation-ID"), capturedHeaders[1].Get("X-Conversation-ID"))
	require.NotEqual(t, h0.Get("X-Conversation-ID"), capturedHeaders[2].Get("X-Conversation-ID"))
	require.NotEqual(t, h0.Get("X-Conversation-Message-ID"), capturedHeaders[1].Get("X-Conversation-Message-ID"))

	// Device token is never exposed in AccountStatus JSON.
	rawStatus, err := json.Marshal(p.Account().Status())
	require.NoError(t, err)
	require.NotContains(t, string(rawStatus), deviceToken)
}

func TestLocalAccountCodeBuddyRefresh429GuardAndSkew(t *testing.T) {
	dataDir := t.TempDir()
	credPath := filepath.Join(t.TempDir(), "desktop.info")
	writeCred := func(refreshTok string, exp time.Time) {
		require.NoError(t, atomicJSON(credPath, map[string]any{
			"auth": map[string]any{
				"accessToken":  "old-access",
				"refreshToken": refreshTok,
				"domain":       "www.codebuddy.cn",
				"expiresAt":    exp.UnixMilli(),
			},
			"account": map[string]any{"uid": "42"},
		}))
	}
	// Expires in 5 min -> triggers proactive refresh under 10-minute buddyRefreshSkew.
	writeCred("rt-1", time.Now().Add(5*time.Minute))

	var calls atomic.Int32
	var return429 atomic.Bool
	return429.Store(true)
	hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		require.Equal(t, "1", r.Header.Get("X-CodeBuddy-Request"))
		require.Equal(t, "plugin", r.Header.Get("X-Auth-Refresh-Source"))
		if return429.Load() {
			resp := jsonResponse(`{"code":429,"msg":"too many requests","retry_after":600}`)
			resp.StatusCode = http.StatusTooManyRequests
			return resp, nil
		}
		return jsonResponse(fmt.Sprintf(`{"code":0,"data":{"accessToken":"fresh","refreshToken":"rt-2","expiresAt":%d,"domain":"www.codebuddy.cn"}}`, time.Now().Add(time.Hour).UnixMilli())), nil
	})}

	m, err := newManager(schemas.CodeBuddy, schemas.LocalAccountConfig{DataDir: dataDir, CredentialFile: credPath}, hc)
	require.NoError(t, err)
	_, err = m.authorize(context.Background())
	require.ErrorContains(t, err, "throttled (HTTP 429)")
	require.Equal(t, int32(1), calls.Load())

	// Subsequent call during pause does not hit upstream again.
	_, err = m.authorize(context.Background())
	require.ErrorContains(t, err, "paused after HTTP 429")
	require.Equal(t, int32(1), calls.Load())

	// Persists across restart without storing any token in the guard file.
	restarted, err := newManager(schemas.CodeBuddy, schemas.LocalAccountConfig{DataDir: dataDir, CredentialFile: credPath}, hc)
	require.NoError(t, err)
	_, err = restarted.authorize(context.Background())
	require.ErrorContains(t, err, "paused after HTTP 429")
	require.Equal(t, int32(1), calls.Load())
	guardBytes, err := os.ReadFile(restarted.refreshGuardPath())
	require.NoError(t, err)
	require.NotContains(t, string(guardBytes), "rt-1")
	require.NotContains(t, string(guardBytes), "old-access")

	// Replacing credential with a new refresh token clears the old throttle guard and succeeds.
	return429.Store(false)
	writeCred("rt-new-login", time.Now().Add(5*time.Minute))
	sess, err := restarted.authorize(context.Background())
	require.NoError(t, err)
	require.Equal(t, "fresh", sess.token)
	require.Equal(t, int32(2), calls.Load())
	_, err = os.Stat(restarted.refreshGuardPath())
	require.True(t, os.IsNotExist(err))

	// Escalation after 3 consecutive post-expiry 429s within retry window.
	now := time.Now()
	m2, err := newManager(schemas.CodeBuddy, schemas.LocalAccountConfig{DataDir: t.TempDir(), CredentialFile: credPath}, hc)
	require.NoError(t, err)
	_ = m2.recordRefreshThrottle("rt-esc", "", nil, now)
	require.Equal(t, 1, m2.refreshGuard.Consecutive429)
	require.False(t, m2.refreshGuard.ManualReview)
	// Same pause window does not bump count.
	_ = m2.recordRefreshThrottle("rt-esc", "", nil, now.Add(time.Minute))
	require.Equal(t, 1, m2.refreshGuard.Consecutive429)
	// Within 5 min after expiry bumps count.
	t2 := time.UnixMilli(m2.refreshGuard.BlockedUntil).Add(time.Minute)
	_ = m2.recordRefreshThrottle("rt-esc", "", nil, t2)
	require.Equal(t, 2, m2.refreshGuard.Consecutive429)
	t3 := time.UnixMilli(m2.refreshGuard.BlockedUntil).Add(time.Minute)
	_ = m2.recordRefreshThrottle("rt-esc", "", nil, t3)
	require.Equal(t, 3, m2.refreshGuard.Consecutive429)
	require.True(t, m2.refreshGuard.ManualReview)
}

func TestLocalAccountCodeBuddyRetryAfterAndErrorClassification(t *testing.T) {
	now := time.Date(2026, 12, 29, 15, 0, 0, 0, time.UTC)
	require.Equal(t, int64(120), parseBuddyRetryAfterSeconds("120", nil, now))
	require.Equal(t, int64(86400), parseBuddyRetryAfterSeconds("999999", nil, now))
	require.Equal(t, int64(300), parseBuddyRetryAfterSeconds(now.Add(300*time.Second).UTC().Format(http.TimeFormat), nil, now))
	require.Equal(t, int64(450), parseBuddyRetryAfterSeconds("", []byte(`{"retry_policy":{"retry_after":450}}`), now))

	kind, msg := classifyBuddyAuthError(401, `Bearer realm="copilot", error="invalid_token", error_description="Session has been revoked, please login again"`, nil)
	require.Equal(t, "token_revoked", kind)
	require.Equal(t, "Session has been revoked, please login again", msg)

	kind, _ = classifyBuddyAuthError(401, `Bearer realm="copilot", error="invalid_token", error_description="access token expired"`, nil)
	require.Equal(t, "token_expired", kind)

	kind, msg = classifyBuddyAuthError(403, "", []byte(`{"code":11140,"msg":"request illegal","displayMsg":{"zh":"账号存在异常行为，已被限制使用"}}`))
	require.Equal(t, "account_restricted", kind)
	require.Contains(t, msg, "异常行为")

	// Plain 11140 without risk wording is not misclassified as account_restricted.
	kind, _ = classifyBuddyAuthError(403, "", []byte(`{"code":11140,"msg":"request illegal"}`))
	require.Equal(t, "", kind)

	kind, _ = classifyBuddyAuthError(401, "", []byte(`{"code":12153,"msg":"session dead"}`))
	require.Equal(t, "session_dead", kind)

	kind, _ = classifyBuddyAuthError(400, "", []byte(`{"code":"11-128","msg":"conversation id missing"}`))
	require.Equal(t, "channel_check_rejected", kind)
}
