package gemini

import (
	"strings"

	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
)

func toGeminiModelResourceName(modelID string) string {
	if strings.HasPrefix(modelID, "models/") {
		return modelID
	}
	if idx := strings.Index(modelID, "/"); idx >= 0 && idx+1 < len(modelID) {
		return "models/" + modelID[idx+1:]
	}
	return "models/" + modelID
}

// modelSupportsThinking prefers the provider's own reasoning flag (Gemini's "thinking"), then the catalog's supports_reasoning, then the name fallback.
func modelSupportsThinking(model *schemas.Model) bool {
	if model.Reasoning != nil && model.Reasoning.Supported != nil {
		return *model.Reasoning.Supported
	}
	provider, bare := schemas.ParseModelString(strings.TrimPrefix(model.ID, "models/"), schemas.Gemini)
	if supported, ok := schemas.ListedModelReasoning(provider, bare); ok {
		return supported
	}
	return defaultSupportsReasoning(bare)
}

func (response *GeminiListModelsResponse) ToBifrostListModelsResponse(providerKey schemas.ModelProvider, allowedModels schemas.WhiteList, blacklistedModels schemas.BlackList, aliases schemas.KeyAliases, unfiltered bool) *schemas.BifrostListModelsResponse {
	if response == nil {
		return nil
	}

	bifrostResponse := &schemas.BifrostListModelsResponse{
		Data: make([]schemas.Model, 0, len(response.Models)),
	}

	pipeline := &providerUtils.ListModelsPipeline{
		AllowedModels:     allowedModels,
		BlacklistedModels: blacklistedModels,
		Aliases:           aliases,
		Unfiltered:        unfiltered,
		ProviderKey:       providerKey,
		MatchFns:          providerUtils.DefaultMatchFns(),
	}
	if pipeline.ShouldEarlyExit() {
		return bifrostResponse
	}

	included := make(map[string]bool)

	for _, model := range response.Models {
		contextLength := model.InputTokenLimit + model.OutputTokenLimit
		// Gemini returns model names with a "models/" prefix — strip it before filtering
		// so that allowedModels entries like "gemini-1.5-pro" match correctly.
		modelName := strings.TrimPrefix(model.Name, "models/")

		for _, result := range pipeline.FilterModel(modelName) {
			entry := schemas.Model{
				ID:               string(providerKey) + "/" + result.ResolvedID,
				Name:             schemas.Ptr(model.DisplayName),
				Description:      schemas.Ptr(model.Description),
				ContextLength:    schemas.Ptr(int(contextLength)),
				MaxInputTokens:   schemas.Ptr(model.InputTokenLimit),
				MaxOutputTokens:  schemas.Ptr(model.OutputTokenLimit),
				SupportedMethods: model.SupportedGenerationMethods,
				Reasoning:        &schemas.ModelReasoning{Supported: schemas.Ptr(model.Thinking)},
			}
			if result.AliasValue != "" {
				entry.Alias = schemas.Ptr(result.AliasValue)
			}
			bifrostResponse.Data = append(bifrostResponse.Data, entry)
			included[strings.ToLower(result.ResolvedID)] = true
		}
	}

	bifrostResponse.Data = append(bifrostResponse.Data,
		pipeline.BackfillModels(included)...)

	return bifrostResponse
}

// ToBifrostModelRetrieveResponse converts a Gemini model resource to a Bifrost model retrieve response
func (model *GeminiModel) ToBifrostModelRetrieveResponse(providerKey schemas.ModelProvider) *schemas.BifrostModelRetrieveResponse {
	if model == nil {
		return nil
	}

	return &schemas.BifrostModelRetrieveResponse{
		Model: schemas.Model{
			ID:               string(providerKey) + "/" + strings.TrimPrefix(model.Name, "models/"),
			Name:             schemas.Ptr(model.DisplayName),
			Description:      schemas.Ptr(model.Description),
			ContextLength:    schemas.Ptr(model.InputTokenLimit),
			MaxInputTokens:   schemas.Ptr(model.InputTokenLimit),
			MaxOutputTokens:  schemas.Ptr(model.OutputTokenLimit),
			SupportedMethods: model.SupportedGenerationMethods,
			Reasoning:        &schemas.ModelReasoning{Supported: schemas.Ptr(model.Thinking)},
		},
	}
}

func ToGeminiListModelsResponse(resp *schemas.BifrostListModelsResponse) *GeminiListModelsResponse {
	if resp == nil {
		return nil
	}

	geminiResponse := &GeminiListModelsResponse{
		Models:        make([]GeminiModel, 0, len(resp.Data)),
		NextPageToken: resp.NextPageToken,
	}

	indexByName := make(map[string]int, len(resp.Data))
	for _, model := range resp.Data {
		resourceName := toGeminiModelResourceName(model.ID)
		var displayName string
		if model.Name != nil && *model.Name != "" {
			displayName = *model.Name
		} else if model.NormalizedName != nil && *model.NormalizedName != "" {
			displayName = *model.NormalizedName
		}
		var description string
		if model.Description != nil {
			description = *model.Description
		}
		var inputLimit int
		if model.MaxInputTokens != nil {
			inputLimit = *model.MaxInputTokens
		} else if model.ContextLength != nil {
			inputLimit = *model.ContextLength
		}
		var outputLimit int
		if model.MaxOutputTokens != nil {
			outputLimit = *model.MaxOutputTokens
		}
		thinking := modelSupportsThinking(&model) || (model.Reasoning != nil && ((model.Reasoning.DefaultEnabled != nil && *model.Reasoning.DefaultEnabled) || len(model.Reasoning.SupportedEfforts) > 0 || (model.Reasoning.Mandatory != nil && *model.Reasoning.Mandatory)))
		var methods []string
		if len(model.SupportedMethods) > 0 {
			methods = append([]string(nil), model.SupportedMethods...)
		} else if inputLimit > 0 || outputLimit > 0 || model.Architecture != nil || len(model.SupportedParameters) > 0 {
			methods = []string{"generateContent"}
		}

		if i, ok := indexByName[resourceName]; ok {
			existing := &geminiResponse.Models[i]
			if existing.DisplayName == "" && displayName != "" {
				existing.DisplayName = displayName
			}
			if existing.Description == "" && description != "" {
				existing.Description = description
			}
			if existing.InputTokenLimit == 0 && inputLimit > 0 {
				existing.InputTokenLimit = inputLimit
			}
			if existing.OutputTokenLimit == 0 && outputLimit > 0 {
				existing.OutputTokenLimit = outputLimit
			}
			if !existing.Thinking && thinking {
				existing.Thinking = true
			}
			if len(existing.SupportedGenerationMethods) == 0 && len(methods) > 0 {
				existing.SupportedGenerationMethods = methods
			}
			continue
		}

		geminiModel := GeminiModel{
			Name:                       resourceName,
			DisplayName:                displayName,
			Description:                description,
			InputTokenLimit:            inputLimit,
			OutputTokenLimit:           outputLimit,
			Thinking:                   thinking,
			SupportedGenerationMethods: methods,
		}
		indexByName[resourceName] = len(geminiResponse.Models)
		geminiResponse.Models = append(geminiResponse.Models, geminiModel)
	}

	return geminiResponse
}
