package localaccount

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/bytedance/sonic"
	"github.com/google/uuid"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/valyala/fasthttp"
)

const (
	qwenWorkDefaultMaxTokens         = 8192
	qwenWorkMaxTokensCap             = 32000
	qwenWorkDefaultFirstByteTimeoutS = 45
	qwenWorkDefaultStreamIdleTimeout = 60
	maxQwenWorkSSEEventBytes         = 8 << 20
	maxQwenWorkBodyUnwrapDepth       = 6
)

var qwenWorkPresetModels = []string{
	"qwork-auto",
	"qwork-lite",
	"qwork-advanced",
	"qwork-ultimate",
	"flash",
	"pro",
	"flagship",
	"economy",
	"qmodel_latest",
	"q35model_preview",
	"qwen3.6-plus",
	"qwen3.7-plus",
	"qwen3.7-max",
	"qwen3.8-max",
	"safety",
}

func stripQwenWorkModelPrefix(model string) string {
	trimmed := strings.TrimSpace(model)
	return strings.TrimPrefix(trimmed, string(schemas.QwenWork)+"/")
}

func (p *Provider) qwenListModels(ctx *schemas.BifrostContext) (*schemas.BifrostListModelsResponse, *schemas.BifrostError) {
	s, err := p.account.authorize(ctx)
	if err != nil {
		return nil, providerUtils.NewConfigurationError(err.Error())
	}
	p.modelMu.Lock()
	defer p.modelMu.Unlock()
	if p.models != nil && p.modelIdentity == s.identity && time.Now().Before(p.modelExpiry) {
		cp := *p.models
		cp.Data = append([]schemas.Model(nil), p.models.Data...)
		return &cp, nil
	}

	out := &schemas.BifrostListModelsResponse{
		Data: make([]schemas.Model, 0, len(qwenWorkPresetModels)),
	}
	for _, id := range qwenWorkPresetModels {
		out.Data = append(out.Data, schemas.Model{
			ID: string(schemas.QwenWork) + "/" + id,
		})
	}
	p.models = out
	p.modelIdentity = s.identity
	p.modelExpiry = time.Now().Add(5 * time.Minute)
	cp := *out
	cp.Data = append([]schemas.Model(nil), out.Data...)
	return &cp, nil
}

func buildQwenWorkEnvelope(r *schemas.BifrostChatRequest) (string, string, error) {
	if r == nil || len(r.Input) == 0 {
		return "", "", errors.New("qwenwork inference requires input messages")
	}
	modelKey := stripQwenWorkModelPrefix(r.Model)
	if modelKey == "" {
		modelKey = "qwork-auto"
	}

	seenToolCalls := make(map[string]bool)
	messages := make([]map[string]any, 0, len(r.Input))
	for _, m := range r.Input {
		role := string(m.Role)
		if m.Role == schemas.ChatMessageRoleDeveloper {
			role = string(schemas.ChatMessageRoleSystem)
		}
		if role == "" {
			role = string(schemas.ChatMessageRoleUser)
		}

		msgObj := map[string]any{
			"role": role,
		}
		if m.Name != nil && *m.Name != "" {
			msgObj["name"] = *m.Name
		}

		if m.Content != nil {
			if m.Content.ContentStr != nil {
				msgObj["content"] = *m.Content.ContentStr
			} else if len(m.Content.ContentBlocks) > 0 {
				msgObj["content"] = m.Content.ContentBlocks
			} else {
				msgObj["content"] = ""
			}
		} else {
			msgObj["content"] = ""
		}

		if m.ChatAssistantMessage != nil && len(m.ChatAssistantMessage.ToolCalls) > 0 {
			toolCalls := make([]map[string]any, 0, len(m.ChatAssistantMessage.ToolCalls))
			for _, tc := range m.ChatAssistantMessage.ToolCalls {
				callID := ""
				if tc.ID != nil {
					callID = strings.TrimSpace(*tc.ID)
				}
				if callID != "" {
					seenToolCalls[callID] = true
				}
				tcType := "function"
				if tc.Type != nil && *tc.Type != "" {
					tcType = *tc.Type
				}
				fnName := ""
				if tc.Function.Name != nil {
					fnName = *tc.Function.Name
				}
				toolCalls = append(toolCalls, map[string]any{
					"id":   callID,
					"type": tcType,
					"function": map[string]any{
						"name":      fnName,
						"arguments": tc.Function.Arguments,
					},
				})
			}
			msgObj["tool_calls"] = toolCalls
		}

		if m.Role == schemas.ChatMessageRoleTool {
			callID := ""
			if m.ChatToolMessage != nil && m.ChatToolMessage.ToolCallID != nil {
				callID = strings.TrimSpace(*m.ChatToolMessage.ToolCallID)
			}
			if callID == "" {
				return "", "", errors.New("tool message missing tool_call_id")
			}
			if !seenToolCalls[callID] {
				return "", "", fmt.Errorf("tool message tool_call_id %q does not match any preceding assistant tool_calls", callID)
			}
			msgObj["tool_call_id"] = callID
		}

		messages = append(messages, msgObj)
	}

	maxTokens := qwenWorkDefaultMaxTokens
	if r.Params != nil && r.Params.MaxCompletionTokens != nil && *r.Params.MaxCompletionTokens > 0 {
		maxTokens = *r.Params.MaxCompletionTokens
	}
	if maxTokens > qwenWorkMaxTokensCap {
		maxTokens = qwenWorkMaxTokensCap
	}

	modelConfig := map[string]any{
		"model": modelKey,
	}
	payload := map[string]any{
		"session_type": "qoder_work",
		"agent_id":     "agent_common",
		"task_id":      "common",
		"business": map[string]any{
			"product": "qoder_work",
			"type":    "agent",
			"version": "1",
		},
		"model":        modelKey,
		"model_config": modelConfig,
		"stream":       true,
		"messages":     messages,
		"max_tokens":   maxTokens,
	}

	if r.Params != nil {
		if len(r.Params.Tools) > 0 {
			tools := make([]schemas.ChatTool, 0, len(r.Params.Tools))
			for _, tool := range r.Params.Tools {
				if strings.HasPrefix(string(tool.Type), "tool_search") {
					continue
				}
				if tool.Function != nil && strings.HasPrefix(tool.Function.Name, "tool_search_tool_") {
					continue
				}
				if tool.Type != "" && tool.Type != schemas.ChatToolTypeFunction {
					continue
				}
				if tool.Function == nil {
					continue
				}
				tool.DeferLoading = nil
				if tool.Type == "" {
					tool.Type = schemas.ChatToolTypeFunction
				}
				tools = append(tools, tool)
			}
			if len(tools) > 0 {
				payload["tools"] = tools
				if r.Params.ToolChoice != nil {
					payload["tool_choice"] = r.Params.ToolChoice
				}
				if r.Params.ParallelToolCalls != nil {
					payload["parallel_tool_calls"] = *r.Params.ParallelToolCalls
				}
			}
		}
		if r.Params.Temperature != nil {
			payload["temperature"] = *r.Params.Temperature
		}
		if r.Params.TopP != nil {
			payload["top_p"] = *r.Params.TopP
		}
		if len(r.Params.Stop) > 0 {
			payload["stop"] = r.Params.Stop
		}
		if r.Params.Seed != nil {
			payload["seed"] = *r.Params.Seed
		}
		if r.Params.ResponseFormat != nil {
			payload["response_format"] = r.Params.ResponseFormat
		}
		if r.Params.Reasoning != nil && r.Params.Reasoning.Effort != nil {
			effort := strings.ToLower(strings.TrimSpace(*r.Params.Reasoning.Effort))
			if effort != "" && effort != "none" && effort != "off" {
				modelConfig["is_reasoning"] = true
				payload["reasoning_effort"] = effort
			}
		}
	}

	raw, err := schemas.MarshalSorted(payload)
	if err != nil {
		return "", "", err
	}
	return string(raw), modelKey, nil
}

func isLoopbackBaseURL(raw string) (*url.URL, bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return nil, false
	}
	host := u.Hostname()
	if strings.EqualFold(host, "localhost") {
		return u, true
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return u, true
	}
	return nil, false
}

func qwenSignBaseAndRewrite(configuredBase, credOrigin string) (signBase string, rewriteTo *url.URL) {
	if configuredBase != "" {
		if u, err := url.Parse(configuredBase); err == nil && u.Scheme == "https" && u.Host != "" {
			return "https://" + u.Host, nil
		}
		if loopU, ok := isLoopbackBaseURL(configuredBase); ok {
			// Pass canonical HTTPS base URL to WASM signer so strict URL validation stays enforced,
			// then rewrite scheme/host to the loopback mock server for offline httptest execution.
			return qwenWorkBaseURL(defaultQwenWorkGatewayHost), loopU
		}
	}
	if credOrigin != "" {
		if u, err := url.Parse(credOrigin); err == nil && u.Scheme == "https" && u.Host != "" {
			return "https://" + u.Host, nil
		}
	}
	return qwenWorkBaseURL(defaultQwenWorkGatewayHost), nil
}

func (p *Provider) signQwenWorkRequest(ctx context.Context, cred *qwenWorkCredSnapshot, modelKey, envelopeJSON string) (string, map[string]string, string, *schemas.BifrostError) {
	signer := p.account.qwenSigner
	if signer == nil {
		return "", nil, "", qwenWasmUnavailableError(QwenWorkWasmStatus{
			Status: QwenWorkWasmMissing,
			Error:  "qwenwork WASM signer is not configured",
		})
	}
	signer.MaybeReload(ctx)
	status := signer.Status()
	if status.Status != QwenWorkWasmReady {
		return "", nil, "", qwenWasmUnavailableError(status)
	}

	signBase, rewriteTo := qwenSignBaseAndRewrite(p.account.qwenBaseOverride, cred.Origin)
	clientVer, releaseVer := signer.Versions()

	signed, err := signer.PrepareInfer(ctx, QwenWorkSignInput{
		UID:            cred.UID,
		Name:           cred.Name,
		Email:          cred.Email,
		AccessToken:    cred.AccessToken,
		OrganizationID: cred.OrganizationID,
		MachineID:      cred.MachineID,
		CosyVersion:    clientVer,
		Endpoint:       signBase,
		ModelKey:       modelKey,
		Source:         "system",
		Body:           envelopeJSON,
	})
	if err != nil {
		// Re-check status in case pool wasn't ready.
		latestSt := signer.Status()
		if latestSt.Status != QwenWorkWasmReady {
			return "", nil, "", qwenWasmUnavailableError(latestSt)
		}
		e := providerUtils.NewBifrostOperationError("qwenwork WASM signing failed: "+redactQwenWorkError(err.Error()), nil)
		e.AllowFallbacks = schemas.Ptr(false)
		return "", nil, "", e
	}

	targetURL := signed.URL
	if rewriteTo != nil {
		parsed, pErr := url.Parse(signed.URL)
		if pErr != nil {
			e := providerUtils.NewBifrostOperationError("invalid signed qwenwork URL", pErr)
			return "", nil, "", e
		}
		parsed.Scheme = rewriteTo.Scheme
		parsed.Host = rewriteTo.Host
		targetURL = parsed.String()
	}

	headers := make(map[string]string, len(signed.Headers)+10)
	for k, v := range signed.Headers {
		headers[k] = v
	}
	if headers["X-Model-Key"] == "" {
		headers["X-Model-Key"] = modelKey
	}
	if headers["X-Model-Source"] == "" {
		headers["X-Model-Source"] = "system"
	}
	headers["X-Request-Id"] = uuid.NewString()
	headers["X-QwenWork-Version"] = clientVer
	headers["X-QwenWork-Release-Version"] = releaseVer
	if build := qwenBuildNumberFromRelease(releaseVer); build != "" {
		headers["X-QwenWork-Build"] = build
	}
	headers["Login-Version"] = "v2"
	if cred.DeviceProfile.UserAgent != "" {
		headers["User-Agent"] = cred.DeviceProfile.UserAgent
	}
	return targetURL, headers, signed.Body, nil
}

func qwenWasmUnavailableError(st QwenWorkWasmStatus) *schemas.BifrostError {
	statusCode := http.StatusServiceUnavailable
	msg := "QwenWork WASM signer is unavailable"
	if st.Status == QwenWorkWasmABIMismatch {
		msg = "检测到 QwenWork 客户端 WASM ABI 变化，请升级 Bifrost 或通过 local_account_config.wasm_path / QWENWORK_WASM_PATH 指定兼容版本"
	} else if st.Status == QwenWorkWasmMissing {
		msg = "未检测到 QwenWork WASM 文件，请安装 QwenWork 客户端或通过 local_account_config.wasm_path / QWENWORK_WASM_PATH 指定路径"
	} else if st.Error != "" {
		msg = "QwenWork WASM 签名器异常: " + redactQwenWorkError(st.Error)
	}
	errType := "qwenwork_wasm_unavailable"
	return &schemas.BifrostError{
		IsBifrostError: true,
		StatusCode:     &statusCode,
		AllowFallbacks: schemas.Ptr(false),
		Error: &schemas.ErrorField{
			Message: msg,
			Type:    &errType,
		},
	}
}

func newQwenCooldownBifrostError(modelKey string, rem time.Duration) *schemas.BifrostError {
	secs := int(rem.Seconds())
	if secs < 1 {
		secs = 1
	}
	statusCode := http.StatusTooManyRequests
	errType := "rate_limit_error"
	code := "model_cooldown"
	return &schemas.BifrostError{
		IsBifrostError: false,
		StatusCode:     &statusCode,
		Error: &schemas.ErrorField{
			Message: fmt.Sprintf("qwenwork model %q is rate-limited; retry after %ds", modelKey, secs),
			Type:    &errType,
			Code:    &code,
		},
	}
}

func parseRetryAfterSeconds(raw string) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	if secs, err := strconv.Atoi(raw); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	return 0
}

func (p *Provider) qwenAPIError(resp *fasthttp.Response) *schemas.BifrostError {
	e := p.apiError(resp)
	if e != nil && e.Error != nil && e.Error.Message != "" {
		e.Error.Message = redactQwenWorkError(e.Error.Message)
	}
	if e != nil && e.Error != nil && e.Error.Message == "" {
		e.Error.Message = redactQwenWorkError(string(resp.Body()))
	}
	return e
}

func (p *Provider) qwenChatStream(ctx *schemas.BifrostContext, hook schemas.PostHookRunner, final func(context.Context), r *schemas.BifrostChatRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	if hook == nil {
		hook = identityHook
	}
	if providerUtils.IsLargePayloadPassthroughEnabled(ctx) {
		return nil, providerUtils.NewBifrostBadRequestError("large payload passthrough is not supported for local account providers")
	}
	if r == nil || len(r.Input) == 0 {
		return nil, providerUtils.NewBifrostBadRequestError("account inference requires input")
	}

	idleTimeout := p.network.StreamIdleTimeoutInSeconds
	if idleTimeout <= 0 {
		idleTimeout = qwenWorkDefaultStreamIdleTimeout
	}
	providerUtils.SetStreamIdleTimeoutIfEmpty(ctx, idleTimeout)

	isResponsesFallback := false
	var responsesStreamState *schemas.ChatToResponsesStreamState
	if v, ok := ctx.Value(schemas.BifrostContextKeyIsResponsesToChatCompletionFallback).(bool); ok && v {
		isResponsesFallback = true
		responsesStreamState = schemas.AcquireChatToResponsesStreamState()
	}
	releaseFallbackState := func() {
		if responsesStreamState != nil {
			schemas.ReleaseChatToResponsesStreamState(responsesStreamState)
			responsesStreamState = nil
		}
	}

	envelopeJSON, modelKey, convErr := buildQwenWorkEnvelope(r)
	if convErr != nil {
		releaseFallbackState()
		return nil, providerUtils.NewBifrostBadRequestError(convErr.Error())
	}

	cred, err := p.account.qwenWorkSession(ctx, false)
	if err != nil {
		releaseFallbackState()
		e := providerUtils.NewConfigurationError(redactQwenWorkError(err.Error()))
		e.AllowFallbacks = schemas.Ptr(false)
		return nil, e
	}

	if cooling, rem := p.account.qwenCooldown.IsCooling(cred.Identity, modelKey); cooling {
		releaseFallbackState()
		return nil, newQwenCooldownBifrostError(modelKey, rem)
	}

	ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, false)

	var resp *fasthttp.Response
	var latency time.Duration
	var startTime time.Time

	for attempt := 0; attempt < 2; attempt++ {
		if attempt == 1 {
			cred, err = p.account.qwenWorkSession(ctx, true)
			if err != nil {
				releaseFallbackState()
				e := providerUtils.NewConfigurationError(redactQwenWorkError(err.Error()))
				e.AllowFallbacks = schemas.Ptr(false)
				return nil, e
			}
		}

		targetURL, headers, signedBody, signErr := p.signQwenWorkRequest(ctx, cred, modelKey, envelopeJSON)
		if signErr != nil {
			releaseFallbackState()
			return nil, signErr
		}

		req := fasthttp.AcquireRequest()
		curResp := fasthttp.AcquireResponse()
		curResp.StreamBody = true

		req.Header.SetMethod(http.MethodPost)
		req.SetRequestURI(targetURL)
		providerUtils.SetExtraHeaders(ctx, req, p.network.ExtraHeaders, nil)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		req.SetBodyString(signedBody)

		activeClient := providerUtils.PrepareResponseStreaming(ctx, p.streamingClient, curResp)
		if activeClient != p.streamingClient {
			req.SetConnectionClose()
		}

		startTime = time.Now()
		doErr := providerUtils.DoStreamingRequest(ctx, activeClient, req, curResp)
		latency = time.Since(startTime)
		fasthttp.ReleaseRequest(req)

		if doErr != nil {
			providerUtils.ReleaseStreamingResponse(ctx, curResp)
			releaseFallbackState()
			if errors.Is(doErr, context.Canceled) {
				return nil, providerUtils.EnrichError(ctx, &schemas.BifrostError{
					IsBifrostError: false,
					Error: &schemas.ErrorField{
						Type:    schemas.Ptr(schemas.RequestCancelled),
						Message: schemas.ErrRequestCancelled,
						Error:   doErr,
					},
				}, []byte(envelopeJSON), nil, false, false, latency)
			}
			if errors.Is(doErr, fasthttp.ErrTimeout) || errors.Is(doErr, context.DeadlineExceeded) {
				return nil, providerUtils.EnrichError(ctx, providerUtils.NewBifrostTimeoutError(schemas.ErrProviderRequestTimedOut, doErr), []byte(envelopeJSON), nil, false, false, latency)
			}
			return nil, providerUtils.EnrichError(ctx, providerUtils.NewBifrostUpstreamConnectionError(schemas.ErrProviderDoRequest, doErr), []byte(envelopeJSON), nil, false, false, latency)
		}

		ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, providerUtils.ExtractProviderResponseHeaders(curResp))

		statusCode := curResp.StatusCode()
		if statusCode == fasthttp.StatusUnauthorized && attempt == 0 {
			tempCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			providerUtils.MaterializeStreamErrorBody(tempCtx, curResp)
			providerUtils.ReleaseStreamingResponse(tempCtx, curResp)
			continue
		}
		if statusCode != fasthttp.StatusOK {
			providerUtils.MaterializeStreamErrorBody(ctx, curResp)
			if statusCode == fasthttp.StatusTooManyRequests {
				retryAfter := parseRetryAfterSeconds(string(curResp.Header.Peek("Retry-After")))
				p.account.qwenCooldown.Note(cred.Identity, modelKey, retryAfter)
			}
			bErr := p.qwenAPIError(curResp)
			providerUtils.ReleaseStreamingResponse(ctx, curResp)
			releaseFallbackState()
			return nil, providerUtils.EnrichError(ctx, bErr, []byte(envelopeJSON), nil, false, false, latency)
		}

		resp = curResp
		break
	}

	if resp == nil {
		releaseFallbackState()
		return nil, providerUtils.NewBifrostOperationError("qwenwork upstream did not produce a response", nil)
	}

	responseChan := make(chan *schemas.BifrostStreamChunk, schemas.DefaultStreamBufferSize)

	go func() {
		defer providerUtils.EnsureStreamFinalizerCalled(ctx, final)
		defer func() {
			if ctx.Err() == context.Canceled {
				providerUtils.HandleStreamCancellation(ctx, hook, responseChan, p.logger, final, []byte(envelopeJSON))
			} else if ctx.Err() == context.DeadlineExceeded {
				providerUtils.HandleStreamTimeout(ctx, hook, responseChan, p.logger, final, []byte(envelopeJSON))
			}
			schemas.ReleaseChatToResponsesStreamState(responsesStreamState)
			providerUtils.CloseStream(ctx, responseChan)
		}()
		defer providerUtils.RecoverStreamPanic(ctx, hook, responseChan, p.logger, final)
		defer providerUtils.ReleaseStreamingResponse(ctx, resp)

		reader, releaseGzip := providerUtils.DecompressStreamBody(resp)
		defer releaseGzip()

		reader, stopIdleTimeout := providerUtils.NewIdleTimeoutReader(reader, resp.BodyStream(), providerUtils.GetStreamIdleTimeout(ctx), ctx)
		defer stopIdleTimeout()

		stopCancellation := providerUtils.SetupStreamCancellation(ctx, resp.BodyStream(), p.logger)
		defer stopCancellation()

		reader, nonSSE := providerUtils.DrainNonSSEStreamReader(resp, reader)
		if nonSSE != nil {
			ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
			providerUtils.ProcessAndSendNonSSEStreamError(ctx, hook, nonSSE, responseChan, p.logger, final)
			return
		}

		br := bufio.NewReaderSize(reader, 8*1024)
		chunkIndex := -1
		usage := &schemas.BifrostLLMUsage{}
		ctx.SetValue(schemas.BifrostContextKeyStreamAccumulatedUsage, usage)

		lastChunkTime := startTime
		var choiceZeroFinishReason *string
		sawFinishReason := false
		forwardedTerminalFinishReason := false
		var messageID string
		modelName := modelKey
		var created int
		var pendingFinalEvent *schemas.BifrostResponsesStreamResponse
		usageSeen := false
		sawDone := false

		for {
			if ctx.Err() != nil {
				return
			}
			rawEvent, readErr := readNextQwenWorkSSEData(br, maxQwenWorkSSEEventBytes)
			if readErr != nil {
				if ctx.Err() != nil {
					return
				}
				if errors.Is(readErr, providerUtils.ErrStreamIdleTimeout) && sawFinishReason {
					ctx.SetValue(schemas.BifrostContextKeyStreamParkedAfterFinish, true)
					break
				}
				if readErr != io.EOF {
					ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
					providerUtils.ProcessAndSendError(ctx, hook, readErr, responseChan, p.logger, final)
					return
				}
				ctx.SetValue(schemas.BifrostContextKeyStreamBodyExhausted, true)
				break
			}

			unwrapped, isDone, unwrapErr := unwrapQwenWorkPayload(rawEvent)
			if unwrapErr != nil {
				ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
				providerUtils.ProcessAndSendBifrostError(ctx, hook, providerUtils.NewBifrostOperationError(redactQwenWorkError(unwrapErr.Error()), nil), responseChan, p.logger, final)
				return
			}
			if isDone {
				sawDone = true
				break
			}
			if len(unwrapped) == 0 {
				continue
			}

			if streamErr := parseQwenWorkSSEError(unwrapped); streamErr != nil {
				ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
				providerUtils.ProcessAndSendBifrostError(ctx, hook, providerUtils.EnrichError(ctx, streamErr, []byte(envelopeJSON), nil, false, false, latency), responseChan, p.logger, final)
				return
			}

			var response schemas.BifrostChatResponse
			if umErr := sonic.Unmarshal(unwrapped, &response); umErr != nil {
				p.logger.Warn("Failed to parse QwenWork stream response: %v", umErr)
				continue
			}

			response.Usage.PreserveTokenCountZeros(unwrapped, "usage.prompt_tokens", "usage.completion_tokens")
			if response.Choices == nil {
				response.Choices = []schemas.BifrostResponseChoice{}
			}
			response.Usage.NormalizeReasoningTokens()
			for i := range response.Choices {
				if response.Choices[i].ChatStreamResponseChoice != nil {
					response.Choices[i].ChatNonStreamResponseChoice = nil
				}
			}

			if response.Model != "" {
				modelName = response.Model
			}
			if response.ID != "" && messageID == "" {
				messageID = response.ID
			}
			if response.Created != 0 && created == 0 {
				created = response.Created
			}

			if isResponsesFallback {
				for i := range response.Choices {
					if response.Choices[i].FinishReason != nil && *response.Choices[i].FinishReason != "" {
						sawFinishReason = true
					}
				}
				if response.Usage != nil {
					usageSeen = true
					mergeQwenWorkUsage(usage, response.Usage)
				}
				spreadResponses := response.ToBifrostResponsesStreamResponse(responsesStreamState)
				for _, ev := range spreadResponses {
					if ev.Type == schemas.ResponsesStreamResponseTypeError {
						bErr := &schemas.BifrostError{
							Type:           schemas.Ptr(string(schemas.ResponsesStreamResponseTypeError)),
							IsBifrostError: false,
							Error:          &schemas.ErrorField{},
						}
						if ev.Message != nil {
							bErr.Error.Message = redactQwenWorkError(*ev.Message)
						}
						if ev.Param != nil {
							bErr.Error.Param = *ev.Param
						}
						if ev.Code != nil {
							bErr.Error.Code = ev.Code
						}
						ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
						providerUtils.ProcessAndSendBifrostError(ctx, hook, providerUtils.EnrichError(ctx, bErr, []byte(envelopeJSON), nil, false, false, latency), responseChan, p.logger, final)
						return
					}
					ev.ExtraFields.ChunkIndex = ev.SequenceNumber
					ev.ExtraFields.ConvertedRequestType = schemas.ChatCompletionRequest
					if ev.Type == schemas.ResponsesStreamResponseTypeCompleted || ev.Type == schemas.ResponsesStreamResponseTypeIncomplete {
						pendingFinalEvent = ev
						continue
					}
					ev.ExtraFields.Latency = time.Since(lastChunkTime).Milliseconds()
					lastChunkTime = time.Now()
					providerUtils.ProcessAndSendResponse(ctx, hook, providerUtils.GetBifrostResponseForStreamResponse(nil, nil, ev, nil, nil, nil), responseChan, final)
				}
				continue
			}

			if response.Usage != nil {
				mergeQwenWorkUsage(usage, response.Usage)
				response.Usage = nil
			}
			if len(response.Choices) == 0 {
				continue
			}

			forwardEvent := false
			choiceZeroFinishedInEvent := false
			for i := range response.Choices {
				choice := &response.Choices[i]
				choiceFinished := choice.FinishReason != nil && *choice.FinishReason != ""
				if choiceFinished {
					sawFinishReason = true
					if choice.Index == 0 {
						choiceZeroFinishReason = choice.FinishReason
						choiceZeroFinishedInEvent = true
					}
				}
				if qwenChoiceCarriesDelta(choice) || (choiceFinished && choice.Index != 0) {
					forwardEvent = true
				}
			}

			if forwardEvent {
				if choiceZeroFinishedInEvent {
					forwardedTerminalFinishReason = true
				}
				chunkIndex++
				response.ExtraFields.ChunkIndex = chunkIndex
				response.ExtraFields.Latency = time.Since(lastChunkTime).Milliseconds()
				lastChunkTime = time.Now()
				providerUtils.ProcessAndSendResponse(ctx, hook, providerUtils.GetBifrostResponseForStreamResponse(nil, &response, nil, nil, nil, nil), responseChan, final)
			}
		}

		if !sawFinishReason {
			msg := "upstream QwenWork stream terminated before finish_reason"
			if sawDone {
				msg = "upstream QwenWork stream terminated with [DONE] before finish_reason"
			}
			ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
			providerUtils.ProcessAndSendBifrostError(ctx, hook, providerUtils.NewBifrostOperationError(msg, nil), responseChan, p.logger, final)
			return
		}

		if isResponsesFallback {
			if pendingFinalEvent != nil {
				if usageSeen && pendingFinalEvent.Response != nil {
					pendingFinalEvent.Response.Usage = usage.ToResponsesResponseUsage()
				}
				pendingFinalEvent.ExtraFields.Latency = time.Since(startTime).Milliseconds()
				ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
				providerUtils.ProcessAndSendResponse(ctx, hook, providerUtils.GetBifrostResponseForStreamResponse(nil, nil, pendingFinalEvent, nil, nil, nil), responseChan, final)
			}
			return
		}

		finalFinishReason := choiceZeroFinishReason
		if forwardedTerminalFinishReason {
			finalFinishReason = nil
		}
		finalResp := providerUtils.CreateBifrostChatCompletionChunkResponse(messageID, usage, finalFinishReason, chunkIndex, modelName, created)
		finalResp.ExtraFields.Latency = time.Since(startTime).Milliseconds()
		ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
		providerUtils.ProcessAndSendResponse(ctx, hook, providerUtils.GetBifrostResponseForStreamResponse(nil, finalResp, nil, nil, nil, nil), responseChan, final)
	}()

	return responseChan, nil
}

func readNextQwenWorkSSEData(br *bufio.Reader, maxBytes int) ([]byte, error) {
	for {
		line, err := readBoundedLine(br, maxBytes)
		if err != nil && err != io.EOF {
			return nil, err
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			if err == io.EOF {
				return nil, io.EOF
			}
			continue
		}
		if trimmed[0] == ':' {
			if err == io.EOF {
				return nil, io.EOF
			}
			continue
		}
		if bytes.HasPrefix(trimmed, []byte("data:")) {
			payload := bytes.TrimSpace(trimmed[len("data:"):])
			if len(payload) == 0 {
				if err == io.EOF {
					return nil, io.EOF
				}
				continue
			}
			return payload, nil
		}
		if err == io.EOF {
			return nil, io.EOF
		}
	}
}

func readBoundedLine(br *bufio.Reader, maxBytes int) ([]byte, error) {
	var buf []byte
	for {
		frag, err := br.ReadSlice('\n')
		if len(buf)+len(frag) > maxBytes {
			return nil, fmt.Errorf("qwenwork SSE event exceeds %d bytes limit", maxBytes)
		}
		if err == bufio.ErrBufferFull {
			buf = append(buf, frag...)
			continue
		}
		if len(buf) > 0 {
			buf = append(buf, frag...)
			return buf, err
		}
		cp := make([]byte, len(frag))
		copy(cp, frag)
		return cp, err
	}
}

func unwrapQwenWorkPayload(raw []byte) ([]byte, bool, error) {
	cur := bytes.TrimSpace(raw)
	if len(cur) == 0 {
		return nil, false, nil
	}
	if bytes.Equal(cur, []byte("[DONE]")) {
		return nil, true, nil
	}

	for depth := 0; depth <= maxQwenWorkBodyUnwrapDepth; depth++ {
		if bytes.Equal(cur, []byte("[DONE]")) {
			return nil, true, nil
		}
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(cur, &obj); err != nil {
			// Non-JSON payload after unwrapping (e.g. unexpected plain text)
			return cur, false, nil
		}
		bodyRaw, hasBody := obj["body"]
		if !hasBody {
			return cur, false, nil
		}
		if depth == maxQwenWorkBodyUnwrapDepth {
			return nil, false, fmt.Errorf("qwenwork SSE body nesting exceeds %d levels", maxQwenWorkBodyUnwrapDepth)
		}
		trimmedBody := bytes.TrimSpace(bodyRaw)
		if len(trimmedBody) == 0 || bytes.Equal(trimmedBody, []byte("null")) {
			return nil, false, nil
		}
		if trimmedBody[0] == '"' {
			var innerStr string
			if err := json.Unmarshal(trimmedBody, &innerStr); err != nil {
				return nil, false, fmt.Errorf("invalid nested qwenwork SSE body string: %w", err)
			}
			inner := bytes.TrimSpace([]byte(innerStr))
			if len(inner) == 0 {
				return nil, false, nil
			}
			cur = inner
			continue
		}
		cur = trimmedBody
	}
	return cur, false, nil
}

func parseQwenWorkSSEError(data []byte) *schemas.BifrostError {
	if errorNode, _ := sonic.Get(data, "error"); errorNode.Exists() {
		var bifrostErr schemas.BifrostError
		if err := sonic.Unmarshal(data, &bifrostErr); err == nil && bifrostErr.Error != nil && bifrostErr.Error.Message != "" {
			bifrostErr.Error.Message = redactQwenWorkError(bifrostErr.Error.Message)
			return &bifrostErr
		}
		var rawErr struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(data, &rawErr) == nil && rawErr.Error != "" {
			return providerUtils.NewBifrostOperationError(redactQwenWorkError(rawErr.Error), nil)
		}
	}

	var codeCheck struct {
		Code    int             `json:"code"`
		Message string          `json:"message"`
		Msg     string          `json:"msg"`
		Choices json.RawMessage `json:"choices"`
	}
	if json.Unmarshal(data, &codeCheck) == nil && codeCheck.Code != 0 && len(codeCheck.Choices) == 0 {
		msg := codeCheck.Message
		if msg == "" {
			msg = codeCheck.Msg
		}
		if msg == "" {
			msg = fmt.Sprintf("upstream error code %d", codeCheck.Code)
		}
		return providerUtils.NewBifrostOperationError(redactQwenWorkError(msg), nil)
	}
	return nil
}

func mergeQwenWorkUsage(dst, src *schemas.BifrostLLMUsage) {
	if dst == nil || src == nil {
		return
	}
	dst.PromptTokensExplicitZero = dst.PromptTokensExplicitZero || src.PromptTokensExplicitZero
	dst.CompletionTokensExplicitZero = dst.CompletionTokensExplicitZero || src.CompletionTokensExplicitZero
	if src.PromptTokens > dst.PromptTokens {
		dst.PromptTokens = src.PromptTokens
	}
	if src.CompletionTokens > dst.CompletionTokens {
		dst.CompletionTokens = src.CompletionTokens
	}
	if src.TotalTokens > dst.TotalTokens {
		dst.TotalTokens = src.TotalTokens
	}
	if calc := dst.PromptTokens + dst.CompletionTokens; calc > dst.TotalTokens {
		dst.TotalTokens = calc
	}
	if src.PromptTokensDetails != nil {
		dst.PromptTokensDetails = src.PromptTokensDetails
	}
	if src.CompletionTokensDetails != nil {
		dst.CompletionTokensDetails = src.CompletionTokensDetails
	}
	if src.Cost != nil {
		dst.Cost = src.Cost
	}
}

func qwenChoiceCarriesDelta(choice *schemas.BifrostResponseChoice) bool {
	if choice == nil || choice.ChatStreamResponseChoice == nil || choice.Delta == nil {
		return false
	}
	d := choice.Delta
	return d.Role != nil ||
		d.Content != nil ||
		d.Refusal != nil ||
		d.Reasoning != nil ||
		len(d.ReasoningDetails) > 0 ||
		len(d.ToolCalls) > 0 ||
		len(d.Images) > 0 ||
		d.Audio != nil
}
