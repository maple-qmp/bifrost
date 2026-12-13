package localaccount

import (
	"context"
	"encoding/json"
	"errors"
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
	require.NotEmpty(t, env["request_id"])
	require.Equal(t, env["request_id"], env["request_set_id"])
	require.Equal(t, env["request_id"], env["chat_record_id"])
	require.NotEmpty(t, env["session_id"])
	require.Equal(t, "qoder_work", env["session_type"])
	require.Equal(t, "agent_common", env["agent_id"])
	require.Equal(t, "common", env["task_id"])
	require.Equal(t, "FREE_INPUT", env["chat_task"])
	require.Equal(t, true, env["is_reply"])
	require.Equal(t, false, env["is_retry"])
	require.Equal(t, float64(1), env["source"])
	require.Equal(t, "3", env["version"])
	require.Equal(t, true, env["stream"])
	require.Equal(t, "Be concise.", env["system"])

	params, ok := env["parameters"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, float64(32000), params["max_tokens"])
	require.Equal(t, "high", params["reasoning_effort"])
	require.Equal(t, true, params["enable_thinking"])
	require.Equal(t, "auto", params["tool_choice"])

	tools, ok := env["tools"].([]any)
	require.True(t, ok)
	require.Len(t, tools, 1)

	mc, ok := env["model_config"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "qwen3.8-max", mc["key"])
	require.Equal(t, "openai", mc["format"])
	require.Equal(t, "system", mc["source"])
	require.Equal(t, true, mc["is_reasoning"])
	require.Equal(t, float64(200000), mc["max_input_tokens"])

	chatCtx, ok := env["chat_context"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "Read file", chatCtx["text"])

	msgs, ok := env["messages"].([]any)
	require.True(t, ok)
	require.Len(t, msgs, 4)
	require.Equal(t, "system", msgs[0].(map[string]any)["role"])
	require.Equal(t, "call_1", msgs[3].(map[string]any)["tool_call_id"])

	// max_tokens <= 0 defaults to 8192; reasoning "none" disables is_reasoning; tools is empty slice; orphan tool_call_id errors.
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
	params2, ok := env2["parameters"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, float64(8192), params2["max_tokens"])
	require.Equal(t, "none", params2["reasoning_effort"])
	require.Equal(t, false, params2["enable_thinking"])
	mc2, ok := env2["model_config"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, false, mc2["is_reasoning"])
	require.Equal(t, "flash", mc2["key"])
	tools2, ok := env2["tools"].([]any)
	require.True(t, ok)
	require.Empty(t, tools2)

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
			require.NotEmpty(t, r.Header.Get("X-Request-Id"))
			require.NotEmpty(t, r.Header.Get("X-Session-ID"))
			require.Equal(t, "text/event-stream", r.Header.Get("Accept"))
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

func TestQwenWorkSSEWrapperErrorsControlMarkersAndFallback(t *testing.T) {
	t.Run("statusCodeValue_non_200_surfaces_redacted_error_with_status", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, `data: {"statusCode":400,"statusCodeValue":400,"body":"{\"code\":\"INVALID_PARAM\",\"message\":\"invalid model_config Bearer secret123\"}"}`+"\n\n")
		}))
		defer srv.Close()

		p, _ := setupTestQwenProvider(t, srv.URL, nil)
		_, bErr := p.ChatCompletion(testContext(t), schemas.Key{}, &schemas.BifrostChatRequest{
			Provider: schemas.QwenWork,
			Model:    "flash",
			Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}}},
		})
		require.NotNil(t, bErr)
		require.NotNil(t, bErr.StatusCode)
		require.Equal(t, http.StatusBadRequest, *bErr.StatusCode)
		require.Contains(t, bErr.Error.Message, "invalid model_config")
		require.NotContains(t, bErr.Error.Message, "secret123")
		require.NotContains(t, bErr.Error.Message, "finish_reason")
	})

	t.Run("statusCodeValue_plaintext_login_expired_maps_401_and_redacts_json_secrets", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, `data: {"statusCode":400,"statusCodeValue":400,"body":"login expired {\"token\":\"secret-tok\",\"device_token\":\"dev-tok\"}"}`+"\n\n")
		}))
		defer srv.Close()

		p, _ := setupTestQwenProvider(t, srv.URL, nil)
		_, bErr := p.ChatCompletion(testContext(t), schemas.Key{}, &schemas.BifrostChatRequest{
			Provider: schemas.QwenWork,
			Model:    "flash",
			Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}}},
		})
		require.NotNil(t, bErr)
		require.NotNil(t, bErr.StatusCode)
		require.Equal(t, http.StatusUnauthorized, *bErr.StatusCode)
		require.Contains(t, bErr.Error.Message, "login expired")
		require.NotContains(t, bErr.Error.Message, "secret-tok")
		require.NotContains(t, bErr.Error.Message, "dev-tok")
	})

	t.Run("statusCodeValue_429_triggers_model_cooldown", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, `data: {"statusCode":429,"statusCodeValue":429,"body":"{\"code\":\"429\",\"message\":\"too many requests\"}"}`+"\n\n")
		}))
		defer srv.Close()

		p, _ := setupTestQwenProvider(t, srv.URL, nil)
		_, bErr := p.ChatCompletion(testContext(t), schemas.Key{}, &schemas.BifrostChatRequest{
			Provider: schemas.QwenWork,
			Model:    "flash",
			Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}}},
		})
		require.NotNil(t, bErr)
		require.NotNil(t, bErr.StatusCode)
		require.Equal(t, http.StatusTooManyRequests, *bErr.StatusCode)

		before := calls.Load()
		_, bErr2 := p.ChatCompletion(testContext(t), schemas.Key{}, &schemas.BifrostChatRequest{
			Provider: schemas.QwenWork,
			Model:    "flash",
			Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}}},
		})
		require.NotNil(t, bErr2)
		require.NotNil(t, bErr2.StatusCode)
		require.Equal(t, http.StatusTooManyRequests, *bErr2.StatusCode)
		require.Equal(t, before, calls.Load())
	})

	t.Run("event_error_surfaced_with_redaction", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "event: error\ndata: {\"message\":\"stream boom Bearer secret456\"}\n\n")
		}))
		defer srv.Close()

		p, _ := setupTestQwenProvider(t, srv.URL, nil)
		_, bErr := p.ChatCompletion(testContext(t), schemas.Key{}, &schemas.BifrostChatRequest{
			Provider: schemas.QwenWork,
			Model:    "flash",
			Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}}},
		})
		require.NotNil(t, bErr)
		require.Contains(t, bErr.Error.Message, "stream boom")
		require.NotContains(t, bErr.Error.Message, "secret456")
	})

	t.Run("control_markers_literal_null_finish_reason_finish_event_multiline_data_and_message_fallback", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: [NOT_EXCEED_QUOTA]\n\n")
			fmt.Fprint(w, "data: [EXCEED_QUOTA]warn\n\n")
			fmt.Fprint(w, "data: [NOTIFICATIONS]#{\"notifications\":[{\"id\":1}]}\n\n")
			fmt.Fprint(w, "data: {\"statusCodeValue\":200,\"body\":\"[NOTIFICATIONS]#{\\\"notifications\\\":[]}\"}\n\n")
			fmt.Fprint(w, "data: {\"id\":\"m1\",\"model\":\"flash\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hel\"},\"finish_reason\":\"null\"}]}\n\n")
			fmt.Fprint(w, "data: {\"statusCodeValue\":200,\ndata: \"body\":{\"id\":\"m1\",\"model\":\"flash\",\"choices\":[{\"index\":0,\"message\":{\"role\":\"assistant\",\"content\":\"lo\"},\"finish_reason\":\"stop\"}]}}\n\n")
			fmt.Fprint(w, "event: finish\ndata: {\"statusCode\":500,\"statusCodeValue\":500,\"body\":\"\"}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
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
	})

	t.Run("model_context_window_exceeded_returns_413", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"id\":\"m2\",\"model\":\"flash\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"partial\"},\"finish_reason\":\"model_context_window_exceeded\"}]}\n\n")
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
		require.NotNil(t, bErr.StatusCode)
		require.Equal(t, http.StatusRequestEntityTooLarge, *bErr.StatusCode)
	})

	t.Run("eventless_text_event_stream_json_error_surfaced", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, `{"code":"INVALID_REQUEST","status":400,"message":"missing session_id Bearer secret789"}`+"\n")
		}))
		defer srv.Close()

		p, _ := setupTestQwenProvider(t, srv.URL, nil)
		_, bErr := p.ChatCompletion(testContext(t), schemas.Key{}, &schemas.BifrostChatRequest{
			Provider: schemas.QwenWork,
			Model:    "flash",
			Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}}},
		})
		require.NotNil(t, bErr)
		require.NotNil(t, bErr.StatusCode)
		require.Equal(t, http.StatusBadRequest, *bErr.StatusCode)
		require.Contains(t, bErr.Error.Message, "missing session_id")
		require.NotContains(t, bErr.Error.Message, "secret789")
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

func TestQwenWorkRealWasmEnvelopeSmoke(t *testing.T) {
	if os.Getenv("QWENWORK_REAL_WASM_SMOKE") != "1" {
		t.Skip("set QWENWORK_REAL_WASM_SMOKE=1 to run against local QwenWorkCN WASM")
	}

	meta, err := DiscoverQwenWorkWasm("", "", "")
	if errors.Is(err, os.ErrNotExist) {
		t.Skipf("local QwenWorkCN WASM not present: %v", err)
	}
	require.NoError(t, err)

	env, err := buildQwenWorkEnvelopeDetail(&schemas.BifrostChatRequest{
		Provider: schemas.QwenWork,
		Model:    "qwenwork/flash",
		Input: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("ping")}},
		},
	})
	require.NoError(t, err)

	ctx := context.Background()
	signer, err := NewQwenWorkSigner(ctx, QwenWorkSignerConfig{
		WasmPath: meta.Path,
		PoolSize: 1,
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, signer.Close(ctx)) }()

	in := syntheticQwenSignInput(1)
	in.ModelKey = env.ModelKey
	in.Body = env.Body
	res, err := signer.PrepareInfer(ctx, in)
	require.NoError(t, err)
	require.Equal(t, "https://gateway.qwenwork.cn"+qwenWorkExpectedInferPath+"?FetchKeys=llm_model_result&AgentId=agent_common&Encode=1", res.URL)
	require.NotEmpty(t, res.Headers)
	require.NotEmpty(t, res.Body)
}
