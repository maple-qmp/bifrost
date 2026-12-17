package localaccount

// Doubao Work QR-code login (passport get_qrcode / check_qrconnect, desktop
// aid=582478). Protocol reference: yyydsz/doubao2api manager (MIT). The QR
// image is returned to the management UI as a data URI; the resulting login
// cookies are validated and stored through the same path as cookie import.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	doubaoQRTTL        = 180 * time.Second
	doubaoQRPollGap    = 2200 * time.Millisecond
	doubaoQRMaxPNG     = 512 * 1024
	doubaoAccountsHost = "https://accounts.doubao.com"
)

type doubaoQRSession struct {
	id        string
	token     string
	cookies   map[string]string
	status    string // pending, scanned, completed, expired, canceled, failed
	err       string
	expiresAt time.Time
	nextPoll  time.Time
	failures  int
}

// DoubaoWorkLoginPollResult summarizes one QR login poll attempt.
type DoubaoWorkLoginPollResult struct {
	Status  string        `json:"status"`
	Account AccountStatus `json:"account"`
	Error   string        `json:"error,omitempty"`
}

func (m *Manager) doubaoAccountsBase() string {
	if m.doubaoBaseOverride != "" {
		return strings.TrimRight(m.doubaoBaseOverride, "/")
	}
	return doubaoAccountsHost
}

func doubaoQRParams() url.Values {
	return url.Values{
		"aid":                    {"582478"},
		"language":               {"zh"},
		"next":                   {"https://www.doubao.com/"},
		"is_from_ttaccountsdk":   {"1"},
		"passport_jssdk_version": {"4.4.6"},
		"passport_jssdk_type":    {"normal"},
		"sdk_version":            {"2.2.11-doubao.0"},
		"pkg_type":               {"release_version"},
		"version_code":           {"20800"},
		"device_platform":        {"desktop"},
	}
}

func doubaoCollectCookies(jar map[string]string, resp *http.Response) {
	for _, cookie := range resp.Cookies() {
		if cookie.MaxAge < 0 || cookie.Value == "" {
			continue
		}
		jar[cookie.Name] = cookie.Value
	}
}

func (m *Manager) doubaoQRRequest(ctx context.Context, jar map[string]string, rawURL string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", doubaoDesktopUserAgent)
	req.Header.Set("Referer", "https://www.doubao.com/")
	if len(jar) > 0 {
		req.Header.Set("Cookie", doubaoCookieHeader(jar))
	}
	if csrf := jar["passport_csrf_token"]; csrf != "" {
		req.Header.Set("X-Tt-Passport-Csrf-Token", csrf)
	} else if csrf := jar["passport_csrf_token_default"]; csrf != "" {
		req.Header.Set("X-Tt-Passport-Csrf-Token", csrf)
	}
	client := m.doubaoHTTPClient(false)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return client.Do(req)
}

func doubaoQRData(resp *http.Response) (map[string]any, error) {
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, doubaoMaxJSONBytes+1))
	if err != nil || len(raw) > doubaoMaxJSONBytes {
		return nil, errors.New("doubao qr login response too large")
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, errors.New("doubao qr login returned non-JSON")
	}
	if data, ok := payload["data"].(map[string]any); ok {
		return data, nil
	}
	return payload, nil
}

// StartDoubaoWorkLogin creates a QR login session and returns the QR image
// as a data URI in LoginStart.URL for the management UI to render.
func (m *Manager) StartDoubaoWorkLogin(ctx context.Context) (*LoginStart, error) {
	jar := map[string]string{}
	if resp, err := m.doubaoQRRequest(ctx, jar, m.doubaoBase()+"/"); err == nil {
		doubaoCollectCookies(jar, resp)
		io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
		resp.Body.Close()
	}
	params := doubaoQRParams()
	resp, err := m.doubaoQRRequest(ctx, jar,
		m.doubaoAccountsBase()+"/passport/web/get_qrcode/?"+params.Encode())
	if err != nil {
		return nil, errors.New("cannot reach doubao qr login; check network and retry")
	}
	doubaoCollectCookies(jar, resp)
	data, err := doubaoQRData(resp)
	if err != nil {
		return nil, err
	}
	if code := doubaoAnyInt64(data, "error_code"); code != 0 {
		return nil, fmt.Errorf("doubao qr login failed (%d): %s", code,
			truncateDoubaoMessage(doubaoAnyString(data, "description")))
	}
	token := doubaoAnyString(data, "token")
	image := doubaoAnyString(data, "base64_image")
	if image == "" {
		image = doubaoAnyString(data, "qrcode")
	}
	png, err := decodeDoubaoQRPNG(image)
	if err != nil {
		return nil, err
	}
	if token == "" {
		return nil, errors.New("doubao qr login returned no token")
	}
	session := &doubaoQRSession{
		id:        randomID(),
		token:     token,
		cookies:   jar,
		status:    "pending",
		expiresAt: time.Now().Add(doubaoQRTTL),
	}
	st := m.doubao()
	st.mu.Lock()
	st.qr = session
	st.mu.Unlock()
	return &LoginStart{
		SessionID: session.id,
		URL:       "data:image/png;base64," + base64.StdEncoding.EncodeToString(png),
		ExpiresIn: int(doubaoQRTTL.Seconds()),
	}, nil
}

func decodeDoubaoQRPNG(image string) ([]byte, error) {
	raw := strings.TrimSpace(image)
	if strings.HasPrefix(raw, "data:") {
		comma := strings.Index(raw, ",")
		if comma < 0 {
			return nil, errors.New("doubao qr image is malformed")
		}
		raw = raw[comma+1:]
	}
	png, err := base64.StdEncoding.DecodeString(raw)
	if err != nil || len(png) == 0 || len(png) > doubaoQRMaxPNG {
		return nil, errors.New("doubao qr image is malformed")
	}
	if len(png) < 8 || string(png[1:4]) != "PNG" {
		return nil, errors.New("doubao qr image is not a PNG")
	}
	return png, nil
}

func doubaoQRStatus(raw any) string {
	switch v := raw.(type) {
	case string:
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "new", "0", "1", "waiting", "pending":
			return "pending"
		case "scanning", "scanned", "2", "5":
			return "scanned"
		case "confirmed", "success", "3", "6":
			return "confirmed"
		case "expired", "4", "7":
			return "expired"
		case "canceled", "cancelled", "8":
			return "canceled"
		}
	case float64:
		return doubaoQRStatus(fmt.Sprint(int64(v)))
	}
	return ""
}

// PollDoubaoWorkLogin checks one QR login session, completing sign-in once
// the user confirms in the Doubao app.
func (m *Manager) PollDoubaoWorkLogin(ctx context.Context, sessionID string) (*DoubaoWorkLoginPollResult, error) {
	st := m.doubao()
	st.mu.Lock()
	session := st.qr
	if session == nil || session.id != sessionID {
		st.mu.Unlock()
		return nil, errors.New("qr login session not found; start a new one")
	}
	if session.status == "completed" || session.status == "expired" ||
		session.status == "canceled" || session.status == "failed" {
		result := &DoubaoWorkLoginPollResult{Status: session.status, Error: session.err}
		st.mu.Unlock()
		result.Account = m.Status()
		return result, nil
	}
	if time.Now().After(session.expiresAt) {
		session.status = "expired"
		session.err = "qr code expired; refresh and scan again"
		result := &DoubaoWorkLoginPollResult{Status: "expired", Error: session.err}
		st.mu.Unlock()
		result.Account = m.Status()
		return result, nil
	}
	if time.Now().Before(session.nextPoll) {
		result := &DoubaoWorkLoginPollResult{Status: session.status}
		st.mu.Unlock()
		result.Account = m.Status()
		return result, nil
	}
	session.nextPoll = time.Now().Add(doubaoQRPollGap)
	token := session.token
	jar := session.cookies
	st.mu.Unlock()

	params := doubaoQRParams()
	params.Set("token", token)
	resp, err := m.doubaoQRRequest(ctx, jar,
		m.doubaoAccountsBase()+"/passport/web/check_qrconnect/?"+params.Encode())
	if err != nil {
		return m.doubaoQRFail(session, "cannot reach doubao qr login; retry shortly")
	}
	st.mu.Lock()
	doubaoCollectCookies(session.cookies, resp)
	st.mu.Unlock()
	data, err := doubaoQRData(resp)
	if err != nil {
		return m.doubaoQRFail(session, err.Error())
	}
	if code := doubaoAnyInt64(data, "error_code"); code != 0 {
		if code == 2156 {
			st.mu.Lock()
			session.failures++
			session.nextPoll = time.Now().Add(5 * time.Second)
			failures := session.failures
			st.mu.Unlock()
			if failures > 2 {
				return m.doubaoQRFail(session, "doubao qr login is rate limited; wait 15-30 seconds and refresh the qr code")
			}
			return &DoubaoWorkLoginPollResult{Status: session.status, Account: m.Status()}, nil
		}
		return m.doubaoQRFail(session, fmt.Sprintf("doubao qr login failed (%d): %s", code,
			truncateDoubaoMessage(doubaoAnyString(data, "description"))))
	}
	status := doubaoQRStatus(data["status"])
	switch status {
	case "pending", "scanned":
		st.mu.Lock()
		session.status = status
		session.failures = 0
		st.mu.Unlock()
		return &DoubaoWorkLoginPollResult{Status: status, Account: m.Status()}, nil
	case "expired", "canceled":
		st.mu.Lock()
		session.status = status
		session.err = "qr code " + status + "; refresh and scan again"
		errText := session.err
		st.mu.Unlock()
		return &DoubaoWorkLoginPollResult{Status: status, Error: errText, Account: m.Status()}, nil
	case "confirmed":
		return m.completeDoubaoQRLogin(ctx, session, doubaoAnyString(data, "redirect_url"))
	default:
		return m.doubaoQRFail(session, "doubao qr login returned an unknown status")
	}
}

func (m *Manager) doubaoQRFail(session *doubaoQRSession, message string) (*DoubaoWorkLoginPollResult, error) {
	st := m.doubao()
	st.mu.Lock()
	session.status = "failed"
	session.err = message
	st.mu.Unlock()
	return &DoubaoWorkLoginPollResult{Status: "failed", Error: message, Account: m.Status()}, nil
}

func (m *Manager) completeDoubaoQRLogin(ctx context.Context, session *doubaoQRSession, redirect string) (*DoubaoWorkLoginPollResult, error) {
	st := m.doubao()
	st.mu.Lock()
	jar := session.cookies
	st.mu.Unlock()
	next := redirect
	for hop := 0; hop < 8 && next != ""; hop++ {
		u, err := url.Parse(next)
		if err != nil || !m.doubaoRedirectAllowed(u) {
			return m.doubaoQRFail(session, "doubao qr login redirect was not trusted")
		}
		resp, err := m.doubaoQRRequest(ctx, jar, next)
		if err != nil {
			return m.doubaoQRFail(session, "doubao qr login redirect failed")
		}
		st.mu.Lock()
		doubaoCollectCookies(session.cookies, resp)
		st.mu.Unlock()
		io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
		resp.Body.Close()
		if resp.StatusCode < 300 || resp.StatusCode >= 400 {
			break
		}
		location := resp.Header.Get("Location")
		if location == "" {
			break
		}
		resolved, err := u.Parse(location)
		if err != nil {
			return m.doubaoQRFail(session, "doubao qr login redirect was malformed")
		}
		next = resolved.String()
	}
	st.mu.Lock()
	cookieHeader := doubaoCookieHeader(session.cookies)
	st.mu.Unlock()
	if !strings.Contains(cookieHeader, "sessionid=") {
		return m.doubaoQRFail(session, "doubao qr login did not return a session cookie; try cookie import instead")
	}
	account, err := m.ImportDoubaoWorkCookie(ctx, DoubaoWorkImportRequest{Cookie: cookieHeader})
	if err != nil {
		return m.doubaoQRFail(session, err.Error())
	}
	st.mu.Lock()
	session.status = "completed"
	session.cookies = nil
	session.token = ""
	st.mu.Unlock()
	return &DoubaoWorkLoginPollResult{Status: "completed", Account: account}, nil
}

func (m *Manager) doubaoRedirectAllowed(u *url.URL) bool {
	if m.doubaoBaseOverride != "" {
		base, err := url.Parse(m.doubaoBaseOverride)
		return err == nil && u.Host == base.Host
	}
	return u.Scheme == "https" &&
		(u.Host == "doubao.com" || strings.HasSuffix(u.Host, ".doubao.com"))
}
