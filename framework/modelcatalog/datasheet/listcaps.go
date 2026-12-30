package datasheet

import (
	"slices"
	"strings"

	"github.com/maximhq/bifrost/core/schemas"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/tidwall/gjson"
)

// ListCapabilities holds the subset of model-parameters metadata surfaced on
// model-listing endpoints without reading the database on each listing call.
type ListCapabilities struct {
	Provider          string
	Mode              string
	MaxInputTokens    *int
	MaxOutputTokens   *int
	SupportsVision    *bool
	InputModalities   []string
	OutputModalities  []string
	SupportsReasoning *bool
	ReasoningRequired *bool
	AlwaysReasoning   *bool
	DefaultEffort     *string
	EffortLevels      []string
	SupportedParams   []string
}

func gjsonStringSlice(rawData []byte, path string) []string {
	res := gjson.GetBytes(rawData, path)
	if !res.IsArray() {
		return nil
	}
	var out []string
	for _, elem := range res.Array() {
		if elem.Type != gjson.String {
			continue
		}
		if s := strings.TrimSpace(elem.Str); s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

func buildListCapabilities(caps *schemas.ModelCapabilities, rawData []byte, supported []string) ListCapabilities {
	lc := ListCapabilities{
		Provider:         strings.TrimSpace(gjson.GetBytes(rawData, "provider").String()),
		SupportedParams:  slices.Clone(supported),
		InputModalities:  gjsonStringSlice(rawData, "supported_modalities"),
		OutputModalities: gjsonStringSlice(rawData, "supported_output_modalities"),
	}
	if caps.Mode != nil {
		lc.Mode = strings.TrimSpace(*caps.Mode)
	}
	if maxIn := gjson.GetBytes(rawData, "max_input_tokens"); maxIn.Exists() && maxIn.Int() > 0 {
		v := int(maxIn.Int())
		lc.MaxInputTokens = &v
	}
	if caps.MaxOutputTokens != nil && *caps.MaxOutputTokens > 0 {
		v := *caps.MaxOutputTokens
		lc.MaxOutputTokens = &v
	} else if maxTok := gjson.GetBytes(rawData, "max_tokens"); maxTok.Exists() && maxTok.Int() > 0 {
		v := int(maxTok.Int())
		lc.MaxOutputTokens = &v
	}
	if vis := gjson.GetBytes(rawData, "supports_vision"); vis.Exists() && (vis.Type == gjson.True || vis.Type == gjson.False) {
		v := vis.Bool()
		lc.SupportsVision = &v
	} else if slices.Contains(lc.InputModalities, "image") {
		v := true
		lc.SupportsVision = &v
	}
	if caps.SupportsReasoning != nil {
		v := *caps.SupportsReasoning
		lc.SupportsReasoning = &v
	}
	if caps.ReasoningRequired != nil {
		v := *caps.ReasoningRequired
		lc.ReasoningRequired = &v
	}
	if caps.AlwaysReasoning != nil {
		v := *caps.AlwaysReasoning
		lc.AlwaysReasoning = &v
	}
	if caps.DefaultReasoningEffort != nil && strings.TrimSpace(*caps.DefaultReasoningEffort) != "" {
		v := strings.TrimSpace(*caps.DefaultReasoningEffort)
		lc.DefaultEffort = &v
	}
	lc.EffortLevels = slices.Clone(caps.ReasoningEffortLevels)
	return lc
}

// GetListCapabilities returns a deep copy of the provider-matched capability
// metadata stored for model during the last model-parameters load, or nil.
func (s *Store) GetListCapabilities(model string, provider schemas.ModelProvider) *ListCapabilities {
	if s == nil || model == "" {
		return nil
	}
	provRaw := strings.TrimSpace(string(provider))
	provNorm := normalizeProvider(provRaw)
	candidates := make([]string, 0, 4)
	addCandidate := func(c string) {
		if c != "" && !slices.Contains(candidates, c) {
			candidates = append(candidates, c)
		}
	}
	if provRaw != "" {
		addCandidate(provRaw + "/" + model)
	}
	if provNorm != "" {
		addCandidate(provNorm + "/" + model)
	}
	addCandidate(model)
	addCandidate(s.BaseModelName(model))

	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, key := range candidates {
		lc, ok := s.listCaps[key]
		if !ok {
			continue
		}
		if lc.Provider != "" && provRaw != "" {
			if !strings.EqualFold(lc.Provider, provRaw) && normalizeProvider(lc.Provider) != provNorm {
				continue
			}
		}
		return cloneListCapabilities(&lc)
	}
	return nil
}

// IsCanonicalPricingFallbackProvider reports whether provider is an aggregator
// without its own datasheet rows that should fall back to canonical chat
// metadata and reference pricing when no exact row or override matches.
func IsCanonicalPricingFallbackProvider(provider string) bool {
	return provider == string(schemas.CodeBuddy) || provider == string(schemas.QwenWork)
}

// IsCanonicalPricingExcluded reports whether model is a generic router slug or
// explicitly free alias that must not inherit canonical reference pricing.
func IsCanonicalPricingExcluded(model string) bool {
	lower := strings.ToLower(strings.TrimSpace(model))
	return isGenericCanonicalSlug(lower) || freeOnlyCanonicalPricingSlugs[lower]
}

// HasEffectiveCanonicalPricingEntry reports whether entry carries a positive
// per-token input or output price suitable for reference pricing backfill.
func HasEffectiveCanonicalPricingEntry(entry *Entry) bool {
	if entry == nil {
		return false
	}
	return (entry.InputCostPerToken != nil && *entry.InputCostPerToken > 0) ||
		(entry.OutputCostPerToken != nil && *entry.OutputCostPerToken > 0)
}

// IsMetadataOnlyCanonicalEntry reports whether entry is an attributes-only
// anchor row (no prices, limits, architecture, or deprecation flag).
func IsMetadataOnlyCanonicalEntry(entry *Entry) bool {
	return entry != nil &&
		!HasEffectiveCanonicalPricingEntry(entry) &&
		entry.ContextLength == nil &&
		entry.MaxInputTokens == nil &&
		entry.MaxOutputTokens == nil &&
		entry.Architecture == nil &&
		!entry.IsDeprecated
}

func isMetadataOnlyCanonicalRow(provider string, row configstoreTables.TableModelPricing) bool {
	return IsCanonicalPricingFallbackProvider(provider) &&
		!hasEffectiveCanonicalPricing(row) &&
		row.ContextLength == nil &&
		row.MaxInputTokens == nil &&
		row.MaxOutputTokens == nil &&
		row.Architecture == nil &&
		!row.IsDeprecated
}

func (s *Store) canonicalCandidatesUnsafe(model string) []string {
	lower := strings.ToLower(strings.TrimSpace(model))
	if isGenericCanonicalSlug(lower) {
		return nil
	}
	candidates := make([]string, 0, 4)
	addCandidate := func(c string) {
		c = strings.ToLower(strings.TrimSpace(c))
		if c == "" || isGenericCanonicalSlug(c) || slices.Contains(candidates, c) {
			return
		}
		candidates = append(candidates, c)
	}
	addCandidate(lower)
	for _, alias := range canonicalModelAliases[lower] {
		addCandidate(alias)
	}
	if base := strings.ToLower(strings.TrimSpace(s.baseModelNameUnsafe(model))); base != "" && base != lower && !isTooBroadBaseModel(base) {
		addCandidate(base)
	}
	return candidates
}

// canonicalChatPricingRowUnsafe resolves a positive-priced canonical chat
// pricing row for model. Caller must hold s.mu.RLock.
func (s *Store) canonicalChatPricingRowUnsafe(model string) (*configstoreTables.TableModelPricing, bool) {
	if s == nil || model == "" || IsCanonicalPricingExcluded(model) {
		return nil, false
	}
	for _, slug := range s.canonicalCandidatesUnsafe(model) {
		if row, ok := s.canonicalChatPricing[slug]; ok && hasEffectiveCanonicalPricing(row) {
			return &row, true
		}
	}
	return nil, false
}

// GetCanonicalChatMetadata returns canonical chat metadata (pricing row and
// capability flags) keyed by bare model slug for aggregator providers such as
// codebuddy and qwenwork. Generic tier/router identifiers are never cross-matched.
func (s *Store) GetCanonicalChatMetadata(model string) (*Entry, *ListCapabilities) {
	if s == nil || model == "" {
		return nil, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	candidates := s.canonicalCandidatesUnsafe(model)
	if len(candidates) == 0 {
		return nil, nil
	}
	var entry *Entry
	for _, slug := range candidates {
		if row, ok := s.canonicalChatPricing[slug]; ok {
			entry = convertTablePricingToEntry(&row)
			break
		}
	}
	var caps *ListCapabilities
	for _, slug := range candidates {
		if lc, ok := s.canonicalChatCaps[slug]; ok {
			caps = cloneListCapabilities(&lc)
			break
		}
	}
	return entry, caps
}

func (s *Store) rebuildCanonicalChatPricingUnsafe(rows []configstoreTables.TableModelPricing) {
	canonicalPricing := make(map[string]configstoreTables.TableModelPricing)
	canonicalPricingKeys := make(map[string]string)
	for _, pricing := range rows {
		mode := strings.ToLower(strings.TrimSpace(pricing.Mode))
		if mode != normalizeRequestType(schemas.ChatCompletionRequest) && mode != normalizeRequestType(schemas.ResponsesRequest) {
			continue
		}
		rowKey := makeKey(pricing.Model, pricing.Provider, pricing.Mode)
		for _, slug := range canonicalSlugCandidates(pricing.Model, pricing.BaseModel) {
			cur, exists := canonicalPricing[slug]
			if !exists || canonicalPricingRowBeats(pricing, rowKey, cur, canonicalPricingKeys[slug]) {
				canonicalPricing[slug] = pricing
				canonicalPricingKeys[slug] = rowKey
			}
		}
	}
	s.canonicalChatPricing = canonicalPricing
}

var canonicalVendorPreference = []string{
	"deepseek",
	"zai",
	"z-ai",
	"moonshot",
	"minimax",
	"dashscope",
	"qwencloud",
	"xiaomi",
	"tencent",
	"stepfun",
	"openrouter",
	"together_ai",
	"fireworks_ai",
	"fireworks",
	"novita",
	"empiriolabs",
	"aihubmix",
	"baseten",
}

var canonicalModelAliases = map[string][]string{
	"qwen3.8-max-preview": {"qwen3.8-max"},
	"hy4-preview-x":       {"hy4-preview", "hy4"},
	"hy4std":              {"hy4"},
	"hy4flash":            {"hy4-flash"},
	"hy4.1-flash-paid":    {"hy4.1-flash"},
	"hy4flash-free":       {"hy4flash", "hy4.1-flash"},
	"kimi-k3-1":           {"kimi-k3.1-pro"},
}

var freeOnlyCanonicalPricingSlugs = map[string]bool{
	"hy4free":       true,
	"hy4flash-free": true,
}

var genericCanonicalSlugs = map[string]bool{
	"auto":           true,
	"default":        true,
	"flash":          true,
	"pro":            true,
	"flagship":       true,
	"economy":        true,
	"fast-model":     true,
	"balanced-model": true,
	"deep-model":     true,
	"space-bunny":    true,
}

func isGenericCanonicalSlug(slug string) bool {
	slug = strings.ToLower(strings.TrimSpace(slug))
	return slug == "" || genericCanonicalSlugs[slug] || strings.HasPrefix(slug, "qwork-")
}

func isTooBroadBaseModel(slug string) bool {
	switch slug {
	case "deepseek", "glm", "qwen", "kimi", "minimax", "step", "hunyuan", "hy4", "claude", "gpt", "gemini":
		return true
	default:
		return false
	}
}

func canonicalVendorRank(provider string) int {
	p := normalizeProvider(provider)
	for i, pref := range canonicalVendorPreference {
		if p == pref || strings.EqualFold(provider, pref) {
			return i
		}
	}
	return len(canonicalVendorPreference)
}

func canonicalSlugCandidates(modelKey, baseModel string) []string {
	out := make([]string, 0, 2)
	add := func(s string) {
		s = strings.ToLower(strings.TrimSpace(s))
		if s == "" || isGenericCanonicalSlug(s) || slices.Contains(out, s) {
			return
		}
		out = append(out, s)
	}
	bare := modelKey
	if idx := strings.LastIndexByte(bare, '/'); idx >= 0 && idx+1 < len(bare) {
		bare = bare[idx+1:]
	}
	add(bare)
	if base := strings.ToLower(strings.TrimSpace(baseModel)); base != "" && !isTooBroadBaseModel(base) && !strings.Contains(base, "/") {
		add(base)
	}
	return out
}

func hasEffectiveCanonicalPricing(row configstoreTables.TableModelPricing) bool {
	return (row.InputCostPerToken != nil && *row.InputCostPerToken > 0) ||
		(row.OutputCostPerToken != nil && *row.OutputCostPerToken > 0)
}

func canonicalPricingRowBeats(cand configstoreTables.TableModelPricing, candKey string, cur configstoreTables.TableModelPricing, curKey string) bool {
	if cand.IsDeprecated != cur.IsDeprecated {
		return !cand.IsDeprecated
	}
	candHasPrice := hasEffectiveCanonicalPricing(cand)
	curHasPrice := hasEffectiveCanonicalPricing(cur)
	if candHasPrice != curHasPrice {
		return candHasPrice
	}
	candRank := canonicalVendorRank(cand.Provider)
	curRank := canonicalVendorRank(cur.Provider)
	if candRank != curRank {
		return candRank < curRank
	}
	candHasLimits := 0
	if cand.MaxInputTokens != nil && *cand.MaxInputTokens > 0 {
		candHasLimits++
	}
	if cand.MaxOutputTokens != nil && *cand.MaxOutputTokens > 0 {
		candHasLimits++
	}
	curHasLimits := 0
	if cur.MaxInputTokens != nil && *cur.MaxInputTokens > 0 {
		curHasLimits++
	}
	if cur.MaxOutputTokens != nil && *cur.MaxOutputTokens > 0 {
		curHasLimits++
	}
	if candHasLimits != curHasLimits {
		return candHasLimits > curHasLimits
	}
	return candKey < curKey
}

func canonicalCapsScore(lc ListCapabilities) int {
	score := 0
	if lc.SupportsVision != nil || len(lc.InputModalities) > 0 {
		score += 2
	}
	if lc.SupportsReasoning != nil || (lc.AlwaysReasoning != nil && *lc.AlwaysReasoning) {
		score += 2
	}
	if lc.MaxOutputTokens != nil && *lc.MaxOutputTokens > 0 {
		score += 2
	}
	if lc.MaxInputTokens != nil && *lc.MaxInputTokens > 0 {
		score++
	}
	if len(lc.EffortLevels) > 0 {
		score++
	}
	if len(lc.SupportedParams) > 0 {
		score++
	}
	return score
}

func canonicalCapsBeats(cand ListCapabilities, candKey string, cur ListCapabilities, curKey string) bool {
	candRank := canonicalVendorRank(cand.Provider)
	curRank := canonicalVendorRank(cur.Provider)
	if candRank != curRank {
		return candRank < curRank
	}
	candScore := canonicalCapsScore(cand)
	curScore := canonicalCapsScore(cur)
	if candScore != curScore {
		return candScore > curScore
	}
	return candKey < curKey
}

func cloneListCapabilities(src *ListCapabilities) *ListCapabilities {
	if src == nil {
		return nil
	}
	cp := *src
	if src.MaxInputTokens != nil {
		v := *src.MaxInputTokens
		cp.MaxInputTokens = &v
	}
	if src.MaxOutputTokens != nil {
		v := *src.MaxOutputTokens
		cp.MaxOutputTokens = &v
	}
	if src.SupportsVision != nil {
		v := *src.SupportsVision
		cp.SupportsVision = &v
	}
	if src.SupportsReasoning != nil {
		v := *src.SupportsReasoning
		cp.SupportsReasoning = &v
	}
	if src.ReasoningRequired != nil {
		v := *src.ReasoningRequired
		cp.ReasoningRequired = &v
	}
	if src.AlwaysReasoning != nil {
		v := *src.AlwaysReasoning
		cp.AlwaysReasoning = &v
	}
	if src.DefaultEffort != nil {
		v := *src.DefaultEffort
		cp.DefaultEffort = &v
	}
	cp.InputModalities = slices.Clone(src.InputModalities)
	cp.OutputModalities = slices.Clone(src.OutputModalities)
	cp.EffortLevels = slices.Clone(src.EffortLevels)
	cp.SupportedParams = slices.Clone(src.SupportedParams)
	return &cp
}
