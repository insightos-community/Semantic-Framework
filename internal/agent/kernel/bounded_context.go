// Copyright 2026 InsightOS
// SPDX-License-Identifier: Apache-2.0

package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/schema"
)

// ErrContextBudgetExceeded means no model request was sent for the oversized
// input. The caller can save an incomplete checkpoint and resume explicitly.
var ErrContextBudgetExceeded = errors.New("模型输入超过有界上下文预算")

// BoundedContextConfig opts a short-lived agent out of generative summarization.
// MaxInputBytes bounds encoded messages and tool descriptions; it does not
// claim to be an exact count for an individual provider's tokenizer.
// BeforeModel is called with false if this request will not be sent.
type BoundedContextConfig struct {
	MaxInputBytes int
	BeforeModel   func(context.Context, bool) error
	// RewriteInput may shrink explicitly permitted dynamic messages using the
	// same encoded messages+tools budget checked immediately afterwards.
	// Fixed instructions and other messages remain its caller's responsibility.
	RewriteInput func(context.Context, []*schema.Message, []*schema.ToolInfo, int) ([]*schema.Message, error)
	// PreparedInput observes the exact messages selected for this request. It
	// must not claim delivery until AfterModel confirms a successful response.
	PreparedInput func(context.Context, bool, []*schema.Message) error
	// AfterModel is invoked only after the model has returned a response.
	AfterModel func(context.Context) error
}

type boundedContextMiddleware struct {
	adk.BaseChatModelAgentMiddleware
	config BoundedContextConfig
}

func (m *boundedContextMiddleware) BeforeModelRewriteState(ctx context.Context, state *adk.ChatModelAgentState,
	_ *adk.ModelContext) (context.Context, *adk.ChatModelAgentState, error) {
	if m.config.RewriteInput != nil {
		messages, err := m.config.RewriteInput(ctx, state.Messages, state.ToolInfos, m.config.MaxInputBytes)
		if err != nil {
			return ctx, state, fmt.Errorf("整理模型输入失败: %w", err)
		}
		state.Messages = messages
	}
	size, err := BoundedModelInputSize(state.Messages, state.ToolInfos)
	if err != nil {
		return ctx, state, fmt.Errorf("计算模型输入大小失败: %w", err)
	}
	allowed := size <= m.config.MaxInputBytes
	if m.config.BeforeModel != nil {
		if err := m.config.BeforeModel(ctx, allowed); err != nil {
			return ctx, state, err
		}
	}
	if m.config.PreparedInput != nil {
		if err := m.config.PreparedInput(ctx, allowed, state.Messages); err != nil {
			return ctx, state, err
		}
	}
	if !allowed {
		return ctx, state, fmt.Errorf("%w（%d/%d 字节）", ErrContextBudgetExceeded, size, m.config.MaxInputBytes)
	}
	return ctx, state, nil
}

// BoundedModelInputSize reports the exact UTF-8 length of the JSON checked by
// this middleware, including serialized tool schemas. It is not a token count.
func BoundedModelInputSize(messages []*schema.Message, tools []*schema.ToolInfo) (int, error) {
	body, err := json.Marshal(struct {
		Messages []*schema.Message  `json:"messages"`
		Tools    []*schema.ToolInfo `json:"tools"`
	}{messages, tools})
	if err != nil {
		return 0, err
	}
	return len(body), nil
}

// AfterModelRewriteState runs only after the model returned successfully. It
// must not acknowledge input merely because a request was prepared or sent.
func (m *boundedContextMiddleware) AfterModelRewriteState(ctx context.Context, state *adk.ChatModelAgentState,
	_ *adk.ModelContext) (context.Context, *adk.ChatModelAgentState, error) {
	if m.config.AfterModel != nil {
		if err := m.config.AfterModel(ctx); err != nil {
			return ctx, state, err
		}
	}
	return ctx, state, nil
}
