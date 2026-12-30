package datasheet

import (
	"testing"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCanonicalPricingFallback_SelectionAndCost(t *testing.T) {
	rows := []configstoreTables.TableModelPricing{
		// Unpriced row with more limits must lose to a priced row.
		{
			Model:           "deepseek-ai/deepseek-v4.1-flash",
			Provider:        "nvidia_nim",
			Mode:            "chat",
			MaxInputTokens:  bifrost.Ptr(1048576),
			MaxOutputTokens: bifrost.Ptr(1048576),
		},
		{
			Model:              "deepseek-v4.1-flash",
			Provider:           "dashscope",
			Mode:               "chat",
			MaxInputTokens:     bifrost.Ptr(1000000),
			MaxOutputTokens:    bifrost.Ptr(393216),
			InputCostPerToken:  bifrost.Ptr(0.0000003),
			OutputCostPerToken: bifrost.Ptr(0.0000012),
		},
		// Priced non-vendor row with both limits must lose to priced original vendor row missing max_output_tokens.
		{
			Model:              "ap-guangzhou/minimax-m3.1-flash",
			Provider:           "tencent",
			Mode:               "chat",
			MaxInputTokens:     bifrost.Ptr(1000000),
			MaxOutputTokens:    bifrost.Ptr(512000),
			InputCostPerToken:  bifrost.Ptr(0.000000139),
			OutputCostPerToken: bifrost.Ptr(0.000000556),
		},
		{
			Model:              "MiniMax-M3.1-Flash",
			Provider:           "minimax",
			Mode:               "chat",
			MaxInputTokens:     bifrost.Ptr(1000000),
			InputCostPerToken:  bifrost.Ptr(0.00000015),
			OutputCostPerToken: bifrost.Ptr(0.0000006),
		},
		// Zero-priced row must lose to a positive-priced row.
		{
			Model:              "perplexity/glm-5.3-flash",
			Provider:           "perplexity_orchestrator",
			Mode:               "chat",
			MaxInputTokens:     bifrost.Ptr(1000000),
			MaxOutputTokens:    bifrost.Ptr(131072),
			InputCostPerToken:  bifrost.Ptr(0.0),
			OutputCostPerToken: bifrost.Ptr(0.0),
		},
		{
			Model:              "glm-5.3-flash",
			Provider:           "zai",
			Mode:               "chat",
			MaxInputTokens:     bifrost.Ptr(1000000),
			MaxOutputTokens:    bifrost.Ptr(128000),
			InputCostPerToken:  bifrost.Ptr(0.00000015),
			OutputCostPerToken: bifrost.Ptr(0.0000005),
		},
		// hy4flash alias target.
		{
			Model:              "hy4-flash",
			Provider:           "tencent",
			Mode:               "chat",
			MaxInputTokens:     bifrost.Ptr(960000),
			MaxOutputTokens:    bifrost.Ptr(64000),
			InputCostPerToken:  bifrost.Ptr(0.00000007),
			OutputCostPerToken: bifrost.Ptr(0.000000281),
		},
		// hy4.1-flash-paid alias target.
		{
			Model:              "tencent/hy4.1-flash",
			Provider:           "openrouter",
			Mode:               "chat",
			MaxInputTokens:     bifrost.Ptr(1048576),
			MaxOutputTokens:    bifrost.Ptr(65536),
			InputCostPerToken:  bifrost.Ptr(0.000000035),
			OutputCostPerToken: bifrost.Ptr(0.0000001405),
		},
		// Generic fal_ai/flash row must never cross-match qwenwork/flash.
		{
			Model:              "fal_ai/flash",
			Provider:           "fal_ai",
			Mode:               "chat",
			InputCostPerToken:  bifrost.Ptr(0.00001),
			OutputCostPerToken: bifrost.Ptr(0.00002),
		},
	}

	s := New(nil, bifrost.NewNoOpLogger(), Config{})
	s.mu.Lock()
	for _, r := range rows {
		s.pricingData[makeKeyNormalized(r.Model, r.Provider, r.Mode)] = r
	}
	s.rebuildCanonicalChatPricingUnsafe(rows)
	s.mu.Unlock()

	usage := &schemas.BifrostLLMUsage{PromptTokens: 1_000_000, CompletionTokens: 1_000_000, TotalTokens: 2_000_000}

	// Priced row beats unpriced row with more limits.
	cost := s.CalculateCostForUsage(usage, schemas.RoutingInfo{Provider: schemas.CodeBuddy, Model: "deepseek-v4.1-flash"}, schemas.ChatCompletionRequest, nil)
	assert.InDelta(t, 1.50, cost, 1e-9)

	// Vendor row beats non-vendor row even when missing max_output_tokens.
	cost = s.CalculateCostForUsage(usage, schemas.RoutingInfo{Provider: schemas.CodeBuddy, Model: "minimax-m3.1-flash"}, schemas.ChatCompletionRequest, nil)
	assert.InDelta(t, 0.75, cost, 1e-9)

	// Positive-priced row beats zero-priced row.
	cost = s.CalculateCostForUsage(usage, schemas.RoutingInfo{Provider: schemas.QwenWork, Model: "glm-5.3-flash"}, schemas.ChatCompletionRequest, nil)
	assert.InDelta(t, 0.65, cost, 1e-9)

	// hy4flash maps to tencent/hy4-flash.
	cost = s.CalculateCostForUsage(usage, schemas.RoutingInfo{Provider: schemas.CodeBuddy, Model: "hy4flash"}, schemas.ChatCompletionRequest, nil)
	assert.InDelta(t, 0.351, cost, 1e-9)

	// hy4.1-flash-paid maps to hy4.1-flash.
	cost = s.CalculateCostForUsage(usage, schemas.RoutingInfo{Provider: schemas.CodeBuddy, Model: "hy4.1-flash-paid"}, schemas.ChatCompletionRequest, nil)
	assert.InDelta(t, 0.1755, cost, 1e-9)

	// Generic and explicitly free aliases stay unpriced.
	for _, tc := range []struct {
		provider schemas.ModelProvider
		model    string
	}{
		{schemas.CodeBuddy, "auto"},
		{schemas.QwenWork, "flash"},
		{schemas.QwenWork, "pro"},
		{schemas.CodeBuddy, "hy4free"},
		{schemas.CodeBuddy, "hy4flash-free"},
		// Unrelated providers must never cross-match canonical rows.
		{schemas.OpenAI, "deepseek-v4.1-flash"},
		{schemas.ChatGPT, "deepseek-v4.1-flash"},
	} {
		bd := s.CalculateCostBreakdownForUsage(usage, schemas.RoutingInfo{Provider: tc.provider, Model: tc.model}, schemas.ChatCompletionRequest, nil)
		require.Nil(t, bd, "%s/%s must remain unpriced", tc.provider, tc.model)
	}

	// Text completion mode also resolves canonical reference pricing.
	cost = s.CalculateCostForUsage(usage, schemas.RoutingInfo{Provider: schemas.CodeBuddy, Model: "deepseek-v4.1-flash"}, schemas.TextCompletionRequest, nil)
	assert.InDelta(t, 1.50, cost, 1e-9)

	// Admin pricing override for codebuddy/qwenwork still overrides the canonical fallback.
	providerID := "codebuddy"
	require.NoError(t, s.SetOverrides([]configstoreTables.TablePricingOverride{{
		ID:               "cb-override-1",
		ScopeKind:        string(ScopeKindProvider),
		ProviderID:       &providerID,
		MatchType:        string(MatchTypeExact),
		Pattern:          "deepseek-v4.1-flash",
		RequestTypes:     []schemas.RequestType{schemas.ChatCompletionRequest},
		PricingPatchJSON: `{"input_cost_per_token":0.000002,"output_cost_per_token":0.000004}`,
	}}))
	// Metadata-only anchor row (saved via UI additional_attributes) must not shadow canonical reference pricing.
	anchor := configstoreTables.TableModelPricing{
		Model:                "deepseek-v4.1-flash",
		Provider:             "codebuddy",
		Mode:                 "chat",
		AdditionalAttributes: map[string]string{"description": "cb note"},
	}
	freeAnchor := configstoreTables.TableModelPricing{
		Model:                "hy4free",
		Provider:             "codebuddy",
		Mode:                 "chat",
		AdditionalAttributes: map[string]string{"description": "free note"},
	}
	s.mu.Lock()
	s.pricingData[makeKeyNormalized(anchor.Model, anchor.Provider, anchor.Mode)] = anchor
	s.pricingData[makeKeyNormalized(freeAnchor.Model, freeAnchor.Provider, freeAnchor.Mode)] = freeAnchor
	s.rebuildCanonicalChatPricingUnsafe(append(rows, anchor, freeAnchor))
	s.mu.Unlock()

	cost = s.CalculateCostForUsage(usage, schemas.RoutingInfo{Provider: schemas.CodeBuddy, Model: "deepseek-v4.1-flash"}, schemas.ChatCompletionRequest, nil)
	assert.InDelta(t, 6.00, cost, 1e-9) // override still wins
	require.NoError(t, s.SetOverrides(nil))
	cost = s.CalculateCostForUsage(usage, schemas.RoutingInfo{Provider: schemas.CodeBuddy, Model: "deepseek-v4.1-flash"}, schemas.ChatCompletionRequest, nil)
	assert.InDelta(t, 1.50, cost, 1e-9) // skips anchor row and hits canonical
	cost = s.CalculateCostForUsage(usage, schemas.RoutingInfo{Provider: schemas.CodeBuddy, Model: "deepseek-v4.1-flash"}, schemas.ResponsesRequest, nil)
	assert.InDelta(t, 1.50, cost, 1e-9) // fallbackMode skips anchor row and hits canonical
	assert.Nil(t, s.CalculateCostBreakdownForUsage(usage, schemas.RoutingInfo{Provider: schemas.CodeBuddy, Model: "hy4free"}, schemas.ChatCompletionRequest, nil))
}
