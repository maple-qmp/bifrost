package localaccount

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
)

const (
	buddyBillingCN          = "https://www.codebuddy.cn"
	buddyBillingStagingCN   = "https://staging.codebuddy.cn"
	buddyBillingIntl        = "https://www.workbuddy.ai"
	buddyBillingUserV2      = "/v2/billing/meter/get-user-resource"
	buddyBillingUserV1      = "/billing/meter/get-user-resource"
	buddyBillingEntV2       = "/v2/billing/meter/get-enterprise-user-usage"
	buddyCheckinV2          = "/v2/billing/meter/daily-checkin"
	buddyCheckinV1          = "/billing/meter/daily-checkin"
	buddyPackageEndLayout   = "2006-01-02 15:04:05"
	buddyExpiringSoonWindow = 7 * 24 * time.Hour

	CheckinStatusOK          = "checked_in"
	CheckinStatusAlready     = "already_checked_in"
	CheckinStatusFailed      = "failed"
	CheckinStatusUnsupported = "unsupported"
)

var (
	// Overridden in unit tests so transient retry tests complete quickly.
	billingRetryDelay     = 2 * time.Second
	buddyCNZone           = time.FixedZone("UTC+8", 8*60*60)
	alreadyCheckinMarkers = []string{"已签到", "already"}
)

type checkinRecord struct {
	LastDate    string `json:"last_date,omitempty"`
	LastStatus  string `json:"last_status,omitempty"`
	LastMessage string `json:"last_message,omitempty"`
	LastRunAt   int64  `json:"last_run_at,omitempty"`
}

type billingAPIError struct {
	status    int
	code      int
	msg       string
	transient bool
}

func (e *billingAPIError) Error() string {
	if e.code != 0 && e.msg != "" {
		return fmt.Sprintf("CodeBuddy billing error (code %d): %s", e.code, e.msg)
	}
	if e.msg != "" {
		return fmt.Sprintf("CodeBuddy billing error (HTTP %d): %s", e.status, e.msg)
	}
	return fmt.Sprintf("CodeBuddy billing request failed (HTTP %d)", e.status)
}

func isAlreadyCheckinErr(err error) bool {
	var be *billingAPIError
	if !errors.As(err, &be) {
		return false
	}
	lower := strings.ToLower(be.msg)
	for _, marker := range alreadyCheckinMarkers {
		if strings.Contains(be.msg, marker) || strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func (m *Manager) billingBase(s *session) string {
	if m.billingBaseOverride != "" {
		return m.billingBaseOverride
	}
	if s == nil {
		return buddyBillingCN
	}
	if !s.international {
		if s.origin == buddyStagingOrigin {
			return buddyBillingStagingCN
		}
		return buddyBillingCN
	}
	domain := strings.ToLower(strings.TrimSpace(s.headers["X-Domain"]))
	if domain == "workbuddy.ai" || domain == "www.workbuddy.ai" || strings.HasSuffix(domain, ".workbuddy.ai") {
		return buddyBillingIntl
	}
	if s.origin != "" {
		return s.origin
	}
	return buddyBillingIntl
}

func billingMeterPaths(s *session, v2Path, v1Path string) []string {
	if s != nil && s.international {
		return []string{v1Path, v2Path}
	}
	return []string{v2Path}
}

func deriveStableBillingID(uid, purpose string) string {
	sum := sha256.Sum256([]byte("bifrost:" + purpose + ":" + uid))
	return hex.EncodeToString(sum[:18])
}

func billingHeaders(s *session) map[string]string {
	international := s != nil && s.international
	origin := ""
	if s != nil {
		origin = s.origin
	}
	originHdr := buddyOriginHeader(origin, international)
	h := map[string]string{
		"Authorization":       "Bearer " + s.token,
		"Accept":              "application/json",
		"Content-Type":        "application/json",
		"X-CodeBuddy-Request": "1",
		"X-Requested-With":    "XMLHttpRequest",
		"Accept-Language":     buddyAcceptLanguage(international),
		"Origin":              originHdr,
		"Referer":             originHdr + "/",
		"User-Agent":          "WorkBuddy/" + resolveWorkBuddyVersion(),
	}
	for _, key := range []string{"X-User-Id", "X-Domain", "X-Enterprise-Id", "X-Tenant-Id"} {
		if v := s.headers[key]; v != "" {
			h[key] = v
		}
	}
	if h["X-Enterprise-Id"] == "" {
		h["X-No-Enterprise-Id"] = "1"
	}
	uid := s.uid
	if uid == "" {
		uid = s.headers["X-User-Id"]
	}
	if uid == "" {
		h["X-No-User-Id"] = "1"
	}
	if h["X-Domain"] == "" {
		h["X-No-Department-Info"] = "1"
	}
	if s.deviceID != "" {
		h["X-Device-Id"] = s.deviceID
		h["X-Machine-ID"] = s.deviceID
	} else if uid != "" {
		h["X-Machine-ID"] = deriveStableBillingID(uid, "machine")
	}
	if s.sessionState != "" {
		h["X-Session-ID"] = s.sessionState
	} else if uid != "" {
		h["X-Session-ID"] = deriveStableBillingID(uid, "session")
	}
	if s.deviceToken != "" {
		h["X-Device-Token"] = s.deviceToken
	}
	return h
}

func (m *Manager) doBillingJSON(ctx context.Context, endpoint string, headers map[string]string, body any) (json.RawMessage, string, error) {
	rawBody := []byte("{}")
	if body != nil {
		var err error
		rawBody, err = json.Marshal(body)
		if err != nil {
			return nil, "", err
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(rawBody))
	if err != nil {
		return nil, "", err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := m.http.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxAuthBytes+1))
	if err != nil || len(raw) > maxAuthBytes {
		return nil, "", errors.New("invalid CodeBuddy billing response")
	}
	if resp.StatusCode >= 400 {
		var env struct {
			Code int    `json:"code"`
			Msg  string `json:"msg"`
		}
		_ = json.Unmarshal(raw, &env)
		msg := strings.TrimSpace(env.Msg)
		if _, classified := classifyBuddyAuthError(resp.StatusCode, resp.Header.Get("WWW-Authenticate"), raw); classified != "" {
			msg = classified
		}
		if msg == "" {
			msg = strings.TrimSpace(string(raw))
		}
		if len(msg) > 200 {
			msg = msg[:200]
		}
		return nil, "", &billingAPIError{
			status:    resp.StatusCode,
			code:      env.Code,
			msg:       msg,
			transient: resp.StatusCode >= 500 || env.Code == 10000,
		}
	}
	var env struct {
		Code int             `json:"code"`
		Msg  string          `json:"msg"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, "", errors.New("invalid CodeBuddy billing payload")
	}
	if env.Code != 0 {
		msg := strings.TrimSpace(env.Msg)
		if len(msg) > 200 {
			msg = msg[:200]
		}
		return nil, "", &billingAPIError{
			status:    resp.StatusCode,
			code:      env.Code,
			msg:       msg,
			transient: env.Code == 10000,
		}
	}
	return env.Data, env.Msg, nil
}

func isTransientBillingError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var be *billingAPIError
	if errors.As(err, &be) {
		return be.transient
	}
	return true
}

func (m *Manager) billingCall(ctx context.Context, s *session, paths []string, body any) (json.RawMessage, string, error) {
	base := m.billingBase(s)
	headers := billingHeaders(s)
	runOnce := func() (json.RawMessage, string, error) {
		var lastErr error
		for i, path := range paths {
			data, msg, err := m.doBillingJSON(ctx, base+path, headers, body)
			if err == nil {
				return data, msg, nil
			}
			lastErr = err
			var be *billingAPIError
			if !errors.As(err, &be) || be.status != http.StatusNotFound || i == len(paths)-1 {
				return nil, "", err
			}
		}
		return nil, "", lastErr
	}
	data, msg, err := runOnce()
	if err == nil || !isTransientBillingError(err) {
		return data, msg, err
	}
	for attempt := 1; attempt <= 2; attempt++ {
		timer := time.NewTimer(time.Duration(attempt) * billingRetryDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, "", ctx.Err()
		case <-timer.C:
		}
		data, msg, err = runOnce()
		if err == nil || !isTransientBillingError(err) {
			return data, msg, err
		}
	}
	return nil, "", err
}

func parsePackageEndTime(deductionEndMS int64, expired, packageEnd, cycleEnd string) (time.Time, bool) {
	if deductionEndMS > 0 {
		return time.UnixMilli(deductionEndMS).In(buddyCNZone), true
	}
	for _, raw := range []string{expired, packageEnd, cycleEnd} {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if t, err := time.ParseInLocation(buddyPackageEndLayout, raw, buddyCNZone); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

type rawCreditPackage struct {
	CapacityRemain      int64  `json:"CapacityRemain"`
	CapacityUsed        int64  `json:"CapacityUsed"`
	CapacitySize        int64  `json:"CapacitySize"`
	CycleCapacityRemain int64  `json:"CycleCapacityRemain"`
	CycleCapacityUsed   int64  `json:"CycleCapacityUsed"`
	CycleCapacitySize   int64  `json:"CycleCapacitySize"`
	ExpiredTime         string `json:"ExpiredTime"`
	PackageEndTime      string `json:"PackageEndTime"`
	CycleEndTime        string `json:"CycleEndTime"`
	DeductionEndTime    int64  `json:"DeductionEndTime"`
}

func computePackageQuota(pkg rawCreditPackage) (remain, used, size int64) {
	if pkg.CycleCapacitySize > 0 {
		size = pkg.CycleCapacitySize
		remain = pkg.CycleCapacityRemain
		if remain < 0 {
			remain = 0
		}
		if remain > size {
			remain = size
		}
		used = size - remain
		if pkg.CycleCapacityUsed > used {
			used = pkg.CycleCapacityUsed
			if size >= used {
				remain = size - used
			} else {
				remain = 0
			}
		}
		return remain, used, size
	}
	remain = pkg.CapacityRemain
	if remain < 0 {
		remain = 0
	}
	used = pkg.CapacityUsed
	if used < 0 {
		used = 0
	}
	size = pkg.CapacitySize
	if size < remain {
		size = remain
	}
	if used == 0 && size > remain {
		used = size - remain
	}
	return remain, used, size
}

func parsePersonalCredits(data json.RawMessage, now time.Time) (*CreditQuota, error) {
	var resp struct {
		Response struct {
			Data struct {
				TotalDosage int64              `json:"TotalDosage"`
				Accounts    []rawCreditPackage `json:"Accounts"`
			} `json:"Data"`
		} `json:"Response"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, errors.New("invalid CodeBuddy resource quota payload")
	}
	var remain, used, total, expiring int64
	var earliestAt time.Time
	for _, pkg := range resp.Response.Data.Accounts {
		r, u, s := computePackageQuota(pkg)
		remain += r
		used += u
		total += s
		if r <= 0 {
			continue
		}
		if end, ok := parsePackageEndTime(pkg.DeductionEndTime, pkg.ExpiredTime, pkg.PackageEndTime, pkg.CycleEndTime); ok && end.After(now) {
			if earliestAt.IsZero() || end.Before(earliestAt) {
				earliestAt = end
			}
			if !end.After(now.Add(buddyExpiringSoonWindow)) {
				expiring += r
			}
		}
	}
	if dosage := resp.Response.Data.TotalDosage; dosage > total {
		total = dosage
		if derived := total - remain; derived > used {
			used = derived
		}
	}
	quota := &CreditQuota{
		Remain:    remain,
		Used:      used,
		Total:     total,
		Expiring:  expiring,
		Packages:  len(resp.Response.Data.Accounts),
		UpdatedAt: now.UnixMilli(),
	}
	if !earliestAt.IsZero() {
		quota.EarliestExp = earliestAt.Format("2006-01-02")
	}
	return quota, nil
}

func parseEnterpriseCredits(data json.RawMessage, now time.Time) (*CreditQuota, error) {
	var resp struct {
		Credit         float64 `json:"credit"`
		LimitNum       int64   `json:"limitNum"`
		LimitNumSnake  int64   `json:"limit_num"`
		UsedNum        float64 `json:"used_num"`
		CycleEndTime   string  `json:"cycleEndTime"`
		CycleResetTime string  `json:"cycleResetTime"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, errors.New("invalid CodeBuddy enterprise quota payload")
	}
	limit := resp.LimitNum
	if limit == 0 && resp.LimitNumSnake != 0 {
		limit = resp.LimitNumSnake
	}
	usedFloat := resp.Credit
	if usedFloat == 0 && resp.UsedNum != 0 {
		usedFloat = resp.UsedNum
	}
	used := int64(math.Round(usedFloat))
	if used < 0 {
		used = 0
	}
	if limit < 0 {
		return &CreditQuota{
			Remain:     0,
			Used:       used,
			Total:      -1,
			Unlimited:  true,
			Enterprise: true,
			UpdatedAt:  now.UnixMilli(),
		}, nil
	}
	remain := limit - used
	if remain < 0 {
		remain = 0
	}
	quota := &CreditQuota{
		Remain:     remain,
		Used:       used,
		Total:      limit,
		Enterprise: true,
		UpdatedAt:  now.UnixMilli(),
	}
	if end, ok := parsePackageEndTime(0, "", "", resp.CycleEndTime); ok {
		if end.After(now) {
			quota.EarliestExp = end.Format("2006-01-02")
			if !end.After(now.Add(buddyExpiringSoonWindow)) {
				quota.Expiring = remain
			}
		}
	} else if reset, ok := parsePackageEndTime(0, "", "", resp.CycleResetTime); ok && reset.After(now) {
		quota.EarliestExp = reset.Format("2006-01-02")
		if !reset.After(now.Add(buddyExpiringSoonWindow)) {
			quota.Expiring = remain
		}
	}
	return quota, nil
}

// RefreshCredits fetches the current account credits/quota and caches it on the manager.
func (m *Manager) RefreshCredits(ctx context.Context) (*CreditQuota, error) {
	if m.kind == schemas.QwenWork {
		return m.RefreshQwenWorkCredits(ctx)
	}
	if m.kind != schemas.CodeBuddy {
		return nil, errors.New("credits are only supported for CodeBuddy and QwenWork accounts")
	}
	m.billingMu.Lock()
	defer m.billingMu.Unlock()

	s, err := m.authorize(ctx)
	if err != nil {
		m.setCreditError(err)
		return nil, err
	}
	now := time.Now()
	var quota *CreditQuota
	if s.headers["X-Enterprise-Id"] != "" {
		data, _, callErr := m.billingCall(ctx, s, []string{buddyBillingEntV2}, map[string]any{})
		if callErr != nil {
			m.setCreditError(callErr)
			return nil, callErr
		}
		quota, err = parseEnterpriseCredits(data, now)
	} else {
		body := map[string]any{
			"PageNumber":               1,
			"PageSize":                 100,
			"ProductCode":              "p_tcaca",
			"Status":                   []int{0, 3},
			"PackageEndTimeRangeBegin": now.Format(buddyPackageEndLayout),
			"PackageEndTimeRangeEnd":   now.Add(365 * 101 * 24 * time.Hour).Format(buddyPackageEndLayout),
		}
		data, _, callErr := m.billingCall(ctx, s, billingMeterPaths(s, buddyBillingUserV2, buddyBillingUserV1), body)
		if callErr != nil {
			m.setCreditError(callErr)
			return nil, callErr
		}
		quota, err = parsePersonalCredits(data, now)
	}
	if err != nil {
		m.setCreditError(err)
		return nil, err
	}
	m.mu.Lock()
	cp := *quota
	m.credits = &cp
	m.mu.Unlock()
	return quota, nil
}

func (m *Manager) setCreditError(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.credits != nil {
		cp := *m.credits
		cp.Error = err.Error()
		m.credits = &cp
		return
	}
	m.credits = &CreditQuota{Error: err.Error(), UpdatedAt: time.Now().UnixMilli()}
}

func (m *Manager) checkinRecordPath() string {
	return filepath.Join(m.root, "codebuddy-checkin.json")
}

func (m *Manager) loadCheckinRecord() {
	var rec checkinRecord
	if readObject(m.checkinRecordPath(), &rec) == nil {
		m.checkinState = rec
	}
}

func (m *Manager) saveCheckinRecord(rec checkinRecord) {
	m.mu.Lock()
	m.checkinState = rec
	m.mu.Unlock()
	_ = atomicJSON(m.checkinRecordPath(), rec)
}

func (m *Manager) nextCheckinTimeLocked(now time.Time) int64 {
	if !m.autoCheckin || m.disabled {
		return 0
	}
	target := time.Date(now.Year(), now.Month(), now.Day(), m.checkinHour, m.checkinMinute, 0, 0, now.Location())
	today := now.Format("2006-01-02")
	alreadyDoneToday := m.checkinState.LastDate == today &&
		(m.checkinState.LastStatus == CheckinStatusOK || m.checkinState.LastStatus == CheckinStatusAlready)
	if !target.After(now) && alreadyDoneToday {
		target = target.AddDate(0, 0, 1)
	}
	if !target.After(now) && m.checkinState.LastDate == today && m.checkinState.LastStatus == CheckinStatusFailed {
		target = target.AddDate(0, 0, 1)
	}
	return target.UnixMilli()
}

func (m *Manager) checkinStatusLocked(now time.Time) *CheckinStatus {
	if m.kind != schemas.CodeBuddy {
		return nil
	}
	return &CheckinStatus{
		AutoEnabled: m.autoCheckin,
		CheckinTime: m.checkinTime,
		LastDate:    m.checkinState.LastDate,
		LastStatus:  m.checkinState.LastStatus,
		LastMessage: m.checkinState.LastMessage,
		LastRunAt:   m.checkinState.LastRunAt,
		NextRunAt:   m.nextCheckinTimeLocked(now),
	}
}

// Checkin runs a daily check-in / credit claim and refreshes credits on success.
func (m *Manager) Checkin(ctx context.Context) (*CheckinStatus, error) {
	if m.kind == schemas.QwenWork {
		return m.ClaimQwenWorkDaily(ctx)
	}
	if m.kind != schemas.CodeBuddy {
		return nil, errors.New("check-in is only supported for CodeBuddy and QwenWork accounts")
	}
	m.billingMu.Lock()
	now := time.Now()
	today := now.Format("2006-01-02")
	s, err := m.authorize(ctx)
	if err != nil {
		m.billingMu.Unlock()
		m.saveCheckinRecord(checkinRecord{
			LastDate:    today,
			LastStatus:  CheckinStatusFailed,
			LastMessage: err.Error(),
			LastRunAt:   now.UnixMilli(),
		})
		return m.Status().Checkin, err
	}

	_, msg, callErr := m.billingCall(ctx, s, billingMeterPaths(s, buddyCheckinV2, buddyCheckinV1), map[string]any{})
	var rec checkinRecord
	var retErr error
	switch {
	case callErr == nil:
		if strings.TrimSpace(msg) == "" {
			msg = "Checked in"
		}
		rec = checkinRecord{
			LastDate:    today,
			LastStatus:  CheckinStatusOK,
			LastMessage: msg,
			LastRunAt:   now.UnixMilli(),
		}
	case isAlreadyCheckinErr(callErr):
		var be *billingAPIError
		alreadyMsg := callErr.Error()
		if errors.As(callErr, &be) && be.msg != "" {
			alreadyMsg = be.msg
		}
		rec = checkinRecord{
			LastDate:    today,
			LastStatus:  CheckinStatusAlready,
			LastMessage: alreadyMsg,
			LastRunAt:   now.UnixMilli(),
		}
	default:
		rec = checkinRecord{
			LastDate:    today,
			LastStatus:  CheckinStatusFailed,
			LastMessage: callErr.Error(),
			LastRunAt:   now.UnixMilli(),
		}
		retErr = callErr
	}
	m.saveCheckinRecord(rec)
	m.billingMu.Unlock()

	if retErr == nil {
		_, _ = m.RefreshCredits(ctx)
	}
	return m.Status().Checkin, retErr
}

func (m *Manager) startAutoCheckin() {
	if m.kind != schemas.CodeBuddy {
		return
	}
	m.mu.Lock()
	if !m.autoCheckin || m.checkinCancel != nil {
		m.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.checkinCancel = cancel
	m.checkinWG.Add(1)
	m.mu.Unlock()
	go m.runAutoCheckin(ctx)
}

func (m *Manager) close() {
	m.mu.Lock()
	cancel := m.checkinCancel
	m.checkinCancel = nil
	if m.login != nil {
		m.login.cancel()
		m.login = nil
	}
	m.current = nil
	m.qwenCred = nil
	signer := m.qwenSigner
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	m.checkinWG.Wait()
	if signer != nil {
		ctx, cancelClose := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancelClose()
		_ = signer.Close(ctx)
	}
}

func (m *Manager) runAutoCheckin(ctx context.Context) {
	defer m.checkinWG.Done()
	attemptedDay := ""
	for {
		now := time.Now()
		today := now.Format("2006-01-02")

		m.mu.Lock()
		disabled := m.disabled
		hour, minute := m.checkinHour, m.checkinMinute
		doneToday := m.checkinState.LastDate == today &&
			(m.checkinState.LastStatus == CheckinStatusOK || m.checkinState.LastStatus == CheckinStatusAlready)
		m.mu.Unlock()

		target := time.Date(now.Year(), now.Month(), now.Day(), hour, minute, 0, 0, now.Location())
		if !disabled && !doneToday && attemptedDay != today && !now.Before(target) {
			attemptedDay = today
			runCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
			_, _ = m.Checkin(runCtx)
			cancel()
			continue
		}

		next := target
		if !next.After(now) {
			next = target.AddDate(0, 0, 1)
		}
		timer := time.NewTimer(time.Until(next))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}
