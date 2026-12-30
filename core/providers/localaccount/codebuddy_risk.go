package localaccount

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
)

const (
	buddyOriginCN            = "https://www.codebuddy.cn"
	buddyRefreshSkew         = 10 * time.Minute
	buddyMinRefreshWait      = 5 * time.Minute
	buddyMaxAutoPause        = 6 * time.Hour
	buddyMaxRetryAfter       = 24 * time.Hour
	buddyRetryWindow         = 5 * time.Minute
	buddyMax429Retries       = 3
	maxBuddyDeviceTokenBytes = 4096
)

var (
	buddyRevokedPattern = regexp.MustCompile(`(?i)\brevoked\b|撤销|吊销|撤銷|吊銷`)
	buddyExpiredPattern = regexp.MustCompile(`(?i)\bexpired\b|过期|過期`)
	buddyNotNegPattern  = regexp.MustCompile(`(?i)\b(?:not|never)\s+(?:revoked|expired)\b|未撤销|未过期|未吊销`)
	buddyRestrictWords  = regexp.MustCompile(`(?i)unusual\s+activity|abnormal|异常行为|異常行為|已被限制`)
	buddyChannelWords   = regexp.MustCompile(`(?i)channel\s+verif|official\s+client|unapproved\s+channel|conversation\s+id\s+missing|渠道校验|官方客户端`)
)

type exchangeError struct {
	status     int
	wwwAuth    string
	retryAfter string
	body       []byte
	msg        string
}

func (e *exchangeError) Error() string {
	return e.msg
}

type refreshGuardRecord struct {
	CredFingerprint string `json:"cred_fingerprint,omitempty"`
	BlockedUntil    int64  `json:"blocked_until,omitempty"`
	LastFailedAt    int64  `json:"last_failed_at,omitempty"`
	Consecutive429  int    `json:"consecutive_429,omitempty"`
	ManualReview    bool   `json:"manual_review,omitempty"`
	Reason          string `json:"reason,omitempty"`
}

func buddyOriginHeader(origin string, international bool) string {
	if international {
		if strings.HasPrefix(origin, "https://") {
			return strings.TrimRight(origin, "/")
		}
		return buddyIntlOrigin
	}
	if origin == buddyStagingOrigin {
		return buddyBillingStagingCN
	}
	return buddyOriginCN
}

func buddyAcceptLanguage(international bool) string {
	if international {
		return "en-US"
	}
	return "zh-CN"
}

func sanitizeBuddyDeviceToken(raw string) string {
	v := strings.TrimSpace(raw)
	if v == "" || len(v) > maxBuddyDeviceTokenBytes {
		return ""
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		if c < 0x20 || c > 0x7e {
			return ""
		}
	}
	return v
}

func readBuddyDeviceTokenFile(path string) string {
	if path == "" {
		return ""
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxBuddyDeviceTokenBytes {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxBuddyDeviceTokenBytes+1))
	if err != nil || len(b) > maxBuddyDeviceTokenBytes {
		return ""
	}
	return sanitizeBuddyDeviceToken(string(b))
}

// resolveBuddyDeviceToken resolves an optional X-Device-Token via three tiers:
// per-account auth field > CODEBUDDY_DEVICE_TOKEN env > CODEBUDDY_DEVICE_TOKEN_FILE or <root>/codebuddy-device-token.
// Returned tokens are never logged or exposed in status payloads.
func resolveBuddyDeviceToken(root string, auth buddyAuth) string {
	if tok := sanitizeBuddyDeviceToken(auth.DeviceToken); tok != "" {
		return tok
	}
	if tok := sanitizeBuddyDeviceToken(auth.DeviceTokenSnake); tok != "" {
		return tok
	}
	if tok := sanitizeBuddyDeviceToken(os.Getenv("CODEBUDDY_DEVICE_TOKEN")); tok != "" {
		return tok
	}
	if envPath := strings.TrimSpace(os.Getenv("CODEBUDDY_DEVICE_TOKEN_FILE")); envPath != "" {
		if tok := readBuddyDeviceTokenFile(envPath); tok != "" {
			return tok
		}
	}
	if root != "" {
		return readBuddyDeviceTokenFile(filepath.Join(root, "codebuddy-device-token"))
	}
	return ""
}

func buddyCommonHeaders(uid, enterprise, domain, origin string, international bool, cliVer, deviceID, sessionState, deviceToken string) map[string]string {
	originHdr := buddyOriginHeader(origin, international)
	h := map[string]string{
		"Accept":              "application/json",
		"Accept-Language":     buddyAcceptLanguage(international),
		"X-Requested-With":    "XMLHttpRequest",
		"X-CodeBuddy-Request": "1",
		"Origin":              originHdr,
		"Referer":             originHdr + "/",
		"User-Agent":          codeBuddyUserAgent(cliVer),
		"X-Product":           "CodeBuddy",
		"X-IDE-Type":          "CLI",
		"X-IDE-Name":          "CLI",
		"X-IDE-Version":       cliVer,
		"X-Agent-Purpose":     "conversation",
		"X-Agent-Intent":      "craft",
		"X-Agent-Runtime":     "local-agent",
	}
	if uid != "" {
		h["X-User-Id"] = uid
	} else {
		h["X-No-User-Id"] = "1"
	}
	if enterprise != "" {
		h["X-Enterprise-Id"] = enterprise
		h["X-Tenant-Id"] = enterprise
	} else {
		h["X-No-Enterprise-Id"] = "1"
	}
	if domain != "" {
		h["X-Domain"] = domain
	} else {
		h["X-No-Department-Info"] = "1"
	}
	if deviceID != "" {
		h["X-Device-Id"] = deviceID
		h["X-Machine-ID"] = deviceID
	} else if uid != "" {
		h["X-Machine-ID"] = deriveStableBillingID(uid, "machine")
	}
	if sessionState != "" {
		h["X-Session-ID"] = sessionState
	} else if uid != "" {
		h["X-Session-ID"] = deriveStableBillingID(uid, "session")
	}
	if deviceToken != "" {
		h["X-Device-Token"] = deviceToken
	}
	return h
}

func firstUserMessageAnchor(r *schemas.BifrostChatRequest) string {
	if r == nil {
		return ""
	}
	for _, msg := range r.Input {
		if msg.Role != schemas.ChatMessageRoleUser || msg.Content == nil {
			continue
		}
		if msg.Content.ContentStr != nil {
			if s := strings.TrimSpace(*msg.Content.ContentStr); s != "" {
				return s
			}
		}
		for _, block := range msg.Content.ContentBlocks {
			if block.Type == schemas.ChatContentBlockTypeText && block.Text != nil {
				if s := strings.TrimSpace(*block.Text); s != "" {
					return s
				}
			}
		}
	}
	return ""
}

func deriveBuddyConversationID(r *schemas.BifrostChatRequest) string {
	anchor := firstUserMessageAnchor(r)
	if anchor == "" {
		return codeBuddyHexID()
	}
	sum := sha256.Sum256([]byte("codebuddy:conv:" + anchor))
	return hex.EncodeToString(sum[:16])
}

func buddyRefreshFingerprint(refreshToken string) string {
	if refreshToken == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("codebuddy:refresh:" + refreshToken))
	return hex.EncodeToString(sum[:8])
}

func parseBuddyRetryAfterSeconds(headerVal string, body []byte, now time.Time) int64 {
	clamp := func(sec int64) int64 {
		if sec <= 0 {
			return 0
		}
		maxSec := int64(buddyMaxRetryAfter / time.Second)
		if sec > maxSec {
			return maxSec
		}
		return sec
	}
	if raw := strings.TrimSpace(headerVal); raw != "" {
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n > 0 {
			return clamp(n)
		}
		if t, err := http.ParseTime(raw); err == nil {
			diff := int64(t.Sub(now).Seconds())
			if diff > 0 {
				return clamp(diff)
			}
		}
	}
	if len(body) > 0 && len(body) <= maxAuthBytes {
		var env struct {
			RetryAfter  float64 `json:"retry_after"`
			RetryPolicy struct {
				RetryAfter float64 `json:"retry_after"`
			} `json:"retry_policy"`
			Data struct {
				RetryAfter  float64 `json:"retry_after"`
				RetryPolicy struct {
					RetryAfter float64 `json:"retry_after"`
				} `json:"retry_policy"`
			} `json:"data"`
		}
		if json.Unmarshal(body, &env) == nil {
			for _, candidate := range []float64{env.RetryAfter, env.RetryPolicy.RetryAfter, env.Data.RetryAfter, env.Data.RetryPolicy.RetryAfter} {
				if candidate > 0 {
					return clamp(int64(candidate))
				}
			}
		}
	}
	return 0
}

// classifyBuddyAuthError normalizes CodeBuddy upstream auth/risk errors without exposing raw HTML.
func classifyBuddyAuthError(status int, wwwAuth string, body []byte) (kind, message string) {
	if status == http.StatusTooManyRequests {
		return "refresh_throttled", "CodeBuddy rate limited (HTTP 429)"
	}
	errCode, errDesc := parseWWWAuthenticate(wwwAuth)
	var env struct {
		Code        json.RawMessage `json:"code"`
		Msg         string          `json:"msg"`
		Message     string          `json:"message"`
		Error       string          `json:"error"`
		DisplayMsg  map[string]string `json:"displayMsg"`
		DisplayTips map[string]string `json:"displayTips"`
	}
	_ = json.Unmarshal(body, &env)
	bizCode := strings.Trim(strings.TrimSpace(string(env.Code)), `"`)
	combined := strings.Join([]string{
		errDesc, env.Msg, env.Message, env.Error,
		env.DisplayMsg["zh"], env.DisplayMsg["en"],
		env.DisplayTips["zh"], env.DisplayTips["en"],
	}, " ")
	if errDesc != "" {
		lowDesc := strings.ToLower(errDesc)
		if errCode == "invalid_token" || errCode == "" {
			if !buddyNotNegPattern.MatchString(lowDesc) {
				if buddyRevokedPattern.MatchString(lowDesc) && !buddyExpiredPattern.MatchString(lowDesc) {
					return "token_revoked", errDesc
				}
				if buddyExpiredPattern.MatchString(lowDesc) && !buddyRevokedPattern.MatchString(lowDesc) {
					return "token_expired", errDesc
				}
			}
		}
	}
	if bizCode == "11140" && buddyRestrictWords.MatchString(combined) {
		msg := strings.TrimSpace(env.DisplayMsg["zh"])
		if msg == "" {
			msg = strings.TrimSpace(env.DisplayMsg["en"])
		}
		if msg == "" {
			msg = "CodeBuddy account restricted by upstream (11140); re-login will not lift this restriction"
		}
		return "account_restricted", msg
	}
	if bizCode == "12153" || strings.EqualFold(strings.TrimSpace(env.Error), "invalid_grant") {
		return "session_dead", "CodeBuddy session expired or invalidated (re-login required)"
	}
	if (bizCode == "11128" || bizCode == "11-128") && buddyChannelWords.MatchString(combined) {
		msg := strings.TrimSpace(env.Msg)
		if msg == "" {
			msg = "CodeBuddy channel verification rejected this request"
		}
		return "channel_check_rejected", msg
	}
	if status == http.StatusUnauthorized && errDesc != "" {
		return errCode, errDesc
	}
	if !buddyNotNegPattern.MatchString(combined) {
		if buddyRevokedPattern.MatchString(combined) && !buddyExpiredPattern.MatchString(combined) {
			msg := strings.TrimSpace(errDesc)
			if msg == "" {
				msg = strings.TrimSpace(env.Msg)
			}
			if msg == "" {
				msg = "CodeBuddy session revoked by upstream; sign in again"
			}
			return "token_revoked", msg
		}
	}
	return "", ""
}

func (m *Manager) refreshGuardPath() string {
	return filepath.Join(m.root, "codebuddy-refresh-guard.json")
}

func (m *Manager) loadRefreshGuard() {
	var rec refreshGuardRecord
	if readObject(m.refreshGuardPath(), &rec) == nil {
		m.refreshGuard = rec
	}
}

func (m *Manager) saveRefreshGuard(rec refreshGuardRecord) {
	m.refreshGuard = rec
	_ = atomicJSON(m.refreshGuardPath(), rec)
}

func (m *Manager) clearRefreshGuard() {
	if m.refreshGuard == (refreshGuardRecord{}) {
		return
	}
	m.refreshGuard = refreshGuardRecord{}
	if err := os.Remove(m.refreshGuardPath()); err != nil && !os.IsNotExist(err) {
		_ = atomicJSON(m.refreshGuardPath(), refreshGuardRecord{})
	}
}

func (m *Manager) checkRefreshGuard(refreshToken string, now time.Time) error {
	rec := m.refreshGuard
	if rec.CredFingerprint == "" {
		return nil
	}
	fp := buddyRefreshFingerprint(refreshToken)
	if fp != "" && fp != rec.CredFingerprint {
		// New credential replaced the old one; do not apply old session's throttle state.
		m.clearRefreshGuard()
		return nil
	}
	if rec.ManualReview {
		return errors.New("CodeBuddy token refresh paused after repeated HTTP 429; sign in again or review account status")
	}
	if rec.BlockedUntil > now.UnixMilli() {
		wait := time.Until(time.UnixMilli(rec.BlockedUntil)).Round(time.Second)
		if wait < time.Second {
			wait = time.Second
		}
		return fmt.Errorf("CodeBuddy token refresh paused after HTTP 429 (retry in %s)", wait)
	}
	return nil
}

func (m *Manager) recordRefreshThrottle(refreshToken string, retryHeader string, body []byte, now time.Time) error {
	fp := buddyRefreshFingerprint(refreshToken)
	rec := m.refreshGuard
	if rec.CredFingerprint != fp {
		rec = refreshGuardRecord{CredFingerprint: fp}
	}
	nowMS := now.UnixMilli()
	// Concurrent/in-window failures during the same pause do not advance the recovery counter.
	if rec.BlockedUntil > nowMS {
		wait := time.Until(time.UnixMilli(rec.BlockedUntil)).Round(time.Second)
		return fmt.Errorf("CodeBuddy token refresh paused after HTTP 429 (retry in %s)", wait)
	}
	retrySec := parseBuddyRetryAfterSeconds(retryHeader, body, now)
	wait := buddyMinRefreshWait
	if d := time.Duration(retrySec) * time.Second; d > wait {
		wait = d
	}
	// Cap automatic backoff at 6 hours unless upstream explicitly requested a longer Retry-After.
	if retrySec == 0 && wait > buddyMaxAutoPause {
		wait = buddyMaxAutoPause
	}
	if rec.BlockedUntil > 0 && nowMS-rec.BlockedUntil <= buddyRetryWindow.Milliseconds() {
		rec.Consecutive429++
	} else {
		rec.Consecutive429 = 1
	}
	rec.LastFailedAt = nowMS
	rec.BlockedUntil = now.Add(wait).UnixMilli()
	rec.Reason = fmt.Sprintf("token refresh throttled (HTTP 429, wait=%s)", wait.Round(time.Second))
	if rec.Consecutive429 >= buddyMax429Retries {
		rec.ManualReview = true
		rec.Reason = "token refresh repeatedly throttled (HTTP 429 x3); manual review or re-login required"
	}
	m.saveRefreshGuard(rec)
	if rec.ManualReview {
		return errors.New("CodeBuddy token refresh paused after repeated HTTP 429; sign in again or review account status")
	}
	return fmt.Errorf("CodeBuddy token refresh throttled (HTTP 429); paused for %s", wait.Round(time.Second))
}
