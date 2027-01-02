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
	"sync"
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

type capturingQwenLogger struct {
	testLogger
	mu    sync.Mutex
	warns []string
}

func (l *capturingQwenLogger) Warn(format string, args ...any) {
	l.mu.Lock()
	l.warns = append(l.warns, fmt.Sprintf(format, args...))
	l.mu.Unlock()
}

func (l *capturingQwenLogger) snapshotWarns() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.warns...)
}

func TestQwenWorkListModelsDynamicSuccess(t *testing.T) {
	var seenMethod, seenPath, seenAuth, seenAccept string
	var seenVersion, seenPlatform, seenArch, seenChannel, seenAppMode string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/adapter/user/account-context":
			fmt.Fprint(w, `{"uid":"u-infer-1"}`)
		case "/api/v1/adapter/user/balance":
			fmt.Fprint(w, `{"available":100,"total":100}`)
		case "/api/v1/adapter/user/wallets":
			fmt.Fprint(w, `[]`)
		case qwenWorkChatModesPath:
			seenMethod = r.Method
			seenPath = r.URL.Path
			seenAuth = r.Header.Get("Authorization")
			seenAccept = r.Header.Get("Accept")
			seenVersion = r.Header.Get("X-QwenWork-Version")
			seenPlatform = r.Header.Get("X-QwenWork-Platform")
			seenArch = r.Header.Get("X-QwenWork-Arch")
			seenChannel = r.Header.Get("X-QwenWork-Channel")
			seenAppMode = r.Header.Get("X-QwenWork-App-Mode")
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{
				"schema_version": 2,
				"catalog": [
					{
						"key": "qwen3.8-max",
						"enable": true,
						"i18n": {
							"display_name": {"zh": "千问 3.8 Max", "en": "Qwen 3.8 Max"},
							"description": {"zh": "旗舰推理模型", "en": "Flagship model"}
						},
						"max_input_tokens": 256000,
						"max_output_tokens": 32000,
						"context_config": {
							"128k": {"is_default": false, "token_count": 131072},
							"256k": {"is_default": true, "token_count": 262144}
						},
						"source": "system"
					},
					{
						"key": "deepseek-v4-pro",
						"enabled": true,
						"display_name": "DeepSeek V4 Pro",
						"description": "DeepSeek reasoning model",
						"default_context_window": 131072,
						"max_input_tokens": 131072,
						"max_output_tokens": 16384,
						"model_provider": "deepseek",
						"source": "system"
					},
					{
						"key": "disabled-model",
						"enable": false,
						"display_name": "Should Be Skipped"
					},
					{
						"key": "qwen3.8-max",
						"enable": true,
						"display_name": "Duplicate Should Be Ignored"
					}
				],
				"subtask_routing": {}
			}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	p, tok := setupTestQwenProvider(t, srv.URL, nil)
	res, bErr := p.ListModels(testContext(t), nil, nil)
	require.Nil(t, bErr)
	require.NotNil(t, res)

	require.Equal(t, http.MethodGet, seenMethod)
	require.Equal(t, qwenWorkChatModesPath, seenPath)
	require.Equal(t, "Bearer "+tok, seenAuth)
	require.Equal(t, "application/json", seenAccept)
	require.NotEmpty(t, seenVersion)
	require.NotEmpty(t, seenPlatform)
	require.NotEmpty(t, seenArch)
	require.Equal(t, "stable", seenChannel)
	require.Equal(t, "standard", seenAppMode)

	require.Len(t, res.Data, 2)

	m0 := res.Data[0]
	require.Equal(t, "qwenwork/qwen3.8-max", m0.ID)
	require.NotNil(t, m0.Name)
	require.Equal(t, "千问 3.8 Max", *m0.Name)
	require.NotNil(t, m0.Description)
	require.Equal(t, "旗舰推理模型", *m0.Description)
	require.NotNil(t, m0.ContextLength)
	require.Equal(t, 262144, *m0.ContextLength)
	require.NotNil(t, m0.MaxInputTokens)
	require.Equal(t, 256000, *m0.MaxInputTokens)
	require.NotNil(t, m0.MaxOutputTokens)
	require.Equal(t, 32000, *m0.MaxOutputTokens)
	require.NotNil(t, m0.OwnedBy)
	require.Equal(t, "qwenwork", *m0.OwnedBy)

	m1 := res.Data[1]
	require.Equal(t, "qwenwork/deepseek-v4-pro", m1.ID)
	require.NotNil(t, m1.Name)
	require.Equal(t, "DeepSeek V4 Pro", *m1.Name)
	require.NotNil(t, m1.Description)
	require.Equal(t, "DeepSeek reasoning model", *m1.Description)
	require.NotNil(t, m1.ContextLength)
	require.Equal(t, 131072, *m1.ContextLength)
	require.NotNil(t, m1.MaxInputTokens)
	require.Equal(t, 131072, *m1.MaxInputTokens)
	require.NotNil(t, m1.MaxOutputTokens)
	require.Equal(t, 16384, *m1.MaxOutputTokens)
	require.NotNil(t, m1.OwnedBy)
	require.Equal(t, "deepseek", *m1.OwnedBy)
}

func TestQwenWorkListModelsWrappedAndSceneShapes(t *testing.T) {
	t.Run("nested_data_catalog", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/api/v1/adapter/user/") {
				fmt.Fprint(w, `{"uid":"u-infer-1"}`)
				return
			}
			if r.URL.Path == qwenWorkChatModesPath {
				fmt.Fprint(w, `{"code":"ok","data":{"schema_version":2,"catalog":[{"key":"qwork-auto","i18n":{"display_name":{"en":"Auto"}}}]}}`)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		defer srv.Close()

		p, _ := setupTestQwenProvider(t, srv.URL, nil)
		res, bErr := p.ListModels(testContext(t), nil, nil)
		require.Nil(t, bErr)
		require.Len(t, res.Data, 1)
		require.Equal(t, "qwenwork/qwork-auto", res.Data[0].ID)
		require.NotNil(t, res.Data[0].Name)
		require.Equal(t, "Auto", *res.Data[0].Name)
	})

	t.Run("legacy_scenes_qwork_and_byok_enterprise", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/api/v1/adapter/user/") {
				fmt.Fprint(w, `{"uid":"u-infer-1"}`)
				return
			}
			if r.URL.Path == qwenWorkChatModesPath {
				fmt.Fprint(w, `{"scenes":{"qwork":[{"key":"flash","is_enabled":true},{"key":"hidden","isEnabled":false}],"byok_enterprise":[{"key":"ent-custom","provider":"enterprise","context_config":{"options":[{"is_default":true,"token_count":65536}]}}]}}`)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		defer srv.Close()

		p, _ := setupTestQwenProvider(t, srv.URL, nil)
		res, bErr := p.ListModels(testContext(t), nil, nil)
		require.Nil(t, bErr)
		require.Len(t, res.Data, 2)
		require.Equal(t, "qwenwork/flash", res.Data[0].ID)
		require.Equal(t, "qwenwork/ent-custom", res.Data[1].ID)
		require.NotNil(t, res.Data[1].ContextLength)
		require.Equal(t, 65536, *res.Data[1].ContextLength)
		require.NotNil(t, res.Data[1].OwnedBy)
		require.Equal(t, "enterprise", *res.Data[1].OwnedBy)
	})
}

func TestQwenWorkListModels401RefreshRetry(t *testing.T) {
	initialTok := makeTestJWT(map[string]any{"sub": "u-refresh-1", "exp": time.Now().Add(time.Hour).Unix()})
	refreshedTok := makeTestJWT(map[string]any{"sub": "u-refresh-1", "exp": time.Now().Add(2 * time.Hour).Unix()})

	var chatModesCalls atomic.Int32
	var refreshCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/adapter/user/account-context":
			fmt.Fprint(w, `{"uid":"u-refresh-1"}`)
		case "/api/v1/adapter/user/balance":
			fmt.Fprint(w, `{"available":100,"total":100}`)
		case "/api/v1/adapter/user/wallets":
			fmt.Fprint(w, `[]`)
		case "/api/v1/deviceToken/refresh":
			refreshCalls.Add(1)
			fmt.Fprintf(w, `{"access_token":%q,"refresh_token":"ory_rt_new_1","expires_in":7200}`, refreshedTok)
		case qwenWorkChatModesPath:
			n := chatModesCalls.Add(1)
			if n == 1 {
				require.Equal(t, "Bearer "+initialTok, r.Header.Get("Authorization"))
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			require.Equal(t, "Bearer "+refreshedTok, r.Header.Get("Authorization"))
			fmt.Fprint(w, `{"schema_version":2,"catalog":[{"key":"deepseek-v4-flash","enable":true}]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	wasmPath := filepath.Join(dir, "qoder_auth_wasm_bg.wasm")
	require.NoError(t, os.WriteFile(wasmPath, buildSyntheticQwenWorkWasm(syntheticWasmOpts{}), 0o600))
	p, err := NewProvider(schemas.QwenWork, &schemas.ProviderConfig{
		NetworkConfig:      schemas.NetworkConfig{BaseURL: srv.URL, AllowPrivateNetwork: true},
		LocalAccountConfig: &schemas.LocalAccountConfig{DataDir: filepath.Join(dir, "data"), WasmPath: wasmPath, WasmPoolSize: 1},
	}, testLogger{})
	require.NoError(t, err)
	defer p.Close()

	_, err = p.Account().ImportQwenWorkToken(context.Background(), QwenWorkImportRequest{
		AccessToken:  initialTok,
		RefreshToken: "ory_rt_old_1",
		UID:          "u-refresh-1",
	})
	require.NoError(t, err)

	res, bErr := p.ListModels(testContext(t), nil, nil)
	require.Nil(t, bErr)
	require.EqualValues(t, 1, refreshCalls.Load())
	require.EqualValues(t, 2, chatModesCalls.Load())
	require.Len(t, res.Data, 1)
	require.Equal(t, "qwenwork/deepseek-v4-flash", res.Data[0].ID)
}

func TestQwenWorkListModelsFallbackOnUpstreamErrors(t *testing.T) {
	expectedPreset := make([]string, len(qwenWorkPresetModels))
	for i, m := range qwenWorkPresetModels {
		expectedPreset[i] = string(schemas.QwenWork) + "/" + m
	}

	assertPresetFallback := func(t *testing.T, res *schemas.BifrostListModelsResponse, bErr *schemas.BifrostError) {
		t.Helper()
		require.Nil(t, bErr)
		require.NotNil(t, res)
		got := make([]string, len(res.Data))
		for i, m := range res.Data {
			got[i] = m.ID
		}
		require.Equal(t, expectedPreset, got)
	}

	cases := []struct {
		name      string
		closeSrv  bool
		writeResp func(w http.ResponseWriter)
	}{
		{
			name: "http_404",
			writeResp: func(w http.ResponseWriter) {
				w.WriteHeader(http.StatusNotFound)
				fmt.Fprint(w, `{"error":"not found"}`)
			},
		},
		{
			name: "http_500_with_secret_body_redacted",
			writeResp: func(w http.ResponseWriter) {
				w.WriteHeader(http.StatusInternalServerError)
				fmt.Fprint(w, `{"message":"boom Bearer secret-token-123"}`)
			},
		},
		{
			name: "invalid_json",
			writeResp: func(w http.ResponseWriter) {
				fmt.Fprint(w, `{not valid json`)
			},
		},
		{
			name: "empty_or_all_disabled_catalog",
			writeResp: func(w http.ResponseWriter) {
				fmt.Fprint(w, `{"schema_version":2,"catalog":[{"key":"x","enable":false}]}`)
			},
		},
		{
			name: "oversized_response",
			writeResp: func(w http.ResponseWriter) {
				fmt.Fprint(w, `{"schema_version":2,"catalog":[{"key":"big","description":"`+strings.Repeat("a", maxAuthBytes+32)+`"}]}`)
			},
		},
		{
			name:     "connection_error",
			closeSrv: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasPrefix(r.URL.Path, "/api/v1/adapter/user/") {
					fmt.Fprint(w, `{"uid":"u-err-1"}`)
					return
				}
				if r.URL.Path == qwenWorkChatModesPath && tc.writeResp != nil {
					tc.writeResp(w)
					return
				}
				w.WriteHeader(http.StatusNotFound)
			}))
			defer srv.Close()

			capLog := &capturingQwenLogger{}
			dir := t.TempDir()
			wasmPath := filepath.Join(dir, "qoder_auth_wasm_bg.wasm")
			require.NoError(t, os.WriteFile(wasmPath, buildSyntheticQwenWorkWasm(syntheticWasmOpts{}), 0o600))
			p, err := NewProvider(schemas.QwenWork, &schemas.ProviderConfig{
				NetworkConfig:      schemas.NetworkConfig{BaseURL: srv.URL, AllowPrivateNetwork: true},
				LocalAccountConfig: &schemas.LocalAccountConfig{DataDir: filepath.Join(dir, "data"), WasmPath: wasmPath, WasmPoolSize: 1},
			}, capLog)
			require.NoError(t, err)
			defer p.Close()

			tok := makeTestJWT(map[string]any{"sub": "u-err-1", "exp": time.Now().Add(time.Hour).Unix()})
			_, err = p.Account().ImportQwenWorkToken(context.Background(), QwenWorkImportRequest{AccessToken: tok, UID: "u-err-1"})
			require.NoError(t, err)

			if tc.closeSrv {
				srv.Close()
			}

			res, bErr := p.ListModels(testContext(t), nil, nil)
			assertPresetFallback(t, res, bErr)

			warns := capLog.snapshotWarns()
			require.NotEmpty(t, warns)
			for _, w := range warns {
				require.NotContains(t, w, "secret-token-123")
				require.NotContains(t, w, tok)
			}
		})
	}
}

func TestQwenWorkListModelsCacheIdentityAndConcurrency(t *testing.T) {
	var calls atomic.Int32
	var activeCatalog atomic.Value
	activeCatalog.Store(`{"schema_version":2,"catalog":[{"key":"deepseek-v4-pro","display_name":"DeepSeek V4 Pro"}]}`)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/adapter/user/account-context":
			fmt.Fprint(w, `{}`)
		case "/api/v1/adapter/user/balance":
			fmt.Fprint(w, `{"available":100,"total":100}`)
		case "/api/v1/adapter/user/wallets":
			fmt.Fprint(w, `[]`)
		case qwenWorkChatModesPath:
			calls.Add(1)
			payload := activeCatalog.Load().(string)
			if payload == "ERR_500" {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			fmt.Fprint(w, payload)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	p, _ := setupTestQwenProvider(t, srv.URL, nil)

	// 1. Concurrent calls coalesce under modelMu and cache hit prevents extra upstream calls.
	const workers = 16
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			res, bErr := p.ListModels(testContext(t), nil, nil)
			require.Nil(t, bErr)
			require.Len(t, res.Data, 1)
			require.Equal(t, "qwenwork/deepseek-v4-pro", res.Data[0].ID)
			// Mutate returned copy to verify deep clone isolation.
			res.Data[0].ID = "mutated"
			if res.Data[0].Name != nil {
				*res.Data[0].Name = "mutated-name"
			}
		}()
	}
	wg.Wait()
	require.EqualValues(t, 1, calls.Load())

	// Subsequent read still sees unmutated cached data without hitting upstream.
	cached, bErr := p.ListModels(testContext(t), nil, nil)
	require.Nil(t, bErr)
	require.Equal(t, "qwenwork/deepseek-v4-pro", cached.Data[0].ID)
	require.Equal(t, "DeepSeek V4 Pro", *cached.Data[0].Name)
	require.EqualValues(t, 1, calls.Load())

	// 2. InvalidateModels forces a fresh upstream fetch.
	activeCatalog.Store(`{"schema_version":2,"catalog":[{"key":"qwen3.8-max"}]}`)
	p.InvalidateModels()
	refreshed, bErr := p.ListModels(testContext(t), nil, nil)
	require.Nil(t, bErr)
	require.EqualValues(t, 2, calls.Load())
	require.Equal(t, "qwenwork/qwen3.8-max", refreshed.Data[0].ID)

	// 3. Expired cache triggers fresh upstream fetch, and fallback response is also cached for TTL.
	p.modelMu.Lock()
	p.modelExpiry = time.Now().Add(-time.Second)
	p.modelMu.Unlock()
	activeCatalog.Store("ERR_500")
	fallback1, bErr := p.ListModels(testContext(t), nil, nil)
	require.Nil(t, bErr)
	require.Len(t, fallback1.Data, len(qwenWorkPresetModels))
	require.EqualValues(t, 3, calls.Load())

	fallback2, bErr := p.ListModels(testContext(t), nil, nil)
	require.Nil(t, bErr)
	require.Len(t, fallback2.Data, len(qwenWorkPresetModels))
	require.EqualValues(t, 3, calls.Load(), "fallback list should stay cached for TTL")

	// 4. Switching account identity bypasses cache immediately.
	activeCatalog.Store(`{"schema_version":2,"catalog":[{"key":"qwork-lite"}]}`)
	tok2 := makeTestJWT(map[string]any{"sub": "u-infer-2", "exp": time.Now().Add(time.Hour).Unix()})
	_, err := p.Account().ImportQwenWorkToken(context.Background(), QwenWorkImportRequest{
		AccessToken:  tok2,
		RefreshToken: "ory_rt_infer_2",
		UID:          "u-infer-2",
	})
	require.NoError(t, err)
	acct2Models, bErr := p.ListModels(testContext(t), nil, nil)
	require.Nil(t, bErr)
	require.EqualValues(t, 4, calls.Load())
	require.Len(t, acct2Models.Data, 1)
	require.Equal(t, "qwenwork/qwork-lite", acct2Models.Data[0].ID)

	// 5. Disconnected account returns configuration error.
	require.NoError(t, p.Account().Disconnect())
	_, disconnErr := p.ListModels(testContext(t), nil, nil)
	require.NotNil(t, disconnErr)
}

func TestQwenWorkProbeModelsUsesDynamicCatalogWhenEmpty(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/adapter/user/account-context":
			fmt.Fprint(w, `{"uid":"u-probe-dyn"}`)
		case "/api/v1/adapter/user/balance":
			fmt.Fprint(w, `{"available":100,"total":100}`)
		case "/api/v1/adapter/user/wallets":
			fmt.Fprint(w, `[]`)
		case qwenWorkChatModesPath:
			fmt.Fprint(w, `{"schema_version":2,"catalog":[{"key":"deepseek-v4-pro","enable":true}]}`)
		case qwenWorkExpectedInferPath:
			require.Equal(t, "deepseek-v4-pro", r.Header.Get("X-Model-Key"))
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"id\":\"p1\",\"model\":\"deepseek-v4-pro\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"pong\"},\"finish_reason\":\"stop\"}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	p, _ := setupTestQwenProvider(t, srv.URL, nil)
	res, err := p.ProbeQwenWorkModels(context.Background(), nil)
	require.NoError(t, err)
	require.Len(t, res.Results, 1)
	require.Equal(t, "deepseek-v4-pro", res.Results[0].Model)
	require.Equal(t, "available", res.Results[0].Status)
}

func TestQwenWorkListModelsTolerantFieldParsing(t *testing.T) {
	t.Run("auxiliary_type_mismatches_and_server_model_merge", func(t *testing.T) {
		raw := `{
			"schema_version": 2,
			"catalog": [
				{
					"id": 1001,
					"key": "deepseek-v4-pro",
					"enable": true,
					"source": 1,
					"provider": {"name": "deepseek"},
					"i18n": {
						"display_name": {"meta": 123, "nested": {"a": 1}, "bad": true, "zh": "深度求索 V4 Pro"},
						"description": {"count": 42, "en": "Reasoning model"}
					},
					"context_config": [
						"bad-entry",
						{"is_default": "not-a-bool", "token_count": 999},
						{"is_default": true, "token_count": 131072}
					]
				},
				{
					"id": 1002,
					"key": "qwork-plus",
					"provider": {"id": 42},
					"source": 2,
					"server_model": {
						"display_name": "From Server Model",
						"max_output_tokens": 16384
					},
					"display_name": "Top Override"
				}
			]
		}`
		models, err := parseQwenWorkChatModes([]byte(raw))
		require.NoError(t, err)
		require.Len(t, models, 2)

		m0 := models[0]
		require.Equal(t, "qwenwork/deepseek-v4-pro", m0.ID)
		require.NotNil(t, m0.OwnedBy)
		require.Equal(t, "deepseek", *m0.OwnedBy)
		require.NotNil(t, m0.Name)
		require.Equal(t, "深度求索 V4 Pro", *m0.Name)
		require.NotNil(t, m0.Description)
		require.Equal(t, "Reasoning model", *m0.Description)
		require.NotNil(t, m0.ContextLength)
		require.Equal(t, 131072, *m0.ContextLength)

		m1 := models[1]
		require.Equal(t, "qwenwork/qwork-plus", m1.ID)
		require.NotNil(t, m1.OwnedBy)
		require.Equal(t, "qwenwork", *m1.OwnedBy)
		require.NotNil(t, m1.Name)
		require.Equal(t, "Top Override", *m1.Name)
		require.NotNil(t, m1.MaxOutputTokens)
		require.Equal(t, 16384, *m1.MaxOutputTokens)
	})

	t.Run("scenes_with_non_array_metadata_keys", func(t *testing.T) {
		raw := `{
			"scenes": {
				"version": 2,
				"meta": {"env": "prod"},
				"qwork": [
					{"key": "flash", "id": 99, "enable": true}
				]
			}
		}`
		models, err := parseQwenWorkChatModes([]byte(raw))
		require.NoError(t, err)
		require.Len(t, models, 1)
		require.Equal(t, "qwenwork/flash", models[0].ID)
	})

	t.Run("null_boolean_flags_do_not_disable_or_short_circuit", func(t *testing.T) {
		raw := `{
			"schema_version": 2,
			"catalog": [
				{
					"key": "null-enable-model",
					"enable": null,
					"enabled": null,
					"is_enabled": null,
					"isEnabled": null,
					"context_config": [
						{"is_default": null, "isDefault": true, "token_count": 204800}
					]
				}
			]
		}`
		models, err := parseQwenWorkChatModes([]byte(raw))
		require.NoError(t, err)
		require.Len(t, models, 1)
		require.Equal(t, "qwenwork/null-enable-model", models[0].ID)
		require.NotNil(t, models[0].ContextLength)
		require.Equal(t, 204800, *models[0].ContextLength)
	})
}

func TestQwenWorkListModelsContextDeadlineDoesNotPolluteCache(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/adapter/user/account-context":
			fmt.Fprint(w, `{"uid":"u-deadline-1"}`)
		case "/api/v1/adapter/user/balance":
			fmt.Fprint(w, `{"available":100,"total":100}`)
		case "/api/v1/adapter/user/wallets":
			fmt.Fprint(w, `[]`)
		case qwenWorkChatModesPath:
			n := calls.Add(1)
			if n == 1 {
				<-r.Context().Done()
				return
			}
			fmt.Fprint(w, `{"schema_version":2,"catalog":[{"key":"deepseek-v4-pro","enable":true}]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	p, _ := setupTestQwenProvider(t, srv.URL, nil)

	shortCtx, cancel := schemas.NewBifrostContextWithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	fallback, bErr := p.ListModels(shortCtx, nil, nil)
	require.Nil(t, bErr)
	require.Len(t, fallback.Data, len(qwenWorkPresetModels))
	require.EqualValues(t, 1, calls.Load())

	fresh, bErr2 := p.ListModels(testContext(t), nil, nil)
	require.Nil(t, bErr2)
	require.EqualValues(t, 2, calls.Load())
	require.Len(t, fresh.Data, 1)
	require.Equal(t, "qwenwork/deepseek-v4-pro", fresh.Data[0].ID)
}

func TestQwenWorkListModelsUnifiedOutputLimitAndEnvelope(t *testing.T) {
	raw := `{
		"schema_version": 2,
		"catalog": [
			{
				"key": "flash",
				"display_name": "标准",
				"description": "办公文档类畅用，图片音视频等多模态按量计积分",
				"max_input_tokens": 1000000
			},
			{
				"key": "pro",
				"display_name": "高级",
				"description": "性能均衡，擅长复杂任务",
				"max_input_tokens": 500000
			},
			{
				"key": "vision-model",
				"display_name": "Vision Model",
				"max_input_tokens": 800000,
				"capabilities": {
					"max_output_tokens": 65536,
					"is_vl": true,
					"is_reasoning": true,
					"reasoning_effort_levels": ["low", "high"]
				}
			}
		]
	}`
	models, err := parseQwenWorkChatModes([]byte(raw))
	require.NoError(t, err)
	require.Len(t, models, 3)

	// flash gets unified fallback max_output_tokens=32000, multimodal architecture (from description), reasoning, supported_parameters.
	flash := models[0]
	require.NotNil(t, flash.MaxOutputTokens)
	require.Equal(t, qwenWorkMaxTokensCap, *flash.MaxOutputTokens)
	require.NotNil(t, flash.Architecture)
	require.Equal(t, []string{"text", "image"}, flash.Architecture.InputModalities)
	require.Equal(t, []string{"text"}, flash.Architecture.OutputModalities)
	require.NotNil(t, flash.Reasoning)
	require.Equal(t, []string{"low", "medium", "high"}, flash.Reasoning.SupportedEfforts)
	require.NotEmpty(t, flash.SupportedParameters)

	// pro without vision hint gets text-only architecture.
	pro := models[1]
	require.NotNil(t, pro.MaxOutputTokens)
	require.Equal(t, qwenWorkMaxTokensCap, *pro.MaxOutputTokens)
	require.NotNil(t, pro.Architecture)
	require.Equal(t, []string{"text"}, pro.Architecture.InputModalities)

	// vision-model reads nested capabilities.
	vm := models[2]
	require.NotNil(t, vm.MaxOutputTokens)
	require.Equal(t, 65536, *vm.MaxOutputTokens)
	require.NotNil(t, vm.Architecture)
	require.Equal(t, []string{"text", "image"}, vm.Architecture.InputModalities)
	require.NotNil(t, vm.Reasoning)
	require.True(t, *vm.Reasoning.DefaultEnabled)
	require.Equal(t, []string{"low", "high"}, vm.Reasoning.SupportedEfforts)

	// Inference envelope uses cached model's limits, display_name, and is_vl.
	requestedMax := 100000
	req := &schemas.BifrostChatRequest{
		Provider: schemas.QwenWork,
		Model:    "qwenwork/vision-model",
		Input: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}},
		},
		Params: &schemas.ChatParameters{MaxCompletionTokens: &requestedMax},
	}
	env, err := buildQwenWorkEnvelopeDetailWithModel(req, &vm)
	require.NoError(t, err)
	var decoded map[string]any
	require.NoError(t, json.Unmarshal([]byte(env.Body), &decoded))
	params := decoded["parameters"].(map[string]any)
	require.Equal(t, float64(65536), params["max_tokens"])
	mc := decoded["model_config"].(map[string]any)
	require.Equal(t, float64(800000), mc["max_input_tokens"])
	require.Equal(t, "Vision Model", mc["display_name"])
	require.Equal(t, true, mc["is_vl"])

	// Image content block in request forces is_vl=true even for text-only cached model.
	imgReq := &schemas.BifrostChatRequest{
		Provider: schemas.QwenWork,
		Model:    "qwenwork/pro",
		Input: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{
				ContentBlocks: []schemas.ChatContentBlock{{
					Type:           schemas.ChatContentBlockTypeImage,
					ImageURLStruct: &schemas.ChatInputImage{URL: "https://example.com/a.png"},
				}},
			}},
		},
	}
	imgEnv, err := buildQwenWorkEnvelopeDetailWithModel(imgReq, &pro)
	require.NoError(t, err)
	var imgDecoded map[string]any
	require.NoError(t, json.Unmarshal([]byte(imgEnv.Body), &imgDecoded))
	require.Equal(t, true, imgDecoded["model_config"].(map[string]any)["is_vl"])

	// Preset fallback has 16 current models, owned_by, and max_output_tokens.
	presets := qwenWorkPresetModelsResponse()
	require.Len(t, presets.Data, 16)
	for _, m := range presets.Data {
		require.NotNil(t, m.OwnedBy)
		require.Equal(t, "qwenwork", *m.OwnedBy)
		require.NotNil(t, m.MaxOutputTokens)
		require.Equal(t, qwenWorkMaxTokensCap, *m.MaxOutputTokens)
	}

	// False upstream is_vl without explicit input_modalities must not block catalog vision backfill,
	// while a multimodal description sets text+image->text directly.
	falseVisionRaw := `{
		"schema_version": 2,
		"catalog": [
			{"key": "minimax-m4", "description": "覆盖实时对话、复杂 Agent 与重度编程", "is_vl": false},
			{"key": "glm-5.3-flash", "description": "轻量多模态，擅长视觉编程", "is_vl": false}
		]
	}`
	fvModels, err := parseQwenWorkChatModes([]byte(falseVisionRaw))
	require.NoError(t, err)
	require.Len(t, fvModels, 2)
	require.Nil(t, fvModels[0].Architecture)
	require.NotNil(t, fvModels[1].Architecture)
	require.Equal(t, []string{"text", "image"}, fvModels[1].Architecture.InputModalities)
	require.Equal(t, "text+image->text", *fvModels[1].Architecture.Modality)
}

func TestQwenWorkRawErrorCapture(t *testing.T) {
	newChatReq := func() *schemas.BifrostChatRequest {
		return &schemas.BifrostChatRequest{
			Provider: schemas.QwenWork,
			Model:    "flash",
			Input: []schemas.ChatMessage{
				{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}},
			},
		}
	}
	newCaptureCtx := func(capture, errorsOnly bool) *schemas.BifrostContext {
		ctx := testContext(t)
		ctx.SetValue(schemas.BifrostContextKeyCaptureRawRequest, capture)
		ctx.SetValue(schemas.BifrostContextKeyCaptureRawResponse, capture)
		ctx.SetValue(schemas.BifrostContextKeyCaptureRawErrorsOnly, errorsOnly)
		return ctx
	}

	t.Run("disabled_leaves_raw_fields_nil", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, `data: {"statusCode":402,"statusCodeValue":402,"body":"{\"code\":\"QUOTA\",\"message\":\"Error in upstream response\"}"}`+"\n\n")
		}))
		defer srv.Close()

		p, _ := setupTestQwenProvider(t, srv.URL, nil)
		_, bErr := p.ChatCompletion(newCaptureCtx(false, true), schemas.Key{}, newChatReq())
		require.NotNil(t, bErr)
		require.Nil(t, bErr.ExtraFields.RawRequest)
		require.Nil(t, bErr.ExtraFields.RawResponse)
	})

	t.Run("sse_402_captures_valid_redacted_json", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, `data: {"statusCode":402,"statusCodeValue":402,"body":"{\"code\":\"QUOTA_EXHAUSTED\",\"message\":\"Error in upstream response Bearer secret123\",\"token\":\"secret-tok\"}"}`+"\n\n")
		}))
		defer srv.Close()

		p, _ := setupTestQwenProvider(t, srv.URL, nil)
		_, bErr := p.ChatCompletion(newCaptureCtx(true, true), schemas.Key{}, newChatReq())
		require.NotNil(t, bErr)
		require.NotNil(t, bErr.StatusCode)
		require.Equal(t, http.StatusPaymentRequired, *bErr.StatusCode)
		require.NotNil(t, bErr.ExtraFields.RawRequest)
		require.NotNil(t, bErr.ExtraFields.RawResponse)

		rawBytes, err := json.Marshal(bErr.ExtraFields.RawResponse)
		require.NoError(t, err)
		rawStr := string(rawBytes)
		require.Contains(t, rawStr, "QUOTA_EXHAUSTED")
		require.Contains(t, rawStr, "Error in upstream response")
		require.NotContains(t, rawStr, "secret123")
		require.NotContains(t, rawStr, "secret-tok")
		require.Contains(t, rawStr, "[REDACTED]")
		require.True(t, json.Valid(rawBytes))
	})

	t.Run("non_stream_keeps_raw_fields_when_parent_sets_drop_for_client", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, `data: {"statusCode":402,"statusCodeValue":402,"body":"{\"code\":\"QUOTA_EXHAUSTED\",\"message\":\"Error in upstream response\"}"}`+"\n\n")
		}))
		defer srv.Close()

		ctx := newCaptureCtx(true, true)
		ctx.SetValue(schemas.BifrostContextKeyDropRawRequestFromClient, true)
		ctx.SetValue(schemas.BifrostContextKeyDropRawResponseFromClient, true)
		p, _ := setupTestQwenProvider(t, srv.URL, nil)
		_, bErr := p.ChatCompletion(ctx, schemas.Key{}, newChatReq())
		require.NotNil(t, bErr)
		require.NotNil(t, bErr.ExtraFields.RawRequest)
		require.NotNil(t, bErr.ExtraFields.RawResponse)
		// Parent ctx drop flags must remain untouched so core still strips client responses.
		dropReq, _ := ctx.Value(schemas.BifrostContextKeyDropRawRequestFromClient).(bool)
		dropResp, _ := ctx.Value(schemas.BifrostContextKeyDropRawResponseFromClient).(bool)
		require.True(t, dropReq)
		require.True(t, dropResp)
	})

	t.Run("http_non_200_non_json_wraps_and_redacts", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusPaymentRequired)
			fmt.Fprint(w, "<html>402 payment required cosy-key: supersecret Bearer tok999</html>")
		}))
		defer srv.Close()

		p, _ := setupTestQwenProvider(t, srv.URL, nil)
		_, bErr := p.ChatCompletion(newCaptureCtx(true, true), schemas.Key{}, newChatReq())
		require.NotNil(t, bErr)
		require.NotNil(t, bErr.StatusCode)
		require.Equal(t, http.StatusPaymentRequired, *bErr.StatusCode)
		require.NotNil(t, bErr.ExtraFields.RawResponse)

		rawBytes, err := json.Marshal(bErr.ExtraFields.RawResponse)
		require.NoError(t, err)
		var wrapped struct {
			Raw string `json:"raw"`
		}
		require.NoError(t, json.Unmarshal(rawBytes, &wrapped))
		require.Contains(t, wrapped.Raw, "402 payment required")
		require.NotContains(t, wrapped.Raw, "supersecret")
		require.NotContains(t, wrapped.Raw, "tok999")
	})

	t.Run("oversized_body_truncates_as_valid_json", func(t *testing.T) {
		big := []byte(`{"message":"` + strings.Repeat("你", maxQwenWorkRawErrorBytes) + `"}`)
		sanitized := sanitizeQwenWorkRawErrorBody(big)
		require.True(t, json.Valid(sanitized))
		var wrapped struct {
			Raw       string `json:"raw"`
			Truncated bool   `json:"truncated"`
		}
		require.NoError(t, json.Unmarshal(sanitized, &wrapped))
		require.True(t, wrapped.Truncated)
		require.LessOrEqual(t, len(wrapped.Raw), maxQwenWorkRawErrorBytes)
	})
}

func BenchmarkSanitizeQwenWorkRawErrorBody(b *testing.B) {
	payload := []byte(`{"statusCode":402,"statusCodeValue":402,"body":"{\"code\":\"QUOTA\",\"message\":\"Error in upstream response Bearer secret123\",\"token\":\"secret-tok\"}"}`)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = sanitizeQwenWorkRawErrorBody(payload)
	}
}
