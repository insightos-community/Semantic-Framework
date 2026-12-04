// Copyright 2026 InsightOS
// SPDX-License-Identifier: Apache-2.0
package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	modelapi "github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	"insightos.cn/semantic-framework/internal/agent/kernel"
	"insightos.cn/semantic-framework/internal/memory"
	"insightos.cn/semantic-framework/pkg/llm"
)

type memoryProtocolModel struct {
	kernel.Model
	t *testing.T
}

func (m memoryProtocolModel) check(input []*schema.Message, opts []modelapi.Option) {
	m.t.Helper()
	tools := modelapi.GetCommonOptions(nil, opts...).Tools
	if memoryModelState(m.t, input)["must_save"] == true {
		if len(tools) != 1 || tools[0].Name != "memory_submit" {
			m.t.Fatal("provider received a tool forbidden in save-only mode", tools)
		}
	} else if len(tools) != 2 {
		m.t.Fatal("ordinary reading lost its tools", tools)
	}
}

func (m memoryProtocolModel) Generate(ctx context.Context, input []*schema.Message, opts ...modelapi.Option) (*schema.Message, error) {
	m.check(input, opts)
	return m.Model.Generate(ctx, input, opts...)
}

func (m memoryProtocolModel) Stream(ctx context.Context, input []*schema.Message, opts ...modelapi.Option) (*schema.StreamReader[*schema.Message], error) {
	m.check(input, opts)
	return m.Model.Stream(ctx, input, opts...)
}

func TestMemoryUnifiedReadTarget(t *testing.T) {
	for _, original := range []memoryReadArgs{
		{Action: "read", Path: "source/空 格#?%", Reference: "[event:a/#?%🧠]", Offset: 3},
		{Action: "read", Path: "MEMORY.md", EntryID: "mem-条件#%"},
	} {
		data, err := json.Marshal(original)
		var restored memoryReadArgs
		if err != nil || json.Unmarshal(data, &restored) != nil || restored != original {
			t.Fatal("locator lost source identity", string(data), err)
		}
	}
	task := &memoryTask{directory: t.TempDir(), sources: map[string]memorySource{}, inputLimit: 24000, readLimit: 2000,
		cp: memoryCheckpoint{TokenLimit: 100000, CallLimit: 20}}
	task.addSnapshot("input", memory.Snapshot{Evidence: []memory.Evidence{{Kind: "run", ID: "r", Body: json.RawMessage(`{"observation":"single controlled trial"}`)}}}, false)
	if _, err := task.modelInput(context.Background(), nil, nil, 24000); err != nil {
		t.Fatal(err)
	}
	reader := &memoryTaskTool{task: task}
	listing, err := reader.Run(context.Background(), `{"action":"read","target":"input"}`)
	if err != nil {
		t.Fatal("collection read must return locators", err)
	}
	var result struct {
		Matches []struct {
			Read json.RawMessage `json:"read"`
		} `json:"matches"`
	}
	if err := json.Unmarshal([]byte(listing), &result); err != nil || len(result.Matches) != 1 {
		t.Fatal(listing, err)
	}
	route := string(result.Matches[0].Read)
	if !strings.Contains(route, `"target":`) || strings.Contains(route, `"path":`) || strings.Contains(route, `"reference":`) {
		t.Fatal("conditional read parameters survived", route)
	}
	body, err := reader.Run(context.Background(), route)
	if err != nil || !strings.Contains(body, "single controlled trial") {
		t.Fatal(body, err)
	}
	for _, target := range []string{"../foreign", "https://example.org/input", "input#[run:foreign]"} {
		args, _ := json.Marshal(map[string]any{"action": "read", "target": target})
		if _, err := reader.Run(context.Background(), string(args)); err == nil {
			t.Fatal("foreign target accepted", target)
		}
	}
}

func TestMemorySaveOnlyRejectsRepeatedReadsBeforeFirstSave(t *testing.T) {
	_, svc, project, _, _ := newMemorySoftwareFixture(t)
	svc.memory.maxTotalTokens = 60000
	var model *kernel.MockChatModel
	var failed *memoryTask
	svc.buildModel = func(ctx context.Context, _ llm.Provider, _ string) (kernel.Model, error) {
		failed = ctx.Value(memoryTaskKey{}).(*memoryTask)
		model = kernel.NewMockChatModel()
		read := kernel.MockReply{ToolCalls: []schema.ToolCall{{ID: "refused", Type: "function", Function: schema.FunctionCall{Name: "memory_files", Arguments: `{"action":"read","target":"draft/index"}`}}}}
		model.SetScript(read, read, memorySubmission(map[string]any{"upserts": []any{}, "summary": "Too late", "complete_batch": true, "done": true}))
		return memoryProtocolModel{Model: model, t: t}, nil
	}
	if err := svc.memoryBatch(context.Background(), project.ID, nil, false); err == nil {
		t.Fatal("refused-read loop completed")
	}
	if model == nil || len(model.CallInputs()) != 2 {
		t.Fatal("save-only mode must allow at most one corrective attempt", len(model.CallInputs()))
	}
	previous := failed.cp
	record, err := memory.LoadRecord(failed.directory, "extraction.md")
	if err != nil || !record.Paused {
		t.Fatal("protocol exhaustion must pause automatic wakeups", err)
	}
	var resumed *memoryTask
	svc.buildModel = func(ctx context.Context, _ llm.Provider, _ string) (kernel.Model, error) {
		if resumed == nil {
			resumed = ctx.Value(memoryTaskKey{}).(*memoryTask)
		}
		m := kernel.NewMockChatModel()
		m.SetScript(memorySubmission(map[string]any{"upserts": []any{}, "summary": "Finished from the fixed input", "complete_batch": true, "done": true}))
		return m, nil
	}
	if err := svc.memoryBatch(context.Background(), project.ID, nil, true); err != nil {
		t.Fatal(err)
	}
	if resumed.cp.TokenLimit != previous.TokenLimit || resumed.cp.CallLimit != previous.CallLimit || resumed.cp.Calls <= previous.Calls {
		t.Fatal("protocol retry refreshed spending instead of only releasing the correction cutoff")
	}
}

func TestMemorySavedReviewDeliveredWithoutToolRead(t *testing.T) {
	_, svc, project, _, view := newMemorySoftwareFixture(t)
	var models []*kernel.MockChatModel
	svc.buildModel = func(_ context.Context, p llm.Provider, _ string) (kernel.Model, error) {
		m := kernel.NewMockChatModel()
		models = append(models, m)
		change := map[string]any{"upserts": []memory.DraftEntry{{ID: "mem-condition", Topic: "Check rollback", Conditions: "Single controlled trial; production unverified.", Experience: "Check rollback before changing the schema.", Evidence: []string{"[workflow:" + view.Workflow.ID + "]"}}}, "complete_batch": true, "done": true}
		if p.Options["max_tokens"] == 32768 {
			change["summary"] = "Source boundary: one controlled trial, production unverified."
		} else {
			change["done"] = false
		}
		m.SetScript(memorySubmission(change), memorySubmission(map[string]any{"upserts": []any{}, "complete_batch": true, "done": true}))
		return memoryProtocolModel{Model: m, t: t}, nil
	}
	if err := svc.memoryBatch(context.Background(), project.ID, nil, false); err != nil {
		t.Fatal(err)
	}
	if len(models) != 2 || len(models[1].CallInputs()) != 2 {
		t.Fatal("review introduced an extra lookup call")
	}
	state := memoryModelState(t, models[1].CallInputs()[1])
	review, _ := json.Marshal(state["saved_review"])
	for _, expected := range []string{"Single controlled trial", "Source boundary", "production unverified"} {
		if !strings.Contains(string(review), expected) {
			t.Fatal("saved review lost draft or source scope", string(review))
		}
	}
}

func TestMemorySavedReviewResumesWithoutSkippingScope(t *testing.T) {
	ctx := context.Background()
	task := &memoryTask{directory: t.TempDir(), phase: "memory_consolidate", sources: map[string]memorySource{}, readLimit: 12000, inputLimit: 24000, summaryLimit: 6000,
		allowed: map[string]bool{"workflow:w": true}, cp: memoryCheckpoint{TokenLimit: 1000000, CallLimit: 40}}
	task.addSnapshot("fixed/input", memory.Snapshot{WorkflowID: "w", Evidence: []memory.Evidence{{Kind: "workflow", ID: "w", Body: json.RawMessage(`{}`)}}}, false)
	task.catalog[0]["summary"] = "fixed/summary"
	scope := strings.Repeat("受控测试🧠", 4000) + "SOURCE-END: production unverified"
	task.sources["fixed/summary"] = memorySource{body: scope}
	if _, err := task.modelInput(ctx, nil, nil, 24000); err != nil {
		t.Fatal(err)
	}
	_ = task.afterModel(ctx)
	entry := memory.DraftEntry{ID: "mem-long", Topic: "Scoped result", Conditions: "Controlled test only", Experience: strings.Repeat("有条件的观察。", 1500), Evidence: []string{"[workflow:w] 单次受控观察。\n[workflow:w] 不代表生产验证。"}}
	if err := task.submit(memorySubmitArgs{Upserts: []memory.DraftEntry{entry}}); err != nil {
		t.Fatal(err)
	}
	var deliveredScope strings.Builder
	for count := 0; !task.cp.Done; count++ {
		if count >= 30 {
			t.Fatal("review pagination did not converge")
		}
		input, err := task.modelInput(ctx, nil, nil, 24000)
		if err != nil {
			t.Fatal(err)
		}
		size, _ := kernel.BoundedModelInputSize(input, nil)
		if size > 24000 {
			t.Fatal("review escaped input bound", size)
		}
		before := task.cp
		if err := task.submit(memorySubmitArgs{Done: true}); err == nil || !sameMemoryJSON(before, task.cp) {
			t.Fatal("unsent review finalized")
		}
		state := memoryModelState(t, input)
		for _, item := range state["saved_review"].([]any) {
			page := item.(map[string]any)
			if page["source"] == "fixed/summary" {
				deliveredScope.WriteString(page["body"].(string))
			}
		}
		_ = task.afterModel(ctx)
		remaining := state["review_remaining"].(bool)
		if remaining {
			if err := task.submit(memorySubmitArgs{Done: true}); err == nil {
				t.Fatal("remaining source scope was skipped")
			}
		}
		if err := task.submit(memorySubmitArgs{Done: !remaining}); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(filepath.Join(task.directory, "checkpoint.json"))
		if err != nil {
			t.Fatal(err)
		}
		var cp memoryCheckpoint
		if err := json.Unmarshal(data, &cp); err != nil {
			t.Fatal(err)
		}
		task = &memoryTask{directory: task.directory, phase: task.phase, sources: task.sources, catalog: task.catalog, readLimit: task.readLimit, inputLimit: task.inputLimit, summaryLimit: task.summaryLimit, allowed: task.allowed, cp: cp}
	}
	if deliveredScope.String() != scope {
		t.Fatal("source scope was duplicated or lost on recovery")
	}
}

func TestMemorySaveOnlyReviewCanFinishOrResumeWithinBudget(t *testing.T) {
	for _, name := range []string{"complete", "pause-and-resume", "rewrite-completes", "rewrite-pause-and-resume"} {
		limited := strings.Contains(name, "pause-and-resume")
		rewrite := strings.HasPrefix(name, "rewrite-")
		t.Run(name, func(t *testing.T) {
			_, svc, project, session, view := newMemorySoftwareFixture(t)
			svc.memory.maxTotalTokens = 80000 // Each review fits; a read-and-save pair does not.
			prof, err := svc.profiles.Load("developer")
			if err != nil {
				t.Fatal(err)
			}
			if limited {
				prof.Limits.MaxTurns = 2
				if rewrite {
					prof.Limits.MaxTurns = 3
				}
			}
			source := memory.Record{ID: memory.NewID(), ProjectID: project.ID, SessionID: session.ID, WorkflowID: view.Workflow.ID, SourceCutoffAt: session.CreatedAt, Result: "success", InputRefs: []memory.InputRef{{Kind: "workflow", ID: view.Workflow.ID}}}
			path := filepath.Join(svc.memory.files.OutputRoot, source.WorkflowID, source.ID)
			snapshot, _ := json.Marshal(memoryExtractionInput{Snapshot: memory.Snapshot{ProjectID: project.ID, WorkflowID: source.WorkflowID, Evidence: []memory.Evidence{{Kind: "workflow", ID: source.WorkflowID, Body: json.RawMessage(`{}`)}}}})
			scope := strings.Repeat("source observation; ", 750) + "SOURCE-END: production unverified"
			for name, body := range map[string]string{"raw_memory.md": "", "rollout_summary.md": scope, "extraction_input.md": string(snapshot)} {
				if err := memory.WriteAtomic(filepath.Join(path, name), []byte(body)); err != nil {
					t.Fatal(err)
				}
			}
			entry := memory.DraftEntry{ID: "mem-scoped", Topic: "Scoped observation", Conditions: "Controlled test only", Experience: strings.Repeat("bounded observation; ", 500), Evidence: []string{"[workflow:" + source.WorkflowID + "]"}}
			change := memorySubmission(map[string]any{"upserts": []memory.DraftEntry{entry}, "navigation_ids": []string{entry.ID}, "complete_batch": true, "done": false})
			advance := memorySubmission(map[string]any{"upserts": []any{}, "complete_batch": true, "done": false})
			finish := memorySubmission(map[string]any{"upserts": []any{}, "complete_batch": true, "done": true})
			var tasks []*memoryTask
			var models []*kernel.MockChatModel
			svc.buildModel = func(ctx context.Context, _ llm.Provider, _ string) (kernel.Model, error) {
				task := ctx.Value(memoryTaskKey{}).(*memoryTask)
				tasks = append(tasks, task)
				m := kernel.NewMockChatModel()
				models = append(models, m)
				if rewrite && len(models) == 1 {
					rewritten := entry
					rewritten.Experience += " Changed during review."
					m.SetScript(change, memorySubmission(map[string]any{"upserts": []memory.DraftEntry{rewritten}, "complete_batch": true, "done": false}), advance, advance, finish)
				} else if len(models) == 1 {
					m.SetScript(change, advance, advance, finish)
				} else {
					m.SetScript(advance, finish)
				}
				return memoryProtocolModel{Model: m, t: t}, nil
			}
			err = svc.consolidateMemory(context.Background(), project, []memory.Record{source}, false)
			if limited {
				if !errors.Is(err, errMemoryBudget) {
					t.Fatal("call cap or rewritten review must pause", err)
				}
				cp := tasks[0].cp
				pausedCalls := 2
				if rewrite {
					pausedCalls = 3
				}
				if cp.Done || len(cp.Review) == 0 || cp.Calls != pausedCalls || cp.Tokens != pausedCalls*30 || !cp.BudgetBlocked {
					t.Fatalf("pause lost review or spending: calls=%d tokens=%d done=%v review=%v blocked=%v", cp.Calls, cp.Tokens, cp.Done, cp.Review, cp.BudgetBlocked)
				}
				if _, err := svc.memory.files.Current(project.ID); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("incomplete review published", err)
				}
				err = svc.consolidateMemory(context.Background(), project, []memory.Record{source}, true)
				if err != nil {
					t.Fatal("explicit retry could not finish saved review", err)
				}
			} else if err != nil {
				t.Fatal("affordable finite review stopped before publication", err)
			}
			last := tasks[len(tasks)-1]
			expectedCalls := 4
			if rewrite {
				expectedCalls = 5
			}
			if !last.cp.Done || last.cp.Calls != expectedCalls || last.cp.Tokens != expectedCalls*30 || last.cp.UnknownTokens != 0 || len(last.cp.Review) != 0 {
				t.Fatalf("review completion: done=%v calls=%d tokens=%d unknown=%d review=%v", last.cp.Done, last.cp.Calls, last.cp.Tokens, last.cp.UnknownTokens, last.cp.Review)
			}
			if _, err := svc.memory.files.Current(project.ID); err != nil {
				t.Fatal("review did not publish", err)
			}
			var delivered strings.Builder
			for _, m := range models {
				for _, input := range m.CallInputs() {
					state := memoryModelState(t, input)
					pages, _ := state["saved_review"].([]any)
					for _, value := range pages {
						page := value.(map[string]any)
						if strings.HasSuffix(page["source"].(string), "rollout_summary.md") {
							delivered.WriteString(page["body"].(string))
						}
					}
				}
			}
			if (!rewrite && delivered.String() != scope) || !strings.HasSuffix(delivered.String(), scope) {
				t.Fatal("review source was skipped or duplicated")
			}
		})
	}
}

func TestMemoryLegalRevisionsStillExhaustCallBudget(t *testing.T) {
	_, svc, project, _, _ := newMemorySoftwareFixture(t)
	svc.memory.maxTotalTokens = 60000
	prof, err := svc.profiles.Load("developer")
	if err != nil {
		t.Fatal(err)
	}
	prof.Limits.MaxTurns = 3
	var task *memoryTask
	var model *kernel.MockChatModel
	svc.buildModel = func(ctx context.Context, _ llm.Provider, _ string) (kernel.Model, error) {
		task = ctx.Value(memoryTaskKey{}).(*memoryTask)
		model = kernel.NewMockChatModel()
		var replies []kernel.MockReply
		for _, summary := range []string{"Observation A", "Correction B", "Correction C", "Must not be called"} {
			replies = append(replies, memorySubmission(map[string]any{"upserts": []any{}, "summary": summary, "complete_batch": true, "done": false}))
		}
		model.SetScript(replies...)
		return memoryProtocolModel{Model: model, t: t}, nil
	}
	if err := svc.memoryBatch(context.Background(), project.ID, nil, false); !errors.Is(err, errMemoryBudget) {
		t.Fatal("legal revisions escaped hard call limit", err)
	}
	if len(model.CallInputs()) != 3 || task.cp.Calls != 3 || task.cp.Tokens != 90 || task.cp.UnknownTokens != 0 || !task.cp.BudgetBlocked || task.cp.Done || task.cp.Summary != "Correction C" {
		t.Fatal("budget pause lost latest revision or usage")
	}
	record, err := memory.LoadRecord(task.directory, "extraction.md")
	if err != nil || !record.Paused {
		t.Fatal("exhausted task may wake automatically", err)
	}
}
