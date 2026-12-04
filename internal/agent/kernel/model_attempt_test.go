// Copyright 2026 InsightOS
// SPDX-License-Identifier: Apache-2.0
package kernel

import (
	"context"
	"errors"
	"io"
	"reflect"
	"testing"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
)

type attemptTestModel struct {
	calls        int
	failFirst    bool
	cancelStream bool
	tools        []*ToolInfo
}

func (m *attemptTestModel) Generate(_ context.Context, _ []*Message, opts ...model.Option) (*Message, error) {
	m.calls++
	m.tools = model.GetCommonOptions(nil, opts...).Tools
	if m.failFirst && m.calls == 1 {
		return nil, timeoutNetworkError{}
	}
	return &Message{ResponseMeta: &schema.ResponseMeta{Usage: &schema.TokenUsage{PromptTokens: 10, CompletionTokens: 20, TotalTokens: 25}}}, nil
}
func (m *attemptTestModel) Stream(ctx context.Context, input []*Message, opts ...model.Option) (*schema.StreamReader[*Message], error) {
	msg, err := m.Generate(ctx, input, opts...)
	if err != nil {
		return nil, err
	}
	if m.cancelStream {
		return schema.StreamReaderWithConvert(schema.StreamReaderFromArray([]*Message{schema.AssistantMessage("pending", nil)}), func(message *Message) (*Message, error) { return message, ctx.Err() }), nil
	}
	return schema.StreamReaderFromArray([]*Message{schema.AssistantMessage("visible", nil), msg, msg, {ResponseMeta: &schema.ResponseMeta{Usage: &schema.TokenUsage{TotalTokens: 40}}}}), nil
}
func TestModelAttemptsAdmissionUsageAndRetry(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(map[bool]string{false: "generate", true: "stream"}[stream], func(t *testing.T) {
			inner := &attemptTestModel{failFirst: true}
			admitted := 0
			var totals []int
			wrapped := WithSafeModelRetry(WithModelAttempts(inner, func(context.Context, []*Message) (ModelAttempt, error) {
				admitted++
				return ModelAttempt{Tools: []*ToolInfo{{Name: "save"}}, Usage: func(n int) error { totals = append(totals, n); return nil }}, nil
			}))
			if stream {
				r, err := wrapped.Stream(context.Background(), nil)
				if err != nil {
					t.Fatal(err)
				}
				defer r.Close()
				for {
					_, err := r.Recv()
					if errors.Is(err, io.EOF) {
						break
					}
					if err != nil {
						t.Fatal(err)
					}
				}
				if !reflect.DeepEqual(totals, []int{30, 30, 40}) {
					t.Fatal(totals)
				}
			} else {
				if _, err := wrapped.Generate(context.Background(), nil); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(totals, []int{30}) {
					t.Fatal(totals)
				}
			}
			if admitted != 2 || inner.calls != 2 || len(inner.tools) != 1 || inner.tools[0].Name != "save" {
				t.Fatal(admitted, inner.calls, inner.tools)
			}
			denied := errors.New("checkpoint cannot be saved")
			guard := WithModelAttempts(inner, func(context.Context, []*Message) (ModelAttempt, error) { return ModelAttempt{}, denied })
			if _, err := guard.Generate(context.Background(), nil); !errors.Is(err, denied) || inner.calls != 2 {
				t.Fatal(err, inner.calls)
			}
			guard = WithModelAttempts(inner, func(context.Context, []*Message) (ModelAttempt, error) {
				return ModelAttempt{Usage: func(int) error { return denied }}, nil
			})
			if stream {
				r, err := guard.Stream(context.Background(), nil)
				if err != nil {
					t.Fatal(err)
				}
				defer r.Close()
				_, _ = r.Recv()
				if _, err = r.Recv(); !errors.Is(err, denied) {
					t.Fatal("stream swallowed accounting error", err)
				}
			} else if _, err := guard.Generate(context.Background(), nil); !errors.Is(err, denied) {
				t.Fatal(err)
			}
			canceled, cancel := context.WithCancel(context.Background())
			cancel()
			before := inner.calls
			if _, err := guard.Stream(canceled, nil); !errors.Is(err, context.Canceled) || inner.calls != before {
				t.Fatal(err)
			}
			if WithModelAttempts(inner, nil) != inner {
				t.Fatal("ordinary models changed")
			}
		})
	}
}

func TestModelAttemptsCancelEstablishedStream(t *testing.T) {
	inner := &attemptTestModel{cancelStream: true}
	admitted, reported := 0, 0
	wrapped := WithSafeModelRetry(WithModelAttempts(inner, func(context.Context, []*Message) (ModelAttempt, error) {
		admitted++
		return ModelAttempt{Usage: func(int) error { reported++; return nil }}, nil
	}))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reader, err := wrapped.Stream(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	cancel()
	if _, err = reader.Recv(); !errors.Is(err, context.Canceled) || admitted != 1 || inner.calls != 1 || reported != 0 {
		t.Fatal("canceled stream retried or acknowledged usage", err, admitted, inner.calls, reported)
	}
}
