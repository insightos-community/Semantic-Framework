// Copyright 2026 InsightOS
// SPDX-License-Identifier: Apache-2.0

package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/cloudwego/eino/callbacks"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	"insightos.cn/semantic-framework/internal/store"
)

func boundTraceHandler(st *store.Store) *TraceHandler {
	h := newTestTraceHandler(st)
	h.memoryBinding = &store.MemoryBinding{RunID: "trace-full-run", ProjectID: "trace-full-project", VersionID: "v1"}
	return h
}

// TestTraceFullBodyCapture 验证绑定记忆版本的 Trace 保存结构化完整正文：
// 请求带工具定义与配置，响应带 complete 标记，跨 Trace 读取被拒绝。
func TestTraceFullBodyCapture(t *testing.T) {
	st := openKernelTestStore(t)
	h := boundTraceHandler(st)
	long := strings.Repeat("完整证据", store.SpanIOMaxRunes)
	choice := schema.ToolChoiceAllowed
	ctx := h.OnStart(context.Background(), modelRunInfo(), &model.CallbackInput{
		Messages: []*schema.Message{
			schema.UserMessage(long),
			schema.ToolMessage(`{"api_key":"fixture-secret","ok":true}`, "call-original"),
		},
		Tools: []*schema.ToolInfo{{Name: "memory_read", ParamsOneOf: schema.NewParamsOneOfByParams(
			map[string]*schema.ParameterInfo{"entry_id": {Type: schema.String, Required: true}})}},
		ToolChoice: &choice,
		Config:     &model.Config{Model: "fixture-model", MaxTokens: 100},
	})
	spans, err := st.QuerySpans(h.TraceID())
	if err != nil || len(spans) != 1 {
		t.Fatal(spans, err)
	}
	h.OnEnd(ctx, modelRunInfo(), &model.CallbackOutput{Message: schema.AssistantMessage("完成的响应", nil)})
	h.WaitStreams()

	full, err := st.GetSpanIO(h.TraceID(), spans[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	var request struct {
		Format     string             `json:"format"`
		Messages   []*schema.Message  `json:"messages"`
		Tools      []*schema.ToolInfo `json:"tools"`
		ToolChoice schema.ToolChoice  `json:"tool_choice"`
		Config     model.Config       `json:"config"`
	}
	if err := json.Unmarshal([]byte(full.Input), &request); err != nil {
		t.Fatal(err)
	}
	if request.Format != "model_input" || len(request.Messages) != 2 ||
		len(request.Tools) != 1 || request.Tools[0].Name != "memory_read" ||
		request.ToolChoice != choice || request.Config.Model != "fixture-model" {
		t.Fatal("structured request lost fields")
	}
	if !strings.Contains(full.Input, long) {
		t.Fatal("request body missing content")
	}
	if index := strings.Index(full.Input, "fixture-secret"); index >= 0 {
		start := index - 40
		if start < 0 {
			start = 0
		}
		t.Fatalf("credential leaked: %q", full.Input[start:index+20])
	}
	if len([]rune(full.Input)) <= store.SpanIOMaxRunes {
		t.Fatal("stored body is still bounded by the preview limit")
	}
	var response struct {
		Format   string `json:"format"`
		Complete bool   `json:"complete"`
		Message  struct {
			Content string `json:"content"`
		} `json:"message"`
	}
	if err := json.Unmarshal([]byte(full.Output), &response); err != nil {
		t.Fatal(err)
	}
	if response.Format != "model_output" || !response.Complete || response.Message.Content != "完成的响应" {
		t.Fatal("structured response lost fields")
	}
	if _, err := st.GetSpanIO("foreign-trace", spans[0].ID); err == nil {
		t.Fatal("foreign trace read allowed")
	}
}

// TestTraceInterruptedStreamMarksIncomplete 验证流被中断时保存部分正文、
// complete=false 与捕获错误，而不是把部分输出当成完整输出。
func TestTraceInterruptedStreamMarksIncomplete(t *testing.T) {
	st := openKernelTestStore(t)
	h := boundTraceHandler(st)
	ctx := h.OnStart(context.Background(), modelRunInfo(), &model.CallbackInput{
		Messages: []*schema.Message{schema.UserMessage("开始")},
	})
	spans, err := st.QuerySpans(h.TraceID())
	if err != nil || len(spans) != 1 {
		t.Fatal(spans, err)
	}
	reader, writer := schema.Pipe[callbacks.CallbackOutput](2)
	h.OnEndWithStreamOutput(ctx, modelRunInfo(), reader)
	writer.Send(&model.CallbackOutput{Message: schema.AssistantMessage("保留部分", nil)}, nil)
	writer.Send(nil, context.Canceled)
	writer.Close()
	h.WaitStreams()

	full, err := st.GetSpanIO(h.TraceID(), spans[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	var response struct {
		Complete bool `json:"complete"`
	}
	if err := json.Unmarshal([]byte(full.Output), &response); err != nil {
		t.Fatal(err)
	}
	if response.Complete {
		t.Fatal("interrupted stream marked complete")
	}
	if !strings.Contains(full.Output, "保留部分") {
		t.Fatal("partial output was not kept")
	}
	if !strings.Contains(full.CaptureError, "canceled") {
		t.Fatalf("capture error missing: %q", full.CaptureError)
	}
}

// TestTraceUnboundKeepsPlainText 验证未绑定记忆的 Trace 保持基线纯文本格式，
// 不因记忆能力改变公共 trace 的存储形态。
func TestTraceUnboundKeepsPlainText(t *testing.T) {
	st := openKernelTestStore(t)
	h := newTestTraceHandler(st)
	ctx := h.OnStart(context.Background(), modelRunInfo(), &model.CallbackInput{
		Messages: []*schema.Message{schema.UserMessage("基线请求")},
	})
	spans, err := st.QuerySpans(h.TraceID())
	if err != nil || len(spans) != 1 {
		t.Fatal(spans, err)
	}
	h.OnEnd(ctx, modelRunInfo(), &model.CallbackOutput{Message: schema.AssistantMessage("基线响应", nil)})
	h.WaitStreams()
	full, err := st.GetSpanIO(h.TraceID(), spans[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(full.Input, `"format"`) || strings.Contains(full.Output, `"format"`) {
		t.Fatal("unbound trace unexpectedly stored structured JSON")
	}
	if !strings.Contains(full.Input, "基线请求") || !strings.Contains(full.Output, "基线响应") {
		t.Fatal("plain text body missing")
	}
	if errors.Is(err, context.Canceled) {
		t.Fatal("unexpected cancelled")
	}
}

// TestTraceFullBodyFlagWithoutBinding 验证记忆启用时，未绑定版本的 Trace
// 也保存结构化完整正文（覆盖规划/决策等不绑定记忆的 Run）。
func TestTraceFullBodyFlagWithoutBinding(t *testing.T) {
	st := openKernelTestStore(t)
	h := newTestTraceHandler(st)
	h.fullBody = true
	ctx := h.OnStart(context.Background(), modelRunInfo(), &model.CallbackInput{
		Messages: []*schema.Message{schema.UserMessage("决策输入")},
	})
	spans, err := st.QuerySpans(h.TraceID())
	if err != nil || len(spans) != 1 {
		t.Fatal(spans, err)
	}
	h.OnEnd(ctx, modelRunInfo(), &model.CallbackOutput{Message: schema.AssistantMessage("决策输出", nil)})
	h.WaitStreams()
	full, err := st.GetSpanIO(h.TraceID(), spans[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(full.Input, `"format":"model_input"`) || !strings.Contains(full.Output, `"format":"model_output"`) {
		t.Fatal("full-body flag did not produce structured bodies")
	}
}
