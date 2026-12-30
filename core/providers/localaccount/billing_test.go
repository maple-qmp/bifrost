package localaccount

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/require"
)

func shortBillingRetryForTest(t *testing.T) {
	t.Helper()
	old := billingRetryDelay
	billingRetryDelay = time.Millisecond
	t.Cleanup(func() { billingRetryDelay = old })
}

func writeCodeBuddyCredentialFile(t *testing.T, dir string, domain string, enterpriseID string) string {
	t.Helper()
	path := filepath.Join(dir, "Tencent-Cloud.coding-copilot.info")
	acct := map[string]any{"uid": "user-123"}
	if enterpriseID != "" {
		acct["enterpriseId"] = enterpriseID
	}
	require.NoError(t, atomicJSON(path, map[string]any{
		"auth": map[string]any{
			"accessToken":  "cb-access",
			"refreshToken": "cb-refresh",
			"domain":       domain,
			"expiresAt":    time.Now().Add(time.Hour).UnixMilli(),
		},
		"account": acct,
	}))
	return path
}

func TestLocalAccountCodeBuddyPersonalCreditsAndCheckin(t *testing.T) {
	shortBillingRetryForTest(t)
	expSoon := time.Now().Add(48 * time.Hour).In(buddyCNZone).Format(buddyPackageEndLayout)
	expLater := time.Now().Add(20 * 24 * time.Hour).In(buddyCNZone).Format(buddyPackageEndLayout)

	var checkinCalls atomic.Int32
	var resourceCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "Bearer cb-access", r.Header.Get("Authorization"))
		require.Equal(t, "1", r.Header.Get("X-CodeBuddy-Request"))
		require.Equal(t, "user-123", r.Header.Get("X-User-Id"))
		require.NotEmpty(t, r.Header.Get("X-Machine-ID"))
		require.NotEmpty(t, r.Header.Get("X-Session-ID"))

		switch r.URL.Path {
		case buddyCheckinV2:
			n := checkinCalls.Add(1)
			if n == 1 {
				// First call hits transient 500 and should be retried.
				w.WriteHeader(http.StatusInternalServerError)
				fmt.Fprint(w, `{"code":10000,"msg":"temporary error"}`)
				return
			}
			if n == 2 {
				fmt.Fprint(w, `{"code":0,"msg":"OK","data":{}}`)
				return
			}
			// Subsequent call returns business already-checked-in error (no retry).
			fmt.Fprint(w, `{"code":14001,"msg":"今日已签到"}`)
		case buddyBillingUserV2:
			resourceCalls.Add(1)
			fmt.Fprintf(w, `{"code":0,"msg":"OK","data":{"Response":{"Data":{"TotalDosage":1600,"Accounts":[`+
				`{"PackageName":"Monthly","CycleCapacitySize":1000,"CycleCapacityRemain":750,"CycleCapacityUsed":250,"CycleEndTime":"%s"},`+
				`{"PackageName":"Bonus","CapacitySize":500,"CapacityRemain":300,"CapacityUsed":200,"CycleEndTime":"%s"}`+
				`]}}}}`, expSoon, expLater)
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	dataDir := t.TempDir()
	credPath := writeCodeBuddyCredentialFile(t, t.TempDir(), "www.codebuddy.cn", "")
	p, err := NewProvider(schemas.CodeBuddy, &schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{BaseURL: srv.URL},
		LocalAccountConfig: &schemas.LocalAccountConfig{
			DataDir:        dataDir,
			CredentialFile: credPath,
		},
	}, testLogger{})
	require.NoError(t, err)
	defer p.Close()

	ctx := context.Background()
	status, err := p.Account().Checkin(ctx)
	require.NoError(t, err)
	require.NotNil(t, status)
	require.Equal(t, CheckinStatusOK, status.LastStatus)
	require.Equal(t, time.Now().Format("2006-01-02"), status.LastDate)
	require.Equal(t, int32(2), checkinCalls.Load())
	require.Equal(t, int32(1), resourceCalls.Load())

	acctStatus := p.Account().Status()
	require.True(t, acctStatus.Connected)
	require.NotNil(t, acctStatus.Credits)
	require.Equal(t, int64(1050), acctStatus.Credits.Remain)
	require.Equal(t, int64(550), acctStatus.Credits.Used)
	require.Equal(t, int64(1600), acctStatus.Credits.Total)
	require.Equal(t, int64(750), acctStatus.Credits.Expiring)
	require.Equal(t, 2, acctStatus.Credits.Packages)
	require.False(t, acctStatus.Credits.Enterprise)

	// Calling Checkin again when upstream says "今日已签到" succeeds idempotently without retrying.
	status2, err := p.Account().Checkin(ctx)
	require.NoError(t, err)
	require.Equal(t, CheckinStatusAlready, status2.LastStatus)
	require.Equal(t, "今日已签到", status2.LastMessage)
	require.Equal(t, int32(3), checkinCalls.Load())

	// Check-in state is persisted across manager restarts.
	restarted, err := newManager(schemas.CodeBuddy, schemas.LocalAccountConfig{DataDir: dataDir, CredentialFile: credPath}, p.account.http)
	require.NoError(t, err)
	require.Equal(t, CheckinStatusAlready, restarted.Status().Checkin.LastStatus)
}

func TestLocalAccountCodeBuddyInternationalAndEnterpriseCredits(t *testing.T) {
	t.Run("international falls back from /billing/meter to /v2/billing/meter", func(t *testing.T) {
		var paths []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			paths = append(paths, r.URL.Path)
			require.Equal(t, "en-US", r.Header.Get("Accept-Language"))
			if r.URL.Path == buddyBillingUserV1 {
				w.WriteHeader(http.StatusNotFound)
				fmt.Fprint(w, `{"code":404,"msg":"not found"}`)
				return
			}
			require.Equal(t, buddyBillingUserV2, r.URL.Path)
			fmt.Fprint(w, `{"code":0,"msg":"OK","data":{"Response":{"Data":{"Accounts":[{"CapacitySize":200,"CapacityRemain":125,"CapacityUsed":75}]}}}}`)
		}))
		defer srv.Close()

		credPath := writeCodeBuddyCredentialFile(t, t.TempDir(), "www.codebuddy.ai", "")
		p, err := NewProvider(schemas.CodeBuddy, &schemas.ProviderConfig{
			NetworkConfig:      schemas.NetworkConfig{BaseURL: srv.URL},
			LocalAccountConfig: &schemas.LocalAccountConfig{DataDir: t.TempDir(), CredentialFile: credPath},
		}, testLogger{})
		require.NoError(t, err)
		defer p.Close()

		q, err := p.Account().RefreshCredits(context.Background())
		require.NoError(t, err)
		require.Equal(t, []string{buddyBillingUserV1, buddyBillingUserV2}, paths)
		require.Equal(t, int64(125), q.Remain)
		require.Equal(t, int64(200), q.Total)
	})

	t.Run("enterprise allocated and unlimited", func(t *testing.T) {
		var mode atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, buddyBillingEntV2, r.URL.Path)
			require.Equal(t, "ent-99", r.Header.Get("X-Enterprise-Id"))
			if mode.Load() == 0 {
				end := time.Now().Add(3 * 24 * time.Hour).In(buddyCNZone).Format(buddyPackageEndLayout)
				fmt.Fprintf(w, `{"code":0,"msg":"OK","data":{"credit":812.45,"limitNum":2000,"cycleEndTime":"%s"}}`, end)
				return
			}
			fmt.Fprint(w, `{"code":0,"msg":"OK","data":{"credit":42.2,"limitNum":-1}}`)
		}))
		defer srv.Close()

		credPath := writeCodeBuddyCredentialFile(t, t.TempDir(), "www.codebuddy.cn", "ent-99")
		p, err := NewProvider(schemas.CodeBuddy, &schemas.ProviderConfig{
			NetworkConfig:      schemas.NetworkConfig{BaseURL: srv.URL},
			LocalAccountConfig: &schemas.LocalAccountConfig{DataDir: t.TempDir(), CredentialFile: credPath},
		}, testLogger{})
		require.NoError(t, err)
		defer p.Close()

		q, err := p.Account().RefreshCredits(context.Background())
		require.NoError(t, err)
		require.True(t, q.Enterprise)
		require.False(t, q.Unlimited)
		require.Equal(t, int64(1188), q.Remain)
		require.Equal(t, int64(812), q.Used)
		require.Equal(t, int64(2000), q.Total)
		require.Equal(t, int64(1188), q.Expiring)

		mode.Store(1)
		q2, err := p.Account().RefreshCredits(context.Background())
		require.NoError(t, err)
		require.True(t, q2.Enterprise)
		require.True(t, q2.Unlimited)
		require.Equal(t, int64(-1), q2.Total)
		require.Equal(t, int64(42), q2.Used)
	})
}

func TestLocalAccountCodeBuddyAutoCheckinScheduler(t *testing.T) {
	shortBillingRetryForTest(t)
	var checkinCount atomic.Int32
	doneCh := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case buddyCheckinV2:
			checkinCount.Add(1)
			fmt.Fprint(w, `{"code":0,"msg":"OK","data":{}}`)
			select {
			case doneCh <- struct{}{}:
			default:
			}
		case buddyBillingUserV2:
			fmt.Fprint(w, `{"code":0,"msg":"OK","data":{"Response":{"Data":{"Accounts":[{"CapacitySize":100,"CapacityRemain":90,"CapacityUsed":10}]}}}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	// Schedule at 00:00 so any current time of day is >= target and triggers immediate catch-up.
	credPath := writeCodeBuddyCredentialFile(t, t.TempDir(), "www.codebuddy.cn", "")
	auto := true
	p, err := NewProvider(schemas.CodeBuddy, &schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{BaseURL: srv.URL},
		LocalAccountConfig: &schemas.LocalAccountConfig{
			DataDir:        t.TempDir(),
			CredentialFile: credPath,
			AutoCheckin:    &auto,
			CheckinTime:    "00:00",
		},
	}, testLogger{})
	require.NoError(t, err)

	select {
	case <-doneCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for auto check-in catch-up")
	}

	require.Eventually(t, func() bool {
		st := p.Account().Status()
		return st.Checkin != nil && st.Checkin.AutoEnabled && st.Checkin.LastStatus == CheckinStatusOK && st.Credits != nil && st.Credits.Remain == 90
	}, 2*time.Second, 20*time.Millisecond)

	p.Close()
	require.Equal(t, int32(1), checkinCount.Load())

	// Verify persisted check-in record does not contain any token.
	raw, err := os.ReadFile(p.Account().checkinRecordPath())
	require.NoError(t, err)
	require.NotContains(t, string(raw), "cb-access")
	var rec map[string]any
	require.NoError(t, json.Unmarshal(raw, &rec))
	require.Equal(t, CheckinStatusOK, rec["last_status"])
}

func TestLocalAccountChatGPTRejectsCreditsAndCheckin(t *testing.T) {
	p := testProvider(t, schemas.ChatGPT, "https://example.invalid")
	defer p.Close()
	_, err := p.Account().RefreshCredits(context.Background())
	require.ErrorContains(t, err, "CodeBuddy")
	_, err = p.Account().Checkin(context.Background())
	require.ErrorContains(t, err, "CodeBuddy")
	require.Nil(t, p.Account().Status().Credits)
	require.Nil(t, p.Account().Status().Checkin)
}

func TestLocalAccountCheckinTimeValidation(t *testing.T) {
	h, m, norm, err := schemas.ParseLocalAccountCheckinTime("")
	require.NoError(t, err)
	require.Equal(t, 9, h)
	require.Equal(t, 0, m)
	require.Equal(t, "09:00", norm)

	h, m, norm, err = schemas.ParseLocalAccountCheckinTime("23:45")
	require.NoError(t, err)
	require.Equal(t, 23, h)
	require.Equal(t, 45, m)
	require.Equal(t, "23:45", norm)

	for _, bad := range []string{"9:00", "24:00", "12:60", "ab:cd", "09:00:00"} {
		require.Error(t, schemas.ValidateLocalAccountConfig(&schemas.LocalAccountConfig{CheckinTime: bad}), "value=%q", bad)
	}
}

func TestLocalAccountCodeBuddyBillingUsesRealDeviceAndSession(t *testing.T) {
	shortBillingRetryForTest(t)
	const deviceID = "12345678-1234-1234-1234-1234567890ab"
	const sessionState = "abcdef01-2345-6789-abcd-ef0123456789"
	expectedUA := "WorkBuddy/" + resolveWorkBuddyVersion()

	credDir := t.TempDir()
	credPath := filepath.Join(credDir, "Tencent-Cloud.coding-copilot.info")
	require.NoError(t, os.WriteFile(credPath+".device-report", []byte(deviceID+" MacBook user-123\n"), 0600))
	require.NoError(t, atomicJSON(credPath, map[string]any{
		"auth": map[string]any{
			"accessToken":  "cb-access",
			"refreshToken": "cb-refresh",
			"domain":       "www.codebuddy.cn",
			"sessionState": sessionState,
			"expiresAt":    time.Now().Add(time.Hour).UnixMilli(),
		},
		"account": map[string]any{"uid": "user-123"},
	}))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, expectedUA, r.Header.Get("User-Agent"))
		require.Equal(t, deviceID, r.Header.Get("X-Device-Id"))
		require.Equal(t, deviceID, r.Header.Get("X-Machine-ID"))
		require.Equal(t, sessionState, r.Header.Get("X-Session-ID"))
		fmt.Fprint(w, `{"code":0,"msg":"OK","data":{"Response":{"Data":{"Accounts":[{"CapacitySize":100,"CapacityRemain":80,"CapacityUsed":20}]}}}}`)
	}))
	defer srv.Close()

	p, err := NewProvider(schemas.CodeBuddy, &schemas.ProviderConfig{
		NetworkConfig:      schemas.NetworkConfig{BaseURL: srv.URL},
		LocalAccountConfig: &schemas.LocalAccountConfig{DataDir: t.TempDir(), CredentialFile: credPath},
	}, testLogger{})
	require.NoError(t, err)
	defer p.Close()

	q, err := p.Account().RefreshCredits(context.Background())
	require.NoError(t, err)
	require.Equal(t, int64(80), q.Remain)
}
