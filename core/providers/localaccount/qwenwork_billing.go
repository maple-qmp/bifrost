package localaccount

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
)

// QwenWorkModelProbeResponse summarizes a model availability probe run and current account status.
type QwenWorkModelProbeResponse struct {
	Results []QwenWorkModelProbeResult `json:"results"`
	Account AccountStatus              `json:"account"`
}

func (m *Manager) doQwenAuthedGet(ctx context.Context, path string) (int, []byte, error) {
	for attempt := 0; attempt < 2; attempt++ {
		snap, err := m.qwenWorkSession(ctx, attempt == 1)
		if err != nil {
			return 0, nil, err
		}
		m.mu.Lock()
		headers := m.qwenClientHeadersLocked(&qwenWorkCredential{
			MachineID:     snap.MachineID,
			DeviceProfile: snap.DeviceProfile,
			AccessToken:   snap.AccessToken,
		})
		m.mu.Unlock()

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, snap.Origin+path, nil)
		if err != nil {
			return 0, nil, err
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := m.http.Do(req)
		if err != nil {
			return 0, nil, errors.New("qwenwork request failed")
		}
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxAuthBytes+1))
		resp.Body.Close()
		if readErr != nil || len(raw) > maxAuthBytes {
			return resp.StatusCode, nil, errors.New("invalid qwenwork response")
		}
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			continue
		}
		return resp.StatusCode, raw, nil
	}
	return 0, nil, errors.New("qwenwork authorization failed")
}

func unwrapQwenDataJSON(raw []byte) []byte {
	return unwrapQwenNestedData(raw)
}

func parseFlexibleInt64(raw json.RawMessage) int64 {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return 0
	}
	var f float64
	if json.Unmarshal(raw, &f) == nil {
		return int64(f)
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		if v, err := strconv.ParseFloat(strings.TrimSpace(s), 64); err == nil {
			return int64(v)
		}
	}
	return 0
}

func parseFlexibleTimeMS(raw json.RawMessage) int64 {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return 0
	}
	var f float64
	if json.Unmarshal(raw, &f) == nil && f > 0 {
		if f < 1e11 {
			return int64(f * 1000)
		}
		return int64(f)
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		s = strings.TrimSpace(s)
		if s == "" {
			return 0
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil && f > 0 {
			if f < 1e11 {
				return int64(f * 1000)
			}
			return int64(f)
		}
		for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05", "2006-01-02"} {
			if t, err := time.Parse(layout, s); err == nil {
				return t.UnixMilli()
			}
		}
	}
	return 0
}

func parseQwenWorkBalance(raw []byte, now time.Time) (*CreditQuota, error) {
	target := unwrapQwenDataJSON(raw)
	var b struct {
		Remain       json.RawMessage `json:"remain"`
		Available    json.RawMessage `json:"available"`
		Balance      json.RawMessage `json:"balance"`
		Used         json.RawMessage `json:"used"`
		Total        json.RawMessage `json:"total"`
		Frozen       json.RawMessage `json:"frozen"`
		FreezeCredit json.RawMessage `json:"freeze_credit"`
		Plan         string          `json:"plan"`
		PlanName     string          `json:"plan_name"`
	}
	if err := json.Unmarshal(target, &b); err != nil {
		return nil, errors.New("invalid qwenwork balance payload")
	}
	remain := parseFlexibleInt64(b.Remain)
	if remain == 0 {
		remain = parseFlexibleInt64(b.Available)
	}
	if remain == 0 {
		remain = parseFlexibleInt64(b.Balance)
	}
	used := parseFlexibleInt64(b.Used)
	total := parseFlexibleInt64(b.Total)
	frozen := parseFlexibleInt64(b.Frozen)
	if frozen == 0 {
		frozen = parseFlexibleInt64(b.FreezeCredit)
	}
	if total == 0 && (remain > 0 || used > 0) {
		total = remain + used
	}
	if remain == 0 && total > used {
		remain = total - used
	}
	plan := strings.TrimSpace(b.Plan)
	if plan == "" {
		plan = strings.TrimSpace(b.PlanName)
	}
	return &CreditQuota{
		Remain:    remain,
		Used:      used,
		Total:     total,
		Frozen:    frozen,
		Plan:      plan,
		UpdatedAt: now.UnixMilli(),
	}, nil
}

func parseQwenWorkWallets(raw []byte) ([]QwenWorkWalletInfo, error) {
	target := unwrapQwenDataJSON(raw)
	var list []json.RawMessage
	if err := json.Unmarshal(target, &list); err != nil {
		var wrapper struct {
			Wallets       []json.RawMessage `json:"wallets"`
			Items         []json.RawMessage `json:"items"`
			List          []json.RawMessage `json:"list"`
			ActiveWallets *struct {
				Wallets []json.RawMessage `json:"wallets"`
			} `json:"active_wallets"`
		}
		if err2 := json.Unmarshal(target, &wrapper); err2 != nil {
			return nil, errors.New("invalid qwenwork wallets payload")
		}
		switch {
		case len(wrapper.Wallets) > 0:
			list = wrapper.Wallets
		case wrapper.ActiveWallets != nil && len(wrapper.ActiveWallets.Wallets) > 0:
			list = wrapper.ActiveWallets.Wallets
		case len(wrapper.Items) > 0:
			list = wrapper.Items
		default:
			list = wrapper.List
		}
	}

	out := make([]QwenWorkWalletInfo, 0, len(list))
	for _, item := range list {
		var w struct {
			ID         string          `json:"id"`
			WalletID   string          `json:"wallet_id"`
			Kind       string          `json:"kind"`
			WalletType string          `json:"wallet_type"`
			Type       string          `json:"type"`
			Name       string          `json:"name"`
			Title      string          `json:"title"`
			Balance    json.RawMessage `json:"balance"`
			Remain     json.RawMessage `json:"remain"`
			Available  json.RawMessage `json:"available"`
			Frozen     json.RawMessage `json:"frozen"`
			ValidFrom  json.RawMessage `json:"valid_from"`
			StartTime  json.RawMessage `json:"start_time"`
			ValidTo    json.RawMessage `json:"valid_to"`
			EndTime    json.RawMessage `json:"end_time"`
			ExpireTime json.RawMessage `json:"expire_time"`
			ExpiresAt  json.RawMessage `json:"expires_at"`
		}
		if json.Unmarshal(item, &w) != nil {
			continue
		}
		id := strings.TrimSpace(w.ID)
		if id == "" {
			id = strings.TrimSpace(w.WalletID)
		}
		kind := strings.TrimSpace(w.Kind)
		if kind == "" {
			kind = strings.TrimSpace(w.WalletType)
		}
		if kind == "" {
			kind = strings.TrimSpace(w.Type)
		}
		name := strings.TrimSpace(w.Name)
		if name == "" {
			name = strings.TrimSpace(w.Title)
		}
		bal := parseFlexibleInt64(w.Balance)
		if bal == 0 {
			bal = parseFlexibleInt64(w.Remain)
		}
		if bal == 0 {
			bal = parseFlexibleInt64(w.Available)
		}
		validFrom := parseFlexibleTimeMS(w.ValidFrom)
		if validFrom == 0 {
			validFrom = parseFlexibleTimeMS(w.StartTime)
		}
		validTo := parseFlexibleTimeMS(w.ValidTo)
		if validTo == 0 {
			validTo = parseFlexibleTimeMS(w.EndTime)
		}
		if validTo == 0 {
			validTo = parseFlexibleTimeMS(w.ExpireTime)
		}
		if validTo == 0 {
			validTo = parseFlexibleTimeMS(w.ExpiresAt)
		}
		out = append(out, QwenWorkWalletInfo{
			ID:        id,
			Kind:      kind,
			Name:      name,
			Balance:   bal,
			Frozen:    parseFlexibleInt64(w.Frozen),
			ValidFrom: validFrom,
			ValidTo:   validTo,
		})
	}
	return out, nil
}

// RefreshQwenWorkCredits fetches account-context, balance, and wallets for QwenWork.
func (m *Manager) RefreshQwenWorkCredits(ctx context.Context) (*CreditQuota, error) {
	if m.kind != schemas.QwenWork {
		return nil, errors.New("qwenwork credits are only supported for QwenWork accounts")
	}
	m.billingMu.Lock()
	defer m.billingMu.Unlock()

	snap, err := m.qwenWorkSession(ctx, false)
	if err != nil {
		m.setCreditError(err)
		return nil, err
	}

	now := time.Now()
	var planName string
	if acctInfo, code, acctErr := m.fetchQwenAccountContext(ctx, snap.Origin, snap.AccessToken); acctErr == nil && code == http.StatusOK {
		planName = acctInfo.Plan
	}

	balStatus, balRaw, balErr := m.doQwenAuthedGet(ctx, "/api/v1/adapter/user/balance")
	if balErr != nil {
		m.setCreditError(balErr)
		return nil, balErr
	}
	if balStatus != http.StatusOK {
		err := fmt.Errorf("qwenwork balance request failed (HTTP %d): %s", balStatus, redactQwenWorkError(string(balRaw)))
		m.setCreditError(err)
		return nil, err
	}
	quota, err := parseQwenWorkBalance(balRaw, now)
	if err != nil {
		m.setCreditError(err)
		return nil, err
	}
	if quota.Plan == "" {
		quota.Plan = planName
	}
	if quota.Plan == "" {
		quota.Plan = snap.Plan
	}

	var wallets []QwenWorkWalletInfo
	walStatus, walRaw, walErr := m.doQwenAuthedGet(ctx, "/api/v1/adapter/user/wallets")
	if walErr == nil && walStatus == http.StatusOK {
		if parsed, pErr := parseQwenWorkWallets(walRaw); pErr == nil {
			wallets = parsed
			quota.Packages = len(parsed)
		}
	}

	m.mu.Lock()
	cp := *quota
	m.credits = &cp
	if wallets != nil {
		m.qwenWallets = wallets
	}
	if planName != "" && m.qwenCred != nil {
		m.qwenCred.Plan = planName
	}
	m.mu.Unlock()
	return quota, nil
}

// ClaimQwenWorkDaily sends an empty-body POST to daily-credit-notice/claim.
// Prod returns 404 when unsupported; that marks CheckinStatus.Unsupported without invalidating tokens.
func (m *Manager) ClaimQwenWorkDaily(ctx context.Context) (*CheckinStatus, error) {
	if m.kind != schemas.QwenWork {
		return nil, errors.New("daily credit claim is only supported for QwenWork accounts")
	}
	m.billingMu.Lock()
	defer m.billingMu.Unlock()

	now := time.Now()
	today := now.Format("2006-01-02")

	var statusCode int
	var raw []byte
	var reqErr error

	for attempt := 0; attempt < 2; attempt++ {
		snap, err := m.qwenWorkSession(ctx, attempt == 1)
		if err != nil {
			st := CheckinStatus{
				LastDate:    today,
				LastStatus:  CheckinStatusFailed,
				LastMessage: redactQwenWorkError(err.Error()),
				LastRunAt:   now.UnixMilli(),
			}
			m.mu.Lock()
			m.qwenCheckin = &st
			m.mu.Unlock()
			cp := st
			return &cp, err
		}

		m.mu.Lock()
		headers := m.qwenClientHeadersLocked(&qwenWorkCredential{
			MachineID:     snap.MachineID,
			DeviceProfile: snap.DeviceProfile,
			AccessToken:   snap.AccessToken,
		})
		m.mu.Unlock()

		// Daily claim requires an empty request body (nil, never "{}").
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, snap.Origin+"/api/v1/adapter/user/daily-credit-notice/claim", nil)
		if err != nil {
			return nil, err
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := m.http.Do(req)
		if err != nil {
			reqErr = errors.New("qwenwork daily claim request failed")
			break
		}
		bodyBytes, rErr := io.ReadAll(io.LimitReader(resp.Body, maxAuthBytes+1))
		resp.Body.Close()
		if rErr != nil || len(bodyBytes) > maxAuthBytes {
			reqErr = errors.New("invalid qwenwork daily claim response")
			break
		}
		statusCode = resp.StatusCode
		raw = bodyBytes
		if statusCode == http.StatusUnauthorized && attempt == 0 {
			continue
		}
		break
	}

	if reqErr != nil {
		st := CheckinStatus{
			LastDate:    today,
			LastStatus:  CheckinStatusFailed,
			LastMessage: redactQwenWorkError(reqErr.Error()),
			LastRunAt:   now.UnixMilli(),
		}
		m.mu.Lock()
		m.qwenCheckin = &st
		m.mu.Unlock()
		cp := st
		return &cp, reqErr
	}

	if statusCode == http.StatusNotFound {
		st := CheckinStatus{
			LastDate:    today,
			LastStatus:  CheckinStatusUnsupported,
			LastMessage: "当前环境不支持每日免费积分领取",
			LastRunAt:   now.UnixMilli(),
			Unsupported: true,
			StatusCode:  http.StatusNotFound,
		}
		m.mu.Lock()
		m.qwenCheckin = &st
		m.mu.Unlock()
		cp := st
		return &cp, nil
	}

	if statusCode >= 400 {
		errMsg := redactQwenWorkError(string(raw))
		if errMsg == "" {
			errMsg = fmt.Sprintf("daily claim failed (HTTP %d)", statusCode)
		}
		st := CheckinStatus{
			LastDate:    today,
			LastStatus:  CheckinStatusFailed,
			LastMessage: errMsg,
			LastRunAt:   now.UnixMilli(),
			StatusCode:  statusCode,
		}
		m.mu.Lock()
		m.qwenCheckin = &st
		m.mu.Unlock()
		cp := st
		return &cp, errors.New(errMsg)
	}

	msg := "Claimed daily credits"
	lower := strings.ToLower(string(raw))
	status := CheckinStatusOK
	if strings.Contains(lower, "already") || strings.Contains(string(raw), "已领取") {
		status = CheckinStatusAlready
		msg = "Already claimed today"
	}
	st := CheckinStatus{
		LastDate:    today,
		LastStatus:  status,
		LastMessage: msg,
		LastRunAt:   now.UnixMilli(),
		StatusCode:  statusCode,
	}
	m.mu.Lock()
	m.qwenCheckin = &st
	m.mu.Unlock()

	// Best-effort refresh of credits/wallets after claim.
	go func() {
		rCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = m.RefreshQwenWorkCredits(rCtx)
	}()

	cp := st
	return &cp, nil
}

// ProbeQwenWorkModels sends minimal non-streaming probe requests to classify per-model availability.
func (p *Provider) ProbeQwenWorkModels(ctx context.Context, models []string) (*QwenWorkModelProbeResponse, error) {
	if p.kind != schemas.QwenWork {
		return nil, errors.New("model probing is only supported for QwenWork")
	}

	targets := make([]string, 0, len(models))
	seen := make(map[string]bool)
	sourceList := models
	if len(sourceList) == 0 {
		bCtx := schemas.NewBifrostContext(ctx, schemas.NoDeadline)
		if listed, listErr := p.qwenListModels(bCtx); listErr == nil && listed != nil && len(listed.Data) > 0 {
			sourceList = make([]string, 0, len(listed.Data))
			for _, m := range listed.Data {
				sourceList = append(sourceList, m.ID)
			}
		} else {
			sourceList = qwenWorkPresetModels
		}
	}
	for _, m := range sourceList {
		trimmed := stripQwenWorkModelPrefix(m)
		if trimmed == "" || seen[trimmed] {
			continue
		}
		seen[trimmed] = true
		targets = append(targets, trimmed)
	}

	results := make([]QwenWorkModelProbeResult, 0, len(targets))
	maxTokens := 16
	for _, model := range targets {
		start := time.Now()
		probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		bCtx := schemas.NewBifrostContext(probeCtx, schemas.NoDeadline)
		_, bErr := p.ChatCompletion(bCtx, schemas.Key{}, &schemas.BifrostChatRequest{
			Provider: schemas.QwenWork,
			Model:    model,
			Input: []schemas.ChatMessage{
				{
					Role:    schemas.ChatMessageRoleUser,
					Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("ping")},
				},
			},
			Params: &schemas.ChatParameters{
				MaxCompletionTokens: &maxTokens,
			},
		})
		cancel()
		latMS := time.Since(start).Milliseconds()

		res := QwenWorkModelProbeResult{
			Model:     model,
			LatencyMS: latMS,
			CheckedAt: time.Now().UnixMilli(),
		}
		if bErr == nil {
			res.Status = "available"
			res.HTTPStatus = http.StatusOK
		} else {
			if bErr.StatusCode != nil {
				res.HTTPStatus = *bErr.StatusCode
			}
			if bErr.Error != nil {
				res.Message = redactQwenWorkError(bErr.Error.Message)
			}
			switch {
			case bErr.Error != nil && bErr.Error.Type != nil && *bErr.Error.Type == "qwenwork_wasm_unavailable":
				res.Status = "wasm_unavailable"
			case res.HTTPStatus == http.StatusForbidden:
				res.Status = "plan_restricted"
			case res.HTTPStatus == http.StatusUnauthorized:
				res.Status = "auth_expired"
			case res.HTTPStatus == http.StatusTooManyRequests:
				res.Status = "rate_limited"
			default:
				res.Status = "transport_error"
			}
		}
		results = append(results, res)
	}

	p.account.mu.Lock()
	if p.account.qwenModelHealth == nil {
		p.account.qwenModelHealth = make(map[string]QwenWorkModelProbeResult, len(results))
	}
	for _, r := range results {
		p.account.qwenModelHealth[r.Model] = r
	}
	p.account.modelsDirty = true
	p.account.mu.Unlock()

	return &QwenWorkModelProbeResponse{
		Results: results,
		Account: p.account.Status(),
	}, nil
}
