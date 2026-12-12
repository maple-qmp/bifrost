package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/fasthttp/router"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/providers/localaccount"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

type codebuddyTestAccount struct {
	cfg *schemas.ProviderConfig
}

func (a codebuddyTestAccount) GetConfiguredProviders() ([]schemas.ModelProvider, error) {
	return []schemas.ModelProvider{schemas.CodeBuddy}, nil
}

func (a codebuddyTestAccount) GetKeysForProvider(context.Context, schemas.ModelProvider) ([]schemas.Key, error) {
	return nil, nil
}

func (a codebuddyTestAccount) GetConfigForProvider(provider schemas.ModelProvider) (*schemas.ProviderConfig, error) {
	if provider == schemas.CodeBuddy {
		return a.cfg, nil
	}
	return nil, nil
}

// GetConfiguredMCPClients lists no MCP clients: this account configures none.
func (a codebuddyTestAccount) GetConfiguredMCPClients() ([]string, error) {
	return nil, nil
}

// GetConfigForMCPClient finds no MCP client: this account configures none.
func (a codebuddyTestAccount) GetConfigForMCPClient(string) (*schemas.MCPClientConfig, error) {
	return nil, nil
}

// GetConfigForMCPClientByName finds no MCP client: this account configures none.
func (a codebuddyTestAccount) GetConfigForMCPClientByName(string) (*schemas.MCPClientConfig, error) {
	return nil, nil
}

func TestLocalAccountRequestBoundary(t *testing.T) {
	for _, tc := range []struct {
		name, remote, host, origin, site string
		allowed                          bool
	}{
		{"local", "127.0.0.1", "localhost:8080", "http://localhost:8080", "same-origin", true},
		{"local no browser", "127.0.0.1", "127.0.0.1:8080", "", "", true},
		{"remote", "192.0.2.1", "localhost:8080", "", "", false},
		{"dns rebinding", "127.0.0.1", "evil.test:8080", "", "", false},
		{"cross origin", "127.0.0.1", "localhost:8080", "https://evil.test", "cross-site", false},
		{"null origin", "127.0.0.1", "localhost:8080", "null", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var req fasthttp.Request
			req.SetRequestURI("http://" + tc.host + "/api/providers/chatgpt/account")
			req.Header.Set("Origin", tc.origin)
			req.Header.Set("Sec-Fetch-Site", tc.site)
			var ctx fasthttp.RequestCtx
			ctx.Init(&req, &net.TCPAddr{IP: net.ParseIP(tc.remote), Port: 10000}, nil)
			require.Equal(t, tc.allowed, localAccountRequest(&ctx))
		})
	}
}

func TestCodeBuddyCreditsAndCheckinEndpoints(t *testing.T) {
	SetLogger(&mockLogger{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/billing/meter/daily-checkin":
			fmt.Fprint(w, `{"code":0,"msg":"OK","data":{}}`)
		case "/v2/billing/meter/get-user-resource":
			fmt.Fprint(w, `{"code":0,"msg":"OK","data":{"Response":{"Data":{"Accounts":[{"CapacitySize":500,"CapacityRemain":420,"CapacityUsed":80}]}}}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	credDir := t.TempDir()
	credPath := filepath.Join(credDir, "codebuddy.info")
	credJSON, err := json.Marshal(map[string]any{
		"auth": map[string]any{
			"accessToken":  "cb-access",
			"refreshToken": "cb-refresh",
			"domain":       "www.codebuddy.cn",
			"expiresAt":    time.Now().Add(time.Hour).UnixMilli(),
		},
		"account": map[string]any{"uid": "u-handler"},
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(credPath, credJSON, 0600))

	dataDir := t.TempDir()
	auto := false
	providerCfg := &schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{
			BaseURL:                        upstream.URL,
			AllowPrivateNetwork:            true,
			DefaultRequestTimeoutInSeconds: 5,
		},
		LocalAccountConfig: &schemas.LocalAccountConfig{
			CredentialFile: credPath,
			AutoCheckin:    &auto,
			CheckinTime:    "09:00",
			DataDir:        dataDir,
		},
	}
	cfg := &lib.Config{LiveStore: liveStoreForTest(t)}
	client, err := bifrost.Init(context.Background(), schemas.BifrostConfig{
		Account: codebuddyTestAccount{cfg: providerCfg},
		Logger:  bifrost.NewDefaultLogger(schemas.LogLevelError),
	})
	require.NoError(t, err)
	defer client.Shutdown()

	r := router.New()
	handler, err := NewProviderHandler(&mockProviderManager{}, cfg, client)
	require.NoError(t, err)
	handler.RegisterRoutes(r)

	call := func(method, uri string, body []byte) *fasthttp.RequestCtx {
		var ctx fasthttp.RequestCtx
		var req fasthttp.Request
		req.SetRequestURI("http://127.0.0.1:8080" + uri)
		req.Header.SetMethod(method)
		if body != nil {
			req.SetBody(body)
		}
		ctx.Init(&req, &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 10000}, nil)
		r.Handler(&ctx)
		return &ctx
	}

	creditsCtx := call("POST", "/api/providers/codebuddy/account/credits", nil)
	require.Equal(t, fasthttp.StatusOK, creditsCtx.Response.StatusCode(), string(creditsCtx.Response.Body()))
	var status localaccount.AccountStatus
	require.NoError(t, json.Unmarshal(creditsCtx.Response.Body(), &status))
	require.NotNil(t, status.Credits)
	require.Equal(t, int64(420), status.Credits.Remain)
	require.Equal(t, int64(500), status.Credits.Total)

	checkinCtx := call("POST", "/api/providers/codebuddy/account/checkin", nil)
	require.Equal(t, fasthttp.StatusOK, checkinCtx.Response.StatusCode(), string(checkinCtx.Response.Body()))
	var checkinResp localaccount.AccountStatus
	require.NoError(t, json.Unmarshal(checkinCtx.Response.Body(), &checkinResp))
	require.NotNil(t, checkinResp.Checkin)
	require.Equal(t, localaccount.CheckinStatusOK, checkinResp.Checkin.LastStatus)

	badAddCtx := call("POST", "/api/providers", []byte(`{"provider":"codebuddy","local_account_config":{"checkin_time":"25:00"}}`))
	require.Equal(t, fasthttp.StatusBadRequest, badAddCtx.Response.StatusCode())
}
