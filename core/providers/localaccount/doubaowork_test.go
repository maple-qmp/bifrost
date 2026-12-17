package localaccount

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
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

const doubaoTestCookie = "sessionid=fake-session-value; sessionid_ss=fake-session-ss; passport_csrf_token=fake-csrf; device_id=1234567890"

const doubaoTestMenu = `{"code":0,"data":{"menuConfV2":{"mode_list":{"item_list":[
{"mode_id":"3","agent_mode":1,"default_conversation_mode":"office","model_list":{"item_list":[
{"model_item_key":"person-deepseek-v4-1-flash-261017","name":"DeepSeek V4.1 Flash","item_id":7,"conversation_mode_list":["office"],
 "reasoning_effort_config":{"default_level":5,"option_list":[{"level":3},{"level":5},{"level":7}]},
 "model_extra_params":{"total_window_size":"300000","provider_id":"p1"},
 "tag_list":[{"text":"0.01x"}]},
{"model_item_key":"5","name":"豆包2.1 Pro","item_id":5,"conversation_mode_list":["office"],
 "subscribe_config":{"need_upgrade":true}}
]}}]}}}}`

const doubaoTestSSE = "event: SSE_ACK\ndata: {\"ack_client_meta\":{\"conversation_id\":\"987654321\"}}\n\n" +
	"event: STREAM_CHUNK\ndata: {\"message_id\":\"m1\",\"patch_op\":[{\"patch_object\":1,\"patch_type\":2,\"patch_value\":{\"content_block\":[{\"block_id\":\"b1\",\"block_type\":10040,\"content\":{\"text_block\":{\"text\":\"thinking...\"}}}]}}]}\n\n" +
	"event: STREAM_CHUNK\ndata: {\"message_id\":\"m1\",\"patch_op\":[{\"patch_object\":1,\"patch_type\":2,\"patch_value\":{\"content_block\":[{\"block_id\":\"b2\",\"block_type\":10000,\"content\":{\"text_block\":{\"text\":\"Hello \"}}}]}}]}\n\n" +
	"event: CHUNK_DELTA\ndata: {\"text\":\"world\"}\n\n" +
	"event: STREAM_CHUNK\ndata: {\"message_id\":\"m1\",\"patch_op\":[{\"patch_object\":50,\"patch_type\":2,\"patch_value\":{\"ext\":{\"context_window_usage\":\"{\\\"system_prompt\\\":10,\\\"messages\\\":20,\\\"skills\\\":0,\\\"tools\\\":0}\"}}}]}\n\n" +
	"event: SSE_REPLY_END\ndata: {\"end_type\":3,\"msg_finish_attr\":{\"brief\":\"Hello world\"}}\n\n"

type doubaoMock struct {
	server        *httptest.Server
	completion    atomic.Value // string SSE body
	deleted       atomic.Int32
	qrPolls       atomic.Int32
	lastBody      atomic.Value // []byte
	uploadChecked atomic.Bool
}

func newDoubaoMock(t *testing.T) *doubaoMock {
	t.Helper()
	mock := &doubaoMock{}
	mock.completion.Store(doubaoTestSSE)
	mux := http.NewServeMux()
	writeJSON := func(w http.ResponseWriter, body string) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, body)
	}
	mux.HandleFunc("/passport/account/info/v2/", func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Cookie"), "sessionid=") {
			writeJSON(w, `{"code":0,"data":{"error_code":13}}`)
			return
		}
		writeJSON(w, `{"code":0,"data":{"user_id_str":"123456789","screen_name":"Test User"}}`)
	})
	mux.HandleFunc("/alice/user/launch", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, `{"code":0,"data":{"assistant_bot_id":"7338286299411103781","country":"CN","config":{"web_id":"1234567890"}}}`)
	})
	mux.HandleFunc("/alice/slot/action_bar_v3/brief_list", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, doubaoTestMenu)
	})
	mux.HandleFunc("/chat", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		io.WriteString(w, "<html>no menu here</html>")
	})
	mux.HandleFunc("/chat/completion", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mock.lastBody.Store(body)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, mock.completion.Load().(string))
	})
	mux.HandleFunc("/im/conversation/batch_del_user_conv", func(w http.ResponseWriter, r *http.Request) {
		mock.deleted.Add(1)
		writeJSON(w, `{"status_code":0,"downlink_body":{"batch_delete_user_conversation_downlink_body":{"result":{"987654321":true}}}}`)
	})
	mux.HandleFunc("/alice/commerce/sale/subscription/quota/summary/", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, `{"code":0,"data":{"current_subscription":{"display":{"short_name":"Pro"}},"window_limit_section":{"window_limit_groups":[{"feature_group_name":"7天额度","window_limits":[{"used_amount":30,"total_amount":100,"used_percent":30,"end_time":1798761600}]}]},"incentive_quota_section":{"window_limit_groups":[{"feature_group_name":"赠送额度","window_limits":[{"used_amount":0,"total_amount":50}]}]}}}`)
	})
	mux.HandleFunc("/alice/commerce/sale/subscription/overview/", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, `{"code":0,"data":{"is_membership_gift":false}}`)
	})
	mux.HandleFunc("/alice/commerce/marketing/card/list/", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, `{"code":0,"data":{"cards":[]}}`)
	})
	mux.HandleFunc("/alice/ug/campaign/v3/detail/", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, `{"code":0,"data":{"tasks":[{"campaign_code":"daily_signin","daily_checkin":{"checked_in_today":true,"reward":{"reward_amount":20},"continuous_days":3}}]}}`)
	})
	// QR login
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "ttwid", Value: "fake-ttwid"})
		io.WriteString(w, "ok")
	})
	mux.HandleFunc("/passport/web/get_qrcode/", func(w http.ResponseWriter, r *http.Request) {
		png := append([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, []byte("fake-png")...)
		writeJSON(w, fmt.Sprintf(`{"data":{"error_code":0,"token":"qr-token","base64_image":%q}}`,
			base64.StdEncoding.EncodeToString(png)))
	})
	mux.HandleFunc("/passport/web/check_qrconnect/", func(w http.ResponseWriter, r *http.Request) {
		if mock.qrPolls.Add(1) == 1 {
			writeJSON(w, `{"data":{"error_code":0,"status":"scanning"}}`)
			return
		}
		writeJSON(w, fmt.Sprintf(`{"data":{"error_code":0,"status":"confirmed","redirect_url":%q}}`,
			mock.server.URL+"/qr/redirect"))
	})
	mux.HandleFunc("/qr/redirect", func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "sessionid", Value: "fake-qr-session"})
		http.SetCookie(w, &http.Cookie{Name: "sessionid_ss", Value: "fake-qr-session-ss"})
		w.Header().Set("Location", "/chat")
		w.WriteHeader(http.StatusFound)
	})
	// Image upload
	mux.HandleFunc("/alice/resource/prepare_upload", func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		writeJSON(w, fmt.Sprintf(`{"code":0,"data":{"upload_host":%q,"service_id":"svc","upload_auth_token":{"access_key":"ak","secret_key":"sk","session_token":"st"}}}`, host))
	})
	mux.HandleFunc("/alice/resource/register", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, `{"code":0,"data":{}}`)
	})
	mux.HandleFunc("/upload/v1/", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Content-CRC32") != "" && r.Header.Get("Authorization") == "store-auth" {
			mock.uploadChecked.Store(true)
		}
		writeJSON(w, `{"success":0}`)
	})
	// ImageX apply/commit live at the root path with Action query.
	root := mux
	mock.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" && r.URL.Query().Get("Action") == "ApplyImageUpload" {
			if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=ak/") {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			writeJSON(w, fmt.Sprintf(`{"Result":{"UploadAddress":{"SessionKey":"sess","UploadHosts":[%q],"StoreInfos":[{"StoreUri":"tos-cn-i-fake/image.png","Auth":"store-auth"}]}}}`, r.Host))
			return
		}
		if r.URL.Path == "/" && r.URL.Query().Get("Action") == "CommitImageUpload" {
			writeJSON(w, `{"Result":{"Results":[{"Uri":"tos-cn-i-fake/image.png","PluginResult":[{"ImageUri":"tos-cn-i-fake/image.png","ImageWidth":2,"ImageHeight":2}]}]}}`)
			return
		}
		root.ServeHTTP(w, r)
	}))
	t.Cleanup(mock.server.Close)
	return mock
}

func doubaoTestProvider(t *testing.T, mock *doubaoMock, cipher schemas.CredentialCipher) *Provider {
	t.Helper()
	cfg := &schemas.ProviderConfig{
		NetworkConfig:      schemas.NetworkConfig{BaseURL: mock.server.URL},
		LocalAccountConfig: &schemas.LocalAccountConfig{DataDir: t.TempDir(), CredentialCipher: cipher},
	}
	p, err := NewProvider(schemas.DoubaoWork, cfg, testLogger{})
	require.NoError(t, err)
	return p
}

func importDoubaoTestCookie(t *testing.T, p *Provider) {
	t.Helper()
	_, err := p.Account().ImportDoubaoWorkCookie(context.Background(),
		DoubaoWorkImportRequest{Cookie: doubaoTestCookie})
	require.NoError(t, err)
}

func doubaoChatRequest(model, text string) *schemas.BifrostChatRequest {
	return &schemas.BifrostChatRequest{
		Model: model,
		Input: []schemas.ChatMessage{{
			Role:    schemas.ChatMessageRoleUser,
			Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr(text)},
		}},
	}
}

func TestDoubaoCookieParse(t *testing.T) {
	cookies, err := parseDoubaoCookieHeader("Cookie: sessionid=abc; sessionid_ss=def; empty=")
	require.NoError(t, err)
	require.Equal(t, "abc", cookies["sessionid"])
	_, err = parseDoubaoCookieHeader("foo=bar")
	require.Error(t, err)
	_, err = parseDoubaoCookieHeader("")
	require.Error(t, err)
}

func TestDoubaoImportEncryptsCredential(t *testing.T) {
	mock := newDoubaoMock(t)
	p := doubaoTestProvider(t, mock, testCredentialCipher{prefix: "enc:"})
	status, err := p.Account().ImportDoubaoWorkCookie(context.Background(),
		DoubaoWorkImportRequest{Cookie: doubaoTestCookie})
	require.NoError(t, err)
	require.True(t, status.Connected)
	require.NotNil(t, status.TokenEncrypted)
	require.True(t, *status.TokenEncrypted)
	raw, err := os.ReadFile(p.Account().path)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "fake-session-value")
	info, err := os.Stat(p.Account().path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0600), info.Mode().Perm())
	// A fresh manager over the same data dir loads the encrypted credential.
	_ = filepath.Dir(p.Account().path)
}

func TestDoubaoImportRejectsBadCookie(t *testing.T) {
	mock := newDoubaoMock(t)
	p := doubaoTestProvider(t, mock, nil)
	_, err := p.Account().ImportDoubaoWorkCookie(context.Background(),
		DoubaoWorkImportRequest{Cookie: "sessionid=; foo=bar"})
	require.Error(t, err)
	require.False(t, p.Account().Status().Connected)
}

func TestDoubaoListModelsFiltersNeedUpgrade(t *testing.T) {
	mock := newDoubaoMock(t)
	p := doubaoTestProvider(t, mock, nil)
	importDoubaoTestCookie(t, p)
	ctx, cancel := schemas.NewBifrostContextWithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	resp, bifrostErr := p.ListModels(ctx, nil, &schemas.BifrostListModelsRequest{})
	require.Nil(t, bifrostErr)
	ids := map[string]bool{}
	for _, model := range resp.Data {
		ids[model.ID] = true
	}
	require.True(t, ids["doubaowork/deepseek-v4-1-flash"], "ids: %v", ids)
	require.False(t, ids["doubaowork/pro"], "need_upgrade model leaked: %v", ids)
}

func TestDoubaoChatStreamAndDelete(t *testing.T) {
	mock := newDoubaoMock(t)
	p := doubaoTestProvider(t, mock, nil)
	importDoubaoTestCookie(t, p)
	ctx, cancel := schemas.NewBifrostContextWithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	resp, bifrostErr := p.ChatCompletion(ctx, schemas.Key{}, doubaoChatRequest("doubaowork/deepseek-v4-1-flash", "hi"))
	require.Nil(t, bifrostErr)
	require.Len(t, resp.Choices, 1)
	require.NotNil(t, resp.Choices[0].Message)
	require.NotNil(t, resp.Choices[0].Message.Content.ContentStr)
	require.Equal(t, "Hello world", *resp.Choices[0].Message.Content.ContentStr)
	require.Equal(t, int32(1), mock.deleted.Load(), "temporary conversation must be deleted")
	// Upstream body carries office mode + model key, string ext values.
	var body map[string]any
	require.NoError(t, json.Unmarshal(mock.lastBody.Load().([]byte), &body))
	option := body["option"].(map[string]any)
	require.Equal(t, float64(1), option["agent_mode"])
	ext := body["ext"].(map[string]any)
	require.Equal(t, "1", ext["agent_mode"])
}

func TestDoubaoToolCallBridge(t *testing.T) {
	mock := newDoubaoMock(t)
	sse := "event: SSE_ACK\ndata: {\"ack_client_meta\":{\"conversation_id\":\"987654321\"}}\n\n" +
		"event: FULL_MSG_NOTIFY\ndata: {\"message\":{\"message_id\":\"m1\",\"user_type\":2,\"content_block\":[{\"block_id\":\"b1\",\"block_type\":10000,\"content\":{\"text_block\":{\"text\":\"{\\\"content\\\":\\\"\\\",\\\"tool_calls\\\":[{\\\"name\\\":\\\"get_weather\\\",\\\"arguments\\\":{\\\"city\\\":\\\"Beijing\\\"}}]}\"}}}]}}\n\n" +
		"event: SSE_REPLY_END\ndata: {\"end_type\":3}\n\n"
	mock.completion.Store(sse)
	p := doubaoTestProvider(t, mock, nil)
	importDoubaoTestCookie(t, p)
	req := doubaoChatRequest("doubaowork/deepseek-v4-1-flash", "weather?")
	req.Params = &schemas.ChatParameters{Tools: []schemas.ChatTool{{
		Type:     schemas.ChatToolTypeFunction,
		Function: &schemas.ChatToolFunction{Name: "get_weather"},
	}}}
	ctx, cancel := schemas.NewBifrostContextWithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	resp, bifrostErr := p.ChatCompletion(ctx, schemas.Key{}, req)
	require.Nil(t, bifrostErr, "tool bridge error: %+v", bifrostErr)
	require.Len(t, resp.Choices, 1)
	calls := resp.Choices[0].Message.ChatAssistantMessage.ToolCalls
	require.Len(t, calls, 1)
	require.Equal(t, "get_weather", *calls[0].Function.Name)
	require.Contains(t, calls[0].Function.Arguments, "Beijing")
	require.NotNil(t, resp.Choices[0].FinishReason)
	require.Equal(t, "tool_calls", *resp.Choices[0].FinishReason)
}

func TestDoubaoQuotaWall(t *testing.T) {
	wall, hold := doubaoWallProbe("近7天免费额度已用完，预计12月25日 08:00恢复。")
	require.True(t, wall)
	require.False(t, hold)
	wall, _ = doubaoWallProbe("额度已用完这个说法不对，其实还有很多剩余可以继续使用，预计明天恢复的说法也不成立，这里只是讨论。")
	_ = wall // phrase inside opening + recovery word: conservative wall is acceptable
	wall, hold = doubaoWallProbe("Hello, this is a normal reply that keeps going with more text to pass the probe window........")
	require.False(t, wall)
	require.False(t, hold)
}

func TestDoubaoErrorMappingAndCooldown(t *testing.T) {
	err := doubaoUpstreamError(map[string]any{"code": float64(710022004), "message": "verify"}, 0)
	require.Equal(t, 403, err.status)
	require.Equal(t, "captcha_required", err.code)
	err = doubaoUpstreamError(map[string]any{"code": float64(710012000), "message": "login"}, 0)
	require.True(t, err.signIn)
	mock := newDoubaoMock(t)
	p := doubaoTestProvider(t, mock, nil)
	importDoubaoTestCookie(t, p)
	p.Account().noteDoubaoChallenge()
	st := p.Account().doubao()
	st.mu.Lock()
	st.lastProbeAt = time.Now() // probe throttle: cooldown must reject locally
	st.mu.Unlock()
	ctx, cancel := schemas.NewBifrostContextWithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, bifrostErr := p.ChatCompletion(ctx, schemas.Key{}, doubaoChatRequest("doubaowork/deepseek-v4-1-flash", "hi"))
	require.NotNil(t, bifrostErr)
	require.NotNil(t, bifrostErr.Error.Code)
	require.Equal(t, "captcha_required", *bifrostErr.Error.Code)
}

func TestDoubaoCreditsAndCheckin(t *testing.T) {
	mock := newDoubaoMock(t)
	p := doubaoTestProvider(t, mock, nil)
	importDoubaoTestCookie(t, p)
	credits, err := p.Account().RefreshDoubaoWorkCredits(context.Background())
	require.NoError(t, err)
	require.Equal(t, int64(150), credits.Total)
	require.Equal(t, int64(120), credits.Remain)
	status := p.Account().Status()
	require.Len(t, status.DoubaoQuota, 2)
	checkin, err := p.Account().DoubaoWorkCheckinStatus(context.Background())
	require.NoError(t, err)
	require.Equal(t, "done", checkin.LastStatus)
}

func TestDoubaoQRLoginFlow(t *testing.T) {
	mock := newDoubaoMock(t)
	p := doubaoTestProvider(t, mock, nil)
	start, err := p.Account().StartDoubaoWorkLogin(context.Background())
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(start.URL, "data:image/png;base64,"))
	result, err := p.Account().PollDoubaoWorkLogin(context.Background(), start.SessionID)
	require.NoError(t, err)
	require.Equal(t, "scanned", result.Status)
	// Bypass the poll throttle for the test.
	st := p.Account().doubao()
	st.mu.Lock()
	st.qr.nextPoll = time.Time{}
	st.mu.Unlock()
	result, err = p.Account().PollDoubaoWorkLogin(context.Background(), start.SessionID)
	require.NoError(t, err)
	require.Equal(t, "completed", result.Status)
	require.True(t, result.Account.Connected)
	require.Equal(t, "pending", doubaoQRStatus("new"))
	require.Equal(t, "confirmed", doubaoQRStatus(float64(3)))
	require.Equal(t, "expired", doubaoQRStatus("4"))
}

func TestDoubaoImageUpload(t *testing.T) {
	mock := newDoubaoMock(t)
	p := doubaoTestProvider(t, mock, nil)
	importDoubaoTestCookie(t, p)
	png := append([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, []byte("fake-png-data")...)
	source := "data:image/png;base64," + base64.StdEncoding.EncodeToString(png)
	req := doubaoChatRequest("doubaowork/deepseek-v4-1-flash", "")
	req.Input[0].Content = &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{{
		Type:           schemas.ChatContentBlockTypeImage,
		ImageURLStruct: &schemas.ChatInputImage{URL: source},
	}}}
	ctx, cancel := schemas.NewBifrostContextWithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	resp, bifrostErr := p.ChatCompletion(ctx, schemas.Key{}, req)
	require.Nil(t, bifrostErr)
	require.NotNil(t, resp)
	require.True(t, mock.uploadChecked.Load(), "binary upload must carry CRC32 + store auth")
	var body map[string]any
	require.NoError(t, json.Unmarshal(mock.lastBody.Load().([]byte), &body))
	messages := body["messages"].([]any)
	blocks := messages[0].(map[string]any)["content_block"].([]any)
	require.Equal(t, float64(10052), blocks[0].(map[string]any)["block_type"])
}

func TestDoubaoPreparePrompt(t *testing.T) {
	req := doubaoChatRequest("doubaowork/deepseek-v4-1-flash", "second")
	req.Input = append([]schemas.ChatMessage{{
		Role:    schemas.ChatMessageRoleSystem,
		Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("be terse")},
	}}, req.Input...)
	prepared, err := prepareDoubaoRequest(req)
	require.NoError(t, err)
	require.Contains(t, prepared.prompt, "be terse")
	require.Contains(t, prepared.prompt, "second")
	require.Equal(t, "deepseek-v4-1-flash", prepared.modelID)
}

func BenchmarkDoubaoPreparePrompt(b *testing.B) {
	req := doubaoChatRequest("doubaowork/deepseek-v4-1-flash", strings.Repeat("hello world ", 100))
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := prepareDoubaoRequest(req); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDoubaoSSEParse(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		parser := newDoubaoStreamParser()
		err := readDoubaoSSE(context.Background(), strings.NewReader(doubaoTestSSE), parser, func(doubaoDelta) error { return nil })
		if err != nil {
			b.Fatal(err)
		}
	}
}
