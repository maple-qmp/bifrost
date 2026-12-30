package localaccount

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/require"
)

func TestQwenWorkCreditsWalletsAndDailyClaim404(t *testing.T) {
	ctx := context.Background()
	var claimBodyLen atomic.Int64
	var claimMethod string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/adapter/user/account-context":
			fmt.Fprint(w, `{"uid":"u-bill-1","email":"bill@example.com","plan":"Pro"}`)
		case "/api/v1/adapter/user/balance":
			fmt.Fprint(w, `{"code":"ok","data":{"balance":1200,"used":300,"total":1500,"freeze_credit":50}}`)
		case "/api/v1/adapter/user/wallets":
			fmt.Fprint(w, `{"code":"ok","data":{"active_wallets":{"wallets":[{"id":"w1","wallet_type":"monthly","name":"Monthly Quota","balance":1000,"frozen":50,"valid_to":1800000000},{"id":"w2","wallet_type":"bonus","name":"Bonus","balance":200,"valid_to":"2027-01-01T00:00:00Z"}]}}}`)
		case "/api/v1/adapter/user/daily-credit-notice/claim":
			claimMethod = r.Method
			b, _ := io.ReadAll(r.Body)
			claimBodyLen.Store(int64(len(b)))
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `404 page not found`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	mgr, err := newManager(schemas.QwenWork, schemas.LocalAccountConfig{DataDir: t.TempDir()}, srv.Client())
	require.NoError(t, err)
	mgr.qwenBaseOverride = srv.URL

	tok := makeTestJWT(map[string]any{"sub": "u-bill-1", "exp": time.Now().Add(time.Hour).Unix()})
	_, err = mgr.ImportQwenWorkToken(ctx, QwenWorkImportRequest{
		AccessToken:  tok,
		RefreshToken: "ory_rt_bill_1",
	})
	require.NoError(t, err)

	quota, err := mgr.RefreshCredits(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(1200), quota.Remain)
	require.Equal(t, int64(300), quota.Used)
	require.Equal(t, int64(1500), quota.Total)
	require.Equal(t, int64(50), quota.Frozen)
	require.Equal(t, "Pro", quota.Plan)

	st := mgr.Status()
	require.Len(t, st.Wallets, 2)
	require.Equal(t, "monthly", st.Wallets[0].Kind)
	require.Equal(t, int64(1000), st.Wallets[0].Balance)
	require.Greater(t, st.Wallets[0].ValidTo, int64(0))
	require.Greater(t, st.Wallets[1].ValidTo, int64(0))

	// Daily claim returns 404 in prod -> must send empty body, return unsupported without error, and keep token valid.
	checkin, err := mgr.Checkin(ctx)
	require.NoError(t, err)
	require.Equal(t, http.MethodPost, claimMethod)
	require.Zero(t, claimBodyLen.Load(), "daily claim must send empty request body")
	require.NotNil(t, checkin)
	require.True(t, checkin.Unsupported)
	require.Equal(t, 404, checkin.StatusCode)
	require.Equal(t, CheckinStatusUnsupported, checkin.LastStatus)

	afterSt := mgr.Status()
	require.True(t, afterSt.Connected, "404 on daily claim must never disconnect account or invalidate token")
	require.Empty(t, afterSt.Error)
}

func TestQwenWorkProbeModels(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case qwenWorkExpectedInferPath:
			modelKey := r.Header.Get("X-Model-Key")
			switch modelKey {
			case "flash":
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"id\":\"p1\",\"model\":\"flash\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"pong\"},\"finish_reason\":\"stop\"}]}\n\n")
				fmt.Fprint(w, "data: [DONE]\n\n")
			case "qwork-ultimate":
				w.WriteHeader(http.StatusForbidden)
				fmt.Fprint(w, `{"message":"upgrade plan to use ultimate"}`)
			case "qwen3.8-max":
				w.WriteHeader(http.StatusTooManyRequests)
				fmt.Fprint(w, `{"message":"too many requests"}`)
			default:
				w.WriteHeader(http.StatusBadGateway)
				fmt.Fprint(w, `{"message":"upstream down"}`)
			}
		case "/api/v1/adapter/user/account-context":
			fmt.Fprint(w, `{"uid":"u-probe-1"}`)
		case "/api/v1/adapter/user/balance":
			fmt.Fprint(w, `{"available":100,"total":100}`)
		case "/api/v1/adapter/user/wallets":
			fmt.Fprint(w, `[]`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	p, _ := setupTestQwenProvider(t, srv.URL, nil)
	res, err := p.ProbeQwenWorkModels(context.Background(), []string{"flash", "qwork-ultimate", "qwen3.8-max", "pro"})
	require.NoError(t, err)
	require.Len(t, res.Results, 4)

	byModel := map[string]QwenWorkModelProbeResult{}
	for _, item := range res.Results {
		byModel[item.Model] = item
	}
	require.Equal(t, "available", byModel["flash"].Status)
	require.Equal(t, 200, byModel["flash"].HTTPStatus)
	require.Equal(t, "plan_restricted", byModel["qwork-ultimate"].Status)
	require.Equal(t, 403, byModel["qwork-ultimate"].HTTPStatus)
	require.Equal(t, "rate_limited", byModel["qwen3.8-max"].Status)
	require.Equal(t, 429, byModel["qwen3.8-max"].HTTPStatus)
	require.Equal(t, "transport_error", byModel["pro"].Status)
	require.Equal(t, 502, byModel["pro"].HTTPStatus)

	raw, err := json.Marshal(res)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "redeem")
	require.True(t, res.Account.Connected)
}
