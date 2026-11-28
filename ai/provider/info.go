package provider

import (
	"github.com/futurenestit/harness/ai"
	"github.com/futurenestit/harness/ai/api/anthropicmessages"
	"github.com/futurenestit/harness/ai/api/bedrockconverse"
	"github.com/futurenestit/harness/ai/api/googlegenai"
	"github.com/futurenestit/harness/ai/api/openaicompletions"
	"github.com/futurenestit/harness/ai/api/openaidecisions"
	"github.com/futurenestit/harness/ai/api/openaiembeddings"
	"github.com/futurenestit/harness/ai/api/openaiimages"
	"github.com/futurenestit/harness/ai/api/openairesponses"
	"github.com/futurenestit/harness/ai/api/systemone"
	"github.com/futurenestit/harness/ai/provider/openrouter"
)

// editedInfo returns m's info after edit, keeping what names the model.
func editedInfo(m interface{ Info() ai.ModelInfo }, edit func(*ai.ModelInfo)) ai.ModelInfo {
	info := m.Info()
	edited := info
	edit(&edited)
	edited.Provider, edited.ID, edited.Type = info.Provider, info.ID, info.Type
	return edited
}

// chatLimits are the settings every chat adapter has for its limits and
// prices.
type chatLimits struct {
	contextWindow, maxOutput *int
	pricing                  *ai.Pricing
}

func (l chatLimits) set(info ai.ModelInfo) {
	*l.contextWindow, *l.maxOutput, *l.pricing = info.ContextWindow, info.MaxOutput, info.Pricing
}

func editChatInfo(m ai.ChatModel, edit func(*ai.ModelInfo)) ai.ChatModel {
	info := editedInfo(m, edit)
	switch a := m.(type) {
	case *anthropicmessages.Model:
		chatLimits{&a.ContextWindow, &a.MaxOutput, &a.Pricing}.set(info)
	case *openairesponses.Model:
		chatLimits{&a.ContextWindow, &a.MaxOutput, &a.Pricing}.set(info)
		a.Reasoning = info.Thinking
	case *openaicompletions.Model:
		chatLimits{&a.ContextWindow, &a.MaxOutput, &a.Pricing}.set(info)
		a.Reasoning, a.TextOnly, a.Documents = info.Thinking, !info.Images, info.Documents
	case *openrouter.Model:
		chatLimits{&a.ContextWindow, &a.MaxOutput, &a.Pricing}.set(info)
		a.TextOnly = !info.Images
	case *bedrockconverse.Model:
		chatLimits{&a.ContextWindow, &a.MaxOutput, &a.Pricing}.set(info)
		a.TextOnly = !info.Images
	case *googlegenai.Model:
		chatLimits{&a.ContextWindow, &a.MaxOutput, &a.Pricing}.set(info)
	}
	return chatWithInfo{m, info}
}

func editClassifierInfo(m ai.ClassifierModel, edit func(*ai.ModelInfo)) ai.ClassifierModel {
	info := editedInfo(m, edit)
	switch a := m.(type) {
	case *openaidecisions.Model:
		a.Pricing = info.Pricing
	case *openaicompletions.Classifier:
		a.Model.Pricing = info.Pricing
	case *systemone.Model:
		a.Pricing = info.Pricing
	}
	return classifierWithInfo{m, info}
}

func editImageInfo(m *openaiimages.Model, edit func(*ai.ModelInfo)) ai.ImageModel {
	info := editedInfo(m, edit)
	m.Pricing = info.Pricing
	return imageWithInfo{m, info}
}

func editEmbeddingInfo(m *openaiembeddings.Model, edit func(*ai.ModelInfo)) ai.EmbeddingModel {
	info := editedInfo(m, edit)
	m.ContextWindow, m.Pricing = info.ContextWindow, info.Pricing
	return embeddingWithInfo{m, info}
}

type chatWithInfo struct {
	ai.ChatModel
	info ai.ModelInfo
}

func (m chatWithInfo) Info() ai.ModelInfo { return m.info }

type classifierWithInfo struct {
	ai.ClassifierModel
	info ai.ModelInfo
}

func (m classifierWithInfo) Info() ai.ModelInfo { return m.info }

type imageWithInfo struct {
	ai.ImageModel
	info ai.ModelInfo
}

func (m imageWithInfo) Info() ai.ModelInfo { return m.info }

type embeddingWithInfo struct {
	ai.EmbeddingModel
	info ai.ModelInfo
}

func (m embeddingWithInfo) Info() ai.ModelInfo { return m.info }
