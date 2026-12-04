// Copyright 2026 InsightOS
// SPDX-License-Identifier: Apache-2.0

package kernel

import (
	"context"
	"strings"
	"testing"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	"insightos.cn/semantic-framework/internal/store"
)

// TestTraceFullBodyCapture 验证记忆抽取所需的完整模型正文：超过预览上限的
// 请求仍完整落库，密钥被脱敏，跨 Trace 读取被拒绝。
func TestTraceFullBodyCapture(t *testing.T) {
	st := openKernelTestStore(t)
	h := newTestTraceHandler(st)
	// 完整正文只对绑定记忆版本的 Trace 采集。
	h.memoryBinding = &store.MemoryBinding{RunID: "trace-full-run", ProjectID: "trace-full-project", VersionID: "v1"}
	long := strings.Repeat("完整证据", store.SpanIOMaxRunes)
	ctx := h.OnStart(context.Background(), modelRunInfo(), &model.CallbackInput{
		Messages: []*schema.Message{
			schema.UserMessage(long),
			schema.ToolMessage(`{"api_key":"fixture-secret","ok":true}`, "call-original"),
		},
		Config: &model.Config{Model: "fixture-model", MaxTokens: 100},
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
	if !strings.Contains(full.Input, long) {
		t.Fatal("complete request body was not stored")
	}
	if full.InputTruncated {
		t.Fatal("complete body must not be marked truncated")
	}
	if strings.Contains(full.Input, "fixture-secret") {
		t.Fatal("credential leaked into stored body")
	}
	if len([]rune(full.Input)) <= store.SpanIOMaxRunes {
		t.Fatal("stored body is still bounded by the preview limit")
	}
	full, err = st.GetSpanIO(h.TraceID(), spans[0].ID)
	if err != nil || !strings.Contains(full.Output, "完成的响应") {
		t.Fatal(full, err)
	}
	if _, err := st.GetSpanIO("foreign-trace", spans[0].ID); err == nil {
		t.Fatal("foreign trace read allowed")
	}
}
