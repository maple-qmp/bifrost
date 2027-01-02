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
	"slices"
	"sort"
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
	qwenWorkDefaultMaxInputTokens    = 200000
	qwenWorkDefaultFirstByteTimeoutS = 45
	qwenWorkDefaultStreamIdleTimeout = 60
	maxQwenWorkSSEEventBytes         = 8 << 20
	maxQwenWorkBodyUnwrapDepth       = 6
	maxQwenWorkEventlessPreviewBytes = 2048
	qwenWorkChatModesPath            = "/api/desktop/chat-modes"
	qwenWorkModelCacheTTL            = 5 * time.Minute
	maxQwenWorkCatalogModels         = 4096
)

var qwenWorkPresetModels = []string{
	"flash",
	"pro",
	"qwen4-max",
	"qwen3.8-max-preview",
	"qwen3.8-flash",
	"deepseek-flash",
	"deepseek-v4-pro",
	"glm-5.4",
	"glm-5.3",
	"glm-5.3-flash",
	"kimi-k3.1-pro",
	"kimi-k3.2-flash",
	"ling-3.1-flash",
	"minimax-m4",
	"minimax-m3.1-flash",
	"step-5",
}

var qwenWorkSupportedParameters = []string{
	"max_tokens",
	"temperature",
	"top_p",
	"stop",
	"seed",
	"tools",
	"tool_choice",
	"parallel_tool_calls",
	"response_format",
	"reasoning",
}

func stripQwenWorkModelPrefix(model string) string {
	trimmed := strings.TrimSpace(model)
	return strings.TrimPrefix(trimmed, string(schemas.QwenWork)+"/")
}

func qwenWorkPresetModelsResponse() *schemas.BifrostListModelsResponse {
	out := &schemas.BifrostListModelsResponse{
		Data: make([]schemas.Model, 0, len(qwenWorkPresetModels)),
	}
	for _, id := range qwenWorkPresetModels {
		out.Data = append(out.Data, schemas.Model{
			ID:              string(schemas.QwenWork) + "/" + id,
			OwnedBy:         schemas.Ptr(string(schemas.QwenWork)),
			MaxOutputTokens: schemas.Ptr(qwenWorkMaxTokensCap),
		})
	}
	return out
}

func cloneStringPtr(p *string) *string {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneIntPtr(p *int) *int {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneBoolPtr(p *bool) *bool {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneModel(m schemas.Model) schemas.Model {
	m.CanonicalSlug = cloneStringPtr(m.CanonicalSlug)
	m.Name = cloneStringPtr(m.Name)
	m.NormalizedName = cloneStringPtr(m.NormalizedName)
	m.Alias = cloneStringPtr(m.Alias)
	m.ShutdownDate = cloneStringPtr(m.ShutdownDate)
	m.Description = cloneStringPtr(m.Description)
	m.OwnedBy = cloneStringPtr(m.OwnedBy)
	m.HuggingFaceID = cloneStringPtr(m.HuggingFaceID)
	m.ContextLength = cloneIntPtr(m.ContextLength)
	m.MaxInputTokens = cloneIntPtr(m.MaxInputTokens)
	m.MaxOutputTokens = cloneIntPtr(m.MaxOutputTokens)
	if m.Created != nil {
		v := *m.Created
		m.Created = &v
	}
	if m.Architecture != nil {
		arch := *m.Architecture
		arch.Modality = cloneStringPtr(arch.Modality)
		arch.Tokenizer = cloneStringPtr(arch.Tokenizer)
		arch.InstructType = cloneStringPtr(arch.InstructType)
		if arch.InputModalities != nil {
			arch.InputModalities = append([]string(nil), arch.InputModalities...)
		}
		if arch.OutputModalities != nil {
			arch.OutputModalities = append([]string(nil), arch.OutputModalities...)
		}
		m.Architecture = &arch
	}
	if m.Reasoning != nil {
		r := *m.Reasoning
		r.Mandatory = cloneBoolPtr(r.Mandatory)
		r.DefaultEnabled = cloneBoolPtr(r.DefaultEnabled)
		r.DefaultEffort = cloneStringPtr(r.DefaultEffort)
		if r.SupportedEfforts != nil {
			r.SupportedEfforts = append([]string(nil), r.SupportedEfforts...)
		}
		m.Reasoning = &r
	}
	if m.Pricing != nil {
		pr := *m.Pricing
		pr.Prompt = cloneStringPtr(pr.Prompt)
		pr.Completion = cloneStringPtr(pr.Completion)
		pr.Request = cloneStringPtr(pr.Request)
		pr.Image = cloneStringPtr(pr.Image)
		pr.WebSearch = cloneStringPtr(pr.WebSearch)
		pr.InternalReasoning = cloneStringPtr(pr.InternalReasoning)
		pr.InputCacheRead = cloneStringPtr(pr.InputCacheRead)
		pr.InputCacheWrite = cloneStringPtr(pr.InputCacheWrite)
		m.Pricing = &pr
	}
	if m.SupportedParameters != nil {
		m.SupportedParameters = append([]string(nil), m.SupportedParameters...)
	}
	if m.SupportedMethods != nil {
		m.SupportedMethods = append([]string(nil), m.SupportedMethods...)
	}
	if m.AdditionalAttributes != nil {
		attrs := make(map[string]string, len(m.AdditionalAttributes))
		for k, v := range m.AdditionalAttributes {
			attrs[k] = v
		}
		m.AdditionalAttributes = attrs
	}
	return m
}

func cloneBifrostListModelsResponse(src *schemas.BifrostListModelsResponse) *schemas.BifrostListModelsResponse {
	if src == nil {
		return nil
	}
	cp := *src
	if src.Data != nil {
		cp.Data = make([]schemas.Model, len(src.Data))
		for i, m := range src.Data {
			cp.Data[i] = cloneModel(m)
		}
	}
	return &cp
}

func pickQwenLocalizedText(m map[string]string) string {
	if len(m) == 0 {
		return ""
	}
	if v := strings.TrimSpace(m["zh"]); v != "" {
		return v
	}
	if v := strings.TrimSpace(m["en"]); v != "" {
		return v
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if v := strings.TrimSpace(m[k]); v != "" {
			return v
		}
	}
	return ""
}

func isJSONNull(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null"))
}

func jsonStringValue(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '"' {
		return ""
	}
	var s string
	if json.Unmarshal(trimmed, &s) != nil {
		return ""
	}
	return strings.TrimSpace(s)
}

func jsonFirstString(m map[string]json.RawMessage, keys ...string) string {
	for _, k := range keys {
		if v := jsonStringValue(m[k]); v != "" {
			return v
		}
	}
	return ""
}

func jsonBoolValue(raw json.RawMessage) (bool, bool) {
	trimmed := bytes.TrimSpace(raw)
	switch {
	case bytes.Equal(trimmed, []byte("true")):
		return true, true
	case bytes.Equal(trimmed, []byte("false")):
		return false, true
	default:
		return false, false
	}
}

func parseJSONArray(raw json.RawMessage) ([]json.RawMessage, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return nil, false
	}
	var items []json.RawMessage
	if json.Unmarshal(trimmed, &items) != nil {
		return nil, false
	}
	return items, true
}

func pickQwenLocalizedRaw(raw json.RawMessage) string {
	if isJSONNull(raw) {
		return ""
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil || len(obj) == 0 {
		return ""
	}
	localized := make(map[string]string, len(obj))
	for k, v := range obj {
		if s := jsonStringValue(v); s != "" {
			localized[k] = s
		}
	}
	return pickQwenLocalizedText(localized)
}

type qwenContextTier struct {
	IsDefault    json.RawMessage `json:"is_default"`
	IsDefaultAlt json.RawMessage `json:"isDefault"`
	TokenCount   json.RawMessage `json:"token_count"`
	TokenCountC  json.RawMessage `json:"tokenCount"`
}

func (t qwenContextTier) isDefault() bool {
	if b, ok := jsonBoolValue(t.IsDefault); ok {
		return b
	}
	if b, ok := jsonBoolValue(t.IsDefaultAlt); ok {
		return b
	}
	return false
}

func (t qwenContextTier) tokenCount() int {
	if v := int(parseFlexibleInt64(t.TokenCount)); v > 0 {
		return v
	}
	if v := int(parseFlexibleInt64(t.TokenCountC)); v > 0 {
		return v
	}
	return 0
}

func readQwenDefaultContextTokens(raw json.RawMessage) int {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return 0
	}
	if items, ok := parseJSONArray(trimmed); ok {
		for _, elem := range items {
			var tier qwenContextTier
			if json.Unmarshal(elem, &tier) == nil && tier.isDefault() {
				if tok := tier.tokenCount(); tok > 0 {
					return tok
				}
			}
		}
		return 0
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(trimmed, &obj) != nil {
		return 0
	}
	for _, key := range []string{"available_context_windows", "availableContextWindows", "options", "values"} {
		if sub, ok := obj[key]; ok {
			if tok := readQwenDefaultContextTokens(sub); tok > 0 {
				return tok
			}
		}
	}
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		var tier qwenContextTier
		if json.Unmarshal(obj[k], &tier) == nil && tier.isDefault() {
			if tok := tier.tokenCount(); tok > 0 {
				return tok
			}
		}
	}
	return 0
}

func firstPositiveInt(vals ...int) int {
	for _, v := range vals {
		if v > 0 {
			return v
		}
	}
	return 0
}

type qwenChatModesEnvelope struct {
	Catalog        json.RawMessage `json:"catalog"`
	Scenes         json.RawMessage `json:"scenes"`
	Qwork          json.RawMessage `json:"qwork"`
	ByokEnterprise json.RawMessage `json:"byok_enterprise"`
	Data           json.RawMessage `json:"data"`
}

func extractQwenCatalogItems(env qwenChatModesEnvelope) ([]json.RawMessage, bool) {
	if items, ok := parseJSONArray(env.Catalog); ok {
		return items, true
	}
	if !isJSONNull(env.Scenes) {
		var scenes map[string]json.RawMessage
		if json.Unmarshal(env.Scenes, &scenes) == nil && scenes != nil {
			qworkItems, hasQwork := parseJSONArray(scenes["qwork"])
			byokItems, hasByok := parseJSONArray(scenes["byok_enterprise"])
			if hasQwork || hasByok {
				combined := make([]json.RawMessage, 0, len(qworkItems)+len(byokItems))
				combined = append(combined, qworkItems...)
				combined = append(combined, byokItems...)
				return combined, true
			}
		}
	}
	qworkItems, hasQwork := parseJSONArray(env.Qwork)
	byokItems, hasByok := parseJSONArray(env.ByokEnterprise)
	if hasQwork || hasByok {
		combined := make([]json.RawMessage, 0, len(qworkItems)+len(byokItems))
		combined = append(combined, qworkItems...)
		combined = append(combined, byokItems...)
		return combined, true
	}
	return nil, false
}

func mergeQwenServerModel(rawMap map[string]json.RawMessage) map[string]json.RawMessage {
	srvRaw := rawMap["server_model"]
	if isJSONNull(srvRaw) {
		srvRaw = rawMap["serverModel"]
	}
	if isJSONNull(srvRaw) {
		return rawMap
	}
	var srvMap map[string]json.RawMessage
	if json.Unmarshal(srvRaw, &srvMap) != nil || len(srvMap) == 0 {
		return rawMap
	}
	merged := make(map[string]json.RawMessage, len(srvMap)+len(rawMap))
	for k, v := range srvMap {
		merged[k] = v
	}
	for k, v := range rawMap {
		if !isJSONNull(v) {
			merged[k] = v
		}
	}
	return merged
}

func jsonProviderName(m map[string]json.RawMessage) string {
	if p := jsonFirstString(m, "model_provider", "modelProvider", "provider", "provider_name", "vendor", "vendor_name"); p != "" {
		return p
	}
	for _, key := range []string{"provider", "vendor"} {
		raw := bytes.TrimSpace(m[key])
		if len(raw) > 0 && raw[0] == '{' {
			var obj map[string]json.RawMessage
			if json.Unmarshal(raw, &obj) == nil {
				if name := jsonStringValue(obj["name"]); name != "" {
					return name
				}
			}
		}
	}
	if src := jsonStringValue(m["source"]); src != "" && src != "system" {
		return src
	}
	return string(schemas.QwenWork)
}

func jsonStringSliceValue(raw json.RawMessage) []string {
	elems, ok := parseJSONArray(raw)
	if !ok || len(elems) == 0 {
		return nil
	}
	out := make([]string, 0, len(elems))
	for _, elem := range elems {
		if s := jsonStringValue(elem); s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func jsonNestedObject(m map[string]json.RawMessage, key string) map[string]json.RawMessage {
	raw := bytes.TrimSpace(m[key])
	if len(raw) == 0 || raw[0] != '{' {
		return nil
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil || len(obj) == 0 {
		return nil
	}
	return obj
}

func readNestedMaxOutputTokens(m map[string]json.RawMessage) int {
	readObj := func(obj map[string]json.RawMessage) int {
		if obj == nil {
			return 0
		}
		return firstPositiveInt(
			int(parseFlexibleInt64(obj["max_output_tokens"])),
			int(parseFlexibleInt64(obj["maxOutputTokens"])),
			int(parseFlexibleInt64(obj["max_completion_tokens"])),
			int(parseFlexibleInt64(obj["maxCompletionTokens"])),
			int(parseFlexibleInt64(obj["max_tokens"])),
			int(parseFlexibleInt64(obj["maxTokens"])),
		)
	}
	if v := readObj(m); v > 0 {
		return v
	}
	for _, nestedKey := range []string{"context_config", "contextConfig", "limits", "capabilities"} {
		if v := readObj(jsonNestedObject(m, nestedKey)); v > 0 {
			return v
		}
	}
	return 0
}

func parseModelArchitectureHint(m map[string]json.RawMessage) *schemas.Architecture {
	check := func(obj map[string]json.RawMessage) *schemas.Architecture {
		if obj == nil {
			return nil
		}
		inMods := jsonStringSliceValue(obj["input_modalities"])
		if len(inMods) == 0 {
			inMods = jsonStringSliceValue(obj["inputModalities"])
		}
		outMods := jsonStringSliceValue(obj["output_modalities"])
		if len(outMods) == 0 {
			outMods = jsonStringSliceValue(obj["outputModalities"])
		}
		hasVision := false
		for _, k := range []string{"is_vl", "isVL", "supports_vision", "supportsVision", "vision"} {
			if b, ok := jsonBoolValue(obj[k]); ok {
				hasVision = b
				break
			}
		}
		// Treat false/absent vision booleans without explicit input_modalities as unknown
		// so catalog enrichment can backfill vision metadata on upstream false negatives.
		if len(inMods) == 0 && !hasVision {
			return nil
		}
		if len(inMods) == 0 {
			inMods = []string{"text", "image"}
		} else if hasVision && !slices.Contains(inMods, "image") {
			inMods = append(inMods, "image")
		}
		if len(outMods) == 0 {
			outMods = []string{"text"}
		}
		modality := strings.Join(inMods, "+") + "->" + strings.Join(outMods, "+")
		return &schemas.Architecture{
			Modality:         schemas.Ptr(modality),
			InputModalities:  inMods,
			OutputModalities: outMods,
		}
	}
	if arch := check(m); arch != nil {
		return arch
	}
	return check(jsonNestedObject(m, "capabilities"))
}

func parseModelReasoningHint(m map[string]json.RawMessage) *schemas.ModelReasoning {
	check := func(obj map[string]json.RawMessage) *schemas.ModelReasoning {
		if obj == nil {
			return nil
		}
		for _, k := range []string{"is_reasoning", "isReasoning", "supports_reasoning", "supportsReasoning", "thinking"} {
			if b, ok := jsonBoolValue(obj[k]); ok && b {
				efforts := jsonStringSliceValue(obj["reasoning_effort_levels"])
				if len(efforts) == 0 {
					efforts = jsonStringSliceValue(obj["supported_efforts"])
				}
				return &schemas.ModelReasoning{
					DefaultEnabled:   schemas.Ptr(true),
					SupportedEfforts: efforts,
				}
			}
		}
		return nil
	}
	if r := check(m); r != nil {
		return r
	}
	return check(jsonNestedObject(m, "capabilities"))
}

func qwenDescriptionImpliesVision(desc string) bool {
	return strings.Contains(desc, "图片") || strings.Contains(desc, "多模态") || strings.Contains(desc, "视觉")
}

func hasQwenRequestImageContent(messages []schemas.ChatMessage) bool {
	for _, m := range messages {
		if m.Content == nil {
			continue
		}
		for _, blk := range m.Content.ContentBlocks {
			if blk.Type == schemas.ChatContentBlockTypeImage || blk.ImageURLStruct != nil {
				return true
			}
		}
	}
	return false
}

func parseQwenWorkChatModes(raw []byte) ([]schemas.Model, error) {
	var env qwenChatModesEnvelope
	if json.Unmarshal(raw, &env) != nil {
		return nil, errors.New("invalid qwenwork chat-modes JSON")
	}
	rawItems, found := extractQwenCatalogItems(env)
	if !found && !isJSONNull(env.Data) {
		unwrapped := unwrapQwenNestedData(raw)
		var inner qwenChatModesEnvelope
		if json.Unmarshal(unwrapped, &inner) == nil {
			rawItems, found = extractQwenCatalogItems(inner)
		}
	}
	if !found {
		return nil, errors.New("qwenwork chat-modes response missing catalog")
	}

	out := make([]schemas.Model, 0, min(len(rawItems), maxQwenWorkCatalogModels))
	seen := make(map[string]bool, len(rawItems))
	for _, rawItem := range rawItems {
		var rawMap map[string]json.RawMessage
		if json.Unmarshal(rawItem, &rawMap) != nil || rawMap == nil {
			continue
		}
		item := mergeQwenServerModel(rawMap)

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

		key := stripQwenWorkModelPrefix(jsonFirstString(item, "key", "model_key", "value", "id"))
		if key == "" || strings.ContainsAny(key, "\r\n\x00") || seen[key] {
			continue
		}
		if len(out) >= maxQwenWorkCatalogModels {
			break
		}
		seen[key] = true

		var i18nName, i18nDesc string
		if !isJSONNull(item["i18n"]) {
			var i18nMap map[string]json.RawMessage
			if json.Unmarshal(item["i18n"], &i18nMap) == nil && i18nMap != nil {
				i18nName = firstNonEmptyString(
					pickQwenLocalizedRaw(i18nMap["display_name"]),
					pickQwenLocalizedRaw(i18nMap["displayName"]),
				)
				i18nDesc = pickQwenLocalizedRaw(i18nMap["description"])
			}
		}
		displayName := firstNonEmptyString(
			jsonFirstString(item, "display_name", "displayName", "name"),
			i18nName,
		)
		description := firstNonEmptyString(
			jsonStringValue(item["description"]),
			i18nDesc,
		)

		tierCtx := firstPositiveInt(
			readQwenDefaultContextTokens(item["context_config"]),
			readQwenDefaultContextTokens(item["contextConfig"]),
		)
		maxInput := firstPositiveInt(
			int(parseFlexibleInt64(item["max_input_tokens"])),
			int(parseFlexibleInt64(item["maxInputTokens"])),
			tierCtx,
		)
		ctxLen := firstPositiveInt(
			int(parseFlexibleInt64(item["default_context_window"])),
			int(parseFlexibleInt64(item["defaultContextWindow"])),
			tierCtx,
			maxInput,
		)
		maxOutput := readNestedMaxOutputTokens(item)
		if maxOutput <= 0 {
			maxOutput = qwenWorkMaxTokensCap
		}

		ownedBy := jsonProviderName(item)

		model := schemas.Model{
			ID:              string(schemas.QwenWork) + "/" + key,
			OwnedBy:         schemas.Ptr(ownedBy),
			MaxOutputTokens: schemas.Ptr(maxOutput),
		}
		if displayName != "" {
			model.Name = schemas.Ptr(displayName)
		}
		if description != "" {
			model.Description = schemas.Ptr(description)
		}
		if ctxLen > 0 {
			model.ContextLength = schemas.Ptr(ctxLen)
		}
		if maxInput > 0 {
			model.MaxInputTokens = schemas.Ptr(maxInput)
		}
		if arch := parseModelArchitectureHint(item); arch != nil {
			model.Architecture = arch
		} else if qwenDescriptionImpliesVision(description) {
			model.Architecture = &schemas.Architecture{
				Modality:         schemas.Ptr("text+image->text"),
				InputModalities:  []string{"text", "image"},
				OutputModalities: []string{"text"},
			}
		}
		if reasoning := parseModelReasoningHint(item); reasoning != nil {
			model.Reasoning = reasoning
		}
		if key == "flash" || key == "pro" {
			if model.Architecture == nil {
				model.Architecture = &schemas.Architecture{
					Modality:         schemas.Ptr("text->text"),
					InputModalities:  []string{"text"},
					OutputModalities: []string{"text"},
				}
			}
			if len(model.SupportedParameters) == 0 {
				model.SupportedParameters = append([]string(nil), qwenWorkSupportedParameters...)
			}
			if model.Reasoning == nil {
				model.Reasoning = &schemas.ModelReasoning{
					DefaultEnabled:   schemas.Ptr(false),
					SupportedEfforts: []string{"low", "medium", "high"},
				}
			}
		}
		out = append(out, model)
	}
	if len(out) == 0 {
		return nil, errors.New("qwenwork chat-modes catalog contains no enabled models")
	}
	return out, nil
}

func (p *Provider) fetchQwenWorkModels(ctx context.Context) ([]schemas.Model, int, error) {
	status, raw, err := p.account.doQwenAuthedGet(ctx, qwenWorkChatModesPath)
	if err != nil {
		return nil, status, err
	}
	if status != http.StatusOK {
		return nil, status, fmt.Errorf("upstream HTTP %d", status)
	}
	models, err := parseQwenWorkChatModes(raw)
	if err != nil {
		return nil, status, err
	}
	return models, status, nil
}

func (p *Provider) qwenListModelsContext(ctx context.Context) (*schemas.BifrostListModelsResponse, *schemas.BifrostError) {
	reqCtx := ctx
	if reqCtx == nil {
		reqCtx = context.Background()
	}
	s, err := p.account.authorize(reqCtx)
	if err != nil {
		return nil, providerUtils.NewConfigurationError(redactQwenWorkError(err.Error()))
	}
	p.modelMu.Lock()
	defer p.modelMu.Unlock()
	if p.models != nil && p.modelIdentity == s.identity && time.Now().Before(p.modelExpiry) {
		return cloneBifrostListModelsResponse(p.models), nil
	}

	var out *schemas.BifrostListModelsResponse
	cacheResult := true
	models, statusCode, fetchErr := p.fetchQwenWorkModels(reqCtx)
	if fetchErr == nil && len(models) > 0 {
		out = &schemas.BifrostListModelsResponse{Data: models}
	} else {
		if p.logger != nil {
			reason := "empty model catalog"
			if fetchErr != nil {
				reason = redactQwenWorkError(fetchErr.Error())
			}
			p.logger.Warn("qwenwork dynamic model list failed (status=%d, err=%s); falling back to preset models", statusCode, reason)
		}
		out = qwenWorkPresetModelsResponse()
		if reqCtx.Err() != nil {
			cacheResult = false
		}
	}
	if cacheResult {
		p.models = out
		p.modelIdentity = s.identity
		p.modelExpiry = time.Now().Add(qwenWorkModelCacheTTL)
	}
	return cloneBifrostListModelsResponse(out), nil
}

func (p *Provider) qwenListModels(ctx *schemas.BifrostContext) (*schemas.BifrostListModelsResponse, *schemas.BifrostError) {
	var reqCtx context.Context
	if ctx != nil {
		reqCtx = ctx
	}
	return p.qwenListModelsContext(reqCtx)
}

type qwenWorkEnvelope struct {
	Body      string
	ModelKey  string
	RequestID string
	SessionID string
}

func buildQwenWorkEnvelope(r *schemas.BifrostChatRequest) (string, string, error) {
	env, err := buildQwenWorkEnvelopeDetail(r)
	if err != nil {
		return "", "", err
	}
	return env.Body, env.ModelKey, nil
}

func extractQwenContentBlocksText(blocks []schemas.ChatContentBlock) string {
	var parts []string
	for _, blk := range blocks {
		if blk.Text != nil && *blk.Text != "" {
			parts = append(parts, *blk.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func extractQwenMessageText(m schemas.ChatMessage) string {
	if m.Content == nil {
		return ""
	}
	if m.Content.ContentStr != nil {
		return *m.Content.ContentStr
	}
	if len(m.Content.ContentBlocks) > 0 {
		return extractQwenContentBlocksText(m.Content.ContentBlocks)
	}
	return ""
}

func (p *Provider) cachedQwenModel(modelKey string) *schemas.Model {
	if modelKey == "" {
		return nil
	}
	targetID := string(schemas.QwenWork) + "/" + modelKey
	p.modelMu.Lock()
	defer p.modelMu.Unlock()
	if p.models == nil {
		return nil
	}
	for _, m := range p.models.Data {
		if m.ID == targetID {
			cp := cloneModel(m)
			return &cp
		}
	}
	return nil
}

func buildQwenWorkEnvelopeDetail(r *schemas.BifrostChatRequest) (qwenWorkEnvelope, error) {
	return buildQwenWorkEnvelopeDetailWithModel(r, nil)
}

func buildQwenWorkEnvelopeDetailWithModel(r *schemas.BifrostChatRequest, cached *schemas.Model) (qwenWorkEnvelope, error) {
	if r == nil || len(r.Input) == 0 {
		return qwenWorkEnvelope{}, errors.New("qwenwork inference requires input messages")
	}
	modelKey := stripQwenWorkModelPrefix(r.Model)
	if modelKey == "" {
		modelKey = "qwork-auto"
	}

	seenToolCalls := make(map[string]bool)
	messages := make([]map[string]any, 0, len(r.Input))
	var systemParts []string
	var lastUserText string

	for _, m := range r.Input {
		role := string(m.Role)
		if m.Role == schemas.ChatMessageRoleDeveloper {
			role = string(schemas.ChatMessageRoleSystem)
		}
		if role == "" {
			role = string(schemas.ChatMessageRoleUser)
		}

		msgText := extractQwenMessageText(m)
		if role == string(schemas.ChatMessageRoleSystem) && msgText != "" {
			systemParts = append(systemParts, msgText)
		}
		if role == string(schemas.ChatMessageRoleUser) && msgText != "" {
			lastUserText = msgText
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
				return qwenWorkEnvelope{}, errors.New("tool message missing tool_call_id")
			}
			if !seenToolCalls[callID] {
				return qwenWorkEnvelope{}, fmt.Errorf("tool message tool_call_id %q does not match any preceding assistant tool_calls", callID)
			}
			msgObj["tool_call_id"] = callID
		}

		messages = append(messages, msgObj)
	}

	maxTokensCap := qwenWorkMaxTokensCap
	if cached != nil && cached.MaxOutputTokens != nil && *cached.MaxOutputTokens > 0 {
		maxTokensCap = *cached.MaxOutputTokens
	}
	maxTokens := qwenWorkDefaultMaxTokens
	if r.Params != nil && r.Params.MaxCompletionTokens != nil && *r.Params.MaxCompletionTokens > 0 {
		maxTokens = *r.Params.MaxCompletionTokens
	}
	if maxTokens > maxTokensCap {
		maxTokens = maxTokensCap
	}

	isReasoning := false
	parameters := map[string]any{
		"max_tokens": maxTokens,
	}
	tools := make([]schemas.ChatTool, 0)

	if r.Params != nil {
		if len(r.Params.Tools) > 0 {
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
				if r.Params.ToolChoice != nil {
					parameters["tool_choice"] = r.Params.ToolChoice
				}
				if r.Params.ParallelToolCalls != nil {
					parameters["parallel_tool_calls"] = *r.Params.ParallelToolCalls
				}
			}
		}
		if r.Params.Temperature != nil {
			parameters["temperature"] = *r.Params.Temperature
		}
		if r.Params.TopP != nil {
			parameters["top_p"] = *r.Params.TopP
		}
		if len(r.Params.Stop) > 0 {
			parameters["stop"] = r.Params.Stop
		}
		if r.Params.Seed != nil {
			parameters["seed"] = *r.Params.Seed
		}
		if r.Params.ResponseFormat != nil {
			parameters["response_format"] = r.Params.ResponseFormat
		}
		if r.Params.Reasoning != nil && r.Params.Reasoning.Effort != nil {
			effort := strings.ToLower(strings.TrimSpace(*r.Params.Reasoning.Effort))
			if effort != "" && effort != "none" && effort != "off" {
				isReasoning = true
				parameters["reasoning_effort"] = effort
				parameters["enable_thinking"] = true
			} else if effort == "none" || effort == "off" {
				parameters["reasoning_effort"] = "none"
				parameters["enable_thinking"] = false
			}
		}
	}

	maxInputTokens := qwenWorkDefaultMaxInputTokens
	if cached != nil {
		if cached.MaxInputTokens != nil && *cached.MaxInputTokens > 0 {
			maxInputTokens = *cached.MaxInputTokens
		} else if cached.ContextLength != nil && *cached.ContextLength > 0 {
			maxInputTokens = *cached.ContextLength
		}
	}
	displayName := modelKey
	if cached != nil && cached.Name != nil && *cached.Name != "" {
		displayName = *cached.Name
	}
	isVL := hasQwenRequestImageContent(r.Input)
	if !isVL && cached != nil && cached.Architecture != nil && slices.Contains(cached.Architecture.InputModalities, "image") {
		isVL = true
	}

	modelConfig := map[string]any{
		"key":              modelKey,
		"display_name":     displayName,
		"model":            "",
		"format":           "openai",
		"is_vl":            isVL,
		"is_reasoning":     isReasoning,
		"api_key":          "",
		"url":              "",
		"source":           "system",
		"max_input_tokens": maxInputTokens,
	}

	requestID := uuid.NewString()
	sessionID := uuid.NewString()
	systemText := strings.Join(systemParts, "\n\n")

	payload := map[string]any{
		"request_id":       requestID,
		"request_set_id":   requestID,
		"chat_record_id":   requestID,
		"session_id":       sessionID,
		"session_type":     "qoder_work",
		"agent_id":         "agent_common",
		"task_id":          "common",
		"chat_task":        "FREE_INPUT",
		"is_reply":         true,
		"is_retry":         false,
		"source":           1,
		"version":          "3",
		"aliyun_user_type": "",
		"stream":           true,
		"system":           systemText,
		"messages":         messages,
		"tools":            tools,
		"parameters":       parameters,
		"model_config":     modelConfig,
		"chat_context": map[string]any{
			"text":     lastUserText,
			"features": []any{},
			"extra": map[string]any{
				"context":         []any{},
				"modelConfig":     map[string]any{"key": modelKey, "is_reasoning": isReasoning},
				"originalContent": lastUserText,
			},
			"chatPrompt": "",
			"imageUrls":  nil,
		},
		"business": map[string]any{
			"product": "qoder_work",
			"type":    "agent",
			"version": "1",
		},
	}

	raw, err := schemas.MarshalSorted(payload)
	if err != nil {
		return qwenWorkEnvelope{}, err
	}
	return qwenWorkEnvelope{
		Body:      string(raw),
		ModelKey:  modelKey,
		RequestID: requestID,
		SessionID: sessionID,
	}, nil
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

func (p *Provider) signQwenWorkRequest(ctx context.Context, cred *qwenWorkCredSnapshot, modelKey, envelopeJSON, requestID, sessionID string) (string, map[string]string, string, *schemas.BifrostError) {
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
	if requestID == "" {
		requestID = uuid.NewString()
	}
	if sessionID == "" {
		sessionID = uuid.NewString()
	}
	headers["X-Request-Id"] = requestID
	headers["X-Session-ID"] = sessionID
	if headers["Accept"] == "" {
		headers["Accept"] = "text/event-stream"
	}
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

	cachedModel := p.cachedQwenModel(stripQwenWorkModelPrefix(r.Model))
	env, convErr := buildQwenWorkEnvelopeDetailWithModel(r, cachedModel)
	if convErr != nil {
		releaseFallbackState()
		return nil, providerUtils.NewBifrostBadRequestError(convErr.Error())
	}
	envelopeJSON := env.Body
	modelKey := env.ModelKey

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

		targetURL, headers, signedBody, signErr := p.signQwenWorkRequest(ctx, cred, modelKey, envelopeJSON, env.RequestID, env.SessionID)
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
			var sanitizedResp []byte
			if providerUtils.ShouldCaptureRawResponseOnError(ctx, false) {
				sanitizedResp = sanitizeQwenWorkRawErrorBody(curResp.Body())
			}
			providerUtils.ReleaseStreamingResponse(ctx, curResp)
			releaseFallbackState()
			return nil, providerUtils.EnrichError(ctx, bErr, []byte(envelopeJSON), sanitizedResp, false, false, latency)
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

		upstreamStatus := resp.StatusCode()
		upstreamContentType := string(resp.Header.ContentType())
		br := bufio.NewReaderSize(reader, 8*1024)
		sseReader := newQwenSSEStreamReader(br, maxQwenWorkSSEEventBytes)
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
		parsedChunks := 0
		ignoredEvents := 0
		parseErrors := 0
		lastEventName := ""

		enrichQwenErr := func(bErr *schemas.BifrostError, rawResp []byte) *schemas.BifrostError {
			var sanitizedResp []byte
			if len(rawResp) > 0 && providerUtils.ShouldCaptureRawResponseOnError(ctx, false) {
				sanitizedResp = sanitizeQwenWorkRawErrorBody(rawResp)
			}
			return providerUtils.EnrichError(ctx, bErr, []byte(envelopeJSON), sanitizedResp, false, false, latency)
		}

		failWithBifrostErr := func(bErr *schemas.BifrostError, rawResp []byte) {
			if bErr != nil && bErr.StatusCode != nil && *bErr.StatusCode == http.StatusTooManyRequests {
				retryAfter := parseRetryAfterSeconds(string(resp.Header.Peek("Retry-After")))
				p.account.qwenCooldown.Note(cred.Identity, modelKey, retryAfter)
			}
			ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
			providerUtils.ProcessAndSendBifrostError(ctx, hook, enrichQwenErr(bErr, rawResp), responseChan, p.logger, final)
		}

		for {
			if ctx.Err() != nil {
				return
			}
			sseEv, readErr := sseReader.Next()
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
			if sseEv.Event != "" {
				lastEventName = sseEv.Event
			}

			unwrapped, isDone, apiErr, unwrapErr := unwrapQwenWorkEvent(sseEv.Data, sseEv.Event)
			if apiErr != nil {
				failWithBifrostErr(apiErr, sseEv.Data)
				return
			}
			if unwrapErr != nil {
				failWithBifrostErr(providerUtils.NewBifrostOperationError(redactQwenWorkError(unwrapErr.Error()), nil), sseEv.Data)
				return
			}
			if isDone {
				sawDone = true
				break
			}
			if len(unwrapped) == 0 {
				ignoredEvents++
				continue
			}

			if streamErr := parseQwenWorkSSEError(unwrapped); streamErr != nil {
				failWithBifrostErr(streamErr, sseEv.Data)
				return
			}

			var response schemas.BifrostChatResponse
			if umErr := sonic.Unmarshal(unwrapped, &response); umErr != nil {
				parseErrors++
				if p.logger != nil {
					p.logger.Warn("Failed to parse QwenWork stream response: %v", umErr)
				}
				continue
			}
			parsedChunks++

			response.Usage.PreserveTokenCountZeros(unwrapped, "usage.prompt_tokens", "usage.completion_tokens")
			if response.Choices == nil {
				response.Choices = []schemas.BifrostResponseChoice{}
			}
			response.Usage.NormalizeReasoningTokens()
			for i := range response.Choices {
				promoteQwenNonStreamChoice(&response.Choices[i])
				if response.Choices[i].FinishReason != nil {
					fr := strings.TrimSpace(*response.Choices[i].FinishReason)
					if fr == "" || strings.EqualFold(fr, "null") {
						response.Choices[i].FinishReason = nil
					} else if fr == "model_context_window_exceeded" {
						statusCode := http.StatusRequestEntityTooLarge
						failWithBifrostErr(&schemas.BifrostError{
							IsBifrostError: false,
							StatusCode:     &statusCode,
							Error: &schemas.ErrorField{
								Message: "Model context window exceeded (finish_reason)",
							},
						}, sseEv.Data)
						return
					}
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
						providerUtils.ProcessAndSendBifrostError(ctx, hook, enrichQwenErr(bErr, sseEv.Data), responseChan, p.logger, final)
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
			eventlessPreview := sseReader.EventlessPreview()
			diagPreview := ""
			if sseReader.EventCount() == 0 && len(eventlessPreview) > 0 {
				diagPreview = truncateQwenRunes(redactQwenWorkError(string(eventlessPreview)), 240)
			}
			if p.logger != nil {
				p.logger.Warn(
					"qwenwork stream ended without finish_reason: model=%s status=%d content_type=%s sse_events=%d parsed_chunks=%d ignored_events=%d parse_errors=%d body_bytes=%d saw_done=%v last_event=%s preview=%s",
					modelKey,
					upstreamStatus,
					upstreamContentType,
					sseReader.EventCount(),
					parsedChunks,
					ignoredEvents,
					parseErrors,
					sseReader.BodyBytes(),
					sawDone,
					lastEventName,
					diagPreview,
				)
			}
			if sseReader.EventCount() == 0 && len(eventlessPreview) > 0 {
				if evErr := parseQwenWorkEventlessBody(eventlessPreview); evErr != nil {
					failWithBifrostErr(evErr, eventlessPreview)
					return
				}
			}
			msg := "upstream QwenWork stream terminated before finish_reason"
			if sawDone {
				msg = "upstream QwenWork stream terminated with [DONE] before finish_reason"
			}
			failWithBifrostErr(providerUtils.NewBifrostOperationError(msg, nil), eventlessPreview)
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

type qwenSSEEvent struct {
	Event string
	Data  []byte
}

type qwenSSEStreamReader struct {
	br             *bufio.Reader
	maxBytes       int
	bodyBytes      int
	sseEventCount  int
	eventlessBytes bytes.Buffer
	eof            bool
}

func newQwenSSEStreamReader(br *bufio.Reader, maxBytes int) *qwenSSEStreamReader {
	return &qwenSSEStreamReader{
		br:       br,
		maxBytes: maxBytes,
	}
}

func (r *qwenSSEStreamReader) EventCount() int {
	return r.sseEventCount
}

func (r *qwenSSEStreamReader) BodyBytes() int {
	return r.bodyBytes
}

func (r *qwenSSEStreamReader) EventlessPreview() []byte {
	return bytes.TrimSpace(r.eventlessBytes.Bytes())
}

func (r *qwenSSEStreamReader) recordEventlessLine(line []byte) {
	if r.sseEventCount > 0 || len(line) == 0 {
		return
	}
	rem := maxQwenWorkEventlessPreviewBytes - r.eventlessBytes.Len()
	if rem <= 0 {
		return
	}
	if r.eventlessBytes.Len() > 0 && rem > 1 {
		r.eventlessBytes.WriteByte('\n')
		rem--
	}
	if len(line) > rem {
		r.eventlessBytes.Write(line[:rem])
		return
	}
	r.eventlessBytes.Write(line)
}

func (r *qwenSSEStreamReader) Next() (qwenSSEEvent, error) {
	if r.eof {
		return qwenSSEEvent{}, io.EOF
	}
	var eventName string
	var dataLines [][]byte
	dataLen := 0
	hasEventField := false

	for {
		line, err := readBoundedLine(r.br, r.maxBytes)
		r.bodyBytes += len(line)
		if err != nil && err != io.EOF {
			return qwenSSEEvent{}, err
		}
		if err == io.EOF {
			r.eof = true
		}

		trimmedEOL := bytes.TrimRight(line, "\r\n")
		if len(trimmedEOL) == 0 {
			if len(dataLines) > 0 {
				r.sseEventCount++
				r.eventlessBytes.Reset()
				return qwenSSEEvent{
					Event: eventName,
					Data:  bytes.Join(dataLines, []byte("\n")),
				}, nil
			}
			if hasEventField {
				r.sseEventCount++
				r.eventlessBytes.Reset()
			}
			eventName = ""
			hasEventField = false
			if r.eof {
				return qwenSSEEvent{}, io.EOF
			}
			continue
		}

		if trimmedEOL[0] == ':' {
			if r.eof {
				if len(dataLines) > 0 {
					r.sseEventCount++
					r.eventlessBytes.Reset()
					return qwenSSEEvent{
						Event: eventName,
						Data:  bytes.Join(dataLines, []byte("\n")),
					}, nil
				}
				return qwenSSEEvent{}, io.EOF
			}
			continue
		}

		colon := bytes.IndexByte(trimmedEOL, ':')
		if colon == -1 {
			if len(dataLines) == 0 && !hasEventField {
				r.recordEventlessLine(trimmedEOL)
			}
			if r.eof {
				if len(dataLines) > 0 {
					r.sseEventCount++
					r.eventlessBytes.Reset()
					return qwenSSEEvent{
						Event: eventName,
						Data:  bytes.Join(dataLines, []byte("\n")),
					}, nil
				}
				return qwenSSEEvent{}, io.EOF
			}
			continue
		}

		field := string(trimmedEOL[:colon])
		val := trimmedEOL[colon+1:]
		if len(val) > 0 && val[0] == ' ' {
			val = val[1:]
		}

		switch field {
		case "data":
			if len(dataLines) > 0 {
				dataLen++
			}
			dataLen += len(val)
			if dataLen > r.maxBytes {
				return qwenSSEEvent{}, fmt.Errorf("qwenwork SSE event exceeds %d bytes limit", r.maxBytes)
			}
			cp := make([]byte, len(val))
			copy(cp, val)
			dataLines = append(dataLines, cp)
			hasEventField = true
		case "event":
			eventName = strings.TrimSpace(string(val))
			hasEventField = true
		case "id", "retry":
			hasEventField = true
		default:
			// Plain non-SSE JSON lines contain ':' (e.g. {"code":"..."}), so preserve them for eventless error extraction.
			if len(dataLines) == 0 && !hasEventField {
				r.recordEventlessLine(trimmedEOL)
			}
		}

		if r.eof {
			if len(dataLines) > 0 {
				r.sseEventCount++
				r.eventlessBytes.Reset()
				return qwenSSEEvent{
					Event: eventName,
					Data:  bytes.Join(dataLines, []byte("\n")),
				}, nil
			}
			return qwenSSEEvent{}, io.EOF
		}
	}
}

func readNextQwenWorkSSEData(br *bufio.Reader, maxBytes int) ([]byte, error) {
	ev, err := newQwenSSEStreamReader(br, maxBytes).Next()
	if err != nil {
		return nil, err
	}
	return ev.Data, nil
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

func isQwenControlMarker(b []byte) bool {
	return bytes.Equal(b, []byte("[NOT_EXCEED_QUOTA]")) ||
		bytes.HasPrefix(b, []byte("[EXCEED_QUOTA]")) ||
		bytes.HasPrefix(b, []byte("[NOTIFICATIONS]"))
}

func parseQwenInt(raw json.RawMessage) (int, bool) {
	s := parseFlexibleString(raw)
	if s == "" {
		return 0, false
	}
	v, err := strconv.Atoi(s)
	if err != nil {
		return 0, false
	}
	return v, true
}

func newQwenStatusBifrostError(statusCode int, msg string) *schemas.BifrostError {
	clean := redactQwenWorkError(msg)
	if clean == "" {
		clean = "upstream QwenWork stream error"
	}
	lower := strings.ToLower(clean)
	if statusCode != http.StatusUnauthorized && (strings.Contains(lower, "login expired") || strings.Contains(lower, "login timeout")) {
		statusCode = http.StatusUnauthorized
	}
	bErr := providerUtils.NewBifrostOperationError(clean, nil)
	if statusCode >= 400 && statusCode <= 599 {
		sc := statusCode
		bErr.StatusCode = &sc
	}
	return bErr
}

func unwrapQwenWorkPayload(raw []byte) ([]byte, bool, error) {
	out, isDone, apiErr, err := unwrapQwenWorkEvent(raw, "")
	if err != nil {
		return nil, false, err
	}
	if apiErr != nil && apiErr.Error != nil {
		return nil, false, errors.New(apiErr.Error.Message)
	}
	return out, isDone, nil
}

func unwrapQwenWorkEvent(raw []byte, eventName string) ([]byte, bool, *schemas.BifrostError, error) {
	cur := bytes.TrimSpace(raw)
	if len(cur) == 0 {
		return nil, false, nil, nil
	}
	if bytes.Equal(cur, []byte("[DONE]")) {
		return nil, true, nil, nil
	}
	if isQwenControlMarker(cur) {
		return nil, false, nil, nil
	}

	isErrorEvent := strings.EqualFold(strings.TrimSpace(eventName), "error")
	isFinishEvent := strings.EqualFold(strings.TrimSpace(eventName), "finish")

	for depth := 0; depth <= maxQwenWorkBodyUnwrapDepth; depth++ {
		if bytes.Equal(cur, []byte("[DONE]")) {
			return nil, true, nil, nil
		}
		if isQwenControlMarker(cur) {
			return nil, false, nil, nil
		}

		var obj map[string]json.RawMessage
		if err := json.Unmarshal(cur, &obj); err != nil {
			if isErrorEvent {
				return nil, false, newQwenStatusBifrostError(0, string(cur)), nil
			}
			// Non-JSON payload after unwrapping (e.g. unexpected plain text)
			return cur, false, nil, nil
		}

		if statusRaw, hasStatus := obj["statusCodeValue"]; hasStatus {
			if bodyRaw, hasBody := obj["body"]; hasBody {
				if statusVal, ok := parseQwenInt(statusRaw); ok && statusVal != 0 && statusVal != http.StatusOK && !isFinishEvent {
					bodyText := strings.TrimSpace(string(bodyRaw))
					if len(bodyText) > 0 && bodyText[0] == '"' {
						var unquoted string
						if json.Unmarshal(bodyRaw, &unquoted) == nil {
							bodyText = strings.TrimSpace(unquoted)
						}
					}
					if bodyText != "" {
						if bodyErr := parseQwenWorkSSEError([]byte(bodyText)); bodyErr != nil {
							if bodyErr.StatusCode == nil && statusVal >= 400 && statusVal <= 599 {
								sc := statusVal
								bodyErr.StatusCode = &sc
							}
							return nil, false, bodyErr, nil
						}
					}
					errMsg := bodyText
					if errMsg == "" || errMsg == "null" {
						errMsg = fmt.Sprintf("qwenwork upstream API error (status=%d)", statusVal)
					} else {
						errMsg = fmt.Sprintf("qwenwork upstream API error (status=%d): %s", statusVal, errMsg)
					}
					return nil, false, newQwenStatusBifrostError(statusVal, errMsg), nil
				}
			}
		}

		bodyRaw, hasBody := obj["body"]
		if !hasBody {
			if isErrorEvent {
				if parsed := parseQwenWorkSSEError(cur); parsed != nil {
					return nil, false, parsed, nil
				}
				return nil, false, newQwenStatusBifrostError(0, string(cur)), nil
			}
			return cur, false, nil, nil
		}
		if depth == maxQwenWorkBodyUnwrapDepth {
			return nil, false, nil, fmt.Errorf("qwenwork SSE body nesting exceeds %d levels", maxQwenWorkBodyUnwrapDepth)
		}
		trimmedBody := bytes.TrimSpace(bodyRaw)
		if len(trimmedBody) == 0 || bytes.Equal(trimmedBody, []byte("null")) {
			return nil, false, nil, nil
		}
		if trimmedBody[0] == '"' {
			var innerStr string
			if err := json.Unmarshal(trimmedBody, &innerStr); err != nil {
				return nil, false, nil, fmt.Errorf("invalid nested qwenwork SSE body string: %w", err)
			}
			inner := bytes.TrimSpace([]byte(innerStr))
			if len(inner) == 0 {
				return nil, false, nil, nil
			}
			cur = inner
			continue
		}
		cur = trimmedBody
	}
	return cur, false, nil, nil
}

func parseQwenWorkSSEError(data []byte) *schemas.BifrostError {
	if errorNode, _ := sonic.Get(data, "error"); errorNode.Exists() {
		var bifrostErr schemas.BifrostError
		if err := sonic.Unmarshal(data, &bifrostErr); err == nil && bifrostErr.Error != nil && bifrostErr.Error.Message != "" {
			bifrostErr.Error.Message = redactQwenWorkError(bifrostErr.Error.Message)
			if bifrostErr.StatusCode == nil {
				var statusCheck struct {
					Status     json.RawMessage `json:"status"`
					StatusCode json.RawMessage `json:"statusCode"`
				}
				if json.Unmarshal(data, &statusCheck) == nil {
					if sc, ok := parseQwenInt(statusCheck.Status); ok && sc >= 400 && sc <= 599 {
						bifrostErr.StatusCode = &sc
					} else if sc, ok := parseQwenInt(statusCheck.StatusCode); ok && sc >= 400 && sc <= 599 {
						bifrostErr.StatusCode = &sc
					}
				}
			}
			return &bifrostErr
		}
		var rawErr struct {
			Error      string          `json:"error"`
			Status     json.RawMessage `json:"status"`
			StatusCode json.RawMessage `json:"statusCode"`
		}
		if json.Unmarshal(data, &rawErr) == nil && rawErr.Error != "" {
			statusVal := 0
			if sc, ok := parseQwenInt(rawErr.Status); ok {
				statusVal = sc
			} else if sc, ok := parseQwenInt(rawErr.StatusCode); ok {
				statusVal = sc
			}
			return newQwenStatusBifrostError(statusVal, rawErr.Error)
		}
	}

	var check struct {
		Success         *bool           `json:"success"`
		Code            json.RawMessage `json:"code"`
		Status          json.RawMessage `json:"status"`
		StatusCode      json.RawMessage `json:"statusCode"`
		StatusCodeSnake json.RawMessage `json:"status_code"`
		Message         string          `json:"message"`
		Msg             string          `json:"msg"`
		ErrorMsg        string          `json:"errorMsg"`
		ErrorMessage    string          `json:"errorMessage"`
		ErrorMsgSnake   string          `json:"error_msg"`
		ErrorMessageSnk string          `json:"error_message"`
		Choices         json.RawMessage `json:"choices"`
	}
	if json.Unmarshal(data, &check) == nil && len(check.Choices) == 0 {
		codeStr := parseFlexibleString(check.Code)
		upperCode := strings.ToUpper(codeStr)
		isErrorCode := upperCode != "" && upperCode != "0" && upperCode != "200" && upperCode != "OK" && upperCode != "SUCCESS"
		isSuccessFalse := check.Success != nil && !*check.Success
		statusVal := 0
		for _, rawStatus := range []json.RawMessage{check.Status, check.StatusCode, check.StatusCodeSnake} {
			if sc, ok := parseQwenInt(rawStatus); ok && sc >= 400 && sc <= 599 {
				statusVal = sc
				break
			}
		}
		if statusVal == 0 {
			if sc, ok := parseQwenInt(check.Code); ok && sc >= 400 && sc <= 599 {
				statusVal = sc
			}
		}

		if isErrorCode || isSuccessFalse || statusVal >= 400 {
			msg := firstNonEmptyString(
				check.Message,
				check.Msg,
				check.ErrorMsg,
				check.ErrorMessage,
				check.ErrorMsgSnake,
				check.ErrorMessageSnk,
			)
			if msg == "" {
				if codeStr != "" {
					msg = fmt.Sprintf("upstream error code %s", codeStr)
				} else if statusVal >= 400 {
					msg = fmt.Sprintf("upstream error status %d", statusVal)
				} else {
					msg = "upstream qwenwork error response"
				}
			}
			return newQwenStatusBifrostError(statusVal, msg)
		}
	}
	return nil
}

func parseQwenWorkEventlessBody(preview []byte) *schemas.BifrostError {
	trimmed := bytes.TrimSpace(preview)
	if len(trimmed) == 0 {
		return nil
	}
	o := bytes.IndexByte(trimmed, '{')
	n := bytes.LastIndexByte(trimmed, '}')
	if o != -1 && n > o {
		candidate := trimmed[o : n+1]
		unwrapped, _, apiErr, unwrapErr := unwrapQwenWorkEvent(candidate, "")
		if apiErr != nil {
			return apiErr
		}
		if unwrapErr != nil {
			return newQwenStatusBifrostError(0, unwrapErr.Error())
		}
		if len(unwrapped) > 0 {
			if err := parseQwenWorkSSEError(unwrapped); err != nil {
				return err
			}
		}
	}
	return newQwenStatusBifrostError(0, "qwenwork upstream returned non-SSE response: "+string(trimmed))
}

func promoteQwenNonStreamChoice(choice *schemas.BifrostResponseChoice) {
	if choice == nil {
		return
	}
	if choice.ChatNonStreamResponseChoice != nil && choice.ChatNonStreamResponseChoice.Message != nil {
		if choice.ChatStreamResponseChoice == nil || choice.ChatStreamResponseChoice.Delta == nil {
			msg := choice.ChatNonStreamResponseChoice.Message
			delta := &schemas.ChatStreamResponseChoiceDelta{}
			if msg.Role != "" {
				roleStr := string(msg.Role)
				delta.Role = &roleStr
			}
			if msg.Content != nil {
				if msg.Content.ContentStr != nil {
					delta.Content = msg.Content.ContentStr
				} else if len(msg.Content.ContentBlocks) > 0 {
					if txt := extractQwenContentBlocksText(msg.Content.ContentBlocks); txt != "" {
						delta.Content = &txt
					}
				}
			}
			if msg.ChatAssistantMessage != nil {
				delta.Refusal = msg.ChatAssistantMessage.Refusal
				delta.Reasoning = msg.ChatAssistantMessage.Reasoning
				delta.ReasoningDetails = msg.ChatAssistantMessage.ReasoningDetails
				delta.ToolCalls = msg.ChatAssistantMessage.ToolCalls
			}
			choice.ChatStreamResponseChoice = &schemas.ChatStreamResponseChoice{Delta: delta}
		}
		choice.ChatNonStreamResponseChoice = nil
		return
	}
	if choice.ChatStreamResponseChoice != nil {
		choice.ChatNonStreamResponseChoice = nil
	}
}

func truncateQwenRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes]) + "..."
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
