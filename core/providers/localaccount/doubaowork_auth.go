package localaccount

// Doubao Work (豆包工作) account support.
//
// Protocol reference: miaocell/magpie-doubao-work-auth and yyydsz/doubao2api
// (both MIT). This is an unofficial integration: Doubao Work has no model API,
// so requests ride the web client's own HTTP protocol with the user's login
// cookie. See THIRD_PARTY_NOTICES.md for attribution.
//
// Login is QR scan (passport get_qrcode/check_qrconnect, desktop aid) or
// cookie import. The reference implementations also offer a browser-window
// (CDP) login and desktop-client credential extraction; neither fits a
// headless gateway process, so neither is implemented here.
//
// Two login profiles exist and must not be mixed: web (aid=497858, browser
// cookie) and desktop (aid=582478, QR scan / desktop client). The profile is
// probed at login and stored with the credential.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
)

const (
	doubaoWorkOrigin       = "https://www.doubao.com"
	doubaoWorkFallbackBot  = "7338286299411103781"
	doubaoWorkUserAgent    = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/147.0.0.0 Safari/537.36"
	doubaoChallengeCooling = 5 * time.Minute
	doubaoModelCacheTTL    = 60 * time.Second
	doubaoModelFailBackoff = 10 * time.Minute
	doubaoCheckinCacheTTL  = 10 * time.Minute
	doubaoMaxJSONBytes     = 4 << 20
	doubaoMaxHTMLBytes     = 16 << 20
)

// Desktop/web client query parameters the upstream expects on every request.
// aid must stay 497858: the other product line's aid does not return the
// office (work mode) model menu.
var doubaoWebParams = map[string]string{
	"aid":                    "497858",
	"real_aid":               "497858",
	"device_platform":        "web",
	"doubao_device_platform": "web",
	"version_code":           "20800",
	"language":               "zh",
	"samantha_web":           "1",
	"use-olympus-account":    "1",
	"pkg_type":               "release_version",
	"web_platform":           "browser",
}

var doubaoDesktopParams = map[string]string{
	"aid":                    "582478",
	"real_aid":               "582478",
	"channel":                "win",
	"client_platform":        "pc_client",
	"device_platform":        "desktop",
	"doubao_device_platform": "desktop",
	"web_platform":           "desktop",
	"doubao_pc_version":      "2.32.6",
	"pc_version":             "2.32.6",
	"pkg_type":               "release_version",
	"language":               "zh",
	"region":                 "CN",
	"sys_region":             "CN",
	"runtime":                "web",
	"runtime_version":        "3.37.4",
	"samantha_web":           "1",
	"use-olympus-account":    "1",
	"version_code":           "20800",
	"chromium_version":       "147.0.7727.149",
}

const doubaoDesktopUserAgent = doubaoWorkUserAgent + " SamanthaDoubao/2.32.6"

// DoubaoQuotaWindow is one quota pool (subscription, incentive, cards, ...)
// as reported by the upstream commerce endpoints. Safe for the management UI.
type DoubaoQuotaWindow struct {
	Name    string `json:"name"`
	Used    *int64 `json:"used,omitempty"`
	Total   *int64 `json:"total,omitempty"`
	Remain  *int64 `json:"remain,omitempty"`
	Percent *int   `json:"percent,omitempty"`
	Unit    string `json:"unit,omitempty"`
	Display string `json:"display,omitempty"`
	EndsAt  int64  `json:"ends_at,omitempty"`
	Note    string `json:"note,omitempty"`
}

// DoubaoWorkImportRequest holds a pasted Cookie header from a signed-in
// doubao.com browser session. It is never logged or echoed back.
type DoubaoWorkImportRequest struct {
	Cookie string `json:"cookie"`
}

type doubaoCredential struct {
	Cookies    map[string]string `json:"cookies"`
	Profile    string            `json:"profile,omitempty"` // "web" (aid 497858) or "desktop" (aid 582478)
	UID        string            `json:"uid,omitempty"`
	Name       string            `json:"name,omitempty"`
	DeviceID   string            `json:"device_id,omitempty"`
	WebID      string            `json:"web_id,omitempty"`
	ImportedAt int64             `json:"imported_at,omitempty"`
}

type doubaoClientInfo struct {
	WebID       string
	DeviceID    string
	TeaUUID     string
	Fingerprint string
	Ttwid       string
}

// doubaoState is the runtime state for the single Doubao Work account.
// All fields are guarded by mu; inference holds serial for the whole request.
type doubaoState struct {
	mu             sync.Mutex
	cred           *doubaoCredential
	encrypted      bool
	bot            string
	uid            string
	name           string
	country        string
	client         doubaoClientInfo
	readyAt        time.Time
	catalog        map[string]*doubaoModel
	catalogOrder   []string
	catalogAt      time.Time
	catalogFailed  time.Time
	catalogSource  string
	challengeUntil time.Time
	lastProbeAt    time.Time
	quotaWindows   []DoubaoQuotaWindow
	qr             *doubaoQRSession
	checkin        *CheckinStatus
	checkinAt      time.Time
	serial         chan struct{}
}

func newDoubaoState() *doubaoState {
	return &doubaoState{serial: make(chan struct{}, 1)}
}

func (m *Manager) doubao() *doubaoState {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.doubaoState == nil {
		m.doubaoState = newDoubaoState()
	}
	return m.doubaoState
}

func (m *Manager) doubaoBase() string {
	if m.doubaoBaseOverride != "" {
		return strings.TrimRight(m.doubaoBaseOverride, "/")
	}
	return doubaoWorkOrigin
}

// doubaoError is a mapped upstream failure. Messages never carry credentials.
type doubaoError struct {
	status   int
	code     string
	upstream int64
	message  string
	signIn   bool
}

func (e *doubaoError) Error() string { return e.message }

var doubaoCodeMap = map[int64]struct {
	status int
	code   string
}{
	710012000: {401, "sign_in_required"},
	710012001: {401, "sign_in_expired"},
	710010202: {400, "invalid_param"},
	710020202: {400, "invalid_param"},
	710022004: {403, "captcha_required"},
	710012004: {429, "rate_limited"},
	710010702: {403, "checkin_rejected"},
	13:        {401, "sign_in_expired"},
}

func doubaoUpstreamError(payload map[string]any, fallbackStatus int) *doubaoError {
	inner, _ := payload["data"].(map[string]any)
	code := doubaoAnyInt64(payload, "error_code", "code")
	if code == 0 {
		if errObj, ok := payload["error"].(map[string]any); ok {
			code = doubaoAnyInt64(errObj, "code")
		}
	}
	if code == 0 && inner != nil {
		code = doubaoAnyInt64(inner, "error_code", "code")
	}
	message := ""
	for _, src := range []map[string]any{payload, inner} {
		if src == nil {
			continue
		}
		for _, key := range []string{"error_msg", "description", "message", "msg"} {
			if v, ok := src[key].(string); ok && v != "" && v != "error" {
				message = v
				break
			}
		}
		if message != "" {
			break
		}
	}
	if errObj, ok := payload["error"].(map[string]any); ok && message == "" {
		if v, ok := errObj["message"].(string); ok {
			message = v
		}
	}
	if message == "" {
		message = "豆包返回未知错误"
	}
	mapped, known := doubaoCodeMap[code]
	status, ourCode := fallbackStatus, "upstream_error"
	if known {
		status, ourCode = mapped.status, mapped.code
	}
	if status == 0 {
		status = 502
	}
	// 710012004 is plain rate limiting unless it carries a risk-control
	// decision; with a decision it is a human-verification challenge and
	// retrying only extends it.
	challenge := code == 710022004 || (code == 710012004 && doubaoHasDecision(payload))
	if challenge {
		ourCode = "captcha_required"
		if status == 429 {
			// keep 429: it is how the upstream chose to say it
		} else {
			status = 403
		}
		message += "（豆包要求人工验证：打开 https://www.doubao.com/chat/ 手动发一句话，过掉验证后再试）"
	} else if ourCode == "rate_limited" {
		message += "（豆包侧限流，稍等一会儿再试）"
	}
	if len(message) > 500 {
		message = message[:500]
	}
	return &doubaoError{
		status:   status,
		code:     ourCode,
		upstream: code,
		message:  message,
		signIn:   ourCode == "sign_in_required" || ourCode == "sign_in_expired",
	}
}

func truncateDoubaoMessage(message string) string {
	if len(message) > 500 {
		return message[:500]
	}
	return message
}

func doubaoHasDecision(payload map[string]any) bool {
	if _, ok := payload["decision"]; ok {
		return true
	}
	if extra, ok := payload["extra"].(map[string]any); ok {
		_, ok := extra["decision"]
		return ok
	}
	return false
}

func doubaoAnyInt64(m map[string]any, keys ...string) int64 {
	for _, key := range keys {
		switch v := m[key].(type) {
		case float64:
			return int64(v)
		case string:
			if n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil {
				return n
			}
		case json.Number:
			if n, err := v.Int64(); err == nil {
				return n
			}
		}
	}
	return 0
}

func doubaoAnyString(m map[string]any, keys ...string) string {
	for _, key := range keys {
		switch v := m[key].(type) {
		case string:
			if v != "" {
				return v
			}
		case float64:
			return strconv.FormatInt(int64(v), 10)
		}
	}
	return ""
}

// parseDoubaoCookieHeader parses a pasted "a=1; b=2" Cookie header.
func parseDoubaoCookieHeader(text string) (map[string]string, error) {
	body := strings.TrimSpace(text)
	if strings.HasPrefix(strings.ToLower(body), "cookie:") {
		body = strings.TrimSpace(body[len("cookie:"):])
	}
	out := map[string]string{}
	for _, part := range strings.Split(body, ";") {
		idx := strings.Index(part, "=")
		if idx <= 0 {
			continue
		}
		name := strings.TrimSpace(part[:idx])
		value := strings.TrimSpace(part[idx+1:])
		if name == "" || strings.ContainsAny(name+value, "\r\n\x00") {
			continue
		}
		out[name] = value
	}
	if out["sessionid"] == "" && out["sessionid_ss"] == "" {
		return nil, errors.New("Cookie 里没有 sessionid 或 sessionid_ss。请在豆包网页登录后，从开发者工具复制完整 Cookie 再导入")
	}
	return out, nil
}

func doubaoClientInfoFromCookies(cookies map[string]string) doubaoClientInfo {
	pick := func(names ...string) string {
		for _, name := range names {
			if v := cookies[name]; doubaoIsNumericID(v) {
				return v
			}
		}
		return ""
	}
	deviceID := pick("device_id", "deviceid", "s_v_web_id_number")
	webID := pick("web_id", "webid")
	tea := pick("tea_uuid", "user_unique_id", "uuid")
	info := doubaoClientInfo{
		DeviceID:    deviceID,
		WebID:       webID,
		TeaUUID:     tea,
		Fingerprint: cookies["s_v_web_id"],
	}
	if info.Fingerprint == "" {
		info.Fingerprint = cookies["fp"]
	}
	if info.WebID == "" {
		info.WebID = deviceID
	}
	if info.TeaUUID == "" {
		info.TeaUUID = deviceID
	}
	return info
}

func doubaoIsNumericID(v string) bool {
	if v == "" || v[0] == '0' {
		return false
	}
	for _, c := range v {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func (m *Manager) saveDoubaoCredentialLocked(cred *doubaoCredential) (bool, error) {
	if m.path == "" {
		return false, errors.New("doubaowork credential path is not configured")
	}
	raw, err := schemas.MarshalSorted(cred)
	if err != nil {
		return false, err
	}
	var env qwenWorkStoredEnvelope
	encrypted := false
	if m.cipher != nil {
		payload, err := m.cipher.Encrypt(string(raw))
		if err != nil {
			return false, fmt.Errorf("encrypt doubaowork credentials: %w", err)
		}
		env = qwenWorkStoredEnvelope{Version: 1, Encrypted: true, Payload: payload}
		encrypted = true
	} else {
		env = qwenWorkStoredEnvelope{Version: 1, Encrypted: false, Data: json.RawMessage(raw)}
	}
	if err := atomicJSON(m.path, env); err != nil {
		return false, err
	}
	return encrypted, nil
}

func (m *Manager) loadDoubaoCredentialLocked() (*doubaoCredential, bool, error) {
	if m.path == "" {
		return nil, false, errors.New("doubaowork credential path is not configured")
	}
	f, err := os.Open(m.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false, err
		}
		return nil, false, errors.New("doubaowork credentials are unavailable")
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxAuthBytes+1))
	if err != nil || len(raw) > maxAuthBytes {
		return nil, false, errors.New("invalid doubaowork credential file")
	}
	var env qwenWorkStoredEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, false, errors.New("invalid doubaowork credential file")
	}
	var cred doubaoCredential
	encrypted := env.Encrypted
	switch {
	case env.Encrypted:
		if m.cipher == nil {
			return nil, true, errors.New("doubaowork credentials are encrypted; set BIFROST_ENCRYPTION_KEY or disconnect and import again")
		}
		plain, err := m.cipher.Decrypt(env.Payload)
		if err != nil {
			return nil, true, errors.New("cannot decrypt doubaowork credentials; check BIFROST_ENCRYPTION_KEY or disconnect and import again")
		}
		if err := json.Unmarshal([]byte(plain), &cred); err != nil {
			return nil, true, errors.New("invalid decrypted doubaowork credentials")
		}
	case len(env.Data) > 0:
		if err := json.Unmarshal(env.Data, &cred); err != nil {
			return nil, false, errors.New("invalid doubaowork credential payload")
		}
	default:
		if err := json.Unmarshal(raw, &cred); err != nil {
			return nil, false, errors.New("invalid doubaowork credential payload")
		}
	}
	if cred.Cookies["sessionid"] == "" && cred.Cookies["sessionid_ss"] == "" {
		return nil, encrypted, errors.New("incomplete doubaowork credentials; import the cookie again")
	}
	for name, value := range cred.Cookies {
		if strings.ContainsAny(name+value, "\r\n\x00") {
			return nil, encrypted, errors.New("invalid characters in doubaowork credentials")
		}
	}
	return &cred, encrypted, nil
}

// doubaoSnapshot is an immutable view of the initialized account used by one
// request, so cookie rotation during the request cannot tear state.
type doubaoSnapshot struct {
	profile string
	cookies map[string]string
	bot     string
	uid     string
	name    string
	country string
	client  doubaoClientInfo
}

func (s *doubaoState) snapshotLocked() *doubaoSnapshot {
	cookies := make(map[string]string, len(s.cred.Cookies))
	for k, v := range s.cred.Cookies {
		cookies[k] = v
	}
	profile := "web"
	if s.cred != nil && s.cred.Profile == "desktop" {
		profile = "desktop"
	}
	return &doubaoSnapshot{
		profile: profile,
		cookies: cookies,
		bot:     s.bot,
		uid:     s.uid,
		name:    s.name,
		country: s.country,
		client:  s.client,
	}
}

func doubaoIdentityHash(uid string) string {
	sum := sha256.Sum256([]byte("doubaowork\x00" + uid))
	return fmt.Sprintf("%x", sum[:8])
}

func maskDoubaoIdentity(name, uid string) string {
	if name != "" {
		return name
	}
	if len(uid) > 4 {
		return uid[:2] + "***" + uid[len(uid)-2:]
	}
	return uid
}

// ImportDoubaoWorkCookie verifies a pasted cookie against the upstream and
// only then persists it (encrypted when a cipher is configured).
func (m *Manager) ImportDoubaoWorkCookie(ctx context.Context, req DoubaoWorkImportRequest) (AccountStatus, error) {
	if m.kind != schemas.DoubaoWork {
		return AccountStatus{}, errors.New("cookie import is only supported for Doubao Work")
	}
	cookies, err := parseDoubaoCookieHeader(req.Cookie)
	if err != nil {
		return AccountStatus{}, err
	}
	st := m.doubao()
	st.mu.Lock()
	previous := st.cred
	previousReady := st.readyAt
	st.mu.Unlock()

	// A browser cookie is a web-profile session; a desktop-client cookie is
	// desktop-profile. Probe web first, then desktop: using the wrong aid
	// is rejected as login-invalid, so the first profile that initializes
	// is the account's profile.
	var readyErr error
	for _, profile := range []string{"web", "desktop"} {
		st.mu.Lock()
		st.cred = &doubaoCredential{Cookies: cookies, Profile: profile, ImportedAt: time.Now().Unix()}
		st.readyAt = time.Time{}
		st.catalog = nil
		st.catalogOrder = nil
		st.challengeUntil = time.Time{}
		st.mu.Unlock()
		if _, readyErr = m.doubaoReady(ctx, true); readyErr == nil {
			break
		}
		if de, ok := readyErr.(*doubaoError); !ok || !de.signIn {
			break
		}
	}
	if readyErr != nil {
		st.mu.Lock()
		st.cred = previous
		st.readyAt = previousReady
		st.mu.Unlock()
		return AccountStatus{}, readyErr
	}

	st.mu.Lock()
	cred := st.cred
	cred.UID = st.uid
	cred.Name = st.name
	cred.DeviceID = st.client.DeviceID
	cred.WebID = st.client.WebID
	st.mu.Unlock()

	credentialMutation.Lock()
	encrypted, err := m.saveDoubaoCredentialLocked(cred)
	credentialMutation.Unlock()
	if err != nil {
		return AccountStatus{}, err
	}
	st.mu.Lock()
	st.encrypted = encrypted
	st.mu.Unlock()

	m.mu.Lock()
	m.disabled = false
	m.current = nil
	m.modelsDirty = true
	m.mu.Unlock()
	_ = os.Remove(m.root + "/" + string(m.kind) + ".disconnected")
	return m.Status(), nil
}

// doubaoReady initializes (or reuses) the account session: passport identity
// plus /alice/user/launch for bot_id and device identifiers.
func (m *Manager) doubaoReady(ctx context.Context, force bool) (*doubaoSnapshot, error) {
	st := m.doubao()
	st.mu.Lock()
	if st.cred == nil {
		credentialMutation.Lock()
		cred, encrypted, err := m.loadDoubaoCredentialLocked()
		credentialMutation.Unlock()
		if err != nil {
			st.mu.Unlock()
			if os.IsNotExist(err) {
				return nil, errors.New("doubaowork account is not connected; import the cookie in Providers")
			}
			return nil, err
		}
		st.cred = cred
		st.encrypted = encrypted
	}
	if !force && !st.readyAt.IsZero() && time.Since(st.readyAt) < 60*time.Second && st.bot != "" {
		snap := st.snapshotLocked()
		st.mu.Unlock()
		return snap, nil
	}
	snap := st.snapshotLocked()
	st.mu.Unlock()

	identity, err := m.doubaoJSON(ctx, snap, http.MethodGet, "/passport/account/info/v2/", nil, map[string]string{
		"account_sdk_source": "web",
		"sdk_version":        "2.2.5",
	})
	if err != nil {
		if de, ok := err.(*doubaoError); ok && de.upstream == 13 {
			return nil, &doubaoError{status: 401, code: "sign_in_expired", upstream: 13, signIn: true,
				message: "豆包账号的登录态已过期，需要重新导入 Cookie（在豆包网页重新登录后复制完整 Cookie）"}
		}
		return nil, err
	}
	uid := doubaoAnyString(identity, "user_id_str", "user_id")
	if uid == "" || uid == "0" || identity["is_visitor_account"] == true {
		return nil, &doubaoError{status: 401, code: "sign_in_expired", signIn: true,
			message: "豆包工作的登录态已失效，请重新导入 Cookie"}
	}
	launch, err := m.doubaoJSON(ctx, snap, http.MethodPost, "/alice/user/launch", map[string]any{}, nil)
	if err != nil {
		return nil, err
	}
	bot := doubaoAnyString(launch, "assistant_bot_id")
	if !doubaoIsNumericID(bot) {
		bot = doubaoWorkFallbackBot
	}
	client := doubaoClientInfoFromCookies(snap.cookies)
	st.mu.Lock()
	if st.cred != nil {
		if client.DeviceID == "" {
			client.DeviceID = st.cred.DeviceID
		}
		if client.WebID == "" {
			client.WebID = st.cred.WebID
		}
		if client.TeaUUID == "" {
			client.TeaUUID = client.DeviceID
		}
	}
	st.mu.Unlock()
	config, _ := launch["config"].(map[string]any)
	launchWebID := doubaoAnyString(launch, "web_id")
	if config != nil {
		if v := doubaoAnyString(config, "web_id"); v != "" {
			launchWebID = v
		}
	}
	if doubaoIsNumericID(launchWebID) {
		if client.WebID == "" {
			client.WebID = launchWebID
		}
		if client.DeviceID == "" {
			client.DeviceID = launchWebID
		}
		if client.TeaUUID == "" {
			client.TeaUUID = launchWebID
		}
	}
	ttwid := doubaoAnyString(launch, "ttwid")
	if config != nil {
		if v := doubaoAnyString(config, "ttwid"); v != "" {
			ttwid = v
		}
	}
	if ttwid != "" {
		client.Ttwid = ttwid
	}
	name := doubaoAnyString(identity, "screen_name", "name")

	st.mu.Lock()
	st.bot = bot
	st.uid = uid
	st.name = name
	st.country = doubaoAnyString(launch, "country")
	st.client = client
	st.readyAt = time.Now()
	if st.cred != nil {
		st.cred.UID = uid
		st.cred.Name = name
	}
	snap = st.snapshotLocked()
	st.mu.Unlock()
	return snap, nil
}

func (m *Manager) doubaoURL(snap *doubaoSnapshot, path string, params map[string]string) string {
	q := url.Values{}
	base := doubaoWebParams
	if snap != nil && snap.profile == "desktop" {
		base = doubaoDesktopParams
	}
	for k, v := range base {
		q.Set(k, v)
	}
	if snap != nil {
		c := snap.client
		if c.WebID != "" {
			q.Set("web_id", c.WebID)
		}
		if c.DeviceID != "" {
			q.Set("device_id", c.DeviceID)
		}
		if c.TeaUUID != "" {
			q.Set("tea_uuid", c.TeaUUID)
		}
		if c.Fingerprint != "" {
			q.Set("fp", c.Fingerprint)
		}
		if c.Ttwid != "" {
			q.Set("ttwid", c.Ttwid)
		}
		if snap.country != "" {
			q.Set("region", snap.country)
			q.Set("sys_region", snap.country)
		}
	}
	for k, v := range params {
		q.Set(k, v)
	}
	return m.doubaoBase() + path + "?" + q.Encode()
}

func doubaoCookieHeader(cookies map[string]string) string {
	names := make([]string, 0, len(cookies))
	for name := range cookies {
		names = append(names, name)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, name := range names {
		parts = append(parts, name+"="+cookies[name])
	}
	return strings.Join(parts, "; ")
}

// doubaoHTTPClient returns a client without the short management timeout for
// streaming inference; connect/header waits are bounded by the caller context.
func (m *Manager) doubaoHTTPClient(streaming bool) *http.Client {
	if !streaming {
		return m.http
	}
	clone := *m.http
	clone.Timeout = 0
	return &clone
}

// doubaoRequest performs one upstream request. body==nil means GET when
// method is empty. The caller owns resp.Body.
func (m *Manager) doubaoRequest(ctx context.Context, snap *doubaoSnapshot, method, path string, body any, params, extraHeaders map[string]string, streaming bool) (*http.Response, error) {
	var reader io.Reader
	if body != nil {
		raw, err := schemas.MarshalSorted(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(raw)
	}
	if method == "" {
		if body == nil {
			method = http.MethodGet
		} else {
			method = http.MethodPost
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, m.doubaoURL(snap, path, params), reader)
	if err != nil {
		return nil, err
	}
	base := m.doubaoBase()
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Agw-Js-Conv", "str")
	req.Header.Set("Origin", base)
	req.Header.Set("Referer", base+"/")
	ua := doubaoWorkUserAgent
	if snap != nil && snap.profile == "desktop" {
		ua = doubaoDesktopUserAgent
	}
	req.Header.Set("User-Agent", ua)
	if snap != nil && len(snap.cookies) > 0 {
		req.Header.Set("Cookie", doubaoCookieHeader(snap.cookies))
		if csrf := snap.cookies["passport_csrf_token"]; csrf != "" {
			req.Header.Set("X-Tt-Passport-Csrf-Token", csrf)
		} else if csrf := snap.cookies["passport_csrf_token_default"]; csrf != "" {
			req.Header.Set("X-Tt-Passport-Csrf-Token", csrf)
		}
	}
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}
	resp, err := m.doubaoHTTPClient(streaming).Do(req)
	if err != nil {
		return nil, err
	}
	m.absorbDoubaoCookies(resp)
	return resp, nil
}

// absorbDoubaoCookies folds Set-Cookie rotations back into the stored
// credential so a refreshed sessionid survives restarts.
var doubaoProtectedCookies = map[string]bool{
	"sessionid": true, "sessionid_ss": true, "sid_tt": true, "sid_guard": true,
	"uid_tt": true, "uid_tt_ss": true,
	"passport_csrf_token": true, "passport_csrf_token_default": true,
}

func (m *Manager) absorbDoubaoCookies(resp *http.Response) {
	setCookies := resp.Cookies()
	if len(setCookies) == 0 {
		return
	}
	st := m.doubao()
	st.mu.Lock()
	if st.cred == nil {
		st.mu.Unlock()
		return
	}
	changed := false
	for _, c := range setCookies {
		if c.Name == "" || strings.ContainsAny(c.Name+c.Value, "\r\n\x00") {
			continue
		}
		if c.Value == "" {
			if doubaoProtectedCookies[c.Name] {
				continue
			}
			if _, ok := st.cred.Cookies[c.Name]; ok {
				delete(st.cred.Cookies, c.Name)
				changed = true
			}
			continue
		}
		if st.cred.Cookies[c.Name] != c.Value {
			st.cred.Cookies[c.Name] = c.Value
			changed = true
		}
	}
	cred := st.cred
	st.mu.Unlock()
	if !changed {
		return
	}
	credentialMutation.Lock()
	encrypted, err := m.saveDoubaoCredentialLocked(cred)
	credentialMutation.Unlock()
	if err == nil {
		st.mu.Lock()
		st.encrypted = encrypted
		st.mu.Unlock()
	}
}

// doubaoJSON performs a request and unwraps the {code,message,data} envelope.
func (m *Manager) doubaoJSON(ctx context.Context, snap *doubaoSnapshot, method, path string, body any, params map[string]string) (map[string]any, error) {
	resp, err := m.doubaoRequest(ctx, snap, method, path, body, params, nil, false)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, doubaoMaxJSONBytes+1))
	if err != nil || len(raw) > doubaoMaxJSONBytes {
		return nil, &doubaoError{status: 502, code: "invalid_response", message: "豆包响应过大或读取失败"}
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, &doubaoError{status: 502, code: "invalid_response", message: "豆包返回的不是 JSON"}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, doubaoUpstreamError(payload, resp.StatusCode)
	}
	code, hasCode := payload["code"].(float64)
	if (hasCode && code != 0) || payload["message"] == "error" {
		return nil, doubaoUpstreamError(payload, 0)
	}
	data, ok := payload["data"].(map[string]any)
	if !ok {
		if payload["data"] == nil {
			return map[string]any{}, nil
		}
		return nil, &doubaoError{status: 502, code: "invalid_response", message: "豆包响应缺少 data 字段"}
	}
	if ec := doubaoAnyInt64(data, "error_code"); ec != 0 {
		return nil, doubaoUpstreamError(payload, 0)
	}
	return data, nil
}

func (m *Manager) doubaoStatus(disabled bool, credits *CreditQuota) AccountStatus {
	st := m.doubao()
	st.mu.Lock()
	defer st.mu.Unlock()
	status := AccountStatus{}
	if disabled {
		return status
	}
	if st.cred == nil {
		credentialMutation.Lock()
		cred, encrypted, err := m.loadDoubaoCredentialLocked()
		credentialMutation.Unlock()
		if err == nil {
			st.cred = cred
			st.encrypted = encrypted
		} else if !os.IsNotExist(err) {
			status.Error = err.Error()
			status.TokenEncrypted = schemas.Ptr(encrypted)
			return status
		} else {
			status.TokenEncrypted = schemas.Ptr(m.cipher != nil)
			return status
		}
	}
	uid := st.uid
	if uid == "" {
		uid = st.cred.UID
	}
	name := st.name
	if name == "" {
		name = st.cred.Name
	}
	status.Connected = true
	status.Identity = maskDoubaoIdentity(name, uid)
	status.TokenEncrypted = schemas.Ptr(st.encrypted)
	if credits != nil {
		cp := *credits
		status.Credits = &cp
	}
	if len(st.quotaWindows) > 0 {
		status.DoubaoQuota = append([]DoubaoQuotaWindow(nil), st.quotaWindows...)
	}
	if st.checkin != nil {
		cp := *st.checkin
		status.Checkin = &cp
	}
	if left := time.Until(st.challengeUntil); left > 0 {
		status.Error = fmt.Sprintf("豆包风控冷却中（约 %d 分钟后自动恢复）。打开 https://www.doubao.com/chat/ 手动发一句话，过掉验证后再试", int(left.Minutes())+1)
	}
	return status
}

// noteDoubaoChallenge enters the risk-control cooldown: while it runs,
// inference fails locally instead of hitting the upstream again.
func (m *Manager) noteDoubaoChallenge() {
	st := m.doubao()
	st.mu.Lock()
	until := time.Now().Add(doubaoChallengeCooling)
	if until.After(st.challengeUntil) {
		st.challengeUntil = until
	}
	st.lastProbeAt = time.Time{}
	st.mu.Unlock()
}

// doubaoChallengeLeft returns remaining cooldown, probing the read-only
// launch endpoint at most every 30s to notice a manual verification early.
func (m *Manager) doubaoChallengeLeft(ctx context.Context, snap *doubaoSnapshot) time.Duration {
	st := m.doubao()
	st.mu.Lock()
	left := time.Until(st.challengeUntil)
	probe := left > 0 && time.Since(st.lastProbeAt) >= 30*time.Second
	if probe {
		st.lastProbeAt = time.Now()
	}
	st.mu.Unlock()
	if left <= 0 {
		return 0
	}
	if probe {
		if _, err := m.doubaoJSON(ctx, snap, http.MethodPost, "/alice/user/launch", map[string]any{}, nil); err == nil {
			st.mu.Lock()
			st.challengeUntil = time.Time{}
			st.mu.Unlock()
			return 0
		} else if de, ok := err.(*doubaoError); ok && (de.code == "captcha_required" || de.status == 403 || de.status == 429) {
			st.mu.Lock()
			if until := time.Now().Add(30 * time.Second); until.After(st.challengeUntil) {
				st.challengeUntil = until
			}
			left = time.Until(st.challengeUntil)
			st.mu.Unlock()
		}
	}
	if left < 0 {
		return 0
	}
	return left
}

// acquireDoubaoSerial serializes inference for the single account. The lock
// is held for the whole request, including stream consumption.
func (m *Manager) acquireDoubaoSerial(ctx context.Context) (func(), error) {
	st := m.doubao()
	select {
	case st.serial <- struct{}{}:
		return func() { <-st.serial }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func doubaoNum(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		if n >= 0 {
			return int64(n), true
		}
	case string:
		n = strings.ReplaceAll(strings.TrimSpace(n), ",", "")
		if f, err := strconv.ParseFloat(n, 64); err == nil && f >= 0 {
			return int64(f), true
		}
	}
	return 0, false
}

// RefreshDoubaoWorkCredits reads subscription/incentive quota windows and the
// read-only check-in status. It never claims check-in: the web claim path is
// rejected upstream and a failed claim consumes the day's reward.
func (m *Manager) RefreshDoubaoWorkCredits(ctx context.Context) (*CreditQuota, error) {
	snap, err := m.doubaoReady(ctx, false)
	if err != nil {
		m.setCreditError(err)
		return nil, err
	}
	summary, err := m.doubaoJSON(ctx, snap, http.MethodPost, "/alice/commerce/sale/subscription/quota/summary/", map[string]any{"product_line": "membership"}, nil)
	if err != nil {
		m.setCreditError(err)
		return nil, err
	}
	overview, _ := m.doubaoJSON(ctx, snap, http.MethodPost, "/alice/commerce/sale/subscription/overview/", map[string]any{"product_line": "membership"}, nil)
	cards, _ := m.doubaoJSON(ctx, snap, http.MethodPost, "/alice/commerce/marketing/card/list/", map[string]any{
		"status_in":         []int{1, 2, 3, 4},
		"with_limit_status": true,
	}, nil)

	quota, windows := parseDoubaoQuota(overview, summary, cards)
	quota.UpdatedAt = time.Now().Unix()

	st := m.doubao()
	st.mu.Lock()
	st.quotaWindows = windows
	st.mu.Unlock()

	m.mu.Lock()
	m.credits = quota
	m.mu.Unlock()

	// Check-in status rides along; failure to read it must not fail quota.
	_, _ = m.DoubaoWorkCheckinStatus(ctx)
	return quota, nil
}

func parseDoubaoQuota(overview, summary, cards map[string]any) (*CreditQuota, []DoubaoQuotaWindow) {
	quota := &CreditQuota{}
	var windows []DoubaoQuotaWindow
	sections := []struct{ key, label string }{
		{"window_limit_section", "订阅额度"},
		{"incentive_quota_section", "活动赠送"},
		{"enterprise_window_limit_section", "企业额度"},
	}
	for _, section := range sections {
		sec, _ := summary[section.key].(map[string]any)
		groups, _ := sec["window_limit_groups"].([]any)
		for _, g := range groups {
			group, _ := g.(map[string]any)
			limits, _ := group["window_limits"].([]any)
			for i, w := range limits {
				win, _ := w.(map[string]any)
				name := doubaoAnyString(group, "feature_group_name")
				if name == "" {
					name = section.label
				}
				if len(limits) > 1 {
					name = fmt.Sprintf("%s · 窗口%d", name, i+1)
				}
				window := DoubaoQuotaWindow{Name: name, Unit: "积分"}
				used, hasUsed := doubaoNum(win["used_amount"])
				total, hasTotal := doubaoNum(win["total_amount"])
				if hasUsed && hasTotal {
					remain := total - used
					if remain < 0 {
						remain = 0
					}
					window.Used = &used
					window.Total = &total
					window.Remain = &remain
					window.Display = fmt.Sprintf("%d / %d 积分", used, total)
					quota.Used += used
					quota.Total += total
					quota.Remain += remain
				} else {
					window.Display = "服务端未提供计数"
				}
				if pct, ok := doubaoNum(win["used_percent"]); ok {
					p := int(pct)
					window.Percent = &p
				}
				if win["less_than_one_percent"] == true {
					window.Note = "不足 1%"
				}
				if end, ok := doubaoNum(win["end_time"]); ok && end > 0 {
					if end < 1e12 {
						end *= 1000
					}
					window.EndsAt = end
				}
				windows = append(windows, window)
			}
		}
	}
	if cards != nil {
		list, _ := cards["cards"].([]any)
		for _, c := range list {
			card, _ := c.(map[string]any)
			track, _ := card["track_params"].(map[string]any)
			balance, hasBalance := doubaoNum(track["card_balance"])
			name := doubaoAnyString(card, "source_display_text")
			if name == "" {
				name = "活动赠送"
			}
			if key := doubaoAnyString(card, "card_key"); key != "" {
				name += " · " + key
			}
			window := DoubaoQuotaWindow{Name: name, Unit: "次"}
			if hasBalance {
				window.Remain = &balance
				window.Display = fmt.Sprintf("剩 %d 次", balance)
			} else {
				window.Display = "服务端未提供计数"
			}
			if card["usable_on_current_device"] == false {
				window.Note = "当前设备不可用"
			}
			windows = append(windows, window)
		}
	}
	subscription, _ := overview["current_subscription"].(map[string]any)
	if subscription == nil {
		subscription, _ = summary["current_subscription"].(map[string]any)
	}
	plan := ""
	if subscription != nil {
		if display, ok := subscription["display"].(map[string]any); ok {
			plan = doubaoAnyString(display, "short_name", "product_name")
		}
	}
	if plan == "" {
		plan = "豆包工作"
	}
	if overview["is_membership_gift"] == true && !strings.Contains(plan, "赠送") {
		plan += "（赠送）"
	}
	quota.Plan = plan
	return quota, windows
}

// DoubaoWorkCheckinStatus reads daily check-in state only. It must never
// become a claim: the web claim endpoint is rejected (710010702) and the
// failed write consumes the day's reward irreversibly.
func (m *Manager) DoubaoWorkCheckinStatus(ctx context.Context) (*CheckinStatus, error) {
	st := m.doubao()
	st.mu.Lock()
	if st.checkin != nil && time.Since(st.checkinAt) < doubaoCheckinCacheTTL {
		cp := *st.checkin
		st.mu.Unlock()
		return &cp, nil
	}
	st.mu.Unlock()

	snap, err := m.doubaoReady(ctx, false)
	if err != nil {
		return nil, err
	}
	status := &CheckinStatus{Unsupported: true}
	detail, err := m.doubaoJSON(ctx, snap, http.MethodPost, "/alice/ug/campaign/v3/detail/", map[string]any{
		"campaign_group_code": "pc_incentive_task_mvp_v3",
	}, nil)
	if err != nil {
		if de, ok := err.(*doubaoError); ok && de.signIn {
			return nil, err
		}
		status.LastStatus = "inactive"
		status.LastMessage = "签到状态暂时取不到；签到请在豆包电脑版完成"
	} else {
		claimed, points, streak, found := parseDoubaoCheckin(detail)
		switch {
		case !found:
			status.LastStatus = "inactive"
			status.LastMessage = "这个账号当前没有投放签到活动"
		case claimed:
			status.LastStatus = "done"
			status.LastMessage = fmt.Sprintf("今日已签到，连续 %d 天", streak)
		default:
			status.LastStatus = "unclaimed"
			if points > 0 {
				status.LastMessage = fmt.Sprintf("今日未签，可领 %d 额度；请去豆包电脑版签", points)
			} else {
				status.LastMessage = "今日未签；请去豆包电脑版签"
			}
		}
	}
	status.LastRunAt = time.Now().Unix()
	st.mu.Lock()
	st.checkin = status
	st.checkinAt = time.Now()
	st.mu.Unlock()
	cp := *status
	return &cp, nil
}

func parseDoubaoCheckin(detail map[string]any) (claimed bool, points, streak int64, found bool) {
	tasks, _ := detail["tasks"].([]any)
	if tasks == nil {
		if group, ok := detail["campaign_group"].(map[string]any); ok {
			tasks, _ = group["tasks"].([]any)
		}
	}
	var fallback map[string]any
	for _, t := range tasks {
		task, _ := t.(map[string]any)
		if task == nil || task["daily_checkin"] == nil {
			continue
		}
		if doubaoAnyString(task, "campaign_code") == "daily_signin" {
			fallback = task
			break
		}
		if fallback == nil {
			fallback = task
		}
	}
	if fallback == nil {
		return false, 0, 0, false
	}
	daily, _ := fallback["daily_checkin"].(map[string]any)
	claimed = daily["checked_in_today"] == true
	if reward, ok := daily["reward"].(map[string]any); ok {
		points, _ = doubaoNum(reward["reward_amount"])
	}
	streak, _ = doubaoNum(daily["continuous_days"])
	return claimed, points, streak, true
}
