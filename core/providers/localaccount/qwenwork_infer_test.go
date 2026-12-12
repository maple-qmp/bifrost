package localaccount

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/require"
)

func setupTestQwenProvider(t testing.TB, serverURL string, wasmBytes []byte) (*Provider, string) {
	t.Helper()
	dir := t.TempDir()
	wasmPath := filepath.Join(dir, "qoder_auth_wasm_bg.wasm")
	if wasmBytes == nil {
		wasmBytes = buildSyntheticQwenWorkWasm(syntheticWasmOpts{})
	}
	require.NoError(t, os.WriteFile(wasmPath, wasmBytes, 0o600))

	dataDir := filepath.Join(dir, "data")
	p, err := NewProvider(schemas.QwenWork, &schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{
			BaseURL:                        serverURL,
			AllowPrivateNetwork:            true,
			DefaultRequestTimeoutInSeconds: 5,
			StreamIdleTimeoutInSeconds:     5,
		},
		LocalAccountConfig: &schemas.LocalAccountConfig{
			DataDir:              dataDir,
			WasmPath:             wasmPath,
			WasmPoolSize:         2,
			ModelCooldownSeconds: 2,
		},
	}, testLogger{})
	require.NoError(t, err)
	t.Cleanup(p.Close)

	tok := makeTestJWT(map[string]any{"sub": "u-infer-1", "exp": time.Now().Add(time.Hour).Unix()})
	_, err = p.Account().ImportQwenWorkToken(context.Background(), QwenWorkImportRequest{
		AccessToken:  tok,
		RefreshToken: "ory_rt_infer_1",
		UID:          "u-infer-1",
	})
	require.NoError(t, err)
	return p, tok
}

func TestBuildQwenWorkEnvelope(t *testing.T) {
	temp := 0.3
	topP := 0.9
	seed := 42
	parallel := true
	maxTok := 64000
	effort := "high"
	req := &schemas.BifrostChatRequest{
		Provider: schemas.QwenWork,
		Model:    "qwenwork/qwen3.8-max",
		Input: []schemas.ChatMessage{
			{
				Role:    schemas.ChatMessageRoleDeveloper,
				Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Be concise.")},
			},
			{
				Role:    schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Read file")},
			},
			{
				Role:    schemas.ChatMessageRoleAssistant,
				Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("")},
				ChatAssistantMessage: &schemas.ChatAssistantMessage{
					ToolCalls: []schemas.ChatAssistantMessageToolCall{
						{
							ID:   schemas.Ptr("call_1"),
							Type: schemas.Ptr("function"),
							Function: schemas.ChatAssistantMessageToolCallFunction{
								Name:      schemas.Ptr("read_file"),
								Arguments: `{"path":"a.txt"}`,
							},
						},
					},
				},
			},
			{
				Role:            schemas.ChatMessageRoleTool,
				Content:         &schemas.ChatMessageContent{ContentStr: schemas.Ptr("contents")},
				ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: schemas.Ptr("call_1")},
			},
		},
		Params: &schemas.ChatParameters{
			MaxCompletionTokens: &maxTok,
			Temperature:         &temp,
			TopP:                &topP,
			Seed:                &seed,
			ParallelToolCalls:   &parallel,
			Stop:                []string{"DONE"},
			Reasoning:           &schemas.ChatReasoning{Effort: &effort},
			Tools: []schemas.ChatTool{
				{
					Type: schemas.ChatToolTypeFunction,
					Function: &schemas.ChatToolFunction{
						Name:        "read_file",
						Description: schemas.Ptr("read"),
					},
				},
			},
			ToolChoice: &schemas.ChatToolChoice{ChatToolChoiceStr: schemas.Ptr("auto")},
		},
	}

	raw, modelKey, err := buildQwenWorkEnvelope(req)
	require.NoError(t, err)
	require.Equal(t, "qwen3.8-max", modelKey)

	var env map[string]any
	require.NoError(t, json.Unmarshal([]byte(raw), &env))
	require.Equal(t, "qoder_work", env["session_type"])
	require.Equal(t, "agent_common", env["agent_id"])
	require.Equal(t, "common", env["task_id"])
	require.Equal(t, float64(32000), env["max_tokens"])
	require.Equal(t, true, env["stream"])
	require.Equal(t, "high", env["reasoning_effort"])

	mc, ok := env["model_config"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, true, mc["is_reasoning"])

	msgs, ok := env["messages"].([]any)
	require.True(t, ok)
	require.Len(t, msgs, 4)
	require.Equal(t, "system", msgs[0].(map[string]any)["role"])
	require.Equal(t, "call_1", msgs[3].(map[string]any)["tool_call_id"])

	// max_tokens <= 0 defaults to 8192; reasoning "none" disables is_reasoning; orphan tool_call_id errors.
	zeroTok := 0
	noneEffort := "none"
	req2 := &schemas.BifrostChatRequest{
		Model: "flash",
		Input: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}},
		},
		Params: &schemas.ChatParameters{
			MaxCompletionTokens: &zeroTok,
			Reasoning:           &schemas.ChatReasoning{Effort: &noneEffort},
		},
	}
	raw2, mk2, err := buildQwenWorkEnvelope(req2)
	require.NoError(t, err)
	require.Equal(t, "flash", mk2)
	var env2 map[string]any
	require.NoError(t, json.Unmarshal([]byte(raw2), &env2))
	require.Equal(t, float64(8192), env2["max_tokens"])
	_, hasIsReasoning := env2["model_config"].(map[string]any)["is_reasoning"]
	require.False(t, hasIsReasoning)

	badReq := &schemas.BifrostChatRequest{
		Model: "flash",
		Input: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleTool, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("x")}, ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: schemas.Ptr("missing_call")}},
		},
	}
	_, _, err = buildQwenWorkEnvelope(badReq)
	require.ErrorContains(t, err, "tool_call_id")
}

func TestQwenWorkUnwrapNestedSSEAndTruncationGuard(t *testing.T) {
	// 6-level nested body (mix of JSON objects and JSON-encoded strings) unwraps cleanly.
	leaf := `{"id":"c1","model":"flash","choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":null}]}`
	wrapped := leaf
	for lvl := 1; lvl <= 6; lvl++ {
		if lvl%2 == 1 {
			b, _ := json.Marshal(wrapped)
			wrapped = fmt.Sprintf(`{"body":%s}`, string(b))
		} else {
			wrapped = fmt.Sprintf(`{"body":%s}`, wrapped)
		}
	}
	out, isDone, err := unwrapQwenWorkPayload([]byte(wrapped))
	require.NoError(t, err)
	require.False(t, isDone)
	require.JSONEq(t, leaf, string(out))

	// Exceeding 6 layers fails cleanly.
	b, _ := json.Marshal(wrapped)
	tooDeep := fmt.Sprintf(`{"body":%s}`, string(b))
	_, _, err = unwrapQwenWorkPayload([]byte(tooDeep))
	require.ErrorContains(t, err, "nesting")

	// [DONE] inside nested body is detected as terminal marker.
	doneNested := `{"body":"[DONE]"}`
	_, isDone, err = unwrapQwenWorkPayload([]byte(doneNested))
	require.NoError(t, err)
	require.True(t, isDone)
}

func TestQwenWorkStreamingPostDoneAndTruncationProtection(t *testing.T) {
	t.Run("stops_at_DONE_and_ignores_post_done_frames", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/api/v1/adapter/user/") {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			require.Equal(t, qwenWorkExpectedInferPath, r.URL.Path)
			require.Equal(t, "SYNTHETIC_ENCODED_BODY", readBodyStr(t, r))
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"body\":{\"id\":\"q1\",\"model\":\"flash\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"reasoning_content\":\"think \",\"content\":\"hel\"},\"finish_reason\":null}]}}\n\n")
			fmt.Fprint(w, "data: {\"body\":\"{\\\"id\\\":\\\"q1\\\",\\\"model\\\":\\\"flash\\\",\\\"choices\\\":[{\\\"index\\\":0,\\\"delta\\\":{\\\"content\\\":\\\"lo\\\"},\\\"finish_reason\\\":\\\"stop\\\"}],\\\"usage\\\":{\\\"prompt_tokens\\\":5,\\\"completion_tokens\\\":3,\\\"total_tokens\\\":8}}\"}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			// Trailing telemetry/garbage after [DONE] must never pollute response.
			fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"CORRUPTED_TRAILING\"}}]}\n\n")
		}))
		defer srv.Close()

		p, _ := setupTestQwenProvider(t, srv.URL, nil)
		res, bErr := p.ChatCompletion(testContext(t), schemas.Key{}, &schemas.BifrostChatRequest{
			Provider: schemas.QwenWork,
			Model:    "flash",
			Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}}},
		})
		require.Nil(t, bErr, "err=%+v", bErr)
		require.Len(t, res.Choices, 1)
		require.NotNil(t, res.Choices[0].Message.Content.ContentStr)
		require.Equal(t, "hello", *res.Choices[0].Message.Content.ContentStr)
		require.NotNil(t, res.Choices[0].Message.ChatAssistantMessage)
		require.NotNil(t, res.Choices[0].Message.ChatAssistantMessage.Reasoning)
		require.Equal(t, "think ", *res.Choices[0].Message.ChatAssistantMessage.Reasoning)
	})

	t.Run("DONE_before_finish_reason_reports_truncation_error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"id\":\"q2\",\"model\":\"flash\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"partial\"},\"finish_reason\":null}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		}))
		defer srv.Close()

		p, _ := setupTestQwenProvider(t, srv.URL, nil)
		_, bErr := p.ChatCompletion(testContext(t), schemas.Key{}, &schemas.BifrostChatRequest{
			Provider: schemas.QwenWork,
			Model:    "flash",
			Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}}},
		})
		require.NotNil(t, bErr)
		require.Contains(t, bErr.Error.Message, "finish_reason")
	})

	t.Run("429_cools_only_one_model_and_401_retries_once_with_refresh", func(t *testing.T) {
		var inferCalls atomic.Int32
		var refreshCalls atomic.Int32
		refreshedTok := makeTestJWT(map[string]any{"sub": "u-infer-1", "exp": time.Now().Add(2 * time.Hour).Unix()})

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v1/deviceToken/refresh":
				refreshCalls.Add(1)
				fmt.Fprintf(w, `{"access_token":%q,"refresh_token":"ory_rt_infer_2","expires_in":7200}`, refreshedTok)
			case qwenWorkExpectedInferPath:
				n := inferCalls.Add(1)
				modelHdr := r.Header.Get("X-Model-Key")
				if modelHdr == "qwork-ultimate" {
					w.Header().Set("Retry-After", "5")
					w.WriteHeader(http.StatusTooManyRequests)
					fmt.Fprint(w, `{"message":"rate limited on ultimate"}`)
					return
				}
				if n == 1 {
					w.WriteHeader(http.StatusUnauthorized)
					fmt.Fprint(w, `{"message":"token expired"}`)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"id\":\"q3\",\"model\":\"flash\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"recovered\"},\"finish_reason\":\"stop\"}]}\n\n")
				fmt.Fprint(w, "data: [DONE]\n\n")
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		p, _ := setupTestQwenProvider(t, srv.URL, nil)

		// 401 on flash triggers singleflight refresh and succeeds on 1x retry.
		res, bErr := p.ChatCompletion(testContext(t), schemas.Key{}, &schemas.BifrostChatRequest{
			Provider: schemas.QwenWork,
			Model:    "flash",
			Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}}},
		})
		require.Nil(t, bErr, "err=%+v", bErr)
		require.Equal(t, "recovered", *res.Choices[0].Message.Content.ContentStr)
		require.Equal(t, int32(1), refreshCalls.Load())

		// 429 on qwork-ultimate cools only qwork-ultimate; flash continues working and account stays connected.
		_, coolErr := p.ChatCompletion(testContext(t), schemas.Key{}, &schemas.BifrostChatRequest{
			Provider: schemas.QwenWork,
			Model:    "qwork-ultimate",
			Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}}},
		})
		require.NotNil(t, coolErr)
		require.NotNil(t, coolErr.StatusCode)
		require.Equal(t, 429, *coolErr.StatusCode)

		// Second call to qwork-ultimate is rejected locally by cooldown without hitting upstream.
		before := inferCalls.Load()
		_, coolErr2 := p.ChatCompletion(testContext(t), schemas.Key{}, &schemas.BifrostChatRequest{
			Provider: schemas.QwenWork,
			Model:    "qwork-ultimate",
			Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}}},
		})
		require.NotNil(t, coolErr2)
		require.Equal(t, 429, *coolErr2.StatusCode)
		require.Equal(t, before, inferCalls.Load())

		// flash still works!
		res2, bErr2 := p.ChatCompletion(testContext(t), schemas.Key{}, &schemas.BifrostChatRequest{
			Provider: schemas.QwenWork,
			Model:    "flash",
			Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}}},
		})
		require.Nil(t, bErr2)
		require.Equal(t, "recovered", *res2.Choices[0].Message.Content.ContentStr)
		require.True(t, p.Account().Status().Connected)
	})
}

func TestQwenWorkInferenceFailsClosedOnMissingWasm(t *testing.T) {
	var inferHit atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/v1/adapter/user/") {
			fmt.Fprint(w, `{"uid":"u-miss-1"}`)
			return
		}
		inferHit.Store(true)
		t.Fatalf("unexpected upstream request when WASM is missing: %s", r.URL.Path)
	}))
	defer srv.Close()

	dir := t.TempDir()
	p, err := NewProvider(schemas.QwenWork, &schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{BaseURL: srv.URL, AllowPrivateNetwork: true},
		LocalAccountConfig: &schemas.LocalAccountConfig{
			DataDir:  dir,
			WasmPath: filepath.Join(dir, "does-not-exist.wasm"),
		},
	}, testLogger{})
	require.NoError(t, err)
	defer p.Close()

	st := p.Account().Status()
	require.NotNil(t, st.Wasm)
	require.Equal(t, QwenWorkWasmMissing, st.Wasm.Status)

	tok := makeTestJWT(map[string]any{"sub": "u-miss-1", "exp": time.Now().Add(time.Hour).Unix()})
	_, err = p.Account().ImportQwenWorkToken(context.Background(), QwenWorkImportRequest{AccessToken: tok, UID: "u-miss-1"})
	require.NoError(t, err)

	_, bErr := p.ChatCompletion(testContext(t), schemas.Key{}, &schemas.BifrostChatRequest{
		Provider: schemas.QwenWork,
		Model:    "flash",
		Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}}},
	})
	require.NotNil(t, bErr)
	require.NotNil(t, bErr.StatusCode)
	require.Equal(t, http.StatusServiceUnavailable, *bErr.StatusCode)
	require.Contains(t, strings.ToLower(bErr.Error.Message), "wasm")
	require.False(t, inferHit.Load())
}

func TestQwenWorkSSEFrameExceeding8MiBAndProviderClose(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		oversized := strings.Repeat("a", maxQwenWorkSSEEventBytes+64)
		fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":%q}}]}\n\n", oversized)
	}))
	defer srv.Close()

	p, _ := setupTestQwenProvider(t, srv.URL, nil)
	_, bErr := p.ChatCompletion(testContext(t), schemas.Key{}, &schemas.BifrostChatRequest{
		Provider: schemas.QwenWork,
		Model:    "flash",
		Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}}},
	})
	require.NotNil(t, bErr)
	require.Contains(t, bErr.Error.Message, "limit")

	// Closing provider deterministically closes the wazero instance pool.
	p.Close()
	_, err := p.Account().qwenSigner.PrepareInfer(context.Background(), syntheticQwenSignInput(1))
	require.ErrorContains(t, err, "not initialized")
}

func readBodyStr(t *testing.T, r *http.Request) string {
	t.Helper()
	var buf strings.Builder
	tmp := make([]byte, 1024)
	for {
		n, err := r.Body.Read(tmp)
		if n > 0 {
			buf.Write(tmp[:n])
		}
		if err != nil {
			break
		}
	}
	return buf.String()
}
