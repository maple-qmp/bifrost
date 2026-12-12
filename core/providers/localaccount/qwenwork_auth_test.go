package localaccount

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/require"
)

type testCredentialCipher struct {
	prefix string
	fail   bool
}

func (c testCredentialCipher) Encrypt(plaintext string) (string, error) {
	if c.fail {
		return "", errors.New("cipher encrypt error")
	}
	return c.prefix + base64.StdEncoding.EncodeToString([]byte(plaintext)), nil
}

func (c testCredentialCipher) Decrypt(ciphertext string) (string, error) {
	if c.fail || !strings.HasPrefix(ciphertext, c.prefix) {
		return "", errors.New("cipher decrypt mismatch")
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(ciphertext, c.prefix))
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func makeTestJWT(claims map[string]any) string {
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	payloadBytes, _ := json.Marshal(claims)
	payload := base64.RawURLEncoding.EncodeToString(payloadBytes)
	return hdr + "." + payload + ".sig"
}

func TestQwenWorkCredentialEncryptionAndKeyMismatch(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/adapter/user/account-context" {
			fmt.Fprint(w, `{"uid":"u-enc-1","email":"alice@example.com","name":"Alice"}`)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	// 1. Encrypted persistence when CredentialCipher is configured.
	cipher1 := testCredentialCipher{prefix: "enc1:"}
	mgr, err := newManager(schemas.QwenWork, schemas.LocalAccountConfig{
		DataDir:          dataDir,
		Origin:           srv.URL,
		CredentialCipher: cipher1,
	}, srv.Client())
	require.NoError(t, err)
	mgr.qwenBaseOverride = srv.URL

	tok := makeTestJWT(map[string]any{"sub": "u-enc-1", "exp": time.Now().Add(time.Hour).Unix()})
	st, err := mgr.ImportQwenWorkToken(ctx, QwenWorkImportRequest{
		AccessToken:  tok,
		RefreshToken: "ory_rt_secret_refresh_12345",
	})
	require.NoError(t, err)
	require.True(t, st.Connected)
	require.NotNil(t, st.TokenEncrypted)
	require.True(t, *st.TokenEncrypted)
	require.NotNil(t, st.Fingerprint)
	require.Contains(t, st.Fingerprint.MachineID, "…")

	credPath := filepath.Join(dataDir, "accounts", "qwenwork.json")
	info, err := os.Stat(credPath)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	rawDisk, err := os.ReadFile(credPath)
	require.NoError(t, err)
	require.NotContains(t, string(rawDisk), tok)
	require.NotContains(t, string(rawDisk), "ory_rt_secret_refresh_12345")

	// 2. Restart without key refuses to load and does NOT silently overwrite encrypted file.
	mgrNoKey, err := newManager(schemas.QwenWork, schemas.LocalAccountConfig{
		DataDir: dataDir,
	}, srv.Client())
	require.NoError(t, err)
	_, err = mgrNoKey.authorize(ctx)
	require.ErrorContains(t, err, "BIFROST_ENCRYPTION_KEY")
	rawDiskAfter, err := os.ReadFile(credPath)
	require.NoError(t, err)
	require.Equal(t, rawDisk, rawDiskAfter)

	// 3. Restart with wrong key also refuses without overwriting.
	mgrWrongKey, err := newManager(schemas.QwenWork, schemas.LocalAccountConfig{
		DataDir:          dataDir,
		CredentialCipher: testCredentialCipher{prefix: "enc2:"},
	}, srv.Client())
	require.NoError(t, err)
	_, err = mgrWrongKey.authorize(ctx)
	require.Error(t, err)

	// 4. Restart with matching key succeeds.
	mgrGoodKey, err := newManager(schemas.QwenWork, schemas.LocalAccountConfig{
		DataDir:          dataDir,
		CredentialCipher: cipher1,
	}, srv.Client())
	require.NoError(t, err)
	sess, err := mgrGoodKey.authorize(ctx)
	require.NoError(t, err)
	require.Equal(t, tok, sess.token)

	// 5. Plaintext fallback when no key is configured sets token_encrypted=false and mode 0600.
	plainDir := t.TempDir()
	mgrPlain, err := newManager(schemas.QwenWork, schemas.LocalAccountConfig{
		DataDir: plainDir,
	}, srv.Client())
	require.NoError(t, err)
	mgrPlain.qwenBaseOverride = srv.URL
	plainSt, err := mgrPlain.ImportQwenWorkToken(ctx, QwenWorkImportRequest{
		AccessToken:  tok,
		RefreshToken: "ory_rt_plain_999",
	})
	require.NoError(t, err)
	require.NotNil(t, plainSt.TokenEncrypted)
	require.False(t, *plainSt.TokenEncrypted)
	plainPath := filepath.Join(plainDir, "accounts", "qwenwork.json")
	plainInfo, err := os.Stat(plainPath)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), plainInfo.Mode().Perm())
}

func TestQwenWorkPKCELoginPollAndFingerprintRotate(t *testing.T) {
	ctx := context.Background()
	var pollCalls atomic.Int32
	var capturedChallenge string
	var capturedNonce string

	tok := makeTestJWT(map[string]any{
		"user_id": "u-pkce-1",
		"email":   "bob@example.com",
		"exp":     time.Now().Add(time.Hour).Unix(),
	})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/deviceToken/poll":
			n := pollCalls.Add(1)
			require.Equal(t, capturedNonce, r.URL.Query().Get("nonce"))
			verifier := r.URL.Query().Get("verifier")
			require.NotEmpty(t, verifier)
			sum := sha256.Sum256([]byte(verifier))
			require.Equal(t, capturedChallenge, base64.RawURLEncoding.EncodeToString(sum[:]))
			if n == 1 {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			fmt.Fprintf(w, `{"access_token":%q,"refresh_token":"ory_rt_pkce_1","expires_in":3600,"nonce":%q}`, tok, capturedNonce)
		case "/api/v1/adapter/user/account-context":
			w.WriteHeader(http.StatusForbidden) // verify JWT fallback works on 403
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	mgr, err := newManager(schemas.QwenWork, schemas.LocalAccountConfig{DataDir: t.TempDir()}, srv.Client())
	require.NoError(t, err)
	mgr.qwenBaseOverride = srv.URL
	defer mgr.close()

	start, err := mgr.StartQwenWorkLogin("prod")
	require.NoError(t, err)
	require.NotEmpty(t, start.SessionID)
	require.Equal(t, 300, start.ExpiresIn)

	u, err := url.Parse(start.URL)
	require.NoError(t, err)
	require.Equal(t, "/device/selectAccounts", u.Path)
	capturedChallenge = u.Query().Get("code_challenge")
	capturedNonce = u.Query().Get("nonce")
	require.NotEmpty(t, capturedChallenge)
	require.NotEmpty(t, capturedNonce)
	require.Equal(t, "S256", u.Query().Get("code_challenge_method"))

	// First poll -> pending.
	p1, err := mgr.PollQwenWorkLogin(ctx, start.SessionID)
	require.NoError(t, err)
	require.Equal(t, "pending", p1.Status)
	require.False(t, p1.Account.Connected)

	// Second poll -> completed.
	p2, err := mgr.PollQwenWorkLogin(ctx, start.SessionID)
	require.NoError(t, err)
	require.Equal(t, "completed", p2.Status)
	require.True(t, p2.Account.Connected)
	require.NotNil(t, p2.Account.Fingerprint)
	require.Equal(t, 0, p2.Account.Fingerprint.Rotated)
	firstMasked := p2.Account.Fingerprint.MachineID

	// Rotate fingerprint changes machineID and increments rotated count.
	rotSt, err := mgr.RotateQwenWorkFingerprint()
	require.NoError(t, err)
	require.NotNil(t, rotSt.Fingerprint)
	require.Equal(t, 1, rotSt.Fingerprint.Rotated)
	require.NotEqual(t, firstMasked, rotSt.Fingerprint.MachineID)

	// Status never exposes raw tokens or full machineID.
	rawStatus, err := json.Marshal(rotSt)
	require.NoError(t, err)
	require.NotContains(t, string(rawStatus), tok)
	require.NotContains(t, string(rawStatus), "ory_rt_pkce_1")
}

func TestQwenWorkSingleflightRefreshAndRedaction(t *testing.T) {
	ctx := context.Background()
	var refreshCalls atomic.Int32
	freshTok := makeTestJWT(map[string]any{"sub": "u-sf-1", "exp": time.Now().Add(2 * time.Hour).Unix()})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/deviceToken/refresh":
			refreshCalls.Add(1)
			time.Sleep(40 * time.Millisecond)
			fmt.Fprintf(w, `{"access_token":%q,"refresh_token":"ory_rt_rotated_2","expires_in":7200}`, freshTok)
		case "/api/v1/adapter/user/account-context":
			fmt.Fprint(w, `{"uid":"u-sf-1","email":"carol@example.com"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	mgr, err := newManager(schemas.QwenWork, schemas.LocalAccountConfig{DataDir: t.TempDir()}, srv.Client())
	require.NoError(t, err)
	mgr.qwenBaseOverride = srv.URL

	// Import an already-expiring token (within 5m margin) so authorize triggers refresh.
	staleTok := makeTestJWT(map[string]any{"sub": "u-sf-1", "exp": time.Now().Add(2 * time.Minute).Unix()})
	_, err = mgr.ImportQwenWorkToken(ctx, QwenWorkImportRequest{
		AccessToken:  staleTok,
		RefreshToken: "ory_rt_initial_1",
	})
	require.NoError(t, err)

	const workers = 10
	var wg sync.WaitGroup
	tokens := make([]string, workers)
	errs := make([]error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			snap, err := mgr.qwenWorkSession(ctx, false)
			errs[idx] = err
			if snap != nil {
				tokens[idx] = snap.AccessToken
			}
		}(i)
	}
	wg.Wait()

	for i := 0; i < workers; i++ {
		require.NoError(t, errs[i])
		require.Equal(t, freshTok, tokens[i])
	}
	require.Equal(t, int32(1), refreshCalls.Load())

	// Verify redactor removes Bearer tokens, JWTs, ory_rt_ tokens, and truncates long errors.
	dirty := "failed with Bearer secret123 and " + freshTok + " and ory_rt_abc123 " + strings.Repeat("x", 600)
	clean := redactQwenWorkError(dirty)
	require.NotContains(t, clean, "secret123")
	require.NotContains(t, clean, freshTok)
	require.NotContains(t, clean, "ory_rt_abc123")
	require.LessOrEqual(t, len([]rune(clean)), 500)
}
