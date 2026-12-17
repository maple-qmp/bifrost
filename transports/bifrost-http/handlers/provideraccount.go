package handlers

import (
	"context"
	"net"
	"net/url"
	"strings"
	"time"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/providers/localaccount"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/valyala/fasthttp"
)

// localAccountRequest prevents remote management and cross-origin browser access to local credentials.
func localAccountRequest(ctx *fasthttp.RequestCtx) bool {
	if !ctx.RemoteIP().IsLoopback() {
		return false
	}
	host := string(ctx.Host())
	hostname := host
	if h, _, err := net.SplitHostPort(host); err == nil {
		hostname = h
	}
	ip := net.ParseIP(hostname)
	if hostname != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return false
	}
	if origin := string(ctx.Request.Header.Peek("Origin")); origin != "" {
		u, err := url.Parse(origin)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || (u.Host != host && !(IsDevMode() && isLocalhostOrigin(origin) && u.Port() == "3000")) {
			return false
		}
	}
	return string(ctx.Request.Header.Peek("Sec-Fetch-Site")) != "cross-site"
}

func (h *ProviderHandler) providerAccount(ctx *fasthttp.RequestCtx) {
	ctx.Response.Header.Set("Cache-Control", "no-store")
	if !localAccountRequest(ctx) {
		SendError(ctx, fasthttp.StatusForbidden, "Account management requires a same-origin connection on this computer")
		return
	}
	name, _ := ctx.UserValue("provider").(string)
	p, ok := h.client.GetProviderByKey(schemas.ModelProvider(name)).(*localaccount.Provider)
	if !ok {
		SendError(ctx, fasthttp.StatusNotFound, "Local account provider is not configured")
		return
	}
	manager := p.Account()
	path := string(ctx.Path())
	method := string(ctx.Method())
	var result any
	var err error
	switch {
	case method == "GET":
		result = manager.Status()
	case method == "DELETE":
		err = manager.Disconnect()
		if h.config != nil && h.config.ModelCatalog != nil {
			h.config.ModelCatalog.InvalidateLiveProvider(schemas.ModelProvider(name))
		}
		p.InvalidateModels()
		result = manager.Status()
	case strings.HasSuffix(path, "/login/poll"):
		var payload struct {
			SessionID string `json:"session_id"`
		}
		if len(ctx.PostBody()) > 16384 || sonic.Unmarshal(ctx.PostBody(), &payload) != nil {
			SendError(ctx, fasthttp.StatusBadRequest, "Invalid login poll payload")
			return
		}
		authCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if p.GetProviderKey() == schemas.DoubaoWork {
			result, err = manager.PollDoubaoWorkLogin(authCtx, payload.SessionID)
		} else {
			result, err = manager.PollQwenWorkLogin(authCtx, payload.SessionID)
		}
	case strings.HasSuffix(path, "/login"):
		if p.GetProviderKey() == schemas.QwenWork {
			var payload struct {
				Origin string `json:"origin"`
			}
			if len(ctx.PostBody()) > 0 {
				if len(ctx.PostBody()) > 4096 || sonic.Unmarshal(ctx.PostBody(), &payload) != nil {
					SendError(ctx, fasthttp.StatusBadRequest, "Invalid login start payload")
					return
				}
			}
			result, err = manager.StartQwenWorkLogin(payload.Origin)
		} else if p.GetProviderKey() == schemas.DoubaoWork {
			authCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			result, err = manager.StartDoubaoWorkLogin(authCtx)
		} else {
			result, err = manager.StartLogin()
		}
	case strings.HasSuffix(path, "/import"):
		authCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if p.GetProviderKey() == schemas.DoubaoWork {
			var payload localaccount.DoubaoWorkImportRequest
			if len(ctx.PostBody()) > 65536 || sonic.Unmarshal(ctx.PostBody(), &payload) != nil {
				SendError(ctx, fasthttp.StatusBadRequest, "Invalid cookie import payload")
				return
			}
			result, err = manager.ImportDoubaoWorkCookie(authCtx, payload)
			payload = localaccount.DoubaoWorkImportRequest{}
		} else {
			var payload localaccount.QwenWorkImportRequest
			if len(ctx.PostBody()) > 32768 || sonic.Unmarshal(ctx.PostBody(), &payload) != nil {
				SendError(ctx, fasthttp.StatusBadRequest, "Invalid token import payload")
				return
			}
			result, err = manager.ImportQwenWorkToken(authCtx, payload)
			payload = localaccount.QwenWorkImportRequest{}
		}
		p.InvalidateModels()
	case strings.HasSuffix(path, "/callback"):
		var payload struct {
			SessionID string `json:"session_id"`
			URL       string `json:"url"`
		}
		if len(ctx.PostBody()) > 16384 || sonic.Unmarshal(ctx.PostBody(), &payload) != nil {
			SendError(ctx, 400, "Invalid login callback payload")
			return
		}
		err = manager.CompleteLogin(payload.SessionID, payload.URL)
		p.InvalidateModels()
		result = manager.Status()
	case strings.HasSuffix(path, "/credits"):
		authCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_, err = manager.RefreshCredits(authCtx)
		result = manager.Status()
	case strings.HasSuffix(path, "/checkin"):
		authCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_, err = manager.Checkin(authCtx)
		result = manager.Status()
	case strings.HasSuffix(path, "/models/probe"):
		var payload struct {
			Models []string `json:"models"`
		}
		if len(ctx.PostBody()) > 0 {
			if len(ctx.PostBody()) > 32768 || sonic.Unmarshal(ctx.PostBody(), &payload) != nil {
				SendError(ctx, fasthttp.StatusBadRequest, "Invalid model probe payload")
				return
			}
		}
		probeCtx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		if p.GetProviderKey() != schemas.QwenWork {
			SendError(ctx, fasthttp.StatusBadRequest, "Model probing is only supported for QwenWork accounts")
			return
		}
		result, err = p.ProbeQwenWorkModels(probeCtx, payload.Models)
		p.InvalidateModels()
	case strings.HasSuffix(path, "/fingerprint/rotate"):
		if p.GetProviderKey() != schemas.QwenWork {
			SendError(ctx, fasthttp.StatusBadRequest, "Fingerprint rotation is only supported for QwenWork accounts")
			return
		}
		result, err = manager.RotateQwenWorkFingerprint()
	case strings.HasSuffix(path, "/wasm/check"):
		var payload struct {
			WasmPath string `json:"wasm_path"`
		}
		if len(ctx.PostBody()) > 0 {
			if len(ctx.PostBody()) > 8192 || sonic.Unmarshal(ctx.PostBody(), &payload) != nil {
				SendError(ctx, fasthttp.StatusBadRequest, "Invalid wasm check payload")
				return
			}
		}
		checkCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if p.GetProviderKey() != schemas.QwenWork {
			SendError(ctx, fasthttp.StatusBadRequest, "Wasm check is only supported for QwenWork accounts")
			return
		}
		result, err = manager.CheckQwenWorkWasm(checkCtx, payload.WasmPath)
	default:
		authCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		err = manager.Detect(authCtx)
		if err == nil && (p.GetProviderKey() == schemas.CodeBuddy || p.GetProviderKey() == schemas.QwenWork || p.GetProviderKey() == schemas.DoubaoWork) {
			_, _ = manager.RefreshCredits(authCtx)
		}
		p.InvalidateModels()
		result = manager.Status()
	}
	if err != nil {
		if logger != nil {
			logger.Warn("local account action failed: provider=%s path=%s err=%s", name, path, err.Error())
		}
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}
	if manager.TakeModelRefresh() {
		p.InvalidateModels()
		if h.config != nil && h.config.ModelCatalog != nil {
			h.config.ModelCatalog.InvalidateLiveProvider(schemas.ModelProvider(name))
		}
		refreshCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		_ = h.manager.RefreshLiveModelsForAllKeys(refreshCtx, schemas.ModelProvider(name))
		cancel()
	}
	data, err := schemas.MarshalSorted(result)
	if err != nil {
		SendError(ctx, 500, "Cannot encode account status")
		return
	}
	ctx.SetContentType("application/json")
	ctx.SetBody(data)
}

// Existing custom providers may already use a newly introduced first-party name.
func (h *ProviderHandler) isNativeAccountProvider(provider schemas.ModelProvider) bool {
	if !schemas.IsLocalAccountProvider(provider) {
		return false
	}
	if h.config == nil || h.config.LiveStore == nil {
		return true
	}
	stored, ok := h.config.LiveStore.Collections.Providers.Get(string(provider))
	return !ok || stored.Config.CustomProviderConfig == nil
}
