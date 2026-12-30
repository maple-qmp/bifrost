package server

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/modelcatalog"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/handlers"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUpsertModelPricingAttributes_CanonicalAnchorRows(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	pricingPath := filepath.Join(dir, "pricing.json")
	paramsPath := filepath.Join(dir, "params.json")
	require.NoError(t, os.WriteFile(pricingPath, []byte(`{
		"glm-5.4": {
			"provider": "zai",
			"mode": "chat",
			"base_model": "glm-5.4",
			"max_input_tokens": 1000000,
			"max_output_tokens": 128000,
			"input_cost_per_token": 0.0000014,
			"output_cost_per_token": 0.0000044
		}
	}`), 0o600))
	require.NoError(t, os.WriteFile(paramsPath, []byte(`{}`), 0o600))

	cs, err := configstore.NewConfigStore(ctx, &configstore.Config{
		Enabled: true,
		Type:    configstore.ConfigStoreTypeSQLite,
		Config:  &configstore.SQLiteConfig{Path: filepath.Join(dir, "config.db")},
	}, bifrost.NewNoOpLogger())
	require.NoError(t, err)
	t.Cleanup(func() { _ = cs.Close(ctx) })

	mc, err := modelcatalog.Init(ctx, &modelcatalog.Config{
		PricingURL:         ptr("file://" + pricingPath),
		ModelParametersURL: ptr("file://" + paramsPath),
	}, cs, bifrost.NewNoOpLogger())
	require.NoError(t, err)
	t.Cleanup(func() { _ = mc.Cleanup() })

	s := &BifrostHTTPServer{Config: &lib.Config{ConfigStore: cs, ModelCatalog: mc}}

	// Empty attributes for a missing canonical row is a no-op.
	require.NoError(t, s.UpsertModelPricingAttributes(ctx, []handlers.ModelPricingAttributesEntry{
		{Model: "glm-5.4", Provider: "codebuddy", AdditionalAttributes: map[string]string{}},
	}))

	// Saving attributes for codebuddy/qwenwork seeds a metadata-only anchor row.
	require.NoError(t, s.UpsertModelPricingAttributes(ctx, []handlers.ModelPricingAttributesEntry{
		{Model: "glm-5.4", Provider: "codebuddy", AdditionalAttributes: map[string]string{"description": "cb glm"}},
		{Model: "auto", Provider: "codebuddy", AdditionalAttributes: map[string]string{"description": "cb auto"}},
	}))

	glm := mc.GetModelCapabilityEntryForModel("glm-5.4", schemas.CodeBuddy)
	require.NotNil(t, glm)
	assert.Equal(t, "cb glm", glm.AdditionalAttributes["description"])
	require.NotNil(t, glm.InputCostPerToken)
	assert.InDelta(t, 0.0000014, *glm.InputCostPerToken, 1e-12)

	// Clearing updates the existing anchor row cleanly without removing canonical pricing.
	require.NoError(t, s.UpsertModelPricingAttributes(ctx, []handlers.ModelPricingAttributesEntry{
		{Model: "glm-5.4", Provider: "codebuddy", AdditionalAttributes: map[string]string{}},
	}))
	glm = mc.GetModelCapabilityEntryForModel("glm-5.4", schemas.CodeBuddy)
	require.NotNil(t, glm)
	assert.Empty(t, glm.AdditionalAttributes["description"])
	require.NotNil(t, glm.InputCostPerToken)
	assert.InDelta(t, 0.0000014, *glm.InputCostPerToken, 1e-12)

	// Non-canonical missing providers still fail atomically.
	err = s.UpsertModelPricingAttributes(ctx, []handlers.ModelPricingAttributesEntry{
		{Model: "no-such-model", Provider: "openai", AdditionalAttributes: map[string]string{"description": "x"}},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "openai/no-such-model")
}

func ptr[T any](v T) *T { return &v }
