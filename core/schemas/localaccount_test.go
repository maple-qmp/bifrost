package schemas

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

type testCredentialCipher struct{}

func (testCredentialCipher) Encrypt(plaintext string) (string, error)  { return plaintext, nil }
func (testCredentialCipher) Decrypt(ciphertext string) (string, error) { return ciphertext, nil }

func TestLocalAccountQwenWorkSchemaAndProvider(t *testing.T) {
	require.Equal(t, ModelProvider("qwenwork"), QwenWork)
	require.True(t, slices.Contains(StandardProviders, QwenWork))
	require.Equal(t, ModelProvider("doubaowork"), DoubaoWork)
	require.True(t, slices.Contains(StandardProviders, DoubaoWork))

	for _, provider := range []ModelProvider{ChatGPT, CodeBuddy, QwenWork, DoubaoWork} {
		require.True(t, IsLocalAccountProvider(provider), "expected %s to be a local account provider", provider)
	}
	require.False(t, IsLocalAccountProvider(OpenAI))
}

func TestLocalAccountConfigJSONAndRedaction(t *testing.T) {
	cfg := LocalAccountConfig{
		CredentialFile:       "/tmp/qwenwork.json",
		PromptCompat:         Ptr(true),
		AutoCheckin:          Ptr(false),
		CheckinTime:          "08:30",
		WasmPath:             "/opt/qoder_auth_wasm_bg.wasm",
		WasmPoolSize:         4,
		ClientVersion:        "2.5.2",
		ReleaseVersion:       "2.5.2-26120904",
		Origin:               "prod",
		ModelCooldownSeconds: 90,
		DataDir:              "/secret/data/dir",
		CredentialCipher:     testCredentialCipher{},
	}

	raw, err := json.Marshal(cfg)
	require.NoError(t, err)
	s := string(raw)
	require.Contains(t, s, `"wasm_path":"/opt/qoder_auth_wasm_bg.wasm"`)
	require.Contains(t, s, `"wasm_pool_size":4`)
	require.Contains(t, s, `"client_version":"2.5.2"`)
	require.Contains(t, s, `"release_version":"2.5.2-26120904"`)
	require.Contains(t, s, `"origin":"prod"`)
	require.Contains(t, s, `"model_cooldown_seconds":90`)
	require.NotContains(t, s, "DataDir")
	require.NotContains(t, s, "/secret/data/dir")
	require.NotContains(t, s, "CredentialCipher")

	sorted, err := MarshalSorted(cfg)
	require.NoError(t, err)
	require.Equal(t, string(raw[:0]), "") // sanity
	require.NotContains(t, string(sorted), "/secret/data/dir")
	require.NotContains(t, string(sorted), "CredentialCipher")

	var decoded LocalAccountConfig
	require.NoError(t, json.Unmarshal(raw, &decoded))
	require.Equal(t, cfg.WasmPath, decoded.WasmPath)
	require.Equal(t, cfg.WasmPoolSize, decoded.WasmPoolSize)
	require.Equal(t, cfg.ClientVersion, decoded.ClientVersion)
	require.Equal(t, cfg.ReleaseVersion, decoded.ReleaseVersion)
	require.Equal(t, cfg.Origin, decoded.Origin)
	require.Equal(t, cfg.ModelCooldownSeconds, decoded.ModelCooldownSeconds)
	require.Empty(t, decoded.DataDir)
	require.Nil(t, decoded.CredentialCipher)
}

func TestValidateLocalAccountConfigQwenWork(t *testing.T) {
	require.NoError(t, ValidateLocalAccountConfig(nil))

	validCases := []LocalAccountConfig{
		{},
		{WasmPath: "/Applications/QwenWorkCN.app/Contents/Resources/qoder-auth-wasm/qoder_auth_wasm_bg.wasm"},
		{WasmPoolSize: 0},
		{WasmPoolSize: 8},
		{WasmPoolSize: 64},
		{ClientVersion: "2.5.2", ReleaseVersion: "2.5.2-26120904"},
		{Origin: ""},
		{Origin: "prod"},
		{Origin: "daily"},
		{Origin: "https://gateway.qwenwork.cn"},
		{Origin: "https://gateway.qwenwork.cn/"},
		{ModelCooldownSeconds: 0},
		{ModelCooldownSeconds: 120},
	}
	for _, cfg := range validCases {
		require.NoError(t, ValidateLocalAccountConfig(&cfg), "cfg=%+v", cfg)
	}

	invalidCases := []struct {
		name string
		cfg  LocalAccountConfig
	}{
		{"wasm_path_newline", LocalAccountConfig{WasmPath: "/tmp/a\nb.wasm"}},
		{"wasm_path_cr", LocalAccountConfig{WasmPath: "/tmp/a\rb.wasm"}},
		{"wasm_path_nul", LocalAccountConfig{WasmPath: "/tmp/a\x00b.wasm"}},
		{"client_version_newline", LocalAccountConfig{ClientVersion: "2.5.2\n"}},
		{"client_version_nul", LocalAccountConfig{ClientVersion: "2.5.2\x00"}},
		{"release_version_cr", LocalAccountConfig{ReleaseVersion: "2.5.2\r"}},
		{"origin_http", LocalAccountConfig{Origin: "http://gateway.qwenwork.cn"}},
		{"origin_invalid_url", LocalAccountConfig{Origin: "not a url"}},
		{"origin_userinfo", LocalAccountConfig{Origin: "https://user:pass@gateway.qwenwork.cn"}},
		{"origin_query", LocalAccountConfig{Origin: "https://gateway.qwenwork.cn?foo=bar"}},
		{"origin_fragment", LocalAccountConfig{Origin: "https://gateway.qwenwork.cn#frag"}},
		{"origin_newline", LocalAccountConfig{Origin: "https://gateway.qwenwork.cn\n"}},
		{"origin_empty_host", LocalAccountConfig{Origin: "https:///path"}},
		{"cooldown_negative", LocalAccountConfig{ModelCooldownSeconds: -1}},
		{"pool_size_negative", LocalAccountConfig{WasmPoolSize: -1}},
		{"pool_size_too_large", LocalAccountConfig{WasmPoolSize: 65}},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			require.Error(t, ValidateLocalAccountConfig(&tc.cfg))
		})
	}
}
