package localaccount

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bytedance/sonic"
	"github.com/google/uuid"
	"github.com/maximhq/bifrost/core/providers/openai"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/tidwall/gjson"
	"github.com/valyala/fasthttp"
)

const maxAggregateBytes = 32 << 20

// Provider keeps credentials, the model catalog and bounded unary collectors off contexts.
type Provider struct {
	kind                    schemas.ModelProvider
	logger                  schemas.Logger
	client, streamingClient *fasthttp.Client
	network                 schemas.NetworkConfig
	customBaseURL           bool
	account                 *Manager
	compat                  bool
	modelMu                 sync.Mutex
	models                  *schemas.BifrostListModelsResponse
	modelIdentity           string
	modelExpiry             time.Time
	collectors              sync.Map
}

var _ schemas.Provider = (*Provider)(nil)

// NewProvider builds independent account-backed inference clients.
func NewProvider(kind schemas.ModelProvider, cfg *schemas.ProviderConfig, logger schemas.Logger) (*Provider, error) {
	cfg.CheckAndSetDefaults()
	var ac schemas.LocalAccountConfig
	if cfg.LocalAccountConfig != nil {
		ac = *cfg.LocalAccountConfig
	}
	hc := providerUtils.NewProviderHTTPClient(cfg.ProxyConfig, cfg.NetworkConfig, logger)
	hc.Timeout = 15 * time.Second
	// Never follow an auth endpoint redirect with account headers.
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	manager, err := newManager(kind, ac, hc)
	if err != nil {
		return nil, err
	}
	n := cfg.NetworkConfig
	customBaseURL := strings.TrimSpace(n.BaseURL) != ""
	if n.BaseURL == "" {
		switch kind {
		case schemas.ChatGPT:
			n.BaseURL = resource
		case schemas.QwenWork:
			n.BaseURL = resolveQwenWorkOrigin(ac.Origin)
		default:
			n.BaseURL = buddyBase
		}
	}
	n.BaseURL = strings.TrimRight(n.BaseURL, "/")
	if customBaseURL && kind == schemas.CodeBuddy {
		manager.billingBaseOverride = strings.TrimSuffix(n.BaseURL, "/v2")
	}
	if kind == schemas.QwenWork {
		if customBaseURL {
			manager.qwenBaseOverride = n.BaseURL
		}
		if n.DefaultRequestTimeoutInSeconds <= 0 {
			n.DefaultRequestTimeoutInSeconds = qwenWorkDefaultFirstByteTimeoutS
		}
		if n.StreamIdleTimeoutInSeconds <= 0 {
			n.StreamIdleTimeoutInSeconds = qwenWorkDefaultStreamIdleTimeout
		}
		gatewayHost := defaultQwenWorkGatewayHost
		if u, uErr := url.Parse(n.BaseURL); uErr == nil && u.Scheme == "https" && u.Host != "" {
			gatewayHost = u.Host
		}
		manager.qwenSigner = newQwenWorkSignerBestEffort(context.Background(), QwenWorkSignerConfig{
			WasmPath:       ac.WasmPath,
			ClientVersion:  ac.ClientVersion,
			ReleaseVersion: ac.ReleaseVersion,
			PoolSize:       ac.WasmPoolSize,
			GatewayHost:    gatewayHost,
		})
	}
	c := &fasthttp.Client{ReadTimeout: time.Duration(n.DefaultRequestTimeoutInSeconds) * time.Second, WriteTimeout: time.Duration(n.DefaultRequestTimeoutInSeconds) * time.Second, MaxConnsPerHost: n.MaxConnsPerHost, MaxIdleConnDuration: time.Duration(n.KeepAliveTimeoutInSeconds) * time.Second, MaxResponseBodySize: maxAuthBytes}
	c = providerUtils.ConfigureProxy(c, cfg.ProxyConfig, logger)
	c = providerUtils.ConfigureDialer(c, n.AllowPrivateNetwork)
	c = providerUtils.ConfigureTLS(c, n, logger)
	streaming := providerUtils.BuildStreamingClient(c)
	streaming.MaxResponseBodySize = 0
	manager.startAutoCheckin()
	return &Provider{kind: kind, logger: logger, client: c, streamingClient: streaming, network: n, customBaseURL: customBaseURL, account: manager, compat: ac.PromptCompat == nil || *ac.PromptCompat}, nil
}

func (p *Provider) GetProviderKey() schemas.ModelProvider { return p.kind }

// Account exposes only account lifecycle operations to the transport.
func (p *Provider) Account() *Manager { return p.account }

// InvalidateModels drops the one-account catalog when connection state changes.
func (p *Provider) InvalidateModels() {
	p.modelMu.Lock()
	p.models = nil
	p.modelIdentity = ""
	p.modelExpiry = time.Time{}
	p.modelMu.Unlock()
}

func (p *Provider) apiBaseURL(s *session) string {
	if !p.customBaseURL && p.kind == schemas.CodeBuddy && s != nil && s.origin != "" {
		return s.origin + "/v2"
	}
	return p.network.BaseURL
}

func (p *Provider) buddyOrigin(s *session) string {
	if !p.customBaseURL && s != nil && s.origin != "" {
		return s.origin
	}
	return strings.TrimSuffix(p.network.BaseURL, "/v2")
}

func (p *Provider) authSession(ctx context.Context) (*session, map[string]string, *schemas.BifrostError) {
	s, err := p.account.authorize(ctx)
	if err != nil {
		e := providerUtils.NewConfigurationError(err.Error())
		e.AllowFallbacks = schemas.Ptr(false)
		return nil, nil, e
	}
	h := maps.Clone(s.headers)
	if h == nil {
		h = make(map[string]string, 1)
	}
	h["Authorization"] = "Bearer " + s.token
	return s, h, nil
}

func (p *Provider) auth(ctx context.Context) (map[string]string, *schemas.BifrostError) {
	_, h, e := p.authSession(ctx)
	return h, e
}

func codeBuddyHexID() string {
	id := uuid.New()
	return hex.EncodeToString(id[:])
}

func addCodeBuddyConversationHeaders(h map[string]string, r *schemas.BifrostChatRequest) {
	h["Accept"] = "application/json, text/event-stream"
	if h["X-Conversation-ID"] == "" {
		h["X-Conversation-ID"] = deriveBuddyConversationID(r)
	}
	if h["X-Conversation-Request-ID"] == "" {
		h["X-Conversation-Request-ID"] = codeBuddyHexID()
	}
	if h["X-Conversation-Message-ID"] == "" {
		h["X-Conversation-Message-ID"] = codeBuddyHexID()
	}
	if h["X-Request-ID"] == "" {
		h["X-Request-ID"] = h["X-Conversation-Message-ID"]
	}
	if h["X-Root-Request-ID"] == "" {
		h["X-Root-Request-ID"] = codeBuddyHexID()
	}
	if h["X-Trace-ID"] == "" {
		h["X-Trace-ID"] = codeBuddyHexID()
	}
}

func (p *Provider) fetchModelsResponse(ctx *schemas.BifrostContext, endpoint string, s *session) (int, []byte, *schemas.BifrostError) {
	req := fasthttp.AcquireRequest()
	defer fasthttp.ReleaseRequest(req)
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseResponse(resp)
	req.SetRequestURI(endpoint)
	req.Header.SetMethod("GET")
	providerUtils.SetExtraHeaders(ctx, req, p.network.ExtraHeaders, nil)
	for k, v := range s.headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("Authorization", "Bearer "+s.token)
	_, requestErr, wait := providerUtils.MakeRequestWithContext(ctx, p.client, req, resp)
	defer wait()
	if requestErr != nil {
		return 0, nil, requestErr
	}
	status := resp.StatusCode()
	if status != 200 {
		return status, nil, p.apiError(resp)
	}
	if len(resp.Body()) > maxAuthBytes {
		return status, nil, providerUtils.NewBifrostOperationError("invalid model catalog", nil)
	}
	return status, append([]byte(nil), resp.Body()...), nil
}

func (p *Provider) ListModels(ctx *schemas.BifrostContext, _ []schemas.Key, request *schemas.BifrostListModelsRequest) (*schemas.BifrostListModelsResponse, *schemas.BifrostError) {
	if p.kind == schemas.QwenWork {
		return p.qwenListModels(ctx)
	}
	s, err := p.account.authorize(ctx)
	if err != nil {
		return nil, providerUtils.NewConfigurationError(err.Error())
	}
	p.modelMu.Lock()
	defer p.modelMu.Unlock()
	if p.models != nil && p.modelIdentity == s.identity && time.Now().Before(p.modelExpiry) {
		return cloneBifrostListModelsResponse(p.models), nil
	}
	endpoint := p.network.BaseURL + "/models"
	if p.kind == schemas.CodeBuddy {
		if s.international {
			endpoint = p.buddyOrigin(s) + "/v3/config"
		} else {
			endpoint = p.apiBaseURL(s) + "/enterprises/personal/models"
		}
	}
	status, rawBody, apiErr := p.fetchModelsResponse(ctx, endpoint, s)
	if apiErr != nil {
		if p.kind == schemas.CodeBuddy && !s.international && status == fasthttp.StatusNotFound {
			_, rawBody, apiErr = p.fetchModelsResponse(ctx, p.buddyOrigin(s)+"/v3/config", s)
		}
		if apiErr != nil {
			return nil, apiErr
		}
	}
	var body struct {
		Data   json.RawMessage `json:"data"`
		Models []struct {
			Slug    string `json:"slug"`
			OwnedBy string `json:"owned_by"`
		} `json:"models"`
		Code int `json:"code"`
	}
	if sonic.Unmarshal(rawBody, &body) != nil {
		return nil, providerUtils.NewBifrostOperationError("invalid model catalog", nil)
	}
	var out *schemas.BifrostListModelsResponse
	if p.kind == schemas.CodeBuddy {
		var data struct {
			Models []json.RawMessage `json:"models"`
		}
		if body.Code != 0 || sonic.Unmarshal(body.Data, &data) != nil {
			return nil, providerUtils.NewBifrostOperationError("invalid CodeBuddy model catalog", nil)
		}
		models, parseErr := parseCodeBuddyModels(data.Models)
		if parseErr != nil {
			return nil, parseErr
		}
		out = &schemas.BifrostListModelsResponse{Data: models}
	} else {
		var entries []struct {
			ID      string `json:"id"`
			OwnedBy string `json:"owned_by"`
		}
		if len(body.Models) > 0 {
			for _, m := range body.Models {
				entries = append(entries, struct {
					ID      string `json:"id"`
					OwnedBy string `json:"owned_by"`
				}{ID: m.Slug, OwnedBy: m.OwnedBy})
			}
		} else if sonic.Unmarshal(body.Data, &entries) != nil {
			return nil, providerUtils.NewBifrostOperationError("invalid ChatGPT model catalog", nil)
		}
		out = &schemas.BifrostListModelsResponse{Data: make([]schemas.Model, 0, min(len(entries), 4096))}
		seen := map[string]bool{}
		for _, m := range entries {
			if m.ID == "" || m.ID == "codex-auto-review" || seen[m.ID] {
				continue
			}
			if len(out.Data) >= 4096 {
				return nil, providerUtils.NewBifrostOperationError("account model catalog exceeds 4096 entries", nil)
			}
			seen[m.ID] = true
			ownedBy := strings.TrimSpace(m.OwnedBy)
			if ownedBy == "" {
				ownedBy = string(p.kind)
			}
			out.Data = append(out.Data, schemas.Model{
				ID:      string(p.kind) + "/" + m.ID,
				OwnedBy: schemas.Ptr(ownedBy),
			})
		}
	}
	p.models = out
	p.modelIdentity = s.identity
	p.modelExpiry = time.Now().Add(5 * time.Minute)
	return cloneBifrostListModelsResponse(out), nil
}

func isCodeBuddyNonChatModelKind(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "image", "image_generation", "image_edit", "video", "video_generation", "audio", "tts", "asr", "speech", "transcription", "embedding", "rerank", "3d":
		return true
	default:
		return false
	}
}

func isCodeBuddyNonChatModel(id string, item map[string]json.RawMessage) bool {
	for _, k := range []string{"type", "mode", "model_type", "modelType", "category"} {
		if isCodeBuddyNonChatModelKind(jsonStringValue(item[k])) {
			return true
		}
	}
	for _, k := range []string{"output_modalities", "outputModalities"} {
		if elems, ok := parseJSONArray(item[k]); ok && len(elems) > 0 {
			hasText := false
			hasNonChat := false
			for _, elem := range elems {
				mod := strings.ToLower(jsonStringValue(elem))
				if mod == "text" {
					hasText = true
				} else if isCodeBuddyNonChatModelKind(mod) {
					hasNonChat = true
				}
			}
			if hasNonChat && !hasText {
				return true
			}
		}
	}
	lower := strings.ToLower(id)
	if strings.Contains(lower, "-image-") || strings.HasSuffix(lower, "-image") ||
		strings.Contains(lower, "-video-") || strings.HasSuffix(lower, "-video") ||
		strings.Contains(lower, "text-to-image") || strings.Contains(lower, "text-to-video") ||
		strings.Contains(lower, "image-gen") {
		return true
	}
	return false
}

var codeBuddyFilteredModels = map[string]bool{
	"default":              true,
	"fast-model":           true,
	"balanced-model":       true,
	"deep-model":           true,
	"space-bunny":          true,
	"deepseek-v4-flash":    true,
	"deepseek-v3-2-volc":   true,
	"glm-4.6":              true,
	"glm-4.6v":             true,
	"glm-4.7":              true,
	"glm-5.0":              true,
	"hunyuan-2.0-thinking": true,
	"hunyuan-chat":         true,
	"hy4flash":             true,
	"kimi-k2-thinking":     true,
	"kimi-k2.5":            true,
	"minimax-m2.5":         true,
}

func isCodeBuddyFilteredModel(id string, availableIDs map[string]bool) bool {
	lower := strings.ToLower(id)
	if lower == "kimi-k3-1" && (availableIDs["kimi-k3.1-pro"] || availableIDs["kimi-k3.1"]) {
		return true
	}
	return codeBuddyFilteredModels[lower]
}

func parseCodeBuddyModels(rawItems []json.RawMessage) ([]schemas.Model, *schemas.BifrostError) {
	type parsedItem struct {
		id   string
		item map[string]json.RawMessage
	}
	parsed := make([]parsedItem, 0, len(rawItems))
	availableIDs := make(map[string]bool, len(rawItems))
	for _, rawItem := range rawItems {
		var item map[string]json.RawMessage
		if json.Unmarshal(rawItem, &item) != nil || item == nil {
			continue
		}
		disabled := false
		for _, flagKey := range []string{"enable", "enabled", "is_enabled", "isEnabled"} {
			if b, ok := jsonBoolValue(item[flagKey]); ok && !b {
				disabled = true
				break
			}
		}
		if disabled {
			continue
		}
		if status := strings.ToLower(jsonStringValue(item["status"])); status == "disabled" || status == "offline" || status == "unavailable" {
			continue
		}
		id := strings.TrimPrefix(jsonFirstString(item, "id", "model_id", "modelId", "model", "key"), string(schemas.CodeBuddy)+"/")
		if id == "" || strings.ContainsAny(id, "\r\n\x00") {
			continue
		}
		parsed = append(parsed, parsedItem{id: id, item: item})
		availableIDs[strings.ToLower(id)] = true
	}

	out := make([]schemas.Model, 0, min(len(parsed), 4096))
	seen := make(map[string]bool, len(parsed))
	for _, entry := range parsed {
		id, item := entry.id, entry.item
		if id == "codex-auto-review" || seen[id] {
			continue
		}
		if isCodeBuddyNonChatModel(id, item) || isCodeBuddyFilteredModel(id, availableIDs) {
			continue
		}
		if len(out) >= 4096 {
			return nil, providerUtils.NewBifrostOperationError("account model catalog exceeds 4096 entries", nil)
		}
		seen[id] = true

		ownedBy := jsonFirstString(item, "owned_by", "ownedBy", "vendor", "vendor_name", "provider", "provider_name")
		if len(ownedBy) < 2 {
			ownedBy = string(schemas.CodeBuddy)
		}
		name := jsonFirstString(item, "display_name", "displayName", "name")
		if name == id {
			name = ""
		}
		if name == "" && strings.EqualFold(id, "auto") {
			name = "Auto"
		}
		desc := jsonFirstString(item, "description", "desc")

		maxInput := firstPositiveInt(
			int(parseFlexibleInt64(item["max_input_tokens"])),
			int(parseFlexibleInt64(item["maxInputTokens"])),
			int(parseFlexibleInt64(item["max_context_tokens"])),
			int(parseFlexibleInt64(item["maxContextTokens"])),
			int(parseFlexibleInt64(item["context_length"])),
			int(parseFlexibleInt64(item["contextLength"])),
			int(parseFlexibleInt64(item["context_window"])),
			int(parseFlexibleInt64(item["contextWindow"])),
		)
		ctxLen := firstPositiveInt(
			int(parseFlexibleInt64(item["context_length"])),
			int(parseFlexibleInt64(item["contextLength"])),
			int(parseFlexibleInt64(item["context_window"])),
			int(parseFlexibleInt64(item["contextWindow"])),
			int(parseFlexibleInt64(item["max_context_tokens"])),
			int(parseFlexibleInt64(item["maxContextTokens"])),
			maxInput,
		)
		maxOutput := firstPositiveInt(
			int(parseFlexibleInt64(item["max_output_tokens"])),
			int(parseFlexibleInt64(item["maxOutputTokens"])),
			int(parseFlexibleInt64(item["max_completion_tokens"])),
			int(parseFlexibleInt64(item["maxCompletionTokens"])),
			int(parseFlexibleInt64(item["max_tokens"])),
			int(parseFlexibleInt64(item["maxTokens"])),
		)

		model := schemas.Model{
			ID:      string(schemas.CodeBuddy) + "/" + id,
			OwnedBy: schemas.Ptr(ownedBy),
		}
		if name != "" {
			model.Name = schemas.Ptr(name)
		}
		if desc != "" {
			model.Description = schemas.Ptr(desc)
		}
		if ctxLen > 0 {
			model.ContextLength = schemas.Ptr(ctxLen)
		}
		if maxInput > 0 {
			model.MaxInputTokens = schemas.Ptr(maxInput)
		}
		if maxOutput > 0 {
			model.MaxOutputTokens = schemas.Ptr(maxOutput)
		}
		if arch := parseModelArchitectureHint(item); arch != nil {
			model.Architecture = arch
		}
		if reasoning := parseModelReasoningHint(item); reasoning != nil {
			model.Reasoning = reasoning
		}
		out = append(out, model)
	}
	return out, nil
}

func (p *Provider) apiError(resp *fasthttp.Response) *schemas.BifrostError {
	e := openai.ParseOpenAIError(resp)
	if detail := providerUtils.GetJSONField(resp.Body(), "detail"); detail.Type == gjson.String && detail.Str != "" {
		e.Error.Message = detail.Str
	}
	if requestID := string(resp.Header.Peek("x-request-id")); requestID != "" {
		e.EventID = schemas.Ptr(requestID)
	}
	if p.kind == schemas.ChatGPT {
		e.AllowFallbacks = schemas.Ptr(false)
	}
	if p.kind == schemas.CodeBuddy {
		if msg := providerUtils.GetJSONField(resp.Body(), "msg"); msg.Type == gjson.String && msg.Str != "" {
			e.Error.Message = msg.Str
		}
		if code := providerUtils.GetJSONField(resp.Body(), "code"); code.Exists() {
			if code.Int() == 11128 {
				e.Error.Code = schemas.Ptr("upstream_rejected_11128")
			} else if code.Int() != 0 && (e.Error.Code == nil || *e.Error.Code == "") {
				e.Error.Code = schemas.Ptr(strconv.FormatInt(code.Int(), 10))
			}
		}
		if kind, classifiedMsg := classifyBuddyAuthError(resp.StatusCode(), string(resp.Header.Peek("WWW-Authenticate")), resp.Body()); kind != "" {
			if classifiedMsg != "" {
				e.Error.Message = classifiedMsg
			}
			switch kind {
			case "token_revoked", "token_expired", "account_restricted", "session_dead", "channel_check_rejected":
				e.Error.Code = schemas.Ptr(kind)
			default:
				if e.Error.Code == nil || *e.Error.Code == "" {
					e.Error.Code = schemas.Ptr(kind)
				}
			}
		}
	}
	return e
}

// ChatGPT's direct-plan route is stateless HTTP Responses with a narrower wire surface.
// See https://developers.openai.com/siwc/token-sharing-open-source/preview-limitations.
func (p *Provider) responseRequest(r *openai.OpenAIResponsesRequest) *openai.OpenAIResponsesRequest {
	r.Store = schemas.Ptr(false)
	r.Background = nil
	r.Conversation = nil
	r.PreviousResponseID = nil
	r.MaxOutputTokens = nil
	r.MaxToolCalls = nil
	r.Temperature = nil
	r.Metadata = nil
	r.PromptCacheRetention = nil
	r.SafetyIdentifier = nil
	r.TopLogProbs = nil
	r.TopP = nil
	r.Truncation = nil
	r.User = nil
	r.ExtraParams = maps.Clone(r.ExtraParams)
	for _, k := range []string{"max_tokens", "max_completion_tokens", "max_output_tokens", "background", "conversation", "max_tool_calls", "metadata", "moderation", "multi_agent", "prompt", "prompt_cache_retention", "safety_identifier", "temperature", "top_logprobs", "top_p", "truncation", "user", "previous_response_id", "store", "stream", "input", "model", "tools"} {
		delete(r.ExtraParams, k)
	}
	if r.Input.OpenAIResponsesRequestInputStr != nil {
		r.Input.OpenAIResponsesRequestInputArray = (&schemas.BifrostChatRequest{Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: r.Input.OpenAIResponsesRequestInputStr}}}}).ToResponsesRequest().Input
		r.Input.OpenAIResponsesRequestInputStr = nil
	}
	for i, m := range r.Input.OpenAIResponsesRequestInputArray {
		if m.Role != nil && *m.Role == schemas.ResponsesInputMessageRoleSystem {
			r.Input.OpenAIResponsesRequestInputArray[i].Role = schemas.Ptr(schemas.ResponsesInputMessageRoleDeveloper)
		}
	}
	// Functions are declared through additional_tools so their names remain unchanged.
	// Decode the one constructed item to engage the schema's raw-preserved item path.
	var functions, hosted []schemas.ResponsesTool
	for _, tool := range r.Tools {
		if tool.Type == schemas.ResponsesToolTypeToolSearch || (tool.Name != nil && strings.HasPrefix(*tool.Name, "tool_search_tool_")) {
			continue
		}
		tool.DeferLoading = nil
		tool.CacheControl = nil
		tool.AllowedCallers = nil
		tool.InputExamples = nil
		tool.EagerInputStreaming = nil
		switch tool.Type {
		case schemas.ResponsesToolTypeFunction, schemas.ResponsesToolTypeCustom, schemas.ResponsesToolTypeNamespace:
			functions = append(functions, tool)
		default:
			hosted = append(hosted, tool)
		}
	}
	if len(functions) > 0 {
		raw, err := schemas.MarshalSorted(struct {
			Type  string                  `json:"type"`
			Role  string                  `json:"role"`
			Tools []schemas.ResponsesTool `json:"tools"`
		}{"additional_tools", "developer", functions})
		if err == nil {
			var item schemas.ResponsesMessage
			if schemas.Unmarshal(raw, &item) == nil {
				r.Input.OpenAIResponsesRequestInputArray = append([]schemas.ResponsesMessage{item}, r.Input.OpenAIResponsesRequestInputArray...)
			}
		}
	}
	if len(r.Tools) > 0 && len(functions) == 0 && len(hosted) == 0 {
		r.ToolChoice = nil
	}
	r.Tools = hosted
	return r
}

func validatePlanTools(tools []schemas.ResponsesTool) error {
	for _, tool := range tools {
		switch tool.Type {
		case schemas.ResponsesToolTypeFunction, schemas.ResponsesToolTypeCustom, schemas.ResponsesToolTypeWebSearch, schemas.ResponsesToolTypeWebSearchPreview, schemas.ResponsesToolTypeToolSearch:
		case schemas.ResponsesToolTypeNamespace:
			if tool.ResponsesToolNamespace != nil {
				if err := validatePlanTools(tool.ResponsesToolNamespace.Tools); err != nil {
					return err
				}
			}
		default:
			return fmt.Errorf("ChatGPT plan does not support hosted tool %q", tool.Type)
		}
	}
	return nil
}

func (p *Provider) responseStream(ctx *schemas.BifrostContext, hook schemas.PostHookRunner, final func(context.Context), r *schemas.BifrostResponsesRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	if r != nil && r.Params != nil {
		if r.Params.PreviousResponseID != nil || r.Params.Conversation != nil || (r.Params.Background != nil && *r.Params.Background) {
			return nil, providerUtils.NewBifrostBadRequestError("ChatGPT plan HTTP requests require full input history; stored conversations, previous_response_id and background mode are unsupported")
		}
		if err := validatePlanTools(r.Params.Tools); err != nil {
			return nil, providerUtils.NewBifrostBadRequestError(err.Error())
		}
	}

	if hook == nil {
		hook = identityHook
	}
	if providerUtils.IsLargePayloadPassthroughEnabled(ctx) {
		return nil, providerUtils.NewBifrostBadRequestError("large payload passthrough is not supported for local account providers")
	}
	if r == nil || r.Input == nil {
		return nil, providerUtils.NewBifrostBadRequestError("account inference requires input")
	}
	h, e := p.auth(ctx)
	if e != nil {
		return nil, e
	}
	// Account providers require normalized requests; raw passthrough would bypass their protocol restrictions.
	ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, false)
	wrapped := func(c *schemas.BifrostContext, r *schemas.BifrostResponse, e *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
		if e != nil {
			e.AllowFallbacks = schemas.Ptr(false)
		}
		return hook(c, r, e)
	}
	return openai.HandleOpenAIResponsesStreaming(ctx, p.streamingClient, p.network.BaseURL+"/responses", r, h, p.network.ExtraHeaders, p.network.StreamIdleTimeoutInSeconds, false, false, p.kind, wrapped, nil, p.apiError, p.responseRequest, nil, nil, p.logger, final)
}

func (p *Provider) chatStream(ctx *schemas.BifrostContext, hook schemas.PostHookRunner, final func(context.Context), r *schemas.BifrostChatRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	if r != nil && r.Params != nil && r.Params.ToolChoice != nil && r.Params.ToolChoice.ChatToolChoiceStruct != nil {
		return nil, providerUtils.NewBifrostBadRequestError("CodeBuddy does not support selecting a specific tool; use auto or required")
	}
	if hook == nil {
		hook = identityHook
	}
	if providerUtils.IsLargePayloadPassthroughEnabled(ctx) {
		return nil, providerUtils.NewBifrostBadRequestError("large payload passthrough is not supported for local account providers")
	}
	if r == nil || r.Input == nil {
		return nil, providerUtils.NewBifrostBadRequestError("account inference requires input")
	}
	s, h, e := p.authSession(ctx)
	if e != nil {
		return nil, e
	}
	addCodeBuddyConversationHeaders(h, r)
	postReq := p.chatRequest
	if s.international {
		postReq = p.internationalChatRequest
	}
	ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, false)
	return openai.HandleOpenAIChatCompletionStreaming(ctx, p.streamingClient, p.apiBaseURL(s)+"/chat/completions", r, h, p.network.ExtraHeaders, p.network.StreamIdleTimeoutInSeconds, false, false, p.kind, hook, nil, nil, p.apiError, postReq, nil, nil, p.logger, final)
}

func identityHook(_ *schemas.BifrostContext, r *schemas.BifrostResponse, e *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
	return r, e
}

func (p *Provider) ChatCompletionStream(ctx *schemas.BifrostContext, hook schemas.PostHookRunner, final func(context.Context), _ schemas.Key, r *schemas.BifrostChatRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	if r == nil {
		return nil, providerUtils.NewBifrostBadRequestError("account inference requires input")
	}
	if hook == nil {
		hook = identityHook
	}
	if p.kind == schemas.CodeBuddy {
		return p.chatStream(ctx, hook, final, r)
	}
	if p.kind == schemas.QwenWork {
		return p.qwenChatStream(ctx, hook, final, r)
	}
	if r.Params != nil && len(r.Params.Tools) > 0 {
		hook, final = p.chatToolIndexHooks(hook, final)
	}
	// Responses deltas omit response metadata; retain only these small scalar handles.
	id, model := "", r.Model
	created := 0
	wrap := func(c *schemas.BifrostContext, out *schemas.BifrostResponse, e *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
		if out != nil && out.ResponsesStreamResponse != nil {
			event := out.ResponsesStreamResponse
			if id == "" {
				created = int(time.Now().Unix())
				if event.Response != nil {
					if event.Response.ID != nil {
						id = *event.Response.ID
					}
					if event.Response.Model != "" {
						model = event.Response.Model
					}
					if event.Response.CreatedAt > 0 {
						created = event.Response.CreatedAt
					}
				}
				if id == "" {
					id = "chatcmpl-" + uuid.NewString()
				}
			}
			chat := event.ToBifrostChatResponse()
			chat.ID = id
			chat.Model = model
			chat.Created = created
			out = &schemas.BifrostResponse{ChatResponse: chat}
		}
		return hook(c, out, e)
	}
	return p.responseStream(ctx, wrap, final, r.ToResponsesRequest())
}

// chatToolIndexHooks gives Chat clients dense tool-only indices even when the
// Responses stream includes reasoning or text items. The manager retains the
// map only from the first tool delta until stream finalization, including cancel.
// Requests without tools never construct these hooks or allocate index state.
func (p *Provider) chatToolIndexHooks(hook schemas.PostHookRunner, final func(context.Context)) (schemas.PostHookRunner, func(context.Context)) {
	var state *collector
	var stateID string
	wrap := func(ctx *schemas.BifrostContext, out *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
		if out != nil && out.ChatResponse != nil {
			for i := range out.ChatResponse.Choices {
				choice := &out.ChatResponse.Choices[i]
				if choice.ChatStreamResponseChoice == nil || choice.Delta == nil {
					continue
				}
				for j := range choice.Delta.ToolCalls {
					tool := &choice.Delta.ToolCalls[j]
					if state == nil {
						state = &collector{toolIndices: make(map[uint16]uint16)}
						stateID = p.registerCollector(ctx, state)
					}
					index, ok := state.toolIndices[tool.Index]
					if !ok {
						index = uint16(len(state.toolIndices))
						state.toolIndices[tool.Index] = index
					}
					tool.Index = index
				}
			}
		}
		return hook(ctx, out, err)
	}
	finish := func(ctx context.Context) {
		if stateID != "" {
			p.collectors.Delete(stateID)
		}
		if final != nil {
			final(ctx)
		}
	}
	return wrap, finish
}

func (p *Provider) ResponsesStream(ctx *schemas.BifrostContext, hook schemas.PostHookRunner, final func(context.Context), _ schemas.Key, r *schemas.BifrostResponsesRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	if p.kind == schemas.ChatGPT {
		return p.responseStream(ctx, hook, final, r)
	}
	ctx.SetValue(schemas.BifrostContextKeyIsResponsesToChatCompletionFallback, true)
	if p.kind == schemas.QwenWork {
		return p.qwenChatStream(ctx, hook, final, r.ToChatRequest())
	}
	return p.chatStream(ctx, hook, final, r.ToChatRequest())
}

func (p *Provider) ChatCompletion(ctx *schemas.BifrostContext, _ schemas.Key, r *schemas.BifrostChatRequest) (*schemas.BifrostChatResponse, *schemas.BifrostError) {
	if p.kind == schemas.ChatGPT {
		out, e := p.Responses(ctx, schemas.Key{}, r.ToResponsesRequest())
		if e != nil {
			return nil, e
		}
		return out.ToBifrostChatResponse(), nil
	}
	child, cancel := schemas.NewBifrostContextWithCancel(ctx)
	defer cancel()
	// Keep raw fields intact across the internal collector channel; core strips
	// them for the client after PostLLMHooks (e.g. logging) have seen the error.
	child.SetValue(schemas.BifrostContextKeyDropRawRequestFromClient, false)
	child.SetValue(schemas.BifrostContextKeyDropRawResponseFromClient, false)
	var ch chan *schemas.BifrostStreamChunk
	var e *schemas.BifrostError
	if p.kind == schemas.QwenWork {
		ch, e = p.qwenChatStream(child, identityHook, nil, r)
	} else {
		ch, e = p.chatStream(child, identityHook, nil, r)
	}
	if e != nil {
		return nil, e
	}
	state := newCollector()
	id := p.registerCollector(ctx, state)
	defer p.collectors.Delete(id)
	for chunk := range ch {
		if chunk.BifrostError != nil {
			return nil, chunk.BifrostError
		}
		if chunk.BifrostChatResponse == nil {
			continue
		}
		if err := state.addChat(chunk.BifrostChatResponse); err != nil {
			return nil, providerUtils.NewBifrostOperationError(err.Error(), nil)
		}
	}
	if child.Err() != nil {
		return nil, providerUtils.NewBifrostOperationError("account request cancelled", child.Err())
	}
	return state.chat()
}

func collectorID(ctx *schemas.BifrostContext) string {
	id, _ := ctx.Value(schemas.BifrostContextKeyRequestID).(string)
	if id == "" {
		id = uuid.NewString()
	}
	return id
}

func (p *Provider) Responses(ctx *schemas.BifrostContext, _ schemas.Key, r *schemas.BifrostResponsesRequest) (*schemas.BifrostResponsesResponse, *schemas.BifrostError) {
	if p.kind == schemas.CodeBuddy || p.kind == schemas.QwenWork {
		out, e := p.ChatCompletion(ctx, schemas.Key{}, r.ToChatRequest())
		if e != nil {
			return nil, e
		}
		return out.ToBifrostResponsesResponse(), nil
	}
	child, cancel := schemas.NewBifrostContextWithCancel(ctx)
	defer cancel()
	// Keep raw fields intact across the internal collector channel; core strips
	// them for the client after PostLLMHooks (e.g. logging) have seen the error.
	child.SetValue(schemas.BifrostContextKeyDropRawRequestFromClient, false)
	child.SetValue(schemas.BifrostContextKeyDropRawResponseFromClient, false)
	ch, e := p.responseStream(child, identityHook, nil, r)
	if e != nil {
		return nil, e
	}
	state := newCollector()
	id := p.registerCollector(ctx, state)
	defer p.collectors.Delete(id)
	for chunk := range ch {
		if chunk.BifrostError != nil {
			return nil, chunk.BifrostError
		}
		rs := chunk.BifrostResponsesStreamResponse
		if rs == nil {
			continue
		}
		raw, err := schemas.MarshalSorted(rs)
		if err != nil {
			return nil, providerUtils.NewBifrostOperationError("cannot collect Responses event", err)
		}
		state.bytes += len(raw)
		if state.bytes > maxAggregateBytes {
			return nil, providerUtils.NewBifrostOperationError("account response exceeds 32 MiB aggregation limit", nil)
		}
		if rs.Type == schemas.ResponsesStreamResponseTypeOutputItemDone && rs.Item != nil && rs.OutputIndex != nil {
			state.items[*rs.OutputIndex] = *rs.Item
		}
		if rs.Type == schemas.ResponsesStreamResponseTypeCompleted {
			state.response = rs.Response
			if state.response != nil {
				state.response.ExtraFields = rs.ExtraFields
			}
		}
	}
	if state.response == nil {
		return nil, providerUtils.NewBifrostOperationError("upstream Responses stream did not complete", nil)
	}
	if len(state.items) > 0 {
		indexes := make([]int, 0, len(state.items))
		for i := range state.items {
			indexes = append(indexes, i)
		}
		sort.Ints(indexes)
		state.response.Output = nil
		for _, i := range indexes {
			state.response.Output = append(state.response.Output, state.items[i])
		}
	}
	return state.response, nil
}

// collector owns unary aggregation (at most 32 MiB of serialized events) or a
// streaming tool-index map. Entries are released when their request/stream ends.
type reasoningKey struct {
	choice, index int
	kind          string
}

type collector struct {
	toolIndices map[uint16]uint16
	reasoning   map[reasoningKey]map[string]any
	bytes       int
	response    *schemas.BifrostResponsesResponse
	items       map[int]schemas.ResponsesMessage
	base        map[string]any
	choices     map[int]map[string]any
	tools       map[int]map[int]map[string]any
	finished    bool
}

func newCollector() *collector {
	return &collector{items: map[int]schemas.ResponsesMessage{}, base: map[string]any{}, choices: map[int]map[string]any{}, tools: map[int]map[int]map[string]any{}}
}
func appendText(dst map[string]any, key string, v any) {
	s, ok := v.(string)
	if !ok {
		return
	}
	if s == "" {
		return
	}
	builder, _ := dst[key].(*strings.Builder)
	if builder == nil {
		builder = &strings.Builder{}
		dst[key] = builder
	}
	builder.WriteString(s)
}
func (c *collector) addChat(r *schemas.BifrostChatResponse) error {
	b, err := schemas.MarshalSorted(r)
	if err != nil {
		return err
	}
	c.bytes += len(b)
	if c.bytes > maxAggregateBytes {
		return fmt.Errorf("account response exceeds 32 MiB aggregation limit")
	}
	var raw map[string]any
	if err = sonic.Unmarshal(b, &raw); err != nil {
		return err
	}
	for _, k := range []string{"id", "model", "created", "usage", "service_tier", "system_fingerprint", "extra_fields"} {
		if raw[k] != nil {
			c.base[k] = raw[k]
		}
	}
	choices, _ := raw["choices"].([]any)
	for _, entry := range choices {
		ch, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		idx, _ := ch["index"].(float64)
		i := int(idx)
		choice := c.choices[i]
		if choice == nil {
			choice = map[string]any{"index": i, "message": map[string]any{"role": "assistant"}}
			c.choices[i] = choice
			c.tools[i] = map[int]map[string]any{}
		}
		if ch["finish_reason"] != nil {
			choice["finish_reason"] = ch["finish_reason"]
			c.finished = true
		}
		msg := choice["message"].(map[string]any)
		delta, _ := ch["delta"].(map[string]any)
		for _, key := range []string{"content", "reasoning", "reasoning_content", "refusal"} {
			appendText(msg, key, delta[key])
		}
		if details, ok := delta["reasoning_details"].([]any); ok {
			if c.reasoning == nil {
				c.reasoning = map[reasoningKey]map[string]any{}
			}
			for _, entry := range details {
				node, ok := entry.(map[string]any)
				if !ok {
					continue
				}
				index, _ := node["index"].(float64)
				kind, _ := node["type"].(string)
				key := reasoningKey{i, int(index), kind}
				current := c.reasoning[key]
				if current == nil {
					current = map[string]any{"index": int(index), "type": kind}
					c.reasoning[key] = current
				}
				if node["id"] != nil {
					current["id"] = node["id"]
				}
				for _, field := range []string{"text", "summary", "signature", "data"} {
					appendText(current, field, node[field])
				}
			}
		}
		calls, _ := delta["tool_calls"].([]any)
		for _, v := range calls {
			call, ok := v.(map[string]any)
			if !ok {
				continue
			}
			index, _ := call["index"].(float64)
			tool := c.tools[i][int(index)]
			if tool == nil {
				tool = map[string]any{"type": "function", "function": map[string]any{}}
				c.tools[i][int(index)] = tool
			}
			appendText(tool, "id", call["id"])
			fn, _ := call["function"].(map[string]any)
			dst := tool["function"].(map[string]any)
			appendText(dst, "name", fn["name"])
			appendText(dst, "arguments", fn["arguments"])
		}
	}
	return nil
}
func (c *collector) chat() (*schemas.BifrostChatResponse, *schemas.BifrostError) {
	if !c.finished {
		return nil, providerUtils.NewBifrostOperationError("upstream chat stream did not complete", nil)
	}
	indexes := make([]int, 0, len(c.choices))
	for i := range c.choices {
		indexes = append(indexes, i)
	}
	sort.Ints(indexes)
	choices := make([]any, 0, len(indexes))
	for _, i := range indexes {
		choice := c.choices[i]
		if choice["finish_reason"] == nil {
			return nil, providerUtils.NewBifrostOperationError("upstream chat stream did not complete every choice", nil)
		}
		msg := choice["message"].(map[string]any)
		var detailKeys []reasoningKey
		for key := range c.reasoning {
			if key.choice == i {
				detailKeys = append(detailKeys, key)
			}
		}
		sort.Slice(detailKeys, func(a, b int) bool {
			if detailKeys[a].index != detailKeys[b].index {
				return detailKeys[a].index < detailKeys[b].index
			}
			return detailKeys[a].kind < detailKeys[b].kind
		})
		if len(detailKeys) > 0 {
			details := make([]any, 0, len(detailKeys))
			for _, key := range detailKeys {
				details = append(details, c.reasoning[key])
			}
			msg["reasoning_details"] = details
		}
		ti := make([]int, 0, len(c.tools[i]))
		for idx := range c.tools[i] {
			ti = append(ti, idx)
		}
		sort.Ints(ti)
		if len(ti) > 0 {
			tools := make([]any, 0, len(ti))
			for _, idx := range ti {
				tools = append(tools, c.tools[i][idx])
			}
			msg["tool_calls"] = tools
		}
		choices = append(choices, choice)
	}
	c.base["choices"] = choices
	c.base["object"] = "chat.completion"
	b, err := schemas.MarshalSorted(materialize(c.base))
	if err != nil {
		return nil, providerUtils.NewBifrostOperationError("cannot collect chat response", err)
	}
	var out schemas.BifrostChatResponse
	if err = sonic.Unmarshal(b, &out); err != nil {
		return nil, providerUtils.NewBifrostOperationError("cannot collect chat response", err)
	}
	return &out, nil
}

func materialize(value any) any {
	switch v := value.(type) {
	case *strings.Builder:
		return v.String()
	case map[string]any:
		for k, child := range v {
			v[k] = materialize(child)
		}
		return v
	case []any:
		for i, child := range v {
			v[i] = materialize(child)
		}
		return v
	default:
		return value
	}
}

// Close releases caches, pending login listeners and background check-in without disconnecting the stored account.
func (p *Provider) Close() {
	p.account.close()
	p.InvalidateModels()
	p.client.CloseIdleConnections()
	p.streamingClient.CloseIdleConnections()
	p.account.http.CloseIdleConnections()
}

// A caller-supplied RequestID may repeat; suffix only collisions to keep collectors independent.
func (p *Provider) registerCollector(ctx *schemas.BifrostContext, state *collector) string {
	id := collectorID(ctx)
	if _, loaded := p.collectors.LoadOrStore(id, state); loaded {
		id += "/" + uuid.NewString()
		p.collectors.Store(id, state)
	}
	return id
}
