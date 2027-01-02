package localaccount

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/maximhq/bifrost/core/schemas"
)

const (
	qwenWorkProdOrigin    = "https://gateway.qwenwork.cn"
	qwenWorkDailyOrigin   = "https://daily.gateway.qwenwork.cn"
	qwenWorkClientID      = "e883ade2-e6e3-4d6d-adf7-f92ceff5fdcb"
	qwenWorkRedirectURI   = "qwenwork-cn://"
	qwenWorkRefreshMargin    = 5 * time.Minute
	qwenWorkLoginTTL         = 5 * time.Minute
	maxQwenWorkRawErrorBytes = 64 * 1024
)

var (
	qwenBearerRe            = regexp.MustCompile(`(?i)Bearer\s+\S+`)
	qwenRawBearerRe         = regexp.MustCompile(`(?i)Bearer\s+[^\s",;}\\]+`)
	qwenJWTRe               = regexp.MustCompile(`eyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+`)
	qwenRefreshRe           = regexp.MustCompile(`ory_(?:rt|at)_[A-Za-z0-9._~-]+`)
	qwenEscapedJSONSecretRe = regexp.MustCompile(`(?i)\\"(token|device_token|access_token|accessToken|refresh_token|refreshToken|security_oauth_token|encrypt_user_info|key|cosy-key)\\"\s*:\s*\\"[^\\"]*\\"`)
	qwenJSONSecretRe        = regexp.MustCompile(`(?i)"(token|device_token|access_token|accessToken|refresh_token|refreshToken|security_oauth_token|encrypt_user_info|key|cosy-key)"\s*:\s*"[^"]*"`)
	qwenHdrSecretRe         = regexp.MustCompile(`(?i)(cosy-key|authorization)\s*[:=]\s*[^\s,;]+`)
	qwenRawHdrSecretRe      = regexp.MustCompile(`(?i)(cosy-key|authorization)\s*[:=]\s*[^\s",;}\\]+`)
)

type qwenWorkDeviceProfile struct {
	OS        string `json:"os"`
	Arch      string `json:"arch"`
	Platform  string `json:"platform"`
	UserAgent string `json:"user_agent"`
}

type qwenWorkCredential struct {
	UID              string                `json:"uid"`
	Email            string                `json:"email,omitempty"`
	Name             string                `json:"name,omitempty"`
	OrganizationID   string                `json:"organization_id,omitempty"`
	Plan             string                `json:"plan,omitempty"`
	Origin           string                `json:"origin,omitempty"`
	AccessToken      string                `json:"access_token"`
	RefreshToken     string                `json:"refresh_token,omitempty"`
	AccessExpiresMS  int64                 `json:"access_expires_ms,omitempty"`
	RefreshExpiresMS int64                 `json:"refresh_expires_ms,omitempty"`
	MachineID        string                `json:"machine_id"`
	FPSalt           string                `json:"fp_salt"`
	FPRotated        int                   `json:"fp_rotated"`
	DeviceProfile    qwenWorkDeviceProfile `json:"device_profile"`
}

type qwenWorkStoredEnvelope struct {
	Version   int             `json:"version"`
	Encrypted bool            `json:"encrypted"`
	Payload   string          `json:"payload,omitempty"`
	Data      json.RawMessage `json:"data,omitempty"`
}

type qwenWorkCredSnapshot struct {
	UID             string
	Email           string
	Name            string
	OrganizationID  string
	Plan            string
	Origin          string
	AccessToken     string
	AccessExpiresMS int64
	MachineID       string
	DeviceProfile   qwenWorkDeviceProfile
	Identity        string
	MaskedIdentity  string
	FPRotated       int
}

func (s *qwenWorkCredSnapshot) toSession() *session {
	return &session{
		token:    s.AccessToken,
		uid:      s.UID,
		identity: s.Identity,
		expires:  s.AccessExpiresMS,
		origin:   s.Origin,
		headers:  map[string]string{"X-User-Id": s.UID},
	}
}

// QwenWorkLoginPollResult summarizes one PKCE device authorization poll attempt.
type QwenWorkLoginPollResult struct {
	Status  string        `json:"status"`
	Account AccountStatus `json:"account"`
}

// QwenWorkImportRequest holds manually supplied QwenWork account tokens.
type QwenWorkImportRequest struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token,omitempty"`
	UID          string `json:"uid,omitempty"`
	Origin       string `json:"origin,omitempty"`
}

func resolveQwenWorkOrigin(origin string) string {
	trimmed := strings.TrimSpace(origin)
	switch trimmed {
	case "", "prod":
		return qwenWorkProdOrigin
	case "daily":
		return qwenWorkDailyOrigin
	default:
		return strings.TrimRight(trimmed, "/")
	}
}

func redactQwenWorkError(raw string) string {
	s := qwenBearerRe.ReplaceAllString(raw, "Bearer [REDACTED]")
	s = qwenJWTRe.ReplaceAllString(s, "[REDACTED_JWT]")
	s = qwenRefreshRe.ReplaceAllString(s, "[REDACTED_RT]")
	s = qwenJSONSecretRe.ReplaceAllString(s, `"$1":"[REDACTED]"`)
	s = qwenHdrSecretRe.ReplaceAllString(s, "$1=[REDACTED]")
	s = strings.Join(strings.Fields(s), " ")
	runes := []rune(s)
	if len(runes) > 500 {
		return string(runes[:497]) + "..."
	}
	return s
}

func truncateUTF8Bytes(raw []byte, maxBytes int) ([]byte, bool) {
	if len(raw) <= maxBytes {
		return raw, false
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(raw[cut]) {
		cut--
	}
	return raw[:cut], true
}

// sanitizeQwenWorkRawErrorBody redacts credentials from an upstream QwenWork
// error payload while keeping valid JSON structure intact for log storage.
// Non-JSON or truncated bodies are wrapped as JSON objects so downstream
// json.RawMessage / sonic marshaling always succeeds.
func sanitizeQwenWorkRawErrorBody(raw []byte) []byte {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}
	bounded, truncated := truncateUTF8Bytes(trimmed, maxQwenWorkRawErrorBytes)
	redacted := qwenRawBearerRe.ReplaceAll(bounded, []byte("Bearer [REDACTED]"))
	redacted = qwenJWTRe.ReplaceAll(redacted, []byte("[REDACTED_JWT]"))
	redacted = qwenRefreshRe.ReplaceAll(redacted, []byte("[REDACTED_RT]"))
	redacted = qwenEscapedJSONSecretRe.ReplaceAll(redacted, []byte(`\"$1\":\"[REDACTED]\"`))
	redacted = qwenJSONSecretRe.ReplaceAll(redacted, []byte(`"$1":"[REDACTED]"`))
	redacted = qwenRawHdrSecretRe.ReplaceAll(redacted, []byte("$1=[REDACTED]"))
	if !truncated && json.Valid(redacted) {
		return redacted
	}
	wrapped, err := json.Marshal(struct {
		Raw       string `json:"raw"`
		Truncated bool   `json:"truncated,omitempty"`
	}{
		Raw:       string(redacted),
		Truncated: truncated,
	})
	if err != nil {
		return nil
	}
	return wrapped
}

func maskQwenWorkMachineID(id string) string {
	if len(id) <= 12 {
		if id == "" {
			return ""
		}
		return "***"
	}
	return id[:8] + "…" + id[len(id)-4:]
}

func maskQwenWorkIdentity(email, uid string) string {
	email = strings.TrimSpace(email)
	if at := strings.IndexByte(email, '@'); at > 0 && at < len(email)-1 {
		local := email[:at]
		domain := email[at+1:]
		if len(local) <= 1 {
			return "*@" + domain
		}
		return local[:1] + "***@" + domain
	}
	uid = strings.TrimSpace(uid)
	if uid == "" {
		return ""
	}
	if len(uid) <= 8 {
		return uid[:1] + "***"
	}
	return uid[:4] + "…" + uid[len(uid)-4:]
}

func qwenWorkIdentityHash(uid, origin string) string {
	sum := sha256.Sum256([]byte(uid + "\x00" + origin))
	return fmt.Sprintf("%x", sum[:8])
}

func randomHex16() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b[:])
}

func randomPKCEVerifier() string {
	var b [48]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b[:])
}

func deriveQwenWorkFingerprint(salt, uid string) (string, qwenWorkDeviceProfile) {
	sum := md5.Sum([]byte(salt + ":" + uid))
	sum[6] = (sum[6] & 0x0f) | 0x40
	sum[8] = (sum[8] & 0x3f) | 0x80
	machineID := fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		sum[0:4], sum[4:6], sum[6:8], sum[8:10], sum[10:16])

	profiles := []qwenWorkDeviceProfile{
		{OS: "darwin", Arch: "arm64", Platform: "Darwin", UserAgent: "QwenWork/2.5.2 (Macintosh; arm64)"},
		{OS: "win32", Arch: "x64", Platform: "Windows", UserAgent: "QwenWork/2.5.2 (Windows NT 10.0; Win64; x64)"},
		{OS: "linux", Arch: "x64", Platform: "Linux", UserAgent: "QwenWork/2.5.2 (X11; Linux x86_64)"},
	}
	profile := profiles[int(sum[0])%len(profiles)]
	return machineID, profile
}

func fingerprintStatusFromCred(cred *qwenWorkCredential) *QwenWorkFingerprintStatus {
	if cred == nil || cred.MachineID == "" {
		return nil
	}
	return &QwenWorkFingerprintStatus{
		MachineID: maskQwenWorkMachineID(cred.MachineID),
		OS:        cred.DeviceProfile.OS,
		Arch:      cred.DeviceProfile.Arch,
		Platform:  cred.DeviceProfile.Platform,
		Rotated:   cred.FPRotated,
	}
}

func snapshotFromQwenCred(cred *qwenWorkCredential, origin string) *qwenWorkCredSnapshot {
	resolvedOrigin := resolveQwenWorkOrigin(origin)
	if cred.Origin != "" && origin == "" {
		resolvedOrigin = resolveQwenWorkOrigin(cred.Origin)
	}
	return &qwenWorkCredSnapshot{
		UID:             cred.UID,
		Email:           cred.Email,
		Name:            cred.Name,
		OrganizationID:  cred.OrganizationID,
		Plan:            cred.Plan,
		Origin:          resolvedOrigin,
		AccessToken:     cred.AccessToken,
		AccessExpiresMS: cred.AccessExpiresMS,
		MachineID:       cred.MachineID,
		DeviceProfile:   cred.DeviceProfile,
		Identity:        qwenWorkIdentityHash(cred.UID, resolvedOrigin),
		MaskedIdentity:  maskQwenWorkIdentity(cred.Email, cred.UID),
		FPRotated:       cred.FPRotated,
	}
}

func (m *Manager) qwenOriginLocked(explicitOrigin string) string {
	if m.qwenBaseOverride != "" {
		return m.qwenBaseOverride
	}
	if strings.TrimSpace(explicitOrigin) != "" {
		return resolveQwenWorkOrigin(explicitOrigin)
	}
	if m.qwenCred != nil && m.qwenCred.Origin != "" {
		return resolveQwenWorkOrigin(m.qwenCred.Origin)
	}
	if m.qwenOriginCfg != "" {
		return resolveQwenWorkOrigin(m.qwenOriginCfg)
	}
	return qwenWorkProdOrigin
}

func (m *Manager) qwenVersionsLocked() (string, string) {
	if m.qwenSigner != nil {
		return m.qwenSigner.Versions()
	}
	return defaultQwenWorkClientVersion, defaultQwenWorkReleaseVersion
}

func qwenBuildNumberFromRelease(releaseVer string) string {
	if idx := strings.LastIndexByte(releaseVer, '-'); idx >= 0 && idx+1 < len(releaseVer) {
		return releaseVer[idx+1:]
	}
	return ""
}

func defaultQwenPlatformAndArch() (string, string) {
	plat := runtime.GOOS
	if plat == "windows" {
		plat = "win32"
	}
	arch := runtime.GOARCH
	if arch == "amd64" {
		arch = "x64"
	}
	return plat, arch
}

func (m *Manager) qwenClientHeadersLocked(cred *qwenWorkCredential) map[string]string {
	clientVer, releaseVer := m.qwenVersionsLocked()
	plat, arch := defaultQwenPlatformAndArch()
	ua := "QwenWork/" + clientVer
	if cred != nil {
		if cred.DeviceProfile.OS != "" {
			plat = cred.DeviceProfile.OS
		}
		if cred.DeviceProfile.Arch != "" {
			arch = cred.DeviceProfile.Arch
		}
		if cred.DeviceProfile.UserAgent != "" {
			ua = cred.DeviceProfile.UserAgent
		}
	}
	h := map[string]string{
		"Accept":                     "application/json",
		"User-Agent":                 ua,
		"X-Request-Id":               uuid.NewString(),
		"X-QwenWork-Version":         clientVer,
		"X-QwenWork-Release-Version": releaseVer,
		"X-QwenWork-Platform":        plat,
		"X-QwenWork-Arch":            arch,
		"X-QwenWork-Channel":         "stable",
		"X-QwenWork-App-Mode":        "standard",
		"Login-Version":              "v2",
		"Cosy-Version":               clientVer,
	}
	if build := qwenBuildNumberFromRelease(releaseVer); build != "" {
		h["X-QwenWork-Build"] = build
	}
	if cred != nil {
		if cred.MachineID != "" {
			h["Cosy-MachineId"] = cred.MachineID
		}
		if cred.AccessToken != "" {
			h["Authorization"] = "Bearer " + cred.AccessToken
		}
	}
	return h
}

func (m *Manager) saveQwenWorkCredentialLocked(cred *qwenWorkCredential) error {
	if m.path == "" {
		return errors.New("qwenwork credential path is not configured")
	}
	raw, err := schemas.MarshalSorted(cred)
	if err != nil {
		return err
	}
	var env qwenWorkStoredEnvelope
	if m.cipher != nil {
		encrypted, err := m.cipher.Encrypt(string(raw))
		if err != nil {
			return fmt.Errorf("encrypt qwenwork credentials: %w", err)
		}
		env = qwenWorkStoredEnvelope{
			Version:   1,
			Encrypted: true,
			Payload:   encrypted,
		}
		m.qwenTokenEncrypted = true
	} else {
		env = qwenWorkStoredEnvelope{
			Version:   1,
			Encrypted: false,
			Data:      json.RawMessage(raw),
		}
		m.qwenTokenEncrypted = false
	}
	return atomicJSON(m.path, env)
}

func (m *Manager) loadQwenWorkCredentialLocked() (*qwenWorkCredential, bool, error) {
	if m.path == "" {
		return nil, false, errors.New("qwenwork credential path is not configured")
	}
	f, err := os.Open(m.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false, err
		}
		return nil, false, errors.New("qwenwork credentials are unavailable")
	}
	defer f.Close()

	raw, err := io.ReadAll(io.LimitReader(f, maxAuthBytes+1))
	if err != nil || len(raw) > maxAuthBytes {
		return nil, false, errors.New("invalid qwenwork credential file")
	}

	var env qwenWorkStoredEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, false, errors.New("invalid qwenwork credential file")
	}

	var cred qwenWorkCredential
	encrypted := env.Encrypted
	if env.Encrypted {
		if m.cipher == nil {
			return nil, true, errors.New("qwenwork credentials are encrypted; set BIFROST_ENCRYPTION_KEY or disconnect and sign in again")
		}
		plain, err := m.cipher.Decrypt(env.Payload)
		if err != nil {
			return nil, true, errors.New("cannot decrypt qwenwork credentials; check BIFROST_ENCRYPTION_KEY or disconnect and sign in again")
		}
		if err := json.Unmarshal([]byte(plain), &cred); err != nil {
			return nil, true, errors.New("invalid decrypted qwenwork credentials")
		}
	} else if len(env.Data) > 0 {
		if err := json.Unmarshal(env.Data, &cred); err != nil {
			return nil, false, errors.New("invalid qwenwork credential payload")
		}
	} else {
		if err := json.Unmarshal(raw, &cred); err != nil {
			return nil, false, errors.New("invalid qwenwork credential payload")
		}
	}

	if cred.AccessToken == "" || cred.UID == "" {
		return nil, encrypted, errors.New("incomplete qwenwork credentials; sign in again")
	}
	if strings.ContainsAny(cred.AccessToken+cred.RefreshToken+cred.UID+cred.MachineID, "\r\n\x00") {
		return nil, encrypted, errors.New("invalid characters in qwenwork credentials")
	}
	if cred.FPSalt == "" || cred.MachineID == "" || cred.DeviceProfile.OS == "" {
		if cred.FPSalt == "" {
			cred.FPSalt = randomHex16()
		}
		cred.MachineID, cred.DeviceProfile = deriveQwenWorkFingerprint(cred.FPSalt, cred.UID)
	}
	return &cred, encrypted, nil
}

func (m *Manager) qwenWorkStatusLocked() AccountStatus {
	status := AccountStatus{}
	if m.disabled {
		status = AccountStatus{}
	} else if m.qwenCred != nil {
		status = AccountStatus{
			Connected:      true,
			Identity:       maskQwenWorkIdentity(m.qwenCred.Email, m.qwenCred.UID),
			ExpiresAt:      m.qwenCred.AccessExpiresMS,
			TokenEncrypted: schemas.Ptr(m.qwenTokenEncrypted),
			Fingerprint:    fingerprintStatusFromCred(m.qwenCred),
		}
	} else {
		credentialMutation.Lock()
		cred, encrypted, err := m.loadQwenWorkCredentialLocked()
		credentialMutation.Unlock()
		if err == nil && cred != nil {
			m.qwenCred = cred
			m.qwenTokenEncrypted = encrypted
			origin := m.qwenOriginLocked("")
			snap := snapshotFromQwenCred(cred, origin)
			m.current = snap.toSession()
			status = AccountStatus{
				Connected:      true,
				Identity:       snap.MaskedIdentity,
				ExpiresAt:      cred.AccessExpiresMS,
				TokenEncrypted: schemas.Ptr(encrypted),
				Fingerprint:    fingerprintStatusFromCred(cred),
			}
		} else if err != nil && !os.IsNotExist(err) {
			status.Error = err.Error()
			status.TokenEncrypted = schemas.Ptr(encrypted)
		} else {
			status.TokenEncrypted = schemas.Ptr(m.cipher != nil)
		}
	}

	if m.status.Error != "" && status.Error == "" {
		status.Error = m.status.Error
	}
	if m.login != nil {
		status.LoginState = m.login.stateName
		if m.login.err != "" {
			status.Error = m.login.err
		}
	}
	if m.qwenSigner != nil {
		wasmSt := m.qwenSigner.Status()
		status.Wasm = &wasmSt
	}
	if !m.disabled && m.credits != nil {
		cp := *m.credits
		status.Credits = &cp
	}
	if !m.disabled && len(m.qwenWallets) > 0 {
		status.Wallets = append([]QwenWorkWalletInfo(nil), m.qwenWallets...)
	}
	if m.qwenCheckin != nil {
		cp := *m.qwenCheckin
		status.Checkin = &cp
	}
	if len(m.qwenModelHealth) > 0 {
		healthCopy := make(map[string]QwenWorkModelProbeResult, len(m.qwenModelHealth))
		for k, v := range m.qwenModelHealth {
			healthCopy[k] = v
		}
		status.ModelHealth = healthCopy
	}
	return status
}

// StartQwenWorkLogin creates a PKCE device authorization session without opening a local callback port.
func (m *Manager) StartQwenWorkLogin(origin string) (*LoginStart, error) {
	if m.kind != schemas.QwenWork {
		return nil, errors.New("PKCE device login is only supported for QwenWork")
	}
	if strings.TrimSpace(origin) != "" {
		if err := schemas.ValidateLocalAccountConfig(&schemas.LocalAccountConfig{Origin: origin}); err != nil {
			return nil, err
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.login != nil {
		m.login.cancel()
		m.login = nil
	}

	resolvedOrigin := m.qwenOriginLocked(origin)
	verifier := randomPKCEVerifier()
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	nonce := uuid.NewString()
	sessionID := randomID()
	machineID := uuid.NewString()

	ctx, cancel := context.WithTimeout(context.Background(), qwenWorkLoginTTL)
	l := &loginSession{
		id:        sessionID,
		nonce:     nonce,
		verifier:  verifier,
		challenge: challenge,
		origin:    resolvedOrigin,
		machineID: machineID,
		expiresAt: time.Now().Add(qwenWorkLoginTTL),
		stateName: "pending",
		cancel:    cancel,
		context:   ctx,
	}
	m.login = l

	go func() {
		<-ctx.Done()
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.login == l && l.stateName == "pending" {
			l.stateName = "expired"
			l.err = "login timed out; try again"
		}
	}()

	q := url.Values{
		"client_id":        {qwenWorkClientID},
		"redirect_uri":     {qwenWorkRedirectURI},
		"nonce":            {nonce},
		"challenge":        {challenge},
		"challenge_method": {"S256"},
		"machine_id":       {machineID},
	}
	return &LoginStart{
		SessionID: sessionID,
		URL:       resolvedOrigin + "/device/selectAccounts?" + q.Encode(),
		ExpiresIn: int(qwenWorkLoginTTL.Seconds()),
	}, nil
}

// PollQwenWorkLogin checks the upstream device token endpoint and completes QwenWork sign-in once granted.
func (m *Manager) PollQwenWorkLogin(ctx context.Context, sessionID string) (*QwenWorkLoginPollResult, error) {
	if m.kind != schemas.QwenWork {
		return nil, errors.New("device login polling is only supported for QwenWork")
	}

	m.mu.Lock()
	l := m.login
	if l == nil || (sessionID != "" && l.id != sessionID) {
		m.mu.Unlock()
		return nil, errors.New("no matching QwenWork login session")
	}
	if l.stateName == "completed" {
		st := m.qwenWorkStatusLocked()
		m.mu.Unlock()
		return &QwenWorkLoginPollResult{Status: "completed", Account: st}, nil
	}
	if l.stateName != "pending" || time.Now().After(l.expiresAt) || l.context.Err() != nil {
		l.stateName = "expired"
		l.err = "login timed out; try again"
		m.mu.Unlock()
		return nil, errors.New("QwenWork login session expired; start login again")
	}
	origin := l.origin
	nonce := l.nonce
	verifier := l.verifier
	challenge := l.challenge
	headers := m.qwenClientHeadersLocked(nil)
	headers["Cosy-MachineId"] = l.machineID
	m.mu.Unlock()

	q := url.Values{
		"nonce":            {nonce},
		"verifier":         {verifier},
		"challenge_method": {"S256"},
	}
	pollURL := origin + "/api/v1/deviceToken/poll?" + q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, pollURL, nil)
	if err != nil {
		return nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}

	resp, err := m.http.Do(req)
	if err != nil {
		return nil, errors.New("qwenwork login poll request failed")
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxAuthBytes+1))
	if err != nil || len(raw) > maxAuthBytes {
		return nil, errors.New("invalid qwenwork login poll response")
	}

	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusAccepted {
		return &QwenWorkLoginPollResult{Status: "pending", Account: m.Status()}, nil
	}
	flowState := strings.TrimSpace(resp.Header.Get("x-device-flow-state"))
	failureReason := strings.TrimSpace(resp.Header.Get("x-device-flow-failure-reason"))
	if (resp.StatusCode == http.StatusBadGateway || resp.StatusCode == http.StatusServiceUnavailable || resp.StatusCode == http.StatusGatewayTimeout) &&
		flowState != "failed" && failureReason == "" {
		return &QwenWorkLoginPollResult{Status: "pending", Account: m.Status()}, nil
	}
	if resp.StatusCode != http.StatusOK {
		diag := ""
		if flowState != "" {
			diag += " state=" + redactQwenWorkError(flowState)
		}
		if failureReason != "" {
			diag += " reason=" + redactQwenWorkError(failureReason)
		}
		return nil, fmt.Errorf("qwenwork login poll rejected (HTTP %d%s): %s", resp.StatusCode, diag, redactQwenWorkError(string(raw)))
	}

	grant, err := parseQwenWorkTokenGrant(raw)
	if err != nil {
		return nil, err
	}
	if grant.AccessToken == "" {
		return &QwenWorkLoginPollResult{Status: "pending", Account: m.Status()}, nil
	}
	if grant.Nonce != "" && grant.Nonce != nonce {
		return nil, errors.New("qwenwork login nonce mismatch")
	}
	if grant.CodeChallenge != "" && grant.CodeChallenge != challenge {
		return nil, errors.New("qwenwork login code_challenge mismatch")
	}
	if grant.CodeChallengeMethod != "" && grant.CodeChallengeMethod != "S256" {
		return nil, errors.New("qwenwork login code_challenge_method mismatch")
	}
	if strings.ContainsAny(grant.AccessToken+grant.RefreshToken, "\r\n\x00") {
		return nil, errors.New("invalid characters in qwenwork token grant")
	}

	cred, err := m.buildQwenWorkCredentialFromGrant(ctx, origin, grant, grant.UserID)
	if err != nil {
		return nil, err
	}

	m.mu.Lock()
	if m.login != l {
		m.mu.Unlock()
		return nil, errors.New("login session was replaced or cancelled")
	}
	if err := m.persistConnectedQwenWorkLocked(cred); err != nil {
		l.stateName = "failed"
		l.err = err.Error()
		l.cancel()
		m.mu.Unlock()
		return nil, err
	}
	l.stateName = "completed"
	l.err = ""
	l.cancel()
	m.mu.Unlock()

	_, _ = m.RefreshQwenWorkCredits(ctx)
	return &QwenWorkLoginPollResult{Status: "completed", Account: m.Status()}, nil
}

// ImportQwenWorkToken validates and stores manually imported QwenWork credentials.
func (m *Manager) ImportQwenWorkToken(ctx context.Context, req QwenWorkImportRequest) (AccountStatus, error) {
	if m.kind != schemas.QwenWork {
		return AccountStatus{}, errors.New("token import is only supported for QwenWork")
	}
	access := strings.TrimSpace(req.AccessToken)
	refresh := strings.TrimSpace(req.RefreshToken)
	uid := strings.TrimSpace(req.UID)
	originInput := strings.TrimSpace(req.Origin)

	if access == "" {
		return AccountStatus{}, errors.New("access_token is required")
	}
	if strings.ContainsAny(access+refresh+uid+originInput, "\r\n\x00") {
		return AccountStatus{}, errors.New("credentials must not contain control characters")
	}
	if originInput != "" {
		if err := schemas.ValidateLocalAccountConfig(&schemas.LocalAccountConfig{Origin: originInput}); err != nil {
			return AccountStatus{}, err
		}
	}

	m.mu.Lock()
	origin := m.qwenOriginLocked(originInput)
	m.mu.Unlock()

	grant := qwenWorkTokenGrant{
		AccessToken:     access,
		RefreshToken:    refresh,
		AccessExpiresMS: normalizeExpiryMS(0, 0, access, time.Now()),
	}
	cred, err := m.buildQwenWorkCredentialFromGrant(ctx, origin, grant, uid)
	if err != nil {
		return AccountStatus{}, err
	}

	m.mu.Lock()
	err = m.persistConnectedQwenWorkLocked(cred)
	m.mu.Unlock()
	if err != nil {
		return AccountStatus{}, err
	}

	_, _ = m.RefreshQwenWorkCredits(ctx)
	return m.Status(), nil
}

// RotateQwenWorkFingerprint generates a fresh fp_salt, re-derives machineId/device profile, and saves.
func (m *Manager) RotateQwenWorkFingerprint() (AccountStatus, error) {
	if m.kind != schemas.QwenWork {
		return AccountStatus{}, errors.New("fingerprint rotation is only supported for QwenWork")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	credentialMutation.Lock()
	defer credentialMutation.Unlock()

	cred := m.qwenCred
	if cred == nil {
		loaded, _, err := m.loadQwenWorkCredentialLocked()
		if err != nil {
			return AccountStatus{}, err
		}
		cred = loaded
	}

	cp := *cred
	cp.FPSalt = randomHex16()
	cp.MachineID, cp.DeviceProfile = deriveQwenWorkFingerprint(cp.FPSalt, cp.UID)
	cp.FPRotated++

	if err := m.saveQwenWorkCredentialLocked(&cp); err != nil {
		return AccountStatus{}, err
	}
	m.qwenCred = &cp
	origin := m.qwenOriginLocked("")
	snap := snapshotFromQwenCred(&cp, origin)
	m.current = snap.toSession()
	m.status = AccountStatus{
		Connected:      true,
		Identity:       snap.MaskedIdentity,
		ExpiresAt:      cp.AccessExpiresMS,
		TokenEncrypted: schemas.Ptr(m.qwenTokenEncrypted),
		Fingerprint:    fingerprintStatusFromCred(&cp),
	}
	return m.qwenWorkStatusLocked(), nil
}

// CheckQwenWorkWasm reloads the active WASM signer or runs a one-shot check for an override path.
func (m *Manager) CheckQwenWorkWasm(ctx context.Context, overridePath string) (QwenWorkWasmStatus, error) {
	if m.kind != schemas.QwenWork {
		return QwenWorkWasmStatus{}, errors.New("WASM check is only supported for QwenWork")
	}
	trimmed := strings.TrimSpace(overridePath)
	if strings.ContainsAny(trimmed, "\r\n\x00") {
		return QwenWorkWasmStatus{}, errors.New("wasm_path must not contain control characters")
	}
	m.mu.Lock()
	signer := m.qwenSigner
	m.mu.Unlock()
	if trimmed != "" {
		cfg := QwenWorkSignerConfig{WasmPath: trimmed}
		if signer != nil {
			signer.mu.RLock()
			cfg = signer.cfg
			signer.mu.RUnlock()
			cfg.WasmPath = trimmed
		}
		return CheckQwenWorkWasm(ctx, cfg), nil
	}
	if signer == nil {
		return QwenWorkWasmStatus{
			Status: QwenWorkWasmMissing,
			Error:  "qwenwork WASM signer is not configured",
		}, nil
	}
	return signer.Reload(ctx), nil
}

func (m *Manager) persistConnectedQwenWorkLocked(cred *qwenWorkCredential) error {
	credentialMutation.Lock()
	defer credentialMutation.Unlock()

	// Preserve existing device fingerprint across re-imports for the same UID.
	if existing := m.qwenCred; existing != nil && existing.UID == cred.UID && existing.FPSalt != "" {
		cred.FPSalt = existing.FPSalt
		cred.FPRotated = existing.FPRotated
		cred.MachineID, cred.DeviceProfile = deriveQwenWorkFingerprint(cred.FPSalt, cred.UID)
	} else if existing, _, err := m.loadQwenWorkCredentialLocked(); err == nil && existing != nil && existing.UID == cred.UID && existing.FPSalt != "" {
		cred.FPSalt = existing.FPSalt
		cred.FPRotated = existing.FPRotated
		cred.MachineID, cred.DeviceProfile = deriveQwenWorkFingerprint(cred.FPSalt, cred.UID)
	}

	if err := m.saveQwenWorkCredentialLocked(cred); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(m.root, string(schemas.QwenWork)+".disconnected")); err != nil && !os.IsNotExist(err) {
		return err
	}
	m.disabled = false
	m.modelsDirty = true
	m.qwenCred = cred
	origin := m.qwenOriginLocked("")
	snap := snapshotFromQwenCred(cred, origin)
	m.current = snap.toSession()
	m.status = AccountStatus{
		Connected:      true,
		Identity:       snap.MaskedIdentity,
		ExpiresAt:      cred.AccessExpiresMS,
		TokenEncrypted: schemas.Ptr(m.qwenTokenEncrypted),
		Fingerprint:    fingerprintStatusFromCred(cred),
	}
	return nil
}

type qwenWorkTokenGrant struct {
	AccessToken         string
	RefreshToken        string
	AccessExpiresMS     int64
	RefreshExpiresMS    int64
	Nonce               string
	CodeChallenge       string
	CodeChallengeMethod string
	UserID              string
	UserName            string
	Status              string
}

func unwrapQwenNestedData(raw []byte) []byte {
	cur := bytes.TrimSpace(raw)
	for depth := 0; depth < 4; depth++ {
		var env struct {
			Data json.RawMessage `json:"data"`
		}
		if json.Unmarshal(cur, &env) != nil || len(env.Data) == 0 {
			break
		}
		trimmed := bytes.TrimSpace(env.Data)
		if len(trimmed) == 0 || (trimmed[0] != '{' && trimmed[0] != '[') {
			break
		}
		cur = trimmed
	}
	return cur
}

func parseFlexibleString(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return strings.TrimSpace(s)
	}
	var num json.Number
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if dec.Decode(&num) == nil {
		return strings.TrimSpace(num.String())
	}
	return ""
}

func firstNonEmptyString(vals ...string) string {
	for _, v := range vals {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func firstNonZeroInt64(vals ...int64) int64 {
	for _, v := range vals {
		if v > 0 {
			return v
		}
	}
	return 0
}

func firstNonZeroFloat(vals ...float64) float64 {
	for _, v := range vals {
		if v > 0 {
			return v
		}
	}
	return 0
}

func parseQwenWorkTokenGrant(raw []byte) (qwenWorkTokenGrant, error) {
	var envelope struct {
		Status  string          `json:"status"`
		Code    json.RawMessage `json:"code"`
		Message string          `json:"message"`
		Msg     string          `json:"msg"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return qwenWorkTokenGrant{}, errors.New("invalid qwenwork token JSON")
	}

	target := unwrapQwenNestedData(raw)

	var wire struct {
		Status                string          `json:"status"`
		DeviceToken           string          `json:"device_token"`
		Token                 string          `json:"token"`
		AccessToken           string          `json:"access_token"`
		AccessTokenCam        string          `json:"accessToken"`
		RefreshToken          string          `json:"refresh_token"`
		RefreshTokenCam       string          `json:"refreshToken"`
		ExpiresIn             json.RawMessage `json:"expires_in"`
		ExpiresInCam          json.RawMessage `json:"expiresIn"`
		ExpiresAt             json.RawMessage `json:"expires_at"`
		ExpiresAtCam          json.RawMessage `json:"expiresAt"`
		RefreshTokenExpiresIn json.RawMessage `json:"refresh_token_expires_in"`
		RefreshExpiresIn      json.RawMessage `json:"refresh_expires_in"`
		RefreshTokenExpiresAt json.RawMessage `json:"refresh_token_expires_at"`
		RefreshExpiresAt      json.RawMessage `json:"refresh_expires_at"`
		Nonce                 string          `json:"nonce"`
		CodeChallenge         string          `json:"code_challenge"`
		CodeChallengeMethod   string          `json:"code_challenge_method"`
		UserID                json.RawMessage `json:"user_id"`
		UID                   json.RawMessage `json:"uid"`
		UserName              string          `json:"user_name"`
	}
	if err := json.Unmarshal(target, &wire); err != nil {
		return qwenWorkTokenGrant{}, errors.New("invalid qwenwork token grant payload")
	}

	access := firstNonEmptyString(wire.DeviceToken, wire.Token, wire.AccessToken, wire.AccessTokenCam)
	refresh := firstNonEmptyString(wire.RefreshToken, wire.RefreshTokenCam)
	status := firstNonEmptyString(wire.Status, envelope.Status)

	if access == "" {
		codeStr := strings.ToUpper(parseFlexibleString(envelope.Code))
		msg := firstNonEmptyString(envelope.Message, envelope.Msg)
		if codeStr != "" && codeStr != "0" && codeStr != "200" && codeStr != "OK" && codeStr != "SUCCESS" &&
			codeStr != "NOT_FOUND" && codeStr != "PENDING" && !strings.EqualFold(status, "pending") && msg != "" {
			return qwenWorkTokenGrant{}, fmt.Errorf("qwenwork token grant rejected (%s): %s", codeStr, redactQwenWorkError(msg))
		}
	}

	now := time.Now()
	expMS := normalizeExpiryMS(
		firstNonZeroInt64(parseFlexibleTimeMS(wire.ExpiresAt), parseFlexibleTimeMS(wire.ExpiresAtCam)),
		firstNonZeroFloat(parseFlexibleDurationSec(wire.ExpiresIn), parseFlexibleDurationSec(wire.ExpiresInCam)),
		access,
		now,
	)
	refreshExpMS := normalizeExpiryMS(
		firstNonZeroInt64(parseFlexibleTimeMS(wire.RefreshTokenExpiresAt), parseFlexibleTimeMS(wire.RefreshExpiresAt)),
		firstNonZeroFloat(parseFlexibleDurationSec(wire.RefreshTokenExpiresIn), parseFlexibleDurationSec(wire.RefreshExpiresIn)),
		"",
		now,
	)

	return qwenWorkTokenGrant{
		AccessToken:         access,
		RefreshToken:        refresh,
		AccessExpiresMS:     expMS,
		RefreshExpiresMS:    refreshExpMS,
		Nonce:               strings.TrimSpace(wire.Nonce),
		CodeChallenge:       strings.TrimSpace(wire.CodeChallenge),
		CodeChallengeMethod: strings.TrimSpace(wire.CodeChallengeMethod),
		UserID:              firstNonEmptyString(parseFlexibleString(wire.UserID), parseFlexibleString(wire.UID)),
		UserName:            strings.TrimSpace(wire.UserName),
		Status:              status,
	}, nil
}

func parseFlexibleDurationSec(raw json.RawMessage) float64 {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return 0
	}
	var f float64
	if json.Unmarshal(raw, &f) == nil && f > 0 {
		return f
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		if v, err := strconv.ParseFloat(strings.TrimSpace(s), 64); err == nil && v > 0 {
			return v
		}
	}
	return 0
}

func normalizeExpiryMS(absMS int64, expInSec float64, jwtToken string, now time.Time) int64 {
	if absMS > 0 {
		return absMS
	}
	if expInSec > 0 {
		return now.Add(time.Duration(expInSec) * time.Second).UnixMilli()
	}
	if claims := parseJWTPayloadClaims(jwtToken); claims != nil {
		if exp, ok := claimFloat(claims, "exp"); ok && exp > 0 {
			if exp < 1e11 {
				return int64(exp * 1000)
			}
			return int64(exp)
		}
	}
	if jwtToken != "" {
		return now.Add(time.Hour).UnixMilli()
	}
	return 0
}

func parseJWTPayloadClaims(token string) map[string]any {
	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		return nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil
	}
	var claims map[string]any
	if err := json.Unmarshal(raw, &claims); err != nil {
		return nil
	}
	return claims
}

func claimString(claims map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := claims[k].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func claimFloat(claims map[string]any, key string) (float64, bool) {
	v, ok := claims[key].(float64)
	return v, ok
}

type qwenAccountContextInfo struct {
	UID            string
	Email          string
	Name           string
	OrganizationID string
	Plan           string
}

func (m *Manager) fetchQwenAccountContext(ctx context.Context, origin, accessToken string) (qwenAccountContextInfo, int, error) {
	m.mu.Lock()
	headers := m.qwenClientHeadersLocked(nil)
	m.mu.Unlock()
	headers["Authorization"] = "Bearer " + accessToken

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, origin+"/api/v1/adapter/user/account-context?include=user,plan,quota,page,data_sharing", nil)
	if err != nil {
		return qwenAccountContextInfo{}, 0, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := m.http.Do(req)
	if err != nil {
		return qwenAccountContextInfo{}, 0, err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxAuthBytes+1))
	if err != nil || len(raw) > maxAuthBytes {
		return qwenAccountContextInfo{}, resp.StatusCode, errors.New("invalid qwenwork account-context response")
	}
	if resp.StatusCode != http.StatusOK {
		return qwenAccountContextInfo{}, resp.StatusCode, fmt.Errorf("account-context HTTP %d", resp.StatusCode)
	}

	target := unwrapQwenNestedData(raw)

	var body struct {
		UID            json.RawMessage `json:"uid"`
		UserID         json.RawMessage `json:"user_id"`
		Email          string          `json:"email"`
		Name           string          `json:"name"`
		Nickname       string          `json:"nickname"`
		OrganizationID json.RawMessage `json:"organization_id"`
		OrgID          json.RawMessage `json:"org_id"`
		Plan           json.RawMessage `json:"plan"`
		PlanName       string          `json:"plan_name"`
		User           *struct {
			ID             json.RawMessage `json:"id"`
			UID            json.RawMessage `json:"uid"`
			Email          string          `json:"email"`
			Name           string          `json:"name"`
			Username       string          `json:"username"`
			OrganizationID json.RawMessage `json:"organization_id"`
			OrgID          json.RawMessage `json:"orgId"`
			OrgIDSnake     json.RawMessage `json:"org_id"`
		} `json:"user"`
	}
	if err := json.Unmarshal(target, &body); err != nil {
		return qwenAccountContextInfo{}, resp.StatusCode, err
	}

	var nestedPlan struct {
		Name string `json:"name"`
	}
	plan := parseFlexibleString(body.Plan)
	if plan == "" && len(body.Plan) > 0 && json.Unmarshal(body.Plan, &nestedPlan) == nil {
		plan = strings.TrimSpace(nestedPlan.Name)
	}
	if plan == "" {
		plan = strings.TrimSpace(body.PlanName)
	}

	var uid, email, name, orgID string
	if body.User != nil {
		uid = firstNonEmptyString(parseFlexibleString(body.User.ID), parseFlexibleString(body.User.UID))
		email = strings.TrimSpace(body.User.Email)
		name = firstNonEmptyString(body.User.Name, body.User.Username)
		orgID = firstNonEmptyString(
			parseFlexibleString(body.User.OrganizationID),
			parseFlexibleString(body.User.OrgID),
			parseFlexibleString(body.User.OrgIDSnake),
		)
	}
	if uid == "" {
		uid = firstNonEmptyString(parseFlexibleString(body.UID), parseFlexibleString(body.UserID))
	}
	if email == "" {
		email = strings.TrimSpace(body.Email)
	}
	if name == "" {
		name = firstNonEmptyString(body.Name, body.Nickname)
	}
	if orgID == "" {
		orgID = firstNonEmptyString(parseFlexibleString(body.OrganizationID), parseFlexibleString(body.OrgID))
	}
	return qwenAccountContextInfo{
		UID:            uid,
		Email:          email,
		Name:           name,
		OrganizationID: orgID,
		Plan:           plan,
	}, resp.StatusCode, nil
}

func (m *Manager) buildQwenWorkCredentialFromGrant(ctx context.Context, origin string, grant qwenWorkTokenGrant, explicitUID string) (*qwenWorkCredential, error) {
	info, status, _ := m.fetchQwenAccountContext(ctx, origin, grant.AccessToken)
	claims := parseJWTPayloadClaims(grant.AccessToken)

	uid := strings.TrimSpace(info.UID)
	if uid == "" {
		uid = strings.TrimSpace(explicitUID)
	}
	if uid == "" && claims != nil {
		uid = claimString(claims, "user_id", "uid", "sub")
	}
	if uid == "" {
		if status == http.StatusUnauthorized || status == http.StatusForbidden {
			return nil, errors.New("qwenwork account-context rejected token and JWT lacks uid; supply uid manually")
		}
		return nil, errors.New("cannot determine qwenwork uid from account-context or JWT; supply uid")
	}

	email := info.Email
	if email == "" && claims != nil {
		email = claimString(claims, "email")
	}
	name := info.Name
	if name == "" && grant.UserName != "" {
		name = grant.UserName
	}
	if name == "" && claims != nil {
		name = claimString(claims, "name", "nickname")
	}
	orgID := info.OrganizationID
	if orgID == "" && claims != nil {
		orgID = claimString(claims, "organization_id", "org_id")
	}
	if strings.ContainsAny(uid+email+name+orgID, "\r\n\x00") {
		return nil, errors.New("invalid control characters in qwenwork user profile")
	}

	salt := randomHex16()
	machineID, profile := deriveQwenWorkFingerprint(salt, uid)

	return &qwenWorkCredential{
		UID:              uid,
		Email:            email,
		Name:             name,
		OrganizationID:   orgID,
		Plan:             info.Plan,
		Origin:           origin,
		AccessToken:      grant.AccessToken,
		RefreshToken:     grant.RefreshToken,
		AccessExpiresMS:  grant.AccessExpiresMS,
		RefreshExpiresMS: grant.RefreshExpiresMS,
		MachineID:        machineID,
		FPSalt:           salt,
		DeviceProfile:    profile,
	}, nil
}

func (m *Manager) qwenWorkSession(ctx context.Context, forceRefresh bool) (*qwenWorkCredSnapshot, error) {
	m.mu.Lock()
	if m.disabled {
		m.mu.Unlock()
		return nil, errors.New("account disconnected; connect it in Providers")
	}
	cred := m.qwenCred
	if cred == nil {
		credentialMutation.Lock()
		loaded, encrypted, err := m.loadQwenWorkCredentialLocked()
		credentialMutation.Unlock()
		if err != nil {
			m.mu.Unlock()
			if os.IsNotExist(err) {
				return nil, errors.New("QwenWork is not authorized; sign in or import a token in Providers")
			}
			return nil, err
		}
		m.qwenCred = loaded
		m.qwenTokenEncrypted = encrypted
		cred = loaded
	}
	origin := m.qwenOriginLocked("")
	needsRefresh := forceRefresh || cred.AccessExpiresMS <= time.Now().Add(qwenWorkRefreshMargin).UnixMilli()
	if !needsRefresh {
		snap := snapshotFromQwenCred(cred, origin)
		m.current = snap.toSession()
		m.mu.Unlock()
		return snap, nil
	}
	staleToken := cred.AccessToken
	m.mu.Unlock()

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	val, err, _ := m.qwenRefreshGroup.Do("refresh", func() (any, error) {
		m.mu.Lock()
		if m.disabled {
			m.mu.Unlock()
			return nil, errors.New("account disconnected; connect it in Providers")
		}
		cur := m.qwenCred
		if cur == nil {
			credentialMutation.Lock()
			loaded, encrypted, lErr := m.loadQwenWorkCredentialLocked()
			credentialMutation.Unlock()
			if lErr != nil {
				m.mu.Unlock()
				return nil, lErr
			}
			m.qwenCred = loaded
			m.qwenTokenEncrypted = encrypted
			cur = loaded
		}
		curOrigin := m.qwenOriginLocked("")
		if cur.AccessToken != "" && cur.AccessToken != staleToken &&
			cur.AccessExpiresMS > time.Now().Add(qwenWorkRefreshMargin).UnixMilli() {
			snap := snapshotFromQwenCred(cur, curOrigin)
			m.mu.Unlock()
			return snap, nil
		}
		if cur.RefreshToken == "" {
			m.mu.Unlock()
			return nil, errors.New("QwenWork access token expired and no refresh_token is available; reconnect or re-import")
		}
		refreshToken := cur.RefreshToken
		headers := m.qwenClientHeadersLocked(cur)
		headers["Content-Type"] = "application/json"
		m.mu.Unlock()

		refreshBody, err := json.Marshal(map[string]string{
			"refresh_token": refreshToken,
			"target":        "c",
		})
		if err != nil {
			return nil, err
		}

		refreshCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		req, err := http.NewRequestWithContext(refreshCtx, http.MethodPost, curOrigin+"/api/v1/deviceToken/refresh", bytes.NewReader(refreshBody))
		if err != nil {
			return nil, err
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}

		resp, err := m.http.Do(req)
		if err != nil {
			return nil, errors.New("qwenwork token refresh request failed")
		}
		defer resp.Body.Close()

		raw, err := io.ReadAll(io.LimitReader(resp.Body, maxAuthBytes+1))
		if err != nil || len(raw) > maxAuthBytes {
			return nil, errors.New("invalid qwenwork token refresh response")
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("qwenwork token refresh rejected (HTTP %d): %s", resp.StatusCode, redactQwenWorkError(string(raw)))
		}

		grant, err := parseQwenWorkTokenGrant(raw)
		if err != nil || grant.AccessToken == "" {
			return nil, errors.New("incomplete qwenwork token refresh response")
		}
		if strings.ContainsAny(grant.AccessToken+grant.RefreshToken, "\r\n\x00") {
			return nil, errors.New("invalid characters in refreshed qwenwork tokens")
		}

		m.mu.Lock()
		defer m.mu.Unlock()
		credentialMutation.Lock()
		defer credentialMutation.Unlock()

		latest := m.qwenCred
		if latest == nil {
			loaded, _, lErr := m.loadQwenWorkCredentialLocked()
			if lErr != nil {
				return nil, lErr
			}
			latest = loaded
		}
		updated := *latest
		updated.AccessToken = grant.AccessToken
		if grant.RefreshToken != "" {
			updated.RefreshToken = grant.RefreshToken
		}
		updated.AccessExpiresMS = grant.AccessExpiresMS
		if grant.RefreshExpiresMS > 0 {
			updated.RefreshExpiresMS = grant.RefreshExpiresMS
		}
		if err := m.saveQwenWorkCredentialLocked(&updated); err != nil {
			return nil, fmt.Errorf("cannot save refreshed qwenwork credentials: %w", err)
		}
		m.qwenCred = &updated
		snap := snapshotFromQwenCred(&updated, m.qwenOriginLocked(""))
		m.current = snap.toSession()
		m.status = AccountStatus{
			Connected:      true,
			Identity:       snap.MaskedIdentity,
			ExpiresAt:      updated.AccessExpiresMS,
			TokenEncrypted: schemas.Ptr(m.qwenTokenEncrypted),
			Fingerprint:    fingerprintStatusFromCred(&updated),
		}
		return snap, nil
	})
	if err != nil {
		return nil, err
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	return val.(*qwenWorkCredSnapshot), nil
}
