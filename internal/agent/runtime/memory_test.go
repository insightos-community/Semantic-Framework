// Copyright 2026 InsightOS
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudwego/eino/schema"
	"insightos.cn/semantic-framework/internal/agent/kernel"
	"insightos.cn/semantic-framework/internal/memory"
	"insightos.cn/semantic-framework/internal/store"
	"insightos.cn/semantic-framework/internal/tool"
	"insightos.cn/semantic-framework/pkg/config"
	"insightos.cn/semantic-framework/pkg/llm"
)

func TestMemoryRetryEligibilityPersistsAcrossWakeups(t *testing.T) {
	now := time.Now().UTC()
	input := memory.Record{ProjectID: "project", PromptVersion: memory.PromptVersion, InputRefs: []memory.InputRef{{Kind: "workflow", ID: "workflow"}}}
	first, ok := memoryAttempt(nil, input, false, now)
	if !ok || first.RetryCount != 0 {
		t.Fatal(first, ok)
	}
	first.Result = "error"
	first.RetryAt = now.Add(time.Minute)
	if _, ok := memoryAttempt([]memory.Record{first}, input, false, now); ok {
		t.Fatal("early retry admitted")
	}
	next, ok := memoryAttempt([]memory.Record{first}, input, false, now.Add(time.Minute))
	if !ok || next.RetryCount != 1 || next.RetryGroup != first.RetryGroup {
		t.Fatal(next, ok)
	}
	first.RetryCount = 3
	if _, ok := memoryAttempt([]memory.Record{first}, input, false, now.Add(time.Hour)); ok {
		t.Fatal("retry limit ignored")
	}
	first.Paused = true
	if _, ok := memoryAttempt([]memory.Record{first}, input, false, now.Add(time.Hour)); ok {
		t.Fatal("paused input resumed automatically")
	}
	next, ok = memoryAttempt([]memory.Record{first}, input, true, now.Add(time.Hour))
	if !ok || next.RetryCount != 0 || next.RetryGroup == first.RetryGroup {
		t.Fatal("manual reset did not start a new retry cycle")
	}
}

func TestMemoryBusinessEntriesUseRealToolsAndOneNavigation(t *testing.T) {
	fx := newTestFixture(t)
	model := kernel.NewMockChatModel()
	svc := newWorkflowRuntimeForTest(t, fx, model)
	defer svc.Shutdown()
	robotDir := filepath.Join(fx.profileRoot, "robot")
	if err := os.MkdirAll(robotDir, 0700); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"role.yaml": "name: robot\nmode: worker\nmodel: mock\n", "AGENT.md": "只执行当前批准的 Robot 任务。"} {
		if err := os.WriteFile(filepath.Join(robotDir, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	svc.registry = tool.NewRegistry()
	svc.executor = tool.NewExecutor(svc.registry, tool.ExecutorOptions{Logger: fx.logger})
	if err := svc.ConfigureMemory(config.MemoryConfig{Enabled: true, Root: t.TempDir(), OutputRoot: t.TempDir(), SummaryMaxRunes: 6000, ToolMaxRunes: 12000}); err != nil {
		t.Fatal(err)
	}
	project, err := fx.st.CreateProject("entry-owner", "entries")
	if err != nil {
		t.Fatal(err)
	}
	session := store.ChatSession{ID: "memory-entry-session", UserID: project.OwnerID, ProjectID: project.ID, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	if err := fx.st.CreateChatSession(session); err != nil {
		t.Fatal(err)
	}
	record := memory.Record{ID: "entry-version", ProjectID: project.ID, SessionID: session.ID, StartedAt: time.Now().UTC(), SourceCutoffAt: time.Now().UTC(), PromptVersion: memory.PromptVersion, RetryGroup: "entry-group"}
	candidate, err := svc.memory.files.Candidate(project.ID, record)
	if err != nil {
		t.Fatal(err)
	}
	body := "## mem-entry 检查\n\n适用条件\n当前任务。\n\n经验正文\n先验证实际结果。\n\n证据引用\n- [workflow:wf-test]\n"
	for name, text := range map[string]string{"MEMORY.md": body, "memory_summary.md": "- mem-entry 当前任务的检查。"} {
		if err := memory.WriteAtomic(filepath.Join(candidate, name), []byte(text)); err != nil {
			t.Fatal(err)
		}
	}
	if err := svc.memory.files.Publish(candidate, record); err != nil {
		t.Fatal(err)
	}
	cases := []struct{ name, agent, kind, purpose string }{
		{"conversation", "leader", store.RunKindConversation, ""},
		{"conversation-plan", "leader", store.RunKindConversation, interactionModePlan},
		{"planning", "developer-1", store.RunKindTaskPlanning, ""},
		{"task", "developer-1", store.RunKindTaskExecution, "conversation_task"},
		{"robot", "robot:r1pro-test", store.RunKindTaskExecution, ""},
		{"recovery", "robot:r1pro-test", store.RunKindTaskExecution, runtimePurposeTaskRecovery},
	}
	drafts := []store.TaskDraft{}
	for _, tc := range cases {
		if tc.kind == store.RunKindConversation {
			continue
		}
		role := "developer"
		if strings.HasPrefix(tc.agent, "robot:") {
			role = "robot"
		}
		drafts = append(drafts, store.TaskDraft{ID: "memory-entry-task-" + tc.name, RequiredRole: role, Goal: "核对当前任务"})
	}
	workflow := approveRuntimeWorkflow(t, fx.st, project, session, store.WorkflowDraft{Goal: "memory entry contracts", Tasks: drafts}, time.Now().UTC())
	tasks := map[string]store.Task{}
	for _, task := range workflow.Tasks {
		tasks[task.ID] = task
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var rt *sessionRuntime
			var err error
			if tc.name == "conversation" {
				prof, e := svc.profileForSessionAgent(session.ID, tc.agent)
				if e != nil {
					t.Fatal(e)
				}
				rt, err = svc.buildConversationAgentRuntime(context.Background(), session.ID, tc.agent, prof)
			} else {
				rt, err = svc.buildPurposeRuntime(context.Background(), session.ID, tc.agent, tc.kind, tc.purpose)
			}
			if err != nil || !rt.memoryEligible {
				t.Fatal("business memory runtime missing", err)
			}
			run := store.RunSession{ID: "memory-entry-" + tc.name, ProjectID: project.ID, ChatSessionID: session.ID, AgentID: tc.agent, Kind: tc.kind, ContextID: "memory-entry:" + tc.name, Status: store.RunStatusRunning, TraceID: "memory-entry-trace-" + tc.name}
			if tc.kind != store.RunKindConversation {
				task := tasks["memory-entry-task-"+tc.name]
				run.TaskID = task.ID
				run.WorkflowID = workflow.Workflow.ID
				run.ContextID = task.ContextID
			}
			if err := fx.st.CreateRunSession(run); err != nil {
				t.Fatal(err)
			}
			scope := tool.WithExecutionScope(context.Background(), tool.ExecutionScope{RunID: run.ID, RunKind: tc.kind, AgentID: tc.agent, ProjectID: project.ID, SessionID: session.ID, OwnerID: project.OwnerID, WorkspaceRoot: project.WorkspaceRoot, InteractionMode: tc.purpose, MemoryBound: true})
			model.SetScript(kernel.MockReply{ToolCalls: []schema.ToolCall{{ID: "read-" + tc.name, Type: "function", Function: schema.FunctionCall{Name: "memory_read", Arguments: `{"entry_id":"mem-entry"}`}}}}, kernel.MockReply{Content: "已读取经验，继续核对当前事实。"})
			if tc.kind == store.RunKindConversation {
				err = svc.run(scope, rt, run, []*schema.Message{schema.SystemMessage("Project Memory（用户维护）")}, schema.UserMessage("当前任务"))
			} else {
				_, failure, e := svc.consumePurposeRun(scope, rt, run, []*schema.Message{schema.SystemMessage("Project Memory（用户维护）"), schema.UserMessage("当前任务")})
				err = e
				if failure != nil {
					t.Fatal("memory tool was denied", failure)
				}
				if _, e := fx.st.FinishRunSession(run.ID, nil, store.RunStatusCompleted, "", time.Now().UTC()); e != nil {
					t.Fatal(e)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			spans, err := fx.st.GetSpans(run.TraceID)
			if err != nil {
				t.Fatal(err)
			}
			readFound := false
			for _, span := range spans {
				if span.Kind == "Tool" {
					io, e := fx.st.GetSpanIO(run.TraceID, span.ID)
					if e == nil && strings.Contains(io.Output, "先验证实际结果") && strings.Contains(io.Output, record.ID) {
						readFound = true
					}
				}
				if !strings.Contains(span.Attrs, record.ID) {
					t.Fatal("trace lost fixed version", span.Attrs)
				}
			}
			if !readFound {
				t.Fatal("real memory tool result was not traced")
			}
		})
	}
	for _, input := range model.CallInputs() {
		count := 0
		for _, message := range input {
			if message.Role == schema.Tool && strings.Contains(message.Content, "mem-entry") {
				encoded, err := json.Marshal(message.Extra["memory_sources"])
				if err != nil || !strings.Contains(string(encoded), "prior_memory:"+record.ID+":mem-entry") {
					t.Fatal("actual memory receipt lost confirmed provenance", string(encoded), err)
				}
			}
			if message.Extra["automatic_memory_navigation"] == true {
				count++
			}
		}
		if count != 1 {
			t.Fatal("actual model input did not contain exactly one navigation", count)
		}
	}
	for _, purpose := range []string{runtimePurposeWorkflowSummary, runtimePurposeRobotDecision, runtimePurposeRobotNavigationDecision, "memory_extract", "memory_consolidate", "future_local_decision"} {
		if memoryEligiblePurpose(purpose) {
			t.Fatal("special-purpose Run unexpectedly gained business memory", purpose)
		}
	}
}

func TestMemoryWorkerWakeupsAndShutdownPreserveRetryState(t *testing.T) {
	fx := newTestFixture(t)
	svc := newWorkflowRuntimeForTest(t, fx, kernel.NewMockChatModel())
	if err := svc.ConfigureMemory(config.MemoryConfig{Enabled: true, Root: t.TempDir(), OutputRoot: t.TempDir(), SummaryMaxRunes: 6000, ToolMaxRunes: 12000}); err != nil {
		t.Fatal(err)
	}
	project, err := fx.st.CreateProject("worker-owner", "memory worker")
	if err != nil {
		t.Fatal(err)
	}
	session := store.ChatSession{ID: "worker-session", ProjectID: project.ID, UserID: project.OwnerID, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	if err := fx.st.CreateChatSession(session); err != nil {
		t.Fatal(err)
	}
	view := approveRuntimeWorkflow(t, fx.st, project, session, store.WorkflowDraft{Goal: "worker", Tasks: []store.TaskDraft{{ID: "memory-worker-task", RequiredRole: "developer", Goal: "worker"}}}, time.Now().UTC())
	stopping, err := fx.st.TransitionWorkflow(view.Workflow.ID, view.Workflow.Revision, store.WorkflowStatusStopping, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fx.st.TransitionWorkflow(stopping.ID, stopping.Revision, store.WorkflowStatusStopped, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	var calls atomic.Int32
	svc.buildModel = func(ctx context.Context, entry llm.Provider, key string) (kernel.Model, error) {
		if calls.Add(1) == 1 {
			close(started)
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	svc.TryStartMemoryPipeline(project.ID)
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		svc.Shutdown()
		t.Fatal("memory worker did not start")
	}
	for range 12 {
		svc.TryStartMemoryPipeline(project.ID)
	}
	svc.Shutdown()
	if calls.Load() != 1 {
		t.Fatal("overlapping project pipelines ran", calls.Load())
	}
	svc.memory.mu.Lock()
	jobs := len(svc.memory.jobs)
	svc.memory.mu.Unlock()
	if jobs != 0 {
		t.Fatal("memory worker remained active after shutdown")
	}
	records, err := scanMemoryRecords(svc.memory.files.OutputRoot, view.Workflow.ID, "extraction.md", project.ID)
	if err != nil || len(records) != 1 || records[0].Result != "error" || records[0].Paused || records[0].RetryAt.IsZero() {
		t.Fatal("shutdown did not retain a retryable attempt", records, err)
	}
	root := svc.memory.files.Root
	before := svc.memory.enabledAt
	restarted := NewService(Deps{Store: fx.st, Logger: fx.logger})
	defer restarted.Shutdown()
	if err := restarted.ConfigureMemory(config.MemoryConfig{Enabled: true, Root: root, OutputRoot: svc.memory.files.OutputRoot, SummaryMaxRunes: 6000, ToolMaxRunes: 12000}); err != nil {
		t.Fatal(err)
	}
	if !restarted.memory.enabledAt.Equal(before) {
		t.Fatal("restart changed initial activation time")
	}
}
