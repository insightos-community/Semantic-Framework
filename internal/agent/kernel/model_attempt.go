// Copyright 2026 InsightOS
// SPDX-License-Identifier: Apache-2.0
package kernel

import (
	"context"
	"errors"

	"github.com/cloudwego/eino/components"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
)

// ToolInfo is the public description accepted by bounded input assembly.
type ToolInfo = schema.ToolInfo

// ModelAttempt describes one admitted provider call. A nil Tools leaves the
// caller's selection unchanged. Usage receives positive cumulative tokens;
// absent usage never acknowledges or refunds the caller's reservation.
type ModelAttempt struct {
	Tools []*ToolInfo
	Usage func(total int) error
}

// WithModelAttempts belongs inside safe retry, so every attempt is admitted.
// Policy and persistence stay with the caller; stream/options stay in Kernel.
func WithModelAttempts(inner Model, before func(context.Context, []*Message) (ModelAttempt, error)) Model {
	if before == nil {
		return inner
	}
	return &attemptModel{inner: inner, before: before}
}

type attemptModel struct {
	inner  Model
	before func(context.Context, []*Message) (ModelAttempt, error)
}

func (m *attemptModel) GetType() string {
	if typed, ok := m.inner.(components.Typer); ok {
		return typed.GetType()
	}
	return "unknown"
}
func (m *attemptModel) IsCallbacksEnabled() bool { return components.IsCallbacksEnabled(m.inner) }
func attemptOptions(a ModelAttempt, opts []model.Option) []model.Option {
	if a.Tools == nil {
		return opts
	}
	return append(append([]model.Option(nil), opts...), model.WithTools(a.Tools))
}
func (a ModelAttempt) record(message *Message) error {
	if a.Usage == nil || message == nil || message.ResponseMeta == nil || message.ResponseMeta.Usage == nil {
		return nil
	}
	u := message.ResponseMeta.Usage
	if total := max(u.TotalTokens, u.PromptTokens+u.CompletionTokens); total > 0 {
		return a.Usage(total)
	}
	return nil
}
func (m *attemptModel) Generate(ctx context.Context, input []*Message, opts ...model.Option) (*Message, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	a, err := m.before(ctx, input)
	if err != nil {
		return nil, err
	}
	message, err := m.inner.Generate(ctx, input, attemptOptions(a, opts)...)
	return message, errors.Join(err, a.record(message))
}
func (m *attemptModel) Stream(ctx context.Context, input []*Message, opts ...model.Option) (*schema.StreamReader[*Message], error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	a, err := m.before(ctx, input)
	if err != nil {
		return nil, err
	}
	reader, err := m.inner.Stream(ctx, input, attemptOptions(a, opts)...)
	if err != nil {
		return nil, err
	}
	return schema.StreamReaderWithConvert(reader, func(message *Message) (*Message, error) { return message, a.record(message) }), nil
}
