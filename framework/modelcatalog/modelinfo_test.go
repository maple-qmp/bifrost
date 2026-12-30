package modelcatalog

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"slices"
	"testing"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/modelcatalog/datasheet"
	"github.com/maximhq/bifrost/framework/modelcatalog/keyconfig"
	"github.com/maximhq/bifrost/framework/modelcatalog/live"
)

func modelInfoCatalog(t testing.TB) *ModelCatalog {
	t.Helper()
	pricingPath := filepath.Join(t.TempDir(), "pricing.json")
	pricingJSON := []byte(`{
		"claude-opus-5": {
			"provider": "anthropic",
			"mode": "chat",
			"base_model": "claude-opus-5",
			"max_input_tokens": 200000,
			"max_output_tokens": 64000,
			"input_cost_per_token": 0.000005,
			"output_cost_per_token": 0.000025,
			"cache_read_input_token_cost": 0.0000005,
			"cache_creation_input_token_cost": 0.00000625
		},
		"retired-model": {
			"provider": "anthropic",
			"mode": "chat",
			"base_model": "retired-model",
			"is_deprecated": true
		}
	}`)
	if err := os.WriteFile(pricingPath, pricingJSON, 0o600); err != nil {
		t.Fatalf("write pricing testdata: %v", err)
	}

	// Supported parameters live in a separate index fed by its own feed, so
	// seeding pricing alone leaves SupportedParameters empty and any assertion
	// about it passes for the wrong reason.
	paramsPath := filepath.Join(filepath.Dir(pricingPath), "params.json")
	paramsJSON := []byte(`{
		"claude-opus-5": {
			"mode": "chat",
			"model_parameters": [{"id": "temperature"}, {"id": "top_p"}]
		}
	}`)
	if err := os.WriteFile(paramsPath, paramsJSON, 0o600); err != nil {
		t.Fatalf("write model-parameters testdata: %v", err)
	}

	// Pricing resolution logs at debug level, so the store needs a real (no-op)
	// logger once a test prices a response rather than only reading metadata.
	ds := datasheet.New(nil, bifrost.NewNoOpLogger(), datasheet.Config{
		URL:                "file://" + pricingPath,
		ModelParametersURL: "file://" + paramsPath,
	})
	if err := ds.LoadFromURLIntoMemory(t.Context()); err != nil {
		t.Fatalf("load pricing testdata: %v", err)
	}
	if err := ds.LoadModelParamsFromURLIntoMemory(t.Context()); err != nil {
		t.Fatalf("load model-parameters testdata: %v", err)
	}
	mc := &ModelCatalog{
		datasheet: ds,
		live:      live.New(nil),
		keyconf:   keyconfig.New(nil),
		done:      make(chan struct{}),
	}
	mc.initCaches()
	return mc
}

func TestGetModelInfoPopulatesPricingAndLimits(t *testing.T) {
	mc := modelInfoCatalog(t)

	info := mc.GetModelInfo(schemas.Anthropic, "claude-opus-5")
	if info == nil {
		t.Fatal("GetModelInfo = nil, want populated model")
	}
	if info.ID != "claude-opus-5" {
		t.Errorf("ID = %q, want claude-opus-5", info.ID)
	}
	// context_length is absent from the row, so it falls back to max_input_tokens.
	if info.ContextLength == nil || *info.ContextLength != 200000 {
		t.Errorf("ContextLength = %v, want 200000", info.ContextLength)
	}
	if info.MaxInputTokens == nil || *info.MaxInputTokens != 200000 {
		t.Errorf("MaxInputTokens = %v, want 200000", info.MaxInputTokens)
	}
	if info.MaxOutputTokens == nil || *info.MaxOutputTokens != 64000 {
		t.Errorf("MaxOutputTokens = %v, want 64000", info.MaxOutputTokens)
	}
	if info.Pricing == nil {
		t.Fatal("Pricing = nil, want populated")
	}
	// Fixed-decimal, never scientific notation: clients parse these as decimals.
	if info.Pricing.Prompt == nil || *info.Pricing.Prompt != "0.0000050000" {
		t.Errorf("Pricing.Prompt = %v, want 0.0000050000", info.Pricing.Prompt)
	}
	if info.Pricing.Completion == nil || *info.Pricing.Completion != "0.0000250000" {
		t.Errorf("Pricing.Completion = %v, want 0.0000250000", info.Pricing.Completion)
	}
	if info.Pricing.InputCacheRead == nil || *info.Pricing.InputCacheRead != "0.0000005000" {
		t.Errorf("Pricing.InputCacheRead = %v, want 0.0000005000", info.Pricing.InputCacheRead)
	}
	if info.Pricing.InputCacheWrite == nil || *info.Pricing.InputCacheWrite != "0.0000062500" {
		t.Errorf("Pricing.InputCacheWrite = %v, want 0.0000062500", info.Pricing.InputCacheWrite)
	}
}

func TestGetModelInfoReportsDeprecation(t *testing.T) {
	mc := modelInfoCatalog(t)

	info := mc.GetModelInfo(schemas.Anthropic, "retired-model")
	if info == nil {
		t.Fatal("GetModelInfo = nil, want populated model")
	}
	if !info.IsDeprecated {
		t.Error("IsDeprecated = false, want true")
	}
}

func TestGetModelInfoUnknownModel(t *testing.T) {
	mc := modelInfoCatalog(t)

	if got := mc.GetModelInfo(schemas.Anthropic, "not-a-real-model"); got != nil {
		t.Errorf("GetModelInfo for unknown model = %v, want nil", got)
	}
	if got := mc.GetModelInfo(schemas.Anthropic, ""); got != nil {
		t.Errorf("GetModelInfo for empty model = %v, want nil", got)
	}
}

// The catalog backfills what a provider's list-models response omitted; it must
// never overwrite what the provider actually reported.
func TestApplyModelInfoDoesNotOverwriteProviderValues(t *testing.T) {
	mc := modelInfoCatalog(t)
	entry := mc.datasheet.GetPricingEntryForModel("claude-opus-5", schemas.Anthropic)
	if entry == nil {
		t.Fatal("seeded pricing entry not found")
	}

	providerReported := 999
	model := &schemas.Model{
		ID:             "claude-opus-5",
		ContextLength:  &providerReported,
		MaxInputTokens: &providerReported,
		Pricing:        &schemas.Pricing{},
	}
	ApplyModelInfo(model, entry)

	if *model.ContextLength != providerReported {
		t.Errorf("ContextLength = %d, want provider-reported %d", *model.ContextLength, providerReported)
	}
	if *model.MaxInputTokens != providerReported {
		t.Errorf("MaxInputTokens = %d, want provider-reported %d", *model.MaxInputTokens, providerReported)
	}
	if model.Pricing.Prompt != nil {
		t.Errorf("Pricing.Prompt = %v, want untouched nil on a caller-set Pricing", model.Pricing.Prompt)
	}
	// Fields the provider left empty still get filled.
	if model.MaxOutputTokens == nil || *model.MaxOutputTokens != 64000 {
		t.Errorf("MaxOutputTokens = %v, want backfilled 64000", model.MaxOutputTokens)
	}
}

// GetModelInfo hands its result to third-party plugin code via ctx.GetModelInfo,
// and its doc promises the caller owns it. Entry fields alias the shared
// datasheet row, so every reference-typed field must be cloned on the way out:
// a write through an escaped handle would rewrite the catalog for all later
// requests, and racing the pricing sync on the attributes map is a fatal
// concurrent map access rather than a recoverable panic.
func TestGetModelInfoReturnsCallerOwnedCopy(t *testing.T) {
	mc := modelInfoCatalog(t)

	first := mc.GetModelInfo(schemas.Anthropic, "claude-opus-5")
	if first == nil {
		t.Fatal("GetModelInfo = nil, want populated model")
	}

	*first.ContextLength = 1
	*first.MaxInputTokens = 2
	*first.MaxOutputTokens = 3
	first.AdditionalAttributes = map[string]string{"tier": "mutated"}
	if len(first.SupportedParameters) == 0 {
		t.Fatal("SupportedParameters is empty, so mutating it would prove nothing")
	}
	first.SupportedParameters[0] = "mutated"

	second := mc.GetModelInfo(schemas.Anthropic, "claude-opus-5")
	if second == nil {
		t.Fatal("second GetModelInfo = nil, want populated model")
	}
	if *second.ContextLength != 200000 {
		t.Errorf("ContextLength = %d after caller mutation, want untouched 200000", *second.ContextLength)
	}
	if *second.MaxInputTokens != 200000 {
		t.Errorf("MaxInputTokens = %d after caller mutation, want untouched 200000", *second.MaxInputTokens)
	}
	if *second.MaxOutputTokens != 64000 {
		t.Errorf("MaxOutputTokens = %d after caller mutation, want untouched 64000", *second.MaxOutputTokens)
	}
	if second.AdditionalAttributes["tier"] == "mutated" {
		t.Error("AdditionalAttributes leaked a caller mutation into the catalog")
	}
	// SupportedParameters comes straight off the datasheet lookup rather than
	// through ApplyModelInfo's clones, so it needs its own check that the
	// lookup hands back a fresh slice.
	if slices.Contains(second.SupportedParameters, "mutated") {
		t.Errorf("SupportedParameters leaked a caller mutation into the catalog: %v", second.SupportedParameters)
	}

	// The pointers themselves must differ, else a later caller mutating through
	// one handle would still be seen by the other.
	if first.ContextLength == second.ContextLength {
		t.Error("ContextLength pointer is shared between calls, want a fresh allocation per call")
	}
	if first.MaxOutputTokens == second.MaxOutputTokens {
		t.Error("MaxOutputTokens pointer is shared between calls, want a fresh allocation per call")
	}
}

// The rows reached through ApplyModelInfo carry an Architecture and an
// attributes map, which GetModelInfo's seeded rows do not - cover those clones
// directly against the shared entry.
func TestApplyModelInfoClonesMutableEntryFields(t *testing.T) {
	entry := &PricingEntry{
		AdditionalAttributes: map[string]string{"tier": "original"},
		Architecture: &schemas.Architecture{
			// Architecture's scalar pointers are as shareable as its slices: a
			// struct copy carries them through untouched, and the entry's
			// Architecture is the pointer the datasheet itself stores.
			Modality:         new("text->text"),
			Tokenizer:        new("cl100k"),
			InstructType:     new("none"),
			InputModalities:  []string{"text"},
			OutputModalities: []string{"text"},
		},
	}

	model := &schemas.Model{ID: "claude-opus-5"}
	ApplyModelInfo(model, entry)

	if model.Architecture == entry.Architecture {
		t.Fatal("Architecture pointer is shared with the entry, want a clone")
	}
	if model.Architecture.Modality == entry.Architecture.Modality {
		t.Error("Architecture.Modality pointer is shared with the entry, want a clone")
	}
	if model.Architecture.Tokenizer == entry.Architecture.Tokenizer {
		t.Error("Architecture.Tokenizer pointer is shared with the entry, want a clone")
	}
	if model.Architecture.InstructType == entry.Architecture.InstructType {
		t.Error("Architecture.InstructType pointer is shared with the entry, want a clone")
	}

	model.AdditionalAttributes["tier"] = "mutated"
	model.Architecture.InputModalities[0] = "mutated"
	model.Architecture.OutputModalities[0] = "mutated"
	*model.Architecture.Modality = "mutated"
	*model.Architecture.Tokenizer = "mutated"
	*model.Architecture.InstructType = "mutated"

	if entry.AdditionalAttributes["tier"] != "original" {
		t.Errorf("entry AdditionalAttributes[tier] = %q, want untouched original", entry.AdditionalAttributes["tier"])
	}
	if entry.Architecture.InputModalities[0] != "text" {
		t.Errorf("entry InputModalities[0] = %q, want untouched text", entry.Architecture.InputModalities[0])
	}
	if entry.Architecture.OutputModalities[0] != "text" {
		t.Errorf("entry OutputModalities[0] = %q, want untouched text", entry.Architecture.OutputModalities[0])
	}
	if *entry.Architecture.Modality != "text->text" {
		t.Errorf("entry Modality = %q, want untouched text->text", *entry.Architecture.Modality)
	}
	if *entry.Architecture.Tokenizer != "cl100k" {
		t.Errorf("entry Tokenizer = %q, want untouched cl100k", *entry.Architecture.Tokenizer)
	}
	if *entry.Architecture.InstructType != "none" {
		t.Errorf("entry InstructType = %q, want untouched none", *entry.Architecture.InstructType)
	}
}

func TestApplyModelInfoNilSafe(t *testing.T) {
	ApplyModelInfo(nil, nil)
	ApplyModelInfo(&schemas.Model{}, nil)

	var nilCatalog *ModelCatalog
	if got := nilCatalog.GetModelInfo(schemas.Anthropic, "claude-opus-5"); got != nil {
		t.Errorf("GetModelInfo on nil catalog = %v, want nil", got)
	}
	if got := nilCatalog.CalculateRequestCost(nil, nil); got != 0 {
		t.Errorf("CalculateRequestCost on nil catalog = %v, want 0", got)
	}
	if got := nilCatalog.CalculateRequestCostBreakdown(nil, nil); got != nil {
		t.Errorf("CalculateRequestCostBreakdown on nil catalog = %v, want nil", got)
	}
	if got := modelInfoCatalog(t).CalculateRequestCostBreakdown(schemas.NewBifrostContext(nil, schemas.NoDeadline), nil); got != nil {
		t.Errorf("CalculateRequestCostBreakdown with nil response = %v, want nil", got)
	}
}

// Every models route enriches through these two methods, so they must resolve by
// ID, fall back to the alias, keep provider-reported values and be nil-safe.
func TestEnrichModelsResponsesFromCatalog(t *testing.T) {
	mc := modelInfoCatalog(t)
	providerLimit := 1000
	resp := &schemas.BifrostListModelsResponse{Data: []schemas.Model{
		{ID: "anthropic/claude-opus-5"},
		{ID: "anthropic/my-deployment", Alias: schemas.Ptr("claude-opus-5")},
		{ID: "anthropic/claude-opus-5", MaxInputTokens: &providerLimit},
		{ID: "anthropic/retired-model"},
		{ID: "anthropic/unknown-model"},
	}}

	mc.EnrichListModelsResponse(resp)

	for i, want := range []int{200000, 200000, providerLimit} {
		got := resp.Data[i].MaxInputTokens
		if got == nil || *got != want {
			t.Errorf("Data[%d].MaxInputTokens = %v, want %d", i, got, want)
		}
		if out := resp.Data[i].MaxOutputTokens; out == nil || *out != 64000 {
			t.Errorf("Data[%d].MaxOutputTokens = %v, want 64000", i, out)
		}
	}
	if !resp.Data[3].IsDeprecated {
		t.Errorf("retired-model should be marked deprecated")
	}
	if resp.Data[4].MaxInputTokens != nil || resp.Data[4].Pricing != nil {
		t.Errorf("unknown model must stay unenriched, got %#v", resp.Data[4])
	}

	retrieved := &schemas.BifrostModelRetrieveResponse{Model: schemas.Model{ID: "anthropic/claude-opus-5"}}
	mc.EnrichModelRetrieveResponse(retrieved)
	if retrieved.MaxInputTokens == nil || *retrieved.MaxInputTokens != 200000 {
		t.Errorf("retrieve MaxInputTokens = %v, want 200000", retrieved.MaxInputTokens)
	}

	var nilCatalog *ModelCatalog
	nilCatalog.EnrichListModelsResponse(resp)
	nilCatalog.EnrichModelRetrieveResponse(retrieved)
	mc.EnrichListModelsResponse(nil)
	mc.EnrichModelRetrieveResponse(nil)
}

// cachedChatResponse is a chat completion whose prompt was partly served from
// the prompt cache and partly written to it, so every input-side category the
// seeded claude-opus-5 entry prices (text, cache read, cache write) is exercised.
func cachedChatResponse() *schemas.BifrostResponse {
	return &schemas.BifrostResponse{
		ChatResponse: &schemas.BifrostChatResponse{
			Model: "claude-opus-5",
			Usage: &schemas.BifrostLLMUsage{
				PromptTokens: 1000,
				PromptTokensDetails: &schemas.ChatPromptTokensDetails{
					CachedReadTokens:  200,
					CachedWriteTokens: 300,
				},
				CompletionTokens: 100,
				TotalTokens:      1100,
			},
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType: schemas.ChatCompletionRequest,
				RoutingInfo: schemas.RoutingInfo{Provider: schemas.Anthropic, Model: "claude-opus-5"},
			},
		},
	}
}

func approxEqual(a, b float64) bool {
	return math.Abs(a-b) < 1e-12
}

// The plugin-facing breakdown is the same datasheet computation CalculateRequestCost
// reports as a scalar, so its TotalCost must match exactly and the input side must
// carry the cache read / cache write lines a plugin cannot recover from the total.
func TestCalculateRequestCostBreakdownMatchesTotal(t *testing.T) {
	mc := modelInfoCatalog(t)
	ctx := schemas.NewBifrostContext(nil, schemas.NoDeadline)
	resp := cachedChatResponse()

	bd := mc.CalculateRequestCostBreakdown(ctx, resp)
	if bd == nil {
		t.Fatal("CalculateRequestCostBreakdown = nil, want a breakdown for billable usage")
	}
	if bd.InputCostDetails == nil || bd.OutputCostDetails == nil {
		t.Fatalf("details = input %v / output %v, want both populated", bd.InputCostDetails, bd.OutputCostDetails)
	}

	// Seeded rates: input 5e-6, output 25e-6, cache read 5e-7, cache write 6.25e-6.
	// 1000 prompt tokens = 500 uncached text + 200 cache read + 300 cache write.
	const (
		wantText      = 500 * 0.000005
		wantCacheRead = 200 * 0.0000005
		wantCacheWrit = 300 * 0.00000625
		wantOutput    = 100 * 0.000025
	)
	if !approxEqual(bd.InputCostDetails.TextCost, wantText) {
		t.Errorf("InputCostDetails.TextCost = %v, want %v", bd.InputCostDetails.TextCost, wantText)
	}
	if !approxEqual(bd.InputCostDetails.CachedReadCost, wantCacheRead) {
		t.Errorf("InputCostDetails.CachedReadCost = %v, want %v", bd.InputCostDetails.CachedReadCost, wantCacheRead)
	}
	if !approxEqual(bd.InputCostDetails.CachedWriteCost, wantCacheWrit) {
		t.Errorf("InputCostDetails.CachedWriteCost = %v, want %v", bd.InputCostDetails.CachedWriteCost, wantCacheWrit)
	}
	if !approxEqual(bd.OutputCostDetails.TextCost, wantOutput) {
		t.Errorf("OutputCostDetails.TextCost = %v, want %v", bd.OutputCostDetails.TextCost, wantOutput)
	}
	if !approxEqual(bd.InputCost, wantText+wantCacheRead+wantCacheWrit) {
		t.Errorf("InputCost = %v, want sum of its details %v", bd.InputCost, wantText+wantCacheRead+wantCacheWrit)
	}
	if !approxEqual(bd.InputCost+bd.OutputCost+bd.AdditionalCost, bd.TotalCost) {
		t.Errorf("input %v + output %v + additional %v != total %v", bd.InputCost, bd.OutputCost, bd.AdditionalCost, bd.TotalCost)
	}
	if total := mc.CalculateRequestCost(ctx, resp); total != bd.TotalCost {
		t.Errorf("CalculateRequestCost = %v, want breakdown TotalCost %v", total, bd.TotalCost)
	}
}

// The datasheet short-circuits to the provider-supplied usage.Cost pointer when a
// provider priced the request itself (Perplexity, xAI). Plugins own what the
// accessor returns, so that pointer must never leak through.
func TestCalculateRequestCostBreakdownReturnsCallerOwnedCopy(t *testing.T) {
	mc := modelInfoCatalog(t)
	ctx := schemas.NewBifrostContext(nil, schemas.NoDeadline)
	resp := cachedChatResponse()
	resp.ChatResponse.Usage.Cost = &schemas.BifrostCost{
		InputCost:        0.01,
		InputCostDetails: &schemas.InputCostDetails{TextCost: 0.008, CachedReadCost: 0.002},
		OutputCost:       0.02,
		TotalCost:        0.03,
	}

	bd := mc.CalculateRequestCostBreakdown(ctx, resp)
	if bd == nil {
		t.Fatal("CalculateRequestCostBreakdown = nil, want the provider-supplied cost")
	}
	if bd == resp.ChatResponse.Usage.Cost {
		t.Fatal("breakdown aliases resp.Usage.Cost, want a caller-owned copy")
	}
	if bd.InputCostDetails == resp.ChatResponse.Usage.Cost.InputCostDetails {
		t.Fatal("breakdown.InputCostDetails aliases the response's details, want a deep copy")
	}
	if bd.TotalCost != 0.03 || bd.InputCostDetails.CachedReadCost != 0.002 {
		t.Fatalf("copy = total %v / cache read %v, want 0.03 / 0.002", bd.TotalCost, bd.InputCostDetails.CachedReadCost)
	}

	bd.TotalCost = 99
	bd.InputCostDetails.CachedReadCost = 99
	if got := resp.ChatResponse.Usage.Cost; got.TotalCost != 0.03 || got.InputCostDetails.CachedReadCost != 0.002 {
		t.Fatalf("mutating the copy changed the response: total %v / cache read %v", got.TotalCost, got.InputCostDetails.CachedReadCost)
	}
}

// BenchmarkEnrichListModelsResponse measures the per-listing cost the drop-in
// models routes now pay. The "lookup-only" case is what they paid before: the
// same catalog lookup, keeping only the deprecation flag.
func BenchmarkEnrichListModelsResponse(b *testing.B) {
	mc := modelInfoCatalog(b)
	fresh := func() *schemas.BifrostListModelsResponse {
		data := make([]schemas.Model, 0, 50)
		for i := 0; i < 25; i++ {
			data = append(data, schemas.Model{ID: "anthropic/claude-opus-5"}, schemas.Model{ID: "anthropic/unknown-model"})
		}
		return &schemas.BifrostListModelsResponse{Data: data}
	}
	b.Run("lookup-only", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			b.StopTimer()
			resp := fresh()
			b.StartTimer()
			for i := range resp.Data {
				provider, name := schemas.ParseModelString(resp.Data[i].ID, "")
				if e := mc.GetPricingEntryForModel(name, provider); e != nil && e.IsDeprecated {
					resp.Data[i].IsDeprecated = true
				}
			}
		}
	})
	b.Run("enrich", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			b.StopTimer()
			resp := fresh()
			b.StartTimer()
			mc.EnrichListModelsResponse(resp)
		}
	})
}

func TestEnrichListModelsResponse_CapabilitiesAndCanonicalBackfill(t *testing.T) {
	dir := t.TempDir()
	pricingPath := filepath.Join(dir, "pricing.json")
	pricingJSON := []byte(`{
		"deepseek-flash": {
			"provider": "deepseek",
			"mode": "chat",
			"base_model": "deepseek-flash",
			"max_input_tokens": 1048576,
			"max_output_tokens": 393216,
			"input_cost_per_token": 0.0000003,
			"output_cost_per_token": 0.0000012
		},
		"glm-5.4": {
			"provider": "zai",
			"mode": "chat",
			"base_model": "glm-5.4",
			"max_input_tokens": 1000000,
			"max_output_tokens": 128000,
			"input_cost_per_token": 0.000001,
			"output_cost_per_token": 0.000002,
			"is_deprecated": true
		},
		"qwen3.8-max": {
			"provider": "qwencloud",
			"mode": "chat",
			"base_model": "qwen3.8-max",
			"max_input_tokens": 991808,
			"max_output_tokens": 131072,
			"input_cost_per_token": 0.000002,
			"output_cost_per_token": 0.000006
		},
		"hy4-flash": {
			"provider": "tencent",
			"mode": "chat",
			"base_model": "hy4-flash",
			"max_input_tokens": 960000,
			"max_output_tokens": 64000,
			"input_cost_per_token": 0.00000007,
			"output_cost_per_token": 0.000000281
		}
	}`)
	if err := os.WriteFile(pricingPath, pricingJSON, 0o600); err != nil {
		t.Fatalf("write pricing: %v", err)
	}
	paramsPath := filepath.Join(dir, "params.json")
	paramsJSON := []byte(`{
		"deepseek/deepseek-flash": {
			"provider": "deepseek",
			"mode": "chat",
			"base_model": "deepseek-flash",
			"max_input_tokens": 1048576,
			"max_output_tokens": 393216,
			"supports_vision": true,
			"supports_reasoning": true,
			"supports_function_calling": true,
			"supported_modalities": ["text", "image"],
			"supported_output_modalities": ["text"]
		},
		"zai/glm-5.4": {
			"provider": "zai",
			"mode": "chat",
			"base_model": "glm-5.4",
			"max_input_tokens": 1000000,
			"max_output_tokens": 128000,
			"supports_vision": true,
			"supports_reasoning": true,
			"reasoning_effort_levels": ["low", "high", "max"],
			"supports_function_calling": true
		},
		"qwencloud/qwen3.8-max": {
			"provider": "qwencloud",
			"mode": "chat",
			"base_model": "qwen3.8-max",
			"max_input_tokens": 991808,
			"max_output_tokens": 131072,
			"supports_vision": true,
			"supports_reasoning": true,
			"supports_function_calling": true
		},
		"fal_ai/flash": {
			"provider": "fal_ai",
			"mode": "image_generation",
			"supports_vision": true
		}
	}`)
	if err := os.WriteFile(paramsPath, paramsJSON, 0o600); err != nil {
		t.Fatalf("write params: %v", err)
	}

	ds := datasheet.New(nil, bifrost.NewNoOpLogger(), datasheet.Config{
		URL:                "file://" + pricingPath,
		ModelParametersURL: "file://" + paramsPath,
	})
	if err := ds.LoadFromURLIntoMemory(t.Context()); err != nil {
		t.Fatalf("load pricing: %v", err)
	}
	if err := ds.LoadModelParamsFromURLIntoMemory(t.Context()); err != nil {
		t.Fatalf("load params: %v", err)
	}
	mc := &ModelCatalog{
		datasheet: ds,
		live:      live.New(nil),
		keyconf:   keyconfig.New(nil),
		done:      make(chan struct{}),
	}
	mc.initCaches()

	qwenCap := 32000
	qwenCtx := 1000000
	resp := &schemas.BifrostListModelsResponse{Data: []schemas.Model{
		{ID: "deepseek/deepseek-flash"},
		{ID: "codebuddy/glm-5.4"},
		{ID: "qwenwork/qwen3.8-max-preview", ContextLength: &qwenCtx, MaxInputTokens: &qwenCtx, MaxOutputTokens: &qwenCap},
		{ID: "qwenwork/flash", ContextLength: &qwenCtx, MaxInputTokens: &qwenCtx, MaxOutputTokens: &qwenCap},
		{ID: "codebuddy/auto"},
		{ID: "codebuddy/hy4flash"},
		{ID: "codebuddy/hy4free"},
		{ID: "codebuddy/hy4flash-free"},
	}}
	mc.EnrichListModelsResponse(resp)

	// deepseek/deepseek-flash keeps pricing and gains architecture, reasoning, supported_parameters.
	dsModel := resp.Data[0]
	if dsModel.Pricing == nil || dsModel.Pricing.Prompt == nil {
		t.Fatalf("deepseek-flash missing pricing: %+v", dsModel)
	}
	if dsModel.Architecture == nil || !slices.Contains(dsModel.Architecture.InputModalities, "image") {
		t.Fatalf("deepseek-flash missing vision architecture: %+v", dsModel.Architecture)
	}
	if dsModel.Reasoning == nil || dsModel.Reasoning.DefaultEnabled == nil || !*dsModel.Reasoning.DefaultEnabled {
		t.Fatalf("deepseek-flash missing reasoning: %+v", dsModel.Reasoning)
	}
	if !slices.Contains(dsModel.SupportedParameters, "tools") {
		t.Fatalf("deepseek-flash missing tools in SupportedParameters: %v", dsModel.SupportedParameters)
	}

	// codebuddy/glm-5.4 gains canonical limits/capabilities and reference pricing, NO inherited deprecation.
	cbModel := resp.Data[1]
	if cbModel.Pricing == nil || cbModel.Pricing.Prompt == nil || *cbModel.Pricing.Prompt != "0.0000010000" {
		t.Fatalf("codebuddy/glm-5.4 expected canonical reference pricing, got %+v", cbModel.Pricing)
	}
	if cbModel.IsDeprecated {
		t.Fatalf("codebuddy/glm-5.4 must not inherit deprecation from zai")
	}
	if cbModel.MaxInputTokens == nil || *cbModel.MaxInputTokens != 1000000 {
		t.Fatalf("codebuddy/glm-5.4 MaxInputTokens = %v, want 1000000", cbModel.MaxInputTokens)
	}
	if cbModel.MaxOutputTokens == nil || *cbModel.MaxOutputTokens != 128000 {
		t.Fatalf("codebuddy/glm-5.4 MaxOutputTokens = %v, want 128000", cbModel.MaxOutputTokens)
	}
	if cbModel.Reasoning == nil || !slices.Equal(cbModel.Reasoning.SupportedEfforts, []string{"low", "high", "max"}) {
		t.Fatalf("codebuddy/glm-5.4 Reasoning = %+v, want efforts [low high max]", cbModel.Reasoning)
	}

	// qwenwork/qwen3.8-max-preview keeps upstream limits, gains alias canonical vision/reasoning/tools and reference pricing.
	qwPreview := resp.Data[2]
	if qwPreview.Pricing == nil || qwPreview.Pricing.Prompt == nil || *qwPreview.Pricing.Prompt != "0.0000020000" {
		t.Fatalf("qwenwork/qwen3.8-max-preview expected canonical reference pricing, got %+v", qwPreview.Pricing)
	}
	if *qwPreview.MaxInputTokens != 1000000 || *qwPreview.MaxOutputTokens != 32000 {
		t.Fatalf("qwenwork/qwen3.8-max-preview limits overwritten: in=%d out=%d", *qwPreview.MaxInputTokens, *qwPreview.MaxOutputTokens)
	}
	if qwPreview.Architecture == nil || !slices.Contains(qwPreview.Architecture.InputModalities, "image") {
		t.Fatalf("qwenwork/qwen3.8-max-preview missing vision architecture: %+v", qwPreview.Architecture)
	}
	if !slices.Contains(qwPreview.SupportedParameters, "tools") {
		t.Fatalf("qwenwork/qwen3.8-max-preview missing tools: %v", qwPreview.SupportedParameters)
	}

	// Generic IDs must not cross-match unrelated entries (e.g. fal_ai/flash).
	if resp.Data[3].Architecture != nil || resp.Data[3].Pricing != nil {
		t.Fatalf("qwenwork/flash must not cross-match fal_ai/flash or inherit pricing: %+v", resp.Data[3])
	}
	if resp.Data[4].MaxInputTokens != nil || resp.Data[4].Pricing != nil {
		t.Fatalf("codebuddy/auto must remain unenriched: %+v", resp.Data[4])
	}

	// hy4flash maps to tencent/hy4-flash reference pricing.
	hy4Flash := resp.Data[5]
	if hy4Flash.Pricing == nil || hy4Flash.Pricing.Prompt == nil || *hy4Flash.Pricing.Prompt != "0.0000000700" {
		t.Fatalf("codebuddy/hy4flash expected hy4-flash reference pricing, got %+v", hy4Flash.Pricing)
	}
	// Explicitly free aliases must not receive reference pricing.
	if resp.Data[6].Pricing != nil {
		t.Fatalf("codebuddy/hy4free must not inherit pricing: %+v", resp.Data[6].Pricing)
	}
	if resp.Data[7].Pricing != nil {
		t.Fatalf("codebuddy/hy4flash-free must not inherit pricing: %+v", resp.Data[7].Pricing)
	}

	// GetModelCapabilityEntryForModel (backing /api/models/details) must match the same rules.
	cbCap := mc.GetModelCapabilityEntryForModel("glm-5.4", schemas.CodeBuddy)
	if cbCap == nil || cbCap.InputCostPerToken == nil || *cbCap.InputCostPerToken != 0.000001 {
		t.Fatalf("GetModelCapabilityEntryForModel(codebuddy/glm-5.4) = %+v, want input price 1e-6", cbCap)
	}
	if cbCap.IsDeprecated {
		t.Fatalf("GetModelCapabilityEntryForModel(codebuddy/glm-5.4) must not inherit deprecation")
	}
	qwCap := mc.GetModelCapabilityEntryForModel("qwen3.8-max-preview", schemas.QwenWork)
	if qwCap == nil || qwCap.InputCostPerToken == nil || *qwCap.InputCostPerToken != 0.000002 {
		t.Fatalf("GetModelCapabilityEntryForModel(qwenwork/qwen3.8-max-preview) = %+v, want input price 2e-6", qwCap)
	}
	if hy4Cap := mc.GetModelCapabilityEntryForModel("hy4flash", schemas.CodeBuddy); hy4Cap == nil || hy4Cap.InputCostPerToken == nil || *hy4Cap.InputCostPerToken != 0.00000007 {
		t.Fatalf("GetModelCapabilityEntryForModel(codebuddy/hy4flash) = %+v, want hy4-flash input price 7e-8", hy4Cap)
	}
	for _, freeModel := range []string{"hy4free", "hy4flash-free"} {
		if fc := mc.GetModelCapabilityEntryForModel(freeModel, schemas.CodeBuddy); fc != nil && (fc.InputCostPerToken != nil || fc.OutputCostPerToken != nil) {
			t.Fatalf("GetModelCapabilityEntryForModel(codebuddy/%s) must not expose pricing: %+v", freeModel, fc)
		}
	}
	if got := mc.GetModelCapabilityEntryForModel("auto", schemas.CodeBuddy); got != nil {
		t.Fatalf("codebuddy/auto must remain nil, got %+v", got)
	}
	if got := mc.GetModelCapabilityEntryForModel("flash", schemas.QwenWork); got != nil {
		t.Fatalf("qwenwork/flash must remain nil, got %+v", got)
	}
	if got := mc.GetModelCapabilityEntryForModel("glm-5.4", schemas.OpenAI); got != nil {
		t.Fatalf("openai/glm-5.4 must not cross-match canonical rows, got %+v", got)
	}
}

func TestCanonicalMetadataOnlyAnchorPreservesAttributesAndPricing(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	pricingJSON := []byte(`{
		"glm-5.4": {
			"provider": "zai",
			"mode": "chat",
			"base_model": "glm-5.4",
			"max_input_tokens": 1000000,
			"max_output_tokens": 128000,
			"input_cost_per_token": 0.0000014,
			"output_cost_per_token": 0.0000044
		}
	}`)
	if err := os.WriteFile(filepath.Join(dir, "pricing.json"), pricingJSON, 0o600); err != nil {
		t.Fatalf("write pricing: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "params.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatalf("write params: %v", err)
	}
	cs, err := configstore.NewConfigStore(ctx, &configstore.Config{
		Enabled: true,
		Type:    configstore.ConfigStoreTypeSQLite,
		Config:  &configstore.SQLiteConfig{Path: filepath.Join(dir, "config.db")},
	}, bifrost.NewNoOpLogger())
	if err != nil {
		t.Fatalf("new config store: %v", err)
	}
	t.Cleanup(func() { _ = cs.Close(ctx) })

	mc := initDatasheetOverrideCatalog(t, cs, dir)
	for _, anchor := range []configstoreTables.TableModelPricing{
		{Model: "glm-5.4", Provider: "codebuddy", Mode: "chat", AdditionalAttributes: map[string]string{"description": "cb note"}},
		{Model: "auto", Provider: "codebuddy", Mode: "chat", AdditionalAttributes: map[string]string{"description": "auto note"}},
	} {
		if err := cs.UpsertModelPrices(ctx, &anchor); err != nil {
			t.Fatalf("seed anchor %s: %v", anchor.Model, err)
		}
	}
	if err := mc.ReloadPricing(ctx); err != nil {
		t.Fatalf("reload pricing: %v", err)
	}

	// /v1/models keeps saved attributes AND fills canonical reference pricing/limits.
	resp := &schemas.BifrostListModelsResponse{Data: []schemas.Model{
		{ID: "codebuddy/glm-5.4"},
		{ID: "codebuddy/auto"},
	}}
	mc.EnrichListModelsResponse(resp)
	glm := resp.Data[0]
	if glm.AdditionalAttributes["description"] != "cb note" {
		t.Fatalf("glm-5.4 lost AdditionalAttributes: %+v", glm.AdditionalAttributes)
	}
	if glm.Pricing == nil || glm.Pricing.Prompt == nil || *glm.Pricing.Prompt != "0.0000014000" {
		t.Fatalf("glm-5.4 lost canonical reference pricing: %+v", glm.Pricing)
	}
	if glm.MaxOutputTokens == nil || *glm.MaxOutputTokens != 128000 {
		t.Fatalf("glm-5.4 lost canonical MaxOutputTokens: %v", glm.MaxOutputTokens)
	}
	if resp.Data[1].AdditionalAttributes["description"] != "auto note" || resp.Data[1].Pricing != nil {
		t.Fatalf("codebuddy/auto unexpected enrichment: %+v", resp.Data[1])
	}

	// /api/models/details keeps saved attributes AND fills canonical reference pricing/limits.
	cbCap := mc.GetModelCapabilityEntryForModel("glm-5.4", schemas.CodeBuddy)
	if cbCap == nil || cbCap.AdditionalAttributes["description"] != "cb note" {
		t.Fatalf("details glm-5.4 lost AdditionalAttributes: %+v", cbCap)
	}
	if cbCap.InputCostPerToken == nil || *cbCap.InputCostPerToken != 0.0000014 {
		t.Fatalf("details glm-5.4 lost canonical pricing: %+v", cbCap)
	}
	if cbCap.MaxOutputTokens == nil || *cbCap.MaxOutputTokens != 128000 {
		t.Fatalf("details glm-5.4 lost canonical MaxOutputTokens: %v", cbCap.MaxOutputTokens)
	}
	autoCap := mc.GetModelCapabilityEntryForModel("auto", schemas.CodeBuddy)
	if autoCap == nil || autoCap.AdditionalAttributes["description"] != "auto note" || autoCap.InputCostPerToken != nil {
		t.Fatalf("details auto unexpected result: %+v", autoCap)
	}
}
