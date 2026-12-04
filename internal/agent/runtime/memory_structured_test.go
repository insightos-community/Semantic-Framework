// Copyright 2026 InsightOS
// SPDX-License-Identifier: Apache-2.0
package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/cloudwego/eino/schema"
	"insightos.cn/semantic-framework/internal/agent/kernel"
	"insightos.cn/semantic-framework/internal/agent/team"
	"insightos.cn/semantic-framework/internal/memory"
	"insightos.cn/semantic-framework/internal/store"
	"insightos.cn/semantic-framework/internal/tool"
	"insightos.cn/semantic-framework/pkg/config"
	"insightos.cn/semantic-framework/pkg/llm"
)

func memorySubmission(value any) kernel.MockReply {
	args, _ := json.Marshal(value)
	return kernel.MockReply{ToolCalls: []schema.ToolCall{{ID: memory.NewID(), Type: "function", Function: schema.FunctionCall{Name: "memory_submit", Arguments: string(args)}}}}
}

func TestMemoryStructuredSoftwarePipeline(t *testing.T) {
	fx, svc, project, session, view := newMemorySoftwareFixture(t)
	_ = fx
	_ = session
	var models []*kernel.MockChatModel
	svc.buildModel = func(_ context.Context, entry llm.Provider, _ string) (kernel.Model, error) {
		model := kernel.NewMockChatModel()
		models = append(models, model)
		change := map[string]any{"upserts": []any{map[string]any{"id": "mem-rollback", "topic": "迁移回滚检查", "conditions": "修改数据库结构时。", "experience": "单次观察：本次停止，尚未验证回滚；后续应同时检查正向迁移和回滚。", "evidence": []string{"[workflow:" + view.Workflow.ID + "]"}}}, "complete_batch": true, "done": true}
		if entry.Options["max_tokens"] == 32768 {
			change["summary"] = "数据库迁移任务停止，回滚尚未验证。"
		} else {
			change["navigation_ids"] = []string{}
			change["done"] = false
		}
		model.SetScript(memorySubmission(change), memorySubmission(map[string]any{"upserts": []any{}, "complete_batch": true, "done": true}))
		return model, nil
	}
	if err := svc.memoryBatch(context.Background(), project.ID, nil, false); err != nil {
		t.Fatal(err)
	}
	current, err := svc.memory.files.Current(project.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(current.Entries) != 1 || !strings.Contains(current.Body, "### 适用条件") || !strings.Contains(current.Body, "尚未验证") {
		t.Fatal(current.Body)
	}
	if strings.Contains(svc.memory.files.Navigation(current), "mem-rollback") {
		t.Fatal("observation leaked into default navigation")
	}
	for _, query := range []string{"迁移", "单次观察"} {
		result, err := svc.memory.files.Search(project.ID, current.ID, query, 0)
		if err != nil || !strings.Contains(result, "mem-rollback") {
			t.Fatal("unlisted observation is not searchable", result, err)
		}
	}
	if result, err := svc.memory.files.ReadPage(project.ID, current.ID, "mem-rollback", 0); err != nil || !strings.Contains(result, "单次观察") {
		t.Fatal("unlisted observation is not readable", result, err)
	}
	if len(models) != 2 {
		t.Fatalf("want extraction and consolidation, got %d", len(models))
	}
	state := memoryModelState(t, models[1].CallInputs()[0])
	batch := state["batch"].([]any)
	if len(batch) != 2 {
		t.Fatal("consolidation must receive the summary once alongside nonempty candidates", batch)
	}
	first := batch[0].(map[string]any)
	if !strings.HasSuffix(first["source"].(string), "/rollout_summary.md") || first["body"] != "数据库迁移任务停止，回滚尚未验证。" {
		t.Fatal("consolidation lost the workflow outcome and limitations", first)
	}
	for i, model := range models {
		if len(model.CallInputs()) != i+1 {
			t.Fatal("unexpected calls for extraction and saved-draft finalization", len(model.CallInputs()))
		}
	}
	if err := svc.memoryBatch(context.Background(), project.ID, nil, false); err != nil || len(models) != 2 {
		t.Fatal("unchanged input repeated learning", err, len(models))
	}
	if err := svc.memoryBatch(context.Background(), project.ID, map[string]bool{view.Workflow.ID: true}, true); err != nil || len(models) != 4 {
		t.Fatal("explicit re-extraction reused a completed result", err, len(models))
	}
}

func TestMemoryForceReextractStopsAtSuccessfulAttempt(t *testing.T) {
	_, svc, project, _, view := newMemorySoftwareFixture(t)
	var models []*kernel.MockChatModel
	svc.buildModel = func(_ context.Context, p llm.Provider, _ string) (kernel.Model, error) {
		m := kernel.NewMockChatModel()
		if p.Options["max_tokens"] == 24576 {
			m.SetScript(memorySubmission(map[string]any{"upserts": []any{}, "complete_batch": true, "done": true}))
		} else {
			models = append(models, m)
			if len(models) == 1 {
				m.SetScript(memorySubmission(map[string]any{"upserts": []any{}, "summary": "Saved progress", "complete_batch": true, "done": false}), kernel.MockReply{Content: "interruption"})
			} else {
				m.SetScript(memorySubmission(map[string]any{"upserts": []any{}, "summary": "Finished", "complete_batch": true, "done": true}))
			}
		}
		return m, nil
	}
	ctx := context.Background()
	if err := svc.memoryBatch(ctx, project.ID, nil, false); err == nil {
		t.Fatal("expected interrupted extraction")
	}
	if err := svc.memoryBatch(ctx, project.ID, nil, true); err != nil {
		t.Fatal(err)
	}
	if len(models) != 2 || len(memoryModelState(t, models[1].CallInputs()[0])["batch"].([]any)) != 0 {
		t.Fatal("retry did not resume saved progress")
	}
	before, err := svc.memory.files.Current(project.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.memoryBatch(ctx, project.ID, map[string]bool{view.Workflow.ID: true}, true); err != nil {
		t.Fatal(err)
	}
	if len(models) != 3 || len(memoryModelState(t, models[2].CallInputs()[0])["batch"].([]any)) == 0 {
		t.Fatal("forced re-extraction reused obsolete progress instead of reading primary evidence")
	}
	after, err := svc.memory.files.Current(project.ID)
	if err != nil || after.Record.InputVersions[view.Workflow.ID] == before.Record.InputVersions[view.Workflow.ID] {
		t.Fatal("forced re-extraction did not publish a new input", err)
	}
	data, err := os.ReadFile(filepath.Join(svc.memory.files.OutputRoot, view.Workflow.ID, after.Record.InputVersions[view.Workflow.ID], "checkpoint.json"))
	if err != nil {
		t.Fatal(err)
	}
	var saved memoryCheckpoint
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatal(err)
	}
	if saved.ResumedFrom != "" || saved.Calls != 1 {
		t.Fatal("new extraction inherited an obsolete attempt", saved.ResumedFrom, saved.Calls)
	}
}

// Exercises real pagination, source confinement and atomic draft/cursor saves,
// including a partial save that must retain the original continuation range.
func TestMemoryStructuredEvidenceAndAtomicProgress(t *testing.T) {
	ctx := context.Background()
	body := strings.Repeat("原文🧠", 3000)
	encoded, _ := json.Marshal(map[string]any{"text": body})
	task := &memoryTask{directory: t.TempDir(), phase: "memory_extract", sources: map[string]memorySource{}, allowed: map[string]bool{"workflow:w": true, "artifact:a": true}, readLimit: 1200, summaryLimit: 6000, inputLimit: 50000, cp: memoryCheckpoint{TokenLimit: 1000000, CallLimit: 40}}
	snapshot := memory.Snapshot{WorkflowID: "w", Evidence: []memory.Evidence{
		{Kind: "workflow", ID: "w", Body: json.RawMessage(`{"goal":"验证"}`)},
		{Kind: "task", ID: "task", TaskID: "task", Body: json.RawMessage(`{"goal":"inspect"}`)},
		{Kind: "run", ID: "r", TaskID: "task", Body: json.RawMessage(`{"workflow_id":"w","name":"migrate","version":"2","status":"completed"}`)},
		{Kind: "run", ID: "other", TaskID: "another-task", Body: json.RawMessage(`{"status":"failed"}`)},
		{Kind: "execution", ID: "ex", Body: json.RawMessage(`{"body":{"workflow_id":"w","task_id":"task","skill_name":"inspect","skill_version":"3","source":{"origin_id":"shared:inspect/3","revision":2,"irrelevant":"not identity"},"status":"completed"}}`)},
		{Kind: "artifact", ID: "a", TaskID: "task", Body: encoded},
		{Kind: "execution_event", ID: "ex:1", TaskID: "task", Body: json.RawMessage(`{"execution_id":"ex","sequence":1,"body":{"type":"unfamiliar.event","status":"uncertain"}}`)},
	}}
	task.addSnapshot("input", snapshot, true)
	if _, err := task.modelInput(ctx, []*schema.Message{schema.SystemMessage("任务")}, nil, 50000); err != nil {
		t.Fatal(err)
	}
	if err := task.afterModel(ctx); err != nil {
		t.Fatal(err)
	}
	index := task.sources["input/index"].body
	if !strings.Contains(index, "unfamiliar.event") || !strings.Contains(index, "ex:1") || !strings.Contains(index, "uncertain") {
		t.Fatal("directory lost unknown event or relationships", index)
	}
	for _, value := range []string{`"workflow_id": "w"`, `"name": "migrate"`, `"version": "2"`, `"skill_name": "inspect"`, `"skill_version": "3"`, `"origin_id": "shared:inspect/3"`} {
		if !strings.Contains(index, value) {
			t.Error("directory lost explicit source identity", value)
		}
	}
	if strings.Contains(index, "irrelevant") {
		t.Error("directory copied unrelated source payload")
	}
	var records []map[string]json.RawMessage
	if err := json.Unmarshal([]byte(index), &records); err != nil {
		t.Fatal(err)
	}
	for _, record := range records {
		if string(record["reference"]) == `"[artifact:a]"` && (record["workflow_id"] != nil || record["skill_name"] != nil || record["version"] != nil) {
			t.Fatal("directory inferred identity absent from the source", record)
		}
	}
	sources, _ := task.continuationFor(task.cp, task.batch, task.batchEnd)
	related := sources.(map[string]any)["related"].([]map[string]any)
	routes := related[0]["related_records"].([]map[string]any)
	if len(routes) != 3 || related[0]["related_records_omitted"] != false {
		t.Fatal("current task routes are missing or include unrelated tasks", related)
	}
	for _, route := range routes {
		read := route["read"].(memoryReadArgs)
		encoded, _ := json.Marshal(route)
		if read.Reference == "[execution:ex]" && (!strings.Contains(string(encoded), `"skill_name":"inspect"`) || !strings.Contains(string(encoded), `"origin_id":"shared:inspect/3"`)) {
			t.Error("related route lost execution identity", string(encoded))
		}
		if read.Reference == "[run:r]" && !strings.Contains(string(encoded), `"name":"migrate"`) {
			t.Error("related route lost software operation identity", string(encoded))
		}
		if _, err := task.read(route["read"].(memoryReadArgs)); err != nil {
			t.Fatal("inline source route is not readable", err)
		}
	}
	episodes := task.catalog[0]["related_runs_and_executions"].([]map[string]any)
	name := episodes[1]["name"]
	episodes[1]["name"] = strings.Repeat("large operation name", 500)
	bounded, _ := task.continuationFor(task.cp, task.batch, task.batchEnd)
	boundedRoutes := bounded.(map[string]any)["related"].([]map[string]any)[0]["related_records"].([]map[string]any)
	if len(boundedRoutes) != 3 || boundedRoutes[1]["identity_omitted"] != true {
		t.Fatal("oversized identity hid a usable route", boundedRoutes)
	}
	if encoded, _ := json.Marshal(bounded.(map[string]any)["related"]); len(encoded) > min(6000, task.inputLimit/12) {
		t.Fatal("identity metadata exceeded the existing source budget")
	}
	episodes[1]["name"] = name
	reader := &memoryTaskTool{task: task}
	for _, args := range []string{`{"action":"read","target":"../foreign"}`, `{"action":"read","target":"input#[artifact:foreign]"}`, `{"action":"read","offset":-1,"target":"input#[artifact:a]"}`, `{"action":"read","limit":-1,"target":"input#[artifact:a]"}`, `{"action":"read","limit":10,"target":"input#[artifact:a]"}`} {
		if _, err := reader.Run(ctx, args); err == nil {
			t.Fatal("invalid source admitted", args)
		}
	}
	result, err := reader.Run(ctx, `{"action":"search","kind":"artifact","query":"原文","target":"input"}`)
	if err != nil || !strings.Contains(result, "[artifact:a]") {
		t.Fatal(result, err)
	}
	result, err = reader.Run(ctx, `{"action":"read","limit":600,"target":"input#[artifact:a]"}`)
	if err != nil {
		t.Fatal(err)
	}
	var page memory.Page
	if err := json.Unmarshal([]byte(result), &page); err != nil || page.Next == nil {
		t.Fatal("expected a partial raw page", result, err)
	}
	if utf8.RuneCountInString(result) > 600 {
		t.Fatal("requested read limit was ignored")
	}
	defaultPage, err := task.read(memoryReadArgs{Action: "read", Path: "input", Reference: "[artifact:a]"})
	if err != nil || len(defaultPage) <= len(result) {
		t.Fatal("omitting limit changed the default page", err)
	}
	oversized, err := task.read(memoryReadArgs{Action: "read", Path: "input", Reference: "[artifact:a]", Limit: 999999})
	if err != nil || oversized != defaultPage {
		t.Fatal("requested limit exceeded the system ceiling", err)
	}
	summary := "已核验前段，仍须查看后段。"
	change := memorySubmitArgs{Summary: &summary, Note: "当前只读到前页。"}
	if err := task.submit(change); err == nil {
		t.Fatal("same-response unread evidence was accepted")
	}
	if err := task.afterModel(ctx); err != nil {
		t.Fatal(err)
	}
	if err := task.submit(change); err != nil {
		t.Fatal(err)
	}
	if len(task.receipts) != 0 || len(task.cp.ReadPages) < 2 {
		t.Fatal("partial save lost read metadata")
	}
	data, err := os.ReadFile(filepath.Join(task.directory, "checkpoint.json"))
	if err != nil {
		t.Fatal(err)
	}
	var saved memoryCheckpoint
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatal(err)
	}
	last := saved.ReadPages[len(saved.ReadPages)-1]
	if last.Next == nil || *last.Next != *page.Next || last.Body != "" || saved.Position.Item != 0 {
		t.Fatal("partial save advanced required coverage or lost continuation", saved)
	}
	var rebuilt strings.Builder
	rebuilt.WriteString(page.Body)
	for page.Next != nil {
		text, err := task.read(memoryReadArgs{Action: "read", Path: "input", Reference: "[artifact:a]", Offset: *page.Next})
		if err != nil {
			t.Fatal(err)
		}
		page = memory.Page{}
		if err := json.Unmarshal([]byte(text), &page); err != nil {
			t.Fatal(err)
		}
		rebuilt.WriteString(page.Body)
	}
	if rebuilt.String() != string(encoded) {
		t.Fatal("Unicode paging changed source data")
	}
	if _, err := task.modelInput(ctx, []*schema.Message{schema.SystemMessage("任务")}, nil, 50000); err != nil {
		t.Fatal(err)
	}
	_ = task.afterModel(ctx)
	change.Upserts = []memory.DraftEntry{{ID: "mem-false", Topic: "错误", Conditions: "测试", Experience: "未支持", Evidence: []string{"[artifact:foreign]"}}}
	change.CompleteBatch, change.Done = true, true
	if err := task.submit(change); err == nil {
		t.Fatal("foreign citation admitted")
	}
	after, _ := os.ReadFile(filepath.Join(task.directory, "checkpoint.json"))
	if string(after) != string(data) {
		t.Fatal("invalid submission modified draft or progress")
	}
	change.Upserts = nil
	blocked := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(blocked, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	task.directory = blocked
	if err := task.submit(change); err == nil || task.cp.Done || task.cp.Position.Item != 0 {
		t.Fatal("failed durable write advanced memory progress", err, task.cp)
	}
}

func TestMemoryStructuredDraftPreservesLegacyEvidence(t *testing.T) {
	legacy := "## mem-old 条件\n适用条件\n仅本次范围。\n经验正文\n尚未验证恢复效果。\n证据引用\n- [workflow:w] 只记录受理，不构成成功证据。"
	entries, err := memory.DraftEntries(legacy)
	if err != nil {
		t.Fatal(err)
	}
	rendered, err := memory.RenderEntries(entries, map[string]bool{"workflow:w": true})
	if err != nil || !strings.Contains(rendered, "不构成成功证据") {
		t.Fatal("migration discarded evidence qualifiers", rendered, err)
	}
	old := entries[0]
	bad := old
	bad.Experience = "内容\n### 证据引用\n[workflow:w]"
	if _, err := memory.UpdateDraft(entries, []memory.DraftEntry{bad}, nil, map[string]bool{"workflow:w": true}); err == nil {
		t.Fatal("Markdown field injection accepted")
	}
	if entries[0].Experience != old.Experience {
		t.Fatal("invalid update changed original")
	}
}

func TestMemoryStructuredMeterCoversUnknownUsageAndRetries(t *testing.T) {
	task := &memoryTask{directory: t.TempDir(), inputLimit: 12000, outputLimit: 100, mustSave: true, cp: memoryCheckpoint{TokenLimit: 10000, CallLimit: 2}}
	ctx := context.WithValue(context.Background(), memoryTaskKey{}, task)
	input := []*schema.Message{schema.UserMessage("budget")}
	_, reserved, err := reserveMemoryCall(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	if err := finishMemoryCall(task, reserved, 0); err != nil {
		t.Fatal(err)
	}
	if task.cp.UnknownTokens != reserved || task.cp.Tokens != 0 || task.cp.Calls != 1 {
		t.Fatal("unknown usage became free", task.cp)
	}
	_, second, err := reserveMemoryCall(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	message := 30
	if err := finishMemoryCall(task, second, message); err != nil {
		t.Fatal(err)
	}
	if task.cp.Tokens != 30 || task.cp.UnknownTokens != reserved {
		t.Fatal(task.cp)
	}
	if _, _, err := reserveMemoryCall(ctx, input); err == nil || !task.cp.BudgetBlocked {
		t.Fatal("retry escaped cumulative call budget", err)
	}
	data, _ := os.ReadFile(filepath.Join(task.directory, "checkpoint.json"))
	var saved memoryCheckpoint
	if err := json.Unmarshal(data, &saved); err != nil || saved.Calls != 2 || !saved.BudgetBlocked {
		t.Fatal("budget pause was not durable", err, saved)
	}
}

func TestMemoryReadsLeaveRoomToSave(t *testing.T) {
	task := &memoryTask{directory: t.TempDir(), phase: "memory_extract", sources: map[string]memorySource{}, readLimit: 12000, inputLimit: 60000, outputLimit: 1000,
		cp: memoryCheckpoint{TokenLimit: 24000, CallLimit: 20}, required: []memoryMaterial{{Path: "primary", Body: "Required task material."}}}
	ctx := context.WithValue(context.Background(), memoryTaskKey{}, task)
	system := []*schema.Message{schema.SystemMessage("Save supported progress before further reading.")}
	input, err := task.modelInput(ctx, system, nil, 60000)
	if err != nil {
		t.Fatal(err)
	}
	_, reserved, err := reserveMemoryCall(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	usage := 500
	if err := finishMemoryCall(task, reserved, usage); err != nil {
		t.Fatal(err)
	}
	_ = task.afterModel(ctx)
	reader := &memoryTaskTool{task: task}
	rejected := ""
	for _, name := range []string{"first", "second", "third", "fourth", "fifth", "sixth"} {
		task.sources[name] = memorySource{body: strings.Repeat("evidence ", 1000)}
		args, _ := json.Marshal(memoryReadArgs{Action: "read", Path: name})
		if _, err := reader.Run(ctx, string(args)); err != nil {
			rejected = name
			break
		}
	}
	if rejected == "" || len(task.receipts) == 0 {
		t.Fatal("reads did not stop before exhausting the save budget")
	}
	accepted := len(task.receipts)
	input, err = task.modelInput(ctx, system, nil, 60000)
	if err != nil {
		t.Fatal(err)
	}
	state := memoryModelState(t, input)
	if state["must_save"] != true || state["remaining_budget_tokens"] != float64(23500) {
		t.Fatal("save boundary was not visible", state["must_save"], state["remaining_budget_tokens"])
	}
	_, reserved, err = reserveMemoryCall(ctx, input)
	if err != nil {
		t.Fatal("admitted reads left no room to submit", err)
	}
	if err := finishMemoryCall(task, reserved, usage); err != nil {
		t.Fatal(err)
	}
	_ = task.afterModel(ctx)
	if _, err := reader.Run(ctx, `{"action":"read","target":"first"}`); err == nil || len(task.receipts) != accepted {
		t.Fatal("save-only turn admitted another read", err)
	}
	summary := "Partial evidence checked; the remaining ranges still need reading."
	if err := task.submit(memorySubmitArgs{Summary: &summary, Note: "Continue the saved source ranges."}); err != nil {
		t.Fatal(err)
	}
	if task.cp.Position != (memoryPosition{}) || task.cp.Revision != 1 || len(task.receipts) != 0 || len(task.cp.ReadPages) != accepted+1 {
		t.Fatal("partial save lost progress or advanced the batch", task.cp)
	}
	for _, page := range task.cp.ReadPages {
		if page.Source == rejected {
			t.Fatal("rejected read was marked delivered")
		}
	}
	input, err = task.modelInput(ctx, system, nil, 60000)
	if err != nil {
		t.Fatal(err)
	}
	state = memoryModelState(t, input)
	if state["must_save"] != false || state["source_receipts"] != nil || task.cp.Calls != 2 || task.cp.Tokens != 1000 {
		t.Fatal("saving did not release receipts or changed usage")
	}
}

func TestMemoryReceiptSegmentsPreserveEvidenceAndCachePrefix(t *testing.T) {
	for _, inputLimit := range []int{24000, 80000} {
		t.Run(fmt.Sprint(inputLimit), func(t *testing.T) {
			ctx := context.Background()
			task := &memoryTask{directory: t.TempDir(), phase: "memory_extract", sources: map[string]memorySource{},
				readLimit: 12000, outputLimit: 1000, cp: memoryCheckpoint{TokenLimit: 1000000, CallLimit: 100},
				required: []memoryMaterial{{Path: "primary", Body: "Required task result."}}}
			system := []*schema.Message{schema.SystemMessage("Inspect evidence, then save supported progress.")}
			input, err := task.modelInput(ctx, system, nil, inputLimit)
			if err != nil {
				t.Fatal(err)
			}
			reader := &memoryTaskTool{task: task}
			bytesRead := 0
			for !task.mustSave {
				_ = task.afterModel(ctx)
				path := fmt.Sprintf("source-%d", len(task.receipts))
				task.sources[path] = memorySource{body: strings.Repeat("证据🧠", 1000)}
				args, _ := json.Marshal(memoryReadArgs{Action: "read", Path: path, Limit: 800})
				if _, err := reader.Run(ctx, string(args)); err != nil {
					t.Fatal(err)
				}
				bytesRead += len(task.receipts[len(task.receipts)-1])
				if err := task.submit(memorySubmitArgs{}); err == nil {
					t.Fatal("unseen receipt could be saved")
				}
				input, err = task.modelInput(ctx, system, nil, inputLimit)
				if err != nil {
					t.Fatal(err)
				}
				if task.mustSave != (bytesRead >= 2*min(20000, inputLimit/4)) {
					t.Fatal("save boundary did not use receipt bytes")
				}
			}
			state := memoryModelState(t, input)
			if len(state["source_receipts"].([]any)) != len(task.receipts) {
				t.Fatal("save-only input dropped admitted evidence")
			}
			before := input[len(input)-1].Content
			_ = task.afterModel(ctx)
			if _, err := reader.Run(ctx, `{"action":"read","target":"primary"}`); err == nil {
				t.Fatal("segment boundary allowed further reads")
			}
			// A failed checkpoint write must retain receipts and the old progress.
			directory := task.directory
			if err := os.WriteFile(filepath.Join(directory, "blocked"), []byte("file"), 0600); err != nil {
				t.Fatal(err)
			}
			task.directory = filepath.Join(directory, "blocked")
			summary := "Supported result; one specific uncertainty remains."
			if err := task.submit(memorySubmitArgs{Summary: &summary}); err == nil || task.cp.Revision != 0 || len(task.receipts) == 0 {
				t.Fatal("failed save lost receipts or changed progress", err)
			}
			task.directory = directory
			if err := task.submit(memorySubmitArgs{Summary: &summary, Note: "Read next only to resolve the remaining uncertainty."}); err != nil {
				t.Fatal(err)
			}
			input, err = task.modelInput(ctx, system, nil, inputLimit)
			if err != nil {
				t.Fatal(err)
			}
			after := input[len(input)-1].Content
			prefixEnd := strings.Index(before, `"sources":`)
			if prefixEnd <= strings.Index(before, `"batch":`) || before[:prefixEnd] != after[:prefixEnd] {
				t.Fatal("partial save invalidated the current batch prefix")
			}
			if task.mustSave || len(task.receipts) != 0 || task.cp.Position != (memoryPosition{}) || task.cp.Done || len(task.cp.Entries) != 0 {
				t.Fatal("partial save forced progress or did not release receipts")
			}
			if _, err := reader.Run(ctx, `{"action":"read","offset":700,"limit":800,"target":"source-0"}`); err != nil {
				t.Fatal("saving prevented necessary continuation", err)
			}
		})
	}
}

func TestMemoryConsolidationFinalizesOnlySavedChanges(t *testing.T) {
	task := &memoryTask{directory: t.TempDir(), phase: "memory_consolidate", sources: map[string]memorySource{}, readLimit: 2000, summaryLimit: 6000,
		inputLimit: 24000, allowed: map[string]bool{"workflow:w": true}, cp: memoryCheckpoint{TokenLimit: 1000000, CallLimit: 40}}
	ctx := context.Background()
	if _, err := task.modelInput(ctx, nil, nil, 24000); err != nil {
		t.Fatal(err)
	}
	_ = task.afterModel(ctx)
	navigation := []string{}
	change := memorySubmitArgs{Upserts: []memory.DraftEntry{{ID: "mem-observation", Topic: "Conditional result", Conditions: "Single execution", Experience: "A limited observation.", Evidence: []string{"[workflow:w]"}}}, NavigationIDs: &navigation, CompleteBatch: true, Done: true}
	if err := task.submit(change); err == nil || task.cp.Revision != 0 {
		t.Fatal("unsaved rewrite finalized", err)
	}
	change.Done = false
	if err := task.submit(change); err != nil {
		t.Fatal(err)
	}
	if _, err := task.modelInput(ctx, nil, nil, 24000); err != nil {
		t.Fatal(err)
	}
	_ = task.afterModel(ctx)
	if err := task.submit(memorySubmitArgs{Done: true}); err != nil || !task.cp.Done {
		t.Fatal("unchanged saved draft could not finalize", err)
	}
}

func TestMemoryNavigationSelectionLifecycle(t *testing.T) {
	task := &memoryTask{directory: t.TempDir(), phase: "memory_consolidate", sources: map[string]memorySource{}, readLimit: 2000, summaryLimit: 6000,
		inputLimit: 24000, allowed: map[string]bool{"workflow:w": true}, cp: memoryCheckpoint{TokenLimit: 1000000, CallLimit: 40}}
	prepare := func() {
		t.Helper()
		if _, err := task.modelInput(context.Background(), nil, nil, 24000); err != nil {
			t.Fatal(err)
		}
		if err := task.afterModel(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	entry := memory.DraftEntry{ID: "mem-one", Topic: "Observed result", Conditions: "Simulation v1; hardware untested.", Experience: "Limited support.", Evidence: []string{"[workflow:w]"}}
	other := entry
	other.ID = "mem-two"
	ids := []string{"mem-two", "mem-one"}
	prepare()
	if err := task.submit(memorySubmitArgs{Upserts: []memory.DraftEntry{entry, other}, NavigationIDs: &ids}); err != nil {
		t.Fatal(err)
	}
	// Load exactly what recovery reads, rather than relying on in-memory selection.
	data, err := os.ReadFile(filepath.Join(task.directory, "checkpoint.json"))
	var restored memoryCheckpoint
	if err != nil || json.Unmarshal(data, &restored) != nil || strings.Join(restored.NavigationIDs, ",") != "mem-two,mem-one" {
		t.Fatal("selection did not survive checkpoint persistence", err)
	}
	task.cp = restored
	prepare()
	before := task.cp
	for _, invalid := range [][]string{{"mem-missing"}, {"mem-one", "mem-one"}} {
		if err := task.submit(memorySubmitArgs{NavigationIDs: &invalid}); err == nil || !sameMemoryJSON(before, task.cp) {
			t.Fatal("invalid selection changed saved state", invalid, err)
		}
	}
	entry.Conditions = strings.Repeat("Long condition; ", 500)
	if err := task.submit(memorySubmitArgs{Upserts: []memory.DraftEntry{entry}}); err == nil || !sameMemoryJSON(before, task.cp) {
		t.Fatal("oversized update changed saved state", err)
	}
	if saved, err := os.ReadFile(filepath.Join(task.directory, "checkpoint.json")); err != nil || string(saved) != string(data) {
		t.Fatal("rejected navigation changed the persisted checkpoint", err)
	}
	entry.Topic, entry.Conditions = "Revised observation", "Simulation v2 only; still untested on hardware."
	if err := task.submit(memorySubmitArgs{Upserts: []memory.DraftEntry{entry}, RemoveIDs: []string{other.ID}, Note: "Duplicate removed."}); err != nil {
		t.Fatal(err)
	}
	if strings.Join(task.cp.NavigationIDs, ",") != entry.ID || !strings.Contains(task.cp.Navigation, entry.Conditions) || !strings.Contains(task.cp.Navigation, entry.Topic) || strings.Contains(task.cp.Navigation, other.ID) {
		t.Fatal("update/removal did not synchronize navigation", task.cp.Navigation)
	}
	prepare()
	ids = []string{}
	if err := task.submit(memorySubmitArgs{NavigationIDs: &ids}); err != nil || len(task.cp.NavigationIDs) != 0 || strings.Contains(task.cp.Navigation, entry.ID) || !strings.Contains(task.cp.Navigation, "暂无默认推荐") {
		t.Fatal("empty selection did not clear recommendations", err)
	}
	prepare()
	if err := task.submit(memorySubmitArgs{RemoveIDs: []string{entry.ID}, Note: "No reusable evidence remains.", Done: true}); err != nil || task.cp.Navigation != "暂无可复用经验。" {
		t.Fatal("empty body has stale navigation", err)
	}
	var args memorySubmitArgs
	if err := decodeMemoryJSON(`{"navigation":"rewrite the conditions"}`, &args); err == nil {
		t.Fatal("free-text navigation is still accepted")
	}
}

func TestMemoryDraftReadProgressAfterRevision(t *testing.T) {
	for _, phase := range []string{"memory_extract", "memory_consolidate"} {
		t.Run(phase, func(t *testing.T) {
			ctx := context.Background()
			task := &memoryTask{directory: t.TempDir(), phase: phase, sources: map[string]memorySource{"input": {body: "Fixed original evidence"}},
				readLimit: 12000, summaryLimit: 6000, inputLimit: 24000, allowed: map[string]bool{"workflow:w": true}, cp: memoryCheckpoint{TokenLimit: 1000000, CallLimit: 40}}
			prepare := func() {
				t.Helper()
				if _, err := task.modelInput(ctx, nil, nil, 24000); err != nil {
					t.Fatal(err)
				}
				if err := task.afterModel(ctx); err != nil {
					t.Fatal(err)
				}
			}
			read := func(path, id string) {
				t.Helper()
				args, _ := json.Marshal(memoryReadArgs{Action: "read", Path: path, EntryID: id})
				if _, err := (&memoryTaskTool{task: task}).Run(ctx, string(args)); err != nil {
					t.Fatal(err)
				}
			}
			entry := memory.DraftEntry{ID: "mem-drain", Topic: "Drain before switching", Conditions: "Single worker", Experience: "Original observation", Evidence: []string{"[workflow:w]"}}
			other := memory.DraftEntry{ID: "mem-backup", Topic: "Keep a backup", Conditions: "Before migration", Experience: "Independent observation", Evidence: []string{"[workflow:w]"}}
			summary := "Two observations."
			change := memorySubmitArgs{Upserts: []memory.DraftEntry{entry, other}, Summary: &summary}
			if phase == "memory_consolidate" {
				ids := []string{entry.ID, other.ID}
				change.NavigationIDs = &ids
			}
			prepare()
			if err := task.submit(change); err != nil {
				t.Fatal(err)
			}
			prepare()
			read("input", "")
			read("MEMORY.md", "")
			read("MEMORY.md", entry.ID)
			read("MEMORY.md", other.ID)
			read("draft/index", "")
			prepare()
			if err := task.submit(memorySubmitArgs{}); err != nil || len(task.cp.ReadPages) != 5 {
				t.Fatal("initial reads were not saved", err, task.cp.ReadPages)
			}
			prepare()
			read("MEMORY.md", entry.ID) // This receipt must not reintroduce the old range on update.
			prepare()
			before := task.cp
			directory := task.directory
			checkpoint := filepath.Join(directory, "checkpoint.json")
			data, err := os.ReadFile(checkpoint)
			if err != nil {
				t.Fatal(err)
			}
			entry.Experience = "Corrected observation"
			change = memorySubmitArgs{Upserts: []memory.DraftEntry{entry, other}, Note: "Correction affects drain only."}
			task.directory = filepath.Join(directory, "blocked")
			if err := os.WriteFile(task.directory, []byte("not a directory"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := task.submit(change); err == nil || !sameMemoryJSON(task.cp, before) {
				t.Fatal("failed save changed live draft/read progress", err)
			}
			if saved, err := os.ReadFile(checkpoint); err != nil || string(saved) != string(data) {
				t.Fatal("failed save changed checkpoint", err)
			}
			task.directory = directory
			if err := task.submit(change); err != nil {
				t.Fatal(err)
			}
			checkRetained := func() {
				t.Helper()
				pages := task.cp.ReadPages
				original, unaffected := false, false
				for _, page := range pages {
					original = original || page.Source == "input"
					unaffected = unaffected || page.EntryID == other.ID
				}
				if len(pages) != 2 || !original || !unaffected {
					t.Fatal("stale draft reads survived or unaffected evidence was lost", pages)
				}
			}
			checkRetained()
			data, err = os.ReadFile(checkpoint)
			var restored memoryCheckpoint
			if err != nil || json.Unmarshal(data, &restored) != nil {
				t.Fatal("cannot restore updated checkpoint", err)
			}
			task.cp = restored
			checkRetained()
			prepare()
			read("MEMORY.md", entry.ID)
			read("MEMORY.md", "")
			read("draft/index", "")
			prepare()
			if err := task.submit(memorySubmitArgs{Upserts: []memory.DraftEntry{entry}}); err != nil || len(task.cp.ReadPages) != 5 {
				t.Fatal("identical upsert discarded current reads", err)
			}
			prepare()
			if err := task.submit(memorySubmitArgs{RemoveIDs: []string{entry.ID}, Note: "Counterexample withdraws the drain recommendation."}); err != nil {
				t.Fatal(err)
			}
			checkRetained()
			if !sameMemoryJSON(task.cp.Entries, []memory.DraftEntry{other}) || strings.Contains(task.cp.Navigation, entry.ID) {
				t.Fatal("withdrawal damaged unrelated memory or left a stale recommendation")
			}
			prepare()
			if err := task.submit(memorySubmitArgs{Done: true}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestMemoryLastCallCanSaveBeforeBudgetPause(t *testing.T) {
	task := &memoryTask{directory: t.TempDir(), phase: "memory_extract", sources: map[string]memorySource{}, inputLimit: 24000, outputLimit: 1000,
		cp: memoryCheckpoint{TokenLimit: 50000, CallLimit: 1}, required: []memoryMaterial{{Path: "primary", Body: "Required task material."}}}
	ctx := context.WithValue(context.Background(), memoryTaskKey{}, task)
	system := []*schema.Message{schema.SystemMessage("Save progress.")}
	input, err := task.modelInput(ctx, system, nil, 24000)
	if err != nil {
		t.Fatal(err)
	}
	if memoryModelState(t, input)["must_save"] != true {
		t.Fatal("last call was not reserved for saving")
	}
	_, reserved, err := reserveMemoryCall(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	if err := finishMemoryCall(task, reserved, 30); err != nil {
		t.Fatal(err)
	}
	_ = task.afterModel(ctx)
	summary := "Supported partial progress."
	if err := task.submit(memorySubmitArgs{Summary: &summary, Note: "Further evidence still needed."}); err != nil {
		t.Fatal("budget exhaustion prevented saving", err)
	}
	if task.cp.Done || task.cp.Position != (memoryPosition{}) {
		t.Fatal("partial save claimed completion")
	}
	data, err := os.ReadFile(filepath.Join(task.directory, "checkpoint.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &task.cp); err != nil {
		t.Fatal(err)
	}
	input, err = task.modelInput(ctx, system, nil, 24000)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := reserveMemoryCall(ctx, input); !errors.Is(err, errMemoryBudget) {
		t.Fatal("exhausted task dispatched another call", err)
	}
	if task.cp.Summary != summary || task.cp.Note != "Further evidence still needed." || task.cp.Calls != 1 || task.cp.Tokens != 30 || len(task.cp.ReadPages) != 1 {
		t.Fatal("pause lost the checkpoint", task.cp)
	}
}

func TestMemoryRepeatedUnchangedSubmissionPausesWithoutAddingBudget(t *testing.T) {
	_, svc, project, _, view := newMemorySoftwareFixture(t)
	svc.memory.maxTotalTokens = 60000 // One reserved call fits, a read-and-save pair does not.
	var tasks []*memoryTask
	var models []*kernel.MockChatModel
	svc.buildModel = func(ctx context.Context, _ llm.Provider, _ string) (kernel.Model, error) {
		m := kernel.NewMockChatModel()
		tasks = append(tasks, ctx.Value(memoryTaskKey{}).(*memoryTask))
		models = append(models, m)
		m.SetScript(memorySubmission(map[string]any{"upserts": []any{}, "summary": "Saved evidence; continue at the recorded ranges.", "note": "More evidence needed.", "complete_batch": false, "done": false}))
		return m, nil
	}
	ctx := context.Background()
	if err := svc.memoryBatch(ctx, project.ID, nil, false); !errors.Is(err, errMemoryProtocol) {
		t.Fatal("unchanged submissions did not exhaust protocol correction", err)
	}
	if len(models) != 1 || len(models[0].CallInputs()) != 3 {
		t.Fatal("unchanged submissions escaped the correction allowance")
	}
	cp := tasks[0].cp
	if cp.BudgetBlocked || cp.Done || cp.Revision != 1 || cp.Position != (memoryPosition{}) || cp.Calls != 3 || cp.Tokens != 90 || len(cp.ReadPages) == 0 || cp.Note != "More evidence needed." {
		t.Fatal("budget pause lost partial progress", cp)
	}
	svc.buildModel = func(ctx context.Context, _ llm.Provider, _ string) (kernel.Model, error) {
		m := kernel.NewMockChatModel()
		tasks = append(tasks, ctx.Value(memoryTaskKey{}).(*memoryTask))
		models = append(models, m)
		m.SetScript(memorySubmission(map[string]any{"upserts": []any{}, "summary": "Finished", "complete_batch": true, "done": true}))
		return m, nil
	}
	if err := svc.memoryBatch(ctx, project.ID, map[string]bool{view.Workflow.ID: true}, true); err != nil {
		t.Fatal(err)
	}
	state := memoryModelState(t, models[1].CallInputs()[0])
	if state["progress_note"] != cp.Note || state["summary"] != cp.Summary || tasks[1].cp.Calls != 4 || tasks[1].cp.Tokens != 120 || tasks[1].cp.TokenLimit != cp.TokenLimit || tasks[1].cp.CallLimit != cp.CallLimit || tasks[1].cp.ResumedFrom == "" {
		t.Fatal("retry lost saved progress or cumulative usage")
	}
}

func TestMemorySavedLastBatchCanUseFinalCall(t *testing.T) {
	_, svc, project, _, _ := newMemorySoftwareFixture(t)
	prof, err := svc.profiles.Load("developer")
	if err != nil {
		t.Fatal(err)
	}
	prof.Limits.MaxTurns = 2
	var models []*kernel.MockChatModel
	svc.buildModel = func(_ context.Context, _ llm.Provider, _ string) (kernel.Model, error) {
		m := kernel.NewMockChatModel()
		models = append(models, m)
		m.SetScript(memorySubmission(map[string]any{"upserts": []any{}, "summary": "All required material processed; no new experience.", "complete_batch": true, "done": false}),
			memorySubmission(map[string]any{"upserts": []any{}, "complete_batch": false, "done": true}))
		return m, nil
	}
	if err := svc.memoryBatch(context.Background(), project.ID, nil, false); err != nil {
		t.Fatal("saved last batch could not use its final submission call", err)
	}
	for _, m := range models {
		if len(m.CallInputs()) != 2 || memoryModelState(t, m.CallInputs()[1])["must_save"] != true {
			t.Fatal("final call must be save-only and remain within the stage call limit")
		}
	}
}

func TestMemoryHistoricalSummariesRemainDiscoverable(t *testing.T) {
	_, svc, project, session, _ := newMemorySoftwareFixture(t)
	var task *memoryTask
	var inputs []memory.Record
	var models []*kernel.MockChatModel
	svc.buildModel = func(ctx context.Context, _ llm.Provider, _ string) (kernel.Model, error) {
		task = ctx.Value(memoryTaskKey{}).(*memoryTask)
		m := kernel.NewMockChatModel()
		models = append(models, m)
		m.SetScript(memorySubmission(map[string]any{"upserts": []any{}, "complete_batch": true, "done": true}))
		return m, nil
	}
	for i, summary := range []string{"单次观察：确认信号延迟🧠，原因未知，无经验候选。", "常规导出完成，无新增经验。", "再次观察到确认信号延迟，需查找早期条件。"} {
		r := memory.Record{ID: memory.NewID(), ProjectID: project.ID, SessionID: session.ID, WorkflowID: fmt.Sprintf("wf-history-%d", i), SourceCutoffAt: time.Now(), Result: "success"}
		path := filepath.Join(svc.memory.files.OutputRoot, r.WorkflowID, r.ID)
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
		body, _ := json.Marshal(memoryExtractionInput{Snapshot: memory.Snapshot{ProjectID: project.ID, WorkflowID: r.WorkflowID}})
		for name, content := range map[string]string{"raw_memory.md": "", "rollout_summary.md": summary, "extraction_input.md": string(body)} {
			if err := os.WriteFile(filepath.Join(path, name), []byte(content), 0600); err != nil {
				t.Fatal(err)
			}
		}
		inputs = append(inputs, r)
		if err := svc.consolidateMemory(context.Background(), project, inputs, false); err != nil {
			t.Fatal(err)
		}
	}
	if len(task.required) != 1 || len(models) != 3 {
		t.Fatal("unchanged history became required input")
	}
	for _, m := range models {
		if len(m.CallInputs()) != 1 {
			t.Fatal("history introduced mandatory model calls")
		}
	}
	result, err := task.read(memoryReadArgs{Action: "search", Path: "history/summaries", Query: "确认 延迟", Limit: 5000})
	if err != nil {
		t.Fatal("old empty-candidate summary is not searchable", err)
	}
	var found struct {
		Count   int `json:"count"`
		Matches []struct {
			WorkflowID   string         `json:"workflow_id"`
			ExtractionID string         `json:"extraction_id"`
			Read         memoryReadArgs `json:"read"`
		} `json:"matches"`
	}
	if err := json.Unmarshal([]byte(result), &found); err != nil || found.Count != 2 || len(found.Matches) != 2 || found.Matches[0].WorkflowID != inputs[0].WorkflowID || found.Matches[0].ExtractionID != inputs[0].ID {
		t.Fatal("search lost fixed source identity", result, err)
	}
	if body, err := task.read(found.Matches[0].Read); err != nil || !strings.Contains(body, "原因未知") {
		t.Fatal("search did not return a readable hit", body, err)
	}
	seen := map[string]bool{}
	for offset := 0; ; {
		result, err := task.read(memoryReadArgs{Action: "search", Path: "history/summaries", Offset: offset, Limit: 1200})
		if err != nil || utf8.RuneCountInString(result) > 1200 {
			t.Fatal("history search exceeded its result budget", err)
		}
		var page struct {
			Matches []struct {
				WorkflowID string `json:"workflow_id"`
			} `json:"matches"`
			Next *int `json:"next"`
		}
		if err := json.Unmarshal([]byte(result), &page); err != nil {
			t.Fatal(err)
		}
		for _, hit := range page.Matches {
			if seen[hit.WorkflowID] {
				t.Fatal("history pagination repeated a result")
			}
			seen[hit.WorkflowID] = true
		}
		if page.Next == nil {
			break
		}
		if *page.Next <= offset {
			t.Fatal("history pagination did not advance")
		}
		offset = *page.Next
	}
	if len(seen) != 3 || task.allowed["summary:"+inputs[0].WorkflowID] {
		t.Fatal("history omitted a source or promoted a locator into evidence")
	}
	if _, err := task.read(memoryReadArgs{Action: "read", Path: "sources.md", Reference: "[summary:" + inputs[0].WorkflowID + "]"}); err == nil || !strings.Contains(err.Error(), "complete locator") {
		t.Fatal("wrong-source error did not provide the unambiguous read route", err)
	}
	if _, err := task.read(memoryReadArgs{Action: "read", Path: "extractions/foreign/version/rollout_summary.md"}); err == nil {
		t.Fatal("history lookup escaped the fixed project sources")
	}
	if err := svc.consolidateMemory(context.Background(), project, inputs, false); err != nil || len(models) != 3 {
		t.Fatal("unchanged input repeated learning", err)
	}
}

func TestMemorySaveOnlyCorrectionDoesNotLoopOnRefusedReads(t *testing.T) {
	_, svc, project, _, _ := newMemorySoftwareFixture(t)
	svc.memory.maxTotalTokens = 60000
	var models []*kernel.MockChatModel
	svc.buildModel = func(_ context.Context, _ llm.Provider, _ string) (kernel.Model, error) {
		m := kernel.NewMockChatModel()
		models = append(models, m)
		m.SetScript(memorySubmission(map[string]any{"upserts": []any{}, "summary": "All material saved.", "complete_batch": true, "done": false}),
			kernel.MockReply{ToolCalls: []schema.ToolCall{{ID: "refused-read", Type: "function", Function: schema.FunctionCall{Name: "memory_files", Arguments: `{"action":"read","target":"draft/index"}`}}}},
			kernel.MockReply{ToolCalls: []schema.ToolCall{{ID: "refused-again", Type: "function", Function: schema.FunctionCall{Name: "memory_files", Arguments: `{"action":"read","target":"draft/index"}`}}}},
			memorySubmission(map[string]any{"upserts": []any{}, "complete_batch": false, "done": true}))
		return m, nil
	}
	if err := svc.memoryBatch(context.Background(), project.ID, nil, false); !errors.Is(err, errMemoryProtocol) {
		t.Fatal("save-only correction allowed repeated model calls", err)
	}
	if len(models) != 1 || len(models[0].CallInputs()) != 3 {
		t.Fatal("refused reads exceeded one corrective attempt")
	}
	svc.buildModel = func(_ context.Context, _ llm.Provider, _ string) (kernel.Model, error) {
		m := kernel.NewMockChatModel()
		m.SetScript(memorySubmission(map[string]any{"upserts": []any{}, "complete_batch": true, "done": true}))
		return m, nil
	}
	if err := svc.memoryBatch(context.Background(), project.ID, nil, true); err != nil {
		t.Fatal("explicit retry did not release the persisted final-call cutoff", err)
	}
}

func TestMemoryProtocolCutoffSurvivesInterruption(t *testing.T) {
	task := &memoryTask{directory: t.TempDir(), outputLimit: 100, mustSave: true,
		cp: memoryCheckpoint{TokenLimit: 100000, CallLimit: 40, FinalCallLimit: 1}}
	ctx := context.WithValue(context.Background(), memoryTaskKey{}, task)
	input := []*schema.Message{schema.UserMessage("Finalize saved progress.")}
	_, reserved, err := reserveMemoryCall(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	if err := finishMemoryCall(task, reserved, 30); err != nil {
		t.Fatal(err)
	}
	// Interruption before another guard can mark BudgetBlocked.
	data, err := os.ReadFile(filepath.Join(task.directory, "checkpoint.json"))
	if err != nil {
		t.Fatal(err)
	}
	restored := &memoryTask{directory: task.directory, outputLimit: 100}
	if err := json.Unmarshal(data, &restored.cp); err != nil {
		t.Fatal(err)
	}
	if restored.cp.BudgetBlocked {
		t.Fatal("fixture must interrupt before the next guard")
	}
	ctx = context.WithValue(context.Background(), memoryTaskKey{}, restored)
	if _, _, err := reserveMemoryCall(ctx, input); !errors.Is(err, errMemoryProtocol) {
		t.Fatal("recovery forgot the consumed final opportunity", err)
	}
	if restored.cp.Calls != 1 || restored.cp.Tokens != 30 {
		t.Fatal("recovery spent another attempt")
	}
}

func TestMemoryValidationFeedbackExpiresAfterDelivery(t *testing.T) {
	task := &memoryTask{sources: map[string]memorySource{}, inputLimit: 24000,
		cp: memoryCheckpoint{TokenLimit: 100000, CallLimit: 10}, feedback: "previous invalid read", rejected: `{"invalid":"previous submit"}`}
	input, err := task.modelInput(context.Background(), []*schema.Message{schema.SystemMessage("Inspect feedback.")}, nil, 24000)
	if err != nil {
		t.Fatal(err)
	}
	if memoryModelState(t, input)["validation_feedback"] != "previous invalid read" {
		t.Fatal("error not delivered")
	}
	if err := task.afterModel(context.Background()); err != nil {
		t.Fatal(err)
	}
	input, err = task.modelInput(context.Background(), task.system, nil, 24000)
	if err != nil {
		t.Fatal(err)
	}
	state := memoryModelState(t, input)
	if state["validation_feedback"] != "" || state["rejected_submission"] != "" {
		t.Fatal("stale error was replayed after the model already received it", state)
	}
}

func TestMemoryRetryCannotSpendSaveCall(t *testing.T) {
	task := &memoryTask{directory: t.TempDir(), outputLimit: 1000, cp: memoryCheckpoint{TokenLimit: 50000, CallLimit: 2}}
	ctx := context.WithValue(context.Background(), memoryTaskKey{}, task)
	input := []*schema.Message{schema.UserMessage("read evidence")}
	_, reserved, err := reserveMemoryCall(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	if err := finishMemoryCall(task, reserved, 0); err != nil {
		t.Fatal(err)
	}
	if _, _, err := reserveMemoryCall(ctx, input); !errors.Is(err, errMemoryBudget) {
		t.Fatal("retry spent the call reserved for saving", err)
	}
	if task.cp.Calls != 1 || task.cp.UnknownTokens != reserved {
		t.Fatal("rejected retry changed usage", task.cp)
	}
}

func newMemorySoftwareFixture(t *testing.T) (*testFixture, *Service, store.Project, store.ChatSession, store.WorkflowView) {
	t.Helper()
	fx := newTestFixture(t)
	dir := filepath.Join(fx.profileRoot, "developer")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"role.yaml": "name: developer\nmode: worker\nmodel: mock\nlimits:\n  max_turns: 40\n  context_tokens: 120000\n", "AGENT.md": "Developer"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	svc := newWorkflowRuntimeForTest(t, fx, kernel.NewMockChatModel())
	t.Cleanup(svc.Shutdown)
	if err := svc.ConfigureMemory(config.MemoryConfig{Enabled: true, Root: t.TempDir(), OutputRoot: t.TempDir(), SummaryMaxRunes: 6000, ToolMaxRunes: 12000, ExtractionMaxTokens: 32768, ConsolidationMaxTokens: 24576}); err != nil {
		t.Fatal(err)
	}
	if err := svc.AssembleTeam(context.Background(), &team.Def{Name: "default", Leader: team.MemberDef{ID: "leader", Role: "leader"}, Members: []team.MemberDef{{ID: "developer-1", Role: "developer"}}}); err != nil {
		t.Fatal(err)
	}
	project, err := fx.st.CreateProject("memory-software-owner", "software")
	if err != nil {
		t.Fatal(err)
	}
	session := store.ChatSession{ID: "memory-software-session", ProjectID: project.ID, UserID: project.OwnerID, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	if err := fx.st.CreateChatSession(session); err != nil {
		t.Fatal(err)
	}
	view := approveRuntimeWorkflow(t, fx.st, project, session, store.WorkflowDraft{Goal: "检查数据库迁移", Tasks: []store.TaskDraft{{ID: "migration-task", RequiredRole: "developer", Goal: "验证回滚"}}}, time.Now())
	stopping, err := fx.st.TransitionWorkflow(view.Workflow.ID, view.Workflow.Revision, store.WorkflowStatusStopping, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fx.st.TransitionWorkflow(stopping.ID, stopping.Revision, store.WorkflowStatusStopped, time.Now()); err != nil {
		t.Fatal(err)
	}
	return fx, svc, project, session, view
}

func TestMemoryStructuredRecoveryFeedbackAndPinnedVersion(t *testing.T) {
	fx, svc, project, session, view := newMemorySoftwareFixture(t)
	ctx := context.Background()
	candidate := memory.DraftEntry{ID: "mem-rollback", Topic: "回滚检查", Conditions: "迁移前", Experience: "尚未验证", Evidence: []string{"[workflow:" + view.Workflow.ID + "]"}}
	independent := memory.DraftEntry{ID: "mem-backup", Topic: "迁移备份", Conditions: "数据迁移前", Experience: "保留独立可恢复的备份。", Evidence: []string{"[workflow:" + view.Workflow.ID + "]"}}
	stage := "interrupt-extraction"
	var models []*kernel.MockChatModel
	svc.buildModel = func(_ context.Context, provider llm.Provider, _ string) (kernel.Model, error) {
		m := kernel.NewMockChatModel()
		models = append(models, m)
		if provider.Options["max_tokens"] == 32768 {
			if stage == "interrupt-extraction" {
				invalid := candidate
				invalid.Evidence = []string{"[workflow:foreign]"}
				m.SetScript(memorySubmission(map[string]any{"upserts": []memory.DraftEntry{invalid}, "summary": "检查迁移", "complete_batch": true, "done": true}),
					memorySubmission(map[string]any{"upserts": []memory.DraftEntry{candidate, independent}, "summary": "迁移停止，回滚未验证。", "note": "当前任务材料已处理，只剩最终收敛检查。", "complete_batch": true, "done": false}),
					kernel.MockReply{Content: "synthetic interruption"})
			} else if stage == "resume-extraction" {
				m.SetScript(memorySubmission(map[string]any{"upserts": []any{}, "complete_batch": false, "done": true}))
			} else if stage == "withdraw" {
				m.SetScript(memorySubmission(map[string]any{"upserts": []any{}, "remove_ids": []string{candidate.ID}, "summary": "反例撤回回滚建议，保留备份经验。", "note": "用户反例 [message:counterexample] 撤回原建议。", "complete_batch": true, "done": true}))
			} else {
				candidate.Experience = "用户补充回滚失败；不得沿用早先未验证结论。"
				candidate.Evidence = []string{"[message:correction]"}
				m.SetScript(memorySubmission(map[string]any{"upserts": []memory.DraftEntry{candidate}, "summary": "新增纠正：回滚失败。", "complete_batch": true, "done": true}))
			}
		} else if stage == "interrupt-consolidation" {
			m.SetScript(memorySubmission(map[string]any{"upserts": []memory.DraftEntry{candidate}, "note": "纠正已写入草稿，尚未同步导航。", "complete_batch": true, "done": false}), kernel.MockReply{Content: "synthetic interruption"})
		} else if stage == "resume-consolidation" {
			m.SetScript(memorySubmission(map[string]any{"upserts": []any{}, "navigation_ids": []string{candidate.ID, independent.ID}, "complete_batch": false, "done": false}), memorySubmission(map[string]any{"upserts": []any{}, "complete_batch": false, "done": true}))
		} else if stage == "withdraw" {
			m.SetScript(memorySubmission(map[string]any{"upserts": []any{}, "remove_ids": []string{candidate.ID}, "note": "用户反例 [message:counterexample] 撤回原建议。", "complete_batch": true, "done": false}), memorySubmission(map[string]any{"upserts": []any{}, "complete_batch": true, "done": true}))
		} else {
			m.SetScript(memorySubmission(map[string]any{"upserts": []memory.DraftEntry{candidate, independent}, "navigation_ids": []string{candidate.ID, independent.ID}, "complete_batch": true, "done": false}), memorySubmission(map[string]any{"upserts": []any{}, "complete_batch": true, "done": true}))
		}
		return m, nil
	}
	if err := svc.memoryBatch(ctx, project.ID, nil, false); err == nil {
		t.Fatal("unfinished extraction reported success")
	}
	if len(models) != 1 || len(models[0].CallInputs()) != 3 {
		t.Fatal("expected one correction, one save, then interruption", len(models))
	}
	secondInput, _ := json.Marshal(models[0].CallInputs()[1])
	if !strings.Contains(string(secondInput), "rejected_submission") || !strings.Contains(string(secondInput), "workflow:foreign") {
		t.Fatal("correction lost rejected fields and exact feedback")
	}
	stage = "resume-extraction"
	if err := svc.memoryBatch(ctx, project.ID, nil, true); err != nil {
		t.Fatal(err)
	}
	if len(models) != 3 || len(models[1].CallInputs()) != 1 {
		t.Fatal("saved extraction work was repeated")
	}
	state := memoryModelState(t, models[1].CallInputs()[0])
	if len(state["batch"].([]any)) != 0 || !strings.Contains(state["progress_note"].(string), "最终收敛") {
		t.Fatal("resume lost completed cursor or note", state)
	}
	first, err := svc.memory.files.Current(project.ID)
	if err != nil {
		t.Fatal(err)
	}
	var checkpoint memoryCheckpoint
	data, err := os.ReadFile(filepath.Join(svc.memory.files.OutputRoot, view.Workflow.ID, first.Record.InputVersions[view.Workflow.ID], "checkpoint.json"))
	if err != nil || json.Unmarshal(data, &checkpoint) != nil || checkpoint.Calls != 4 || checkpoint.Tokens != 120 || checkpoint.ResumedFrom == "" {
		t.Fatal("retry reset budget or lost provenance", checkpoint, err)
	}
	run := store.RunSession{ID: "pinned-memory-run", ProjectID: project.ID, ChatSessionID: session.ID, Status: store.RunStatusRunning, TraceID: "pinned-memory-trace"}
	if err := fx.st.CreateRunSession(run); err != nil {
		t.Fatal(err)
	}
	svc.memoryRunContext(ctx, run)
	metadata, _ := json.Marshal(map[string]any{"task_id": "migration-task", "target_agent_id": "developer-1"})
	if err := fx.st.AppendChatMessage(store.ChatMessage{ID: "correction", SessionID: session.ID, Message: schema.UserMessage("纠正：回滚实际失败。"), Metadata: string(metadata), CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	stage = "interrupt-consolidation"
	if err := svc.memoryBatch(ctx, project.ID, nil, false); err == nil {
		t.Fatal("unfinished consolidation reported success")
	}
	current, err := svc.memory.files.Current(project.ID)
	if err != nil || current.ID != first.ID {
		t.Fatal("failure replaced current memory", err)
	}
	stage = "resume-consolidation"
	before := len(models)
	if err := svc.memoryBatch(ctx, project.ID, nil, true); err != nil {
		t.Fatal(err)
	}
	if len(models) != before+1 || len(models[before].CallInputs()) != 2 {
		t.Fatal("retry repeated extraction or saved consolidation")
	}
	state = memoryModelState(t, models[before].CallInputs()[0])
	if len(state["batch"].([]any)) != 0 || !strings.Contains(state["progress_note"].(string), "尚未同步导航") {
		t.Fatal("consolidation checkpoint not restored", state)
	}
	current, err = svc.memory.files.Current(project.ID)
	if err != nil || current.ID == first.ID || !strings.Contains(current.Body, "回滚失败") {
		t.Fatal("feedback was not published", current.Body, err)
	}
	unchangedBody, err := memory.RenderEntries([]memory.DraftEntry{independent}, map[string]bool{"workflow:" + view.Workflow.ID: true})
	if err != nil || !strings.Contains(first.Body, unchangedBody) || !strings.Contains(current.Body, unchangedBody) {
		t.Fatal("feedback damaged unrelated memory", err)
	}
	old, err := svc.memory.files.Load(project.ID, first.ID)
	if err != nil || old.Body != first.Body || old.Summary != first.Summary {
		t.Fatal("feedback rewrote the prior version", err)
	}
	binding, err := fx.st.GetMemoryBinding(run.ID)
	if err != nil || binding.VersionID != first.ID {
		t.Fatal("existing Run changed version", binding, err)
	}
	foreign, _ := fx.st.CreateProject("foreign-owner", "foreign")
	if err := svc.RequestMemoryPipeline(foreign.OwnerID, project.ID, nil, false); err == nil {
		t.Fatal("foreign owner queued project memory")
	}
	if err := fx.st.AppendChatMessage(store.ChatMessage{ID: "counterexample", SessionID: session.ID, Message: schema.UserMessage("新反例：撤回回滚建议，备份经验不受影响。"), Metadata: string(metadata), CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	stage = "withdraw"
	if err := svc.memoryBatch(ctx, project.ID, nil, false); err != nil {
		t.Fatal(err)
	}
	current, err = svc.memory.files.Current(project.ID)
	if err != nil || current.Body != unchangedBody || strings.Contains(current.Summary, candidate.ID) || !strings.Contains(current.Summary, independent.ID) {
		t.Fatal("counterexample failed to withdraw only the affected entry and navigation", err, current.Body, current.Summary)
	}
	// A version upgrade does not silently relearn already covered history.
	legacy := current.Record
	legacy.PromptVersion = "previous-prompt"
	if err := memory.SaveRecord(filepath.Join(svc.memory.files.Root, project.ID, "runs", current.ID), "consolidation.md", legacy); err != nil {
		t.Fatal(err)
	}
	before = len(models)
	if err := svc.memoryBatch(ctx, project.ID, nil, false); err != nil || len(models) != before {
		t.Fatal("upgrade relearned unchanged history", err)
	}
	svc.buildModel = func(_ context.Context, _ llm.Provider, _ string) (kernel.Model, error) {
		m := kernel.NewMockChatModel()
		models = append(models, m)
		m.SetResponse("interrupted before submission")
		return m, nil
	}
	before = len(models)
	if err := svc.memoryBatch(ctx, project.ID, map[string]bool{view.Workflow.ID: true}, true); err == nil {
		t.Fatal("failed explicit re-extraction was hidden")
	}
	unchanged, err := svc.memory.files.Current(project.ID)
	if err != nil || unchanged.ID != current.ID || len(models) != before+1 {
		t.Fatal("failed extraction retriggered already covered consolidation", err, len(models)-before)
	}
}

func memoryModelState(t *testing.T, messages []*schema.Message) map[string]any {
	t.Helper()
	var state map[string]any
	if err := json.Unmarshal([]byte(messages[len(messages)-1].Content), &state); err != nil {
		t.Fatal(err)
	}
	// JSON nil slices are represented as null; expose an empty list to assertions.
	if state["batch"] == nil {
		state["batch"] = []any{}
	}
	return state
}

func TestMemoryStableInputAndSavedContinuation(t *testing.T) {
	ctx := context.Background()
	task := &memoryTask{directory: t.TempDir(), phase: "memory_extract", sources: map[string]memorySource{}, readLimit: 1200, summaryLimit: 6000,
		cp: memoryCheckpoint{Record: memory.Record{WorkflowID: "39"}, TokenLimit: 1000000, CallLimit: 40}}
	for i := 0; i < 40; i++ {
		path := fmt.Sprintf("extractions/w-%d/id/extraction_input.md", i)
		body, _ := json.Marshal(strings.Repeat("原文🧠", 8000))
		task.addSnapshot(path, memory.Snapshot{WorkflowID: fmt.Sprint(i), Evidence: []memory.Evidence{
			{Kind: "workflow", ID: fmt.Sprint(i), Body: body},
			{Kind: "artifact", ID: fmt.Sprint(i), Body: body},
		}}, i == 39)
		task.catalog[i]["summary"] = fmt.Sprintf("extractions/w-%d/id/rollout_summary.md", i)
		task.catalog[i]["candidates"] = fmt.Sprintf("extractions/w-%d/id/raw_memory.md", i)
	}
	system := []*schema.Message{schema.SystemMessage("Extract supported evidence.")}
	input, err := task.modelInput(ctx, system, nil, 80000)
	if err != nil {
		t.Fatal(err)
	}
	state := memoryModelState(t, input)
	if state["last_batch"] != false || state["batch_end"] == nil || state["required_items"] != float64(1) {
		t.Error("current page boundary and total required records must be explicit")
	}
	if !strings.Contains(input[len(input)-1].Content, "extractions/w-39/id/rollout_summary.md") {
		t.Error("large catalog hid the current source's summary route")
	}
	_ = task.afterModel(ctx)
	reader := &memoryTaskTool{task: task}
	for _, i := range []int{39, 18} {
		args, _ := json.Marshal(memoryReadArgs{Action: "read", Path: fmt.Sprintf("extractions/w-%d/id/extraction_input.md", i), Reference: fmt.Sprintf("[artifact:%d]", i)})
		if _, err := reader.Run(ctx, string(args)); err != nil {
			t.Fatal(err)
		}
	}
	input, err = task.modelInput(ctx, system, nil, 80000)
	if err != nil {
		t.Fatal(err)
	}
	before := input[len(input)-1].Content
	var receipts []json.RawMessage
	for _, receipt := range task.receipts {
		receipts = append(receipts, json.RawMessage(receipt))
	}
	encodedReceipts, _ := json.Marshal(receipts)
	prefixEnd := strings.Index(before, `"source_receipts":`) + len(`"source_receipts":`) + len(encodedReceipts) - 1
	if _, err := reader.Run(ctx, `{"action":"read","target":"extractions/w-17/id/extraction_input.md#[artifact:17]"}`); err != nil {
		t.Fatal(err)
	}
	input, err = task.modelInput(ctx, system, nil, 80000)
	if err != nil {
		t.Fatal(err)
	}
	if len(input[len(input)-1].Content) < prefixEnd || input[len(input)-1].Content[:prefixEnd] != before[:prefixEnd] {
		t.Error("appending a receipt changed the existing evidence prefix")
	}
	before = input[len(input)-1].Content
	task.cp.Calls++
	task.cp.Tokens += 500
	task.mustSave = true
	task.feedback = "Save now."
	input, err = task.modelInput(ctx, system, nil, 80000)
	if err != nil {
		t.Fatal(err)
	}
	after := input[len(input)-1].Content
	// Compare actual input bytes, not a digest or an inferred cache-hit count.
	end := strings.LastIndex(before, `"validation_feedback"`)
	if end < 0 || len(after) < end || before[:end] != after[:end] || strings.Index(before, `"source_receipts"`) > end {
		t.Error("budget and feedback changes invalidated the evidence prefix")
	}
	_ = task.afterModel(ctx)
	summary := "Known result; later pages still required."
	if err := task.submit(memorySubmitArgs{Summary: &summary, Note: "当前页已处理；后续继续 [artifact:18] 的 next。", CompleteBatch: true}); err != nil {
		t.Fatal(err)
	}
	if task.cp.Done || task.cp.Position != task.batchEnd || task.cp.Position.Offset == 0 {
		t.Fatal("a non-final page must advance independently of global unresolved work")
	}
	data, err := os.ReadFile(filepath.Join(task.directory, "checkpoint.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &task.cp); err != nil {
		t.Fatal(err)
	}
	input, err = task.modelInput(ctx, system, nil, 80000)
	if err != nil {
		t.Fatal(err)
	}
	state = memoryModelState(t, input)
	progress, _ := state["read_progress"].(map[string]any)
	ranges, _ := progress["delivered_ranges"].([]any)
	found := false
	for _, value := range ranges {
		page := value.(map[string]any)
		if page["entry_id"] == "[artifact:18]" {
			next, _ := page["next_read"].(map[string]any)
			offset, _ := next["offset"].(float64)
			data, _ := json.Marshal(next)
			var route memoryReadArgs
			if err := json.Unmarshal(data, &route); err != nil {
				t.Fatal(err)
			}
			found = route.Reference == "[artifact:18]" && offset > 0
		}
	}
	if !found || state["source_receipts"] != nil || state["summary"] != summary {
		t.Fatal("resume lost a note-referenced continuation or retained old raw receipts")
	}
	_ = task.afterModel(ctx)
	if err := task.submit(memorySubmitArgs{CompleteBatch: true, Done: true}); err == nil {
		t.Fatal("unread later pages were accepted as complete")
	}
	task.cp.Position = memoryPosition{Item: len(task.required)}
	task.cp.Note = "Resolve the remaining specific question."
	task.catalog[39]["gaps"] = []string{strings.Repeat("gap ", 3000)}
	input, err = task.modelInput(ctx, system, nil, 80000)
	if err != nil || !strings.Contains(input[len(input)-1].Content, "extractions/w-39/id/rollout_summary.md") {
		t.Fatal("finishing primary input or large gap metadata hid the source route", err)
	}
}

func TestMemorySearchReturnsReadableHitWindows(t *testing.T) {
	body := `{"text":"` + strings.Repeat("K🧠中", 300) + "Release 已验证" + strings.Repeat("后续", 300) + "终态" + `"}`
	task := &memoryTask{sources: map[string]memorySource{"input": {evidence: []memory.Evidence{{Kind: "artifact", ID: "a", TaskID: "task-7", Body: json.RawMessage(body)}}}}, readLimit: 3000, inputLimit: 80000}
	for _, query := range []string{"release 已验证", "release 终态 task-7", "artifact", ""} {
		t.Run(query, func(t *testing.T) {
			text, err := task.read(memoryReadArgs{Action: "search", Path: "input", Query: query})
			if err != nil {
				t.Fatal(err)
			}
			var result struct {
				Matches []struct {
					Preview string            `json:"preview"`
					Start   int               `json:"preview_start"`
					End     int               `json:"preview_end"`
					Omitted []string          `json:"preview_omitted_terms"`
					Fields  map[string]string `json:"matched_fields"`
					Read    memoryReadArgs    `json:"read"`
				} `json:"matches"`
			}
			if err := json.Unmarshal([]byte(text), &result); err != nil || len(result.Matches) != 1 {
				t.Fatal(text, err)
			}
			match := result.Matches[0]
			if strings.Contains(query, "release") && !strings.Contains(match.Preview, "Release") {
				t.Error("search preview omitted the matched body context")
			}
			if strings.Contains(query, "终态") && (len(match.Omitted) != 1 || match.Omitted[0] != "终态" || match.Fields["task_id"] != "task-7") {
				t.Error("distant and metadata hits must be explained")
			}
			if query == "artifact" && match.Fields["kind"] != "artifact" {
				t.Error("metadata-only match not identified")
			}
			if match.End-match.Start != utf8.RuneCountInString(match.Preview) || match.Read.Offset != match.Start {
				t.Fatal("preview and read coordinates disagree")
			}
			text, err = task.read(match.Read)
			var page memory.Page
			if err != nil || json.Unmarshal([]byte(text), &page) != nil || !strings.HasPrefix(page.Body, match.Preview) {
				t.Fatal("hit offset did not read the exact Unicode source window", err)
			}
			if match.Read.Limit <= 0 || match.Read.Limit > 1200 || utf8.RuneCountInString(text) > match.Read.Limit {
				t.Fatal("search continuation did not bound the source window", match.Read)
			}
		})
	}
}

// Optional local replay over immutable captured snapshots. This exercises the
// source view and input boundaries, not model quality or billed-token savings.
func TestMemoryStructuredCapturedSourceView(t *testing.T) {
	root := os.Getenv("MEMORY_REVIEW_ROOT")
	if root == "" {
		t.Skip("set MEMORY_REVIEW_ROOT to replay captured source snapshots")
	}
	paths, err := filepath.Glob(filepath.Join(root, "semantic-framework/.output/memory-extractions/*/mem-*/extraction_input.md"))
	if err != nil || len(paths) != 2 {
		t.Fatalf("expected the two captured success inputs: %d %v", len(paths), err)
	}
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var original memoryExtractionInput
		if err := json.Unmarshal(data, &original); err != nil {
			t.Fatal(err)
		}
		task := &memoryTask{directory: t.TempDir(), phase: "memory_extract", sources: map[string]memorySource{}, readLimit: 12000, summaryLimit: 6000, inputLimit: 100000, cp: memoryCheckpoint{TokenLimit: 1000000, CallLimit: 40}}
		task.addSnapshot("input", original.Snapshot, true)
		sortMemoryMaterials(task.required)
		var index []map[string]any
		if err := json.Unmarshal([]byte(task.sources["input/index"].body), &index); err != nil || len(index) != len(original.Snapshot.Evidence) {
			t.Fatal("source index is incomplete", err)
		}
		rawBytes := 0
		for _, e := range original.Snapshot.Evidence {
			rawBytes += len(e.Body)
			var restored strings.Builder
			offset := 0
			for {
				text, err := task.read(memoryReadArgs{Action: "read", Path: "input", Reference: "[" + e.Kind + ":" + e.ID + "]", Offset: offset})
				if err != nil {
					t.Fatal(err)
				}
				var page memory.Page
				if err := json.Unmarshal([]byte(text), &page); err != nil {
					t.Fatal(err)
				}
				restored.WriteString(page.Body)
				if page.Next == nil {
					break
				}
				if *page.Next <= offset {
					t.Fatal("nonadvancing source cursor")
				}
				offset = *page.Next
			}
			if restored.String() != string(e.Body) {
				t.Fatalf("source changed: %s:%s", e.Kind, e.ID)
			}
		}
		batches, maxBytes := 0, 0
		definitions := []*schema.ToolInfo{}
		// Adapt the real schemas so the measured ceiling includes tool arguments.
		reg := tool.NewRegistry()
		var defs []tool.Definition
		for _, submit := range []bool{false, true} {
			item := &memoryTaskTool{task: task, submit: submit}
			if err := reg.Register(item); err != nil {
				t.Fatal(err)
			}
			defs = append(defs, item.Def())
		}
		// Schema shape alone is enough; no tools or providers execute in this replay.
		adapted, err := kernel.AdaptTools(defs, tool.NewExecutor(reg, tool.ExecutorOptions{Logger: newTestFixture(t).logger}))
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range adapted {
			info, err := item.Info(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			definitions = append(definitions, info)
		}
		summary := "Replay cursor check only; no model conclusions."
		for !task.cp.Done {
			messages, err := task.modelInput(context.Background(), []*schema.Message{schema.SystemMessage(memory.ExtractionPrompt)}, definitions, 100000)
			if err != nil {
				t.Fatal(err)
			}
			size, err := kernel.BoundedModelInputSize(messages, definitions)
			if err != nil {
				t.Fatal(err)
			}
			maxBytes = max(maxBytes, size)
			_ = task.afterModel(context.Background())
			if err := task.submit(memorySubmitArgs{Summary: &summary, CompleteBatch: true, Done: task.batchEnd.Item == len(task.required)}); err != nil {
				t.Fatal(err)
			}
			batches++
			if batches > 100 {
				t.Fatal("replay made no progress")
			}
		}
		t.Logf("workflow=%s records=%d raw_bytes=%d mandatory_batches=%d max_request_bytes=%d all_original_bodies_roundtripped=true", original.Snapshot.WorkflowID, len(index), rawBytes, batches, maxBytes)
	}
}

func TestMemoryStructuredEmptyCandidatesAndBudgetPause(t *testing.T) {
	fx, svc, project, session, view := newMemorySoftwareFixture(t)
	var models []*kernel.MockChatModel
	svc.buildModel = func(_ context.Context, provider llm.Provider, _ string) (kernel.Model, error) {
		m := kernel.NewMockChatModel()
		models = append(models, m)
		value := map[string]any{"upserts": []any{}, "complete_batch": true, "done": true}
		if provider.Options["max_tokens"] == 32768 {
			value["summary"] = "仅记录常规状态，无新的可复用经验。"
		} else {
			value["navigation_ids"] = []string{}
		}
		m.SetScript(memorySubmission(value))
		return m, nil
	}
	ctx := context.Background()
	svc.memory.maxTotalTokens = 1
	if err := svc.memoryBatch(ctx, project.ID, nil, false); err == nil {
		t.Fatal("request exceeded stage budget")
	}
	records, err := scanMemoryRecords(svc.memory.files.OutputRoot, view.Workflow.ID, "extraction.md", project.ID)
	if err != nil || len(records) != 1 || !records[0].Paused || len(models[0].CallInputs()) != 0 {
		t.Fatal("budget failure sent request or failed to pause", records, err)
	}
	if err := svc.memoryBatch(ctx, project.ID, nil, false); err != nil || len(models) != 1 {
		t.Fatal("ordinary wakeup reset budget", err)
	}
	svc.memory.maxTotalTokens = 200000
	if err := svc.memoryBatch(ctx, project.ID, nil, true); err != nil {
		t.Fatal(err)
	}
	first, err := svc.memory.files.Current(project.ID)
	if err != nil || len(first.Entries) != 0 || !strings.Contains(first.Body, "暂无可复用经验") {
		t.Fatal("empty candidates failed publication", first, err)
	}
	metadata, _ := json.Marshal(map[string]any{"task_id": "migration-task", "target_agent_id": "developer-1"})
	if err := fx.st.AppendChatMessage(store.ChatMessage{ID: "routine-update", SessionID: session.ID, Message: schema.UserMessage("补充常规状态。"), Metadata: string(metadata), CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if err := svc.memoryBatch(ctx, project.ID, nil, false); err != nil {
		t.Fatal(err)
	}
	second, err := svc.memory.files.Current(project.ID)
	if err != nil || second.ID == first.ID || second.Record.InputVersions[view.Workflow.ID] == first.Record.InputVersions[view.Workflow.ID] || second.Body != first.Body {
		t.Fatal("empty candidates did not advance input baseline", second, err)
	}
}

func TestMemoryBatchKeepsWholeRecords(t *testing.T) {
	task := &memoryTask{inputLimit: 80000, required: []memoryMaterial{
		{Path: "first", Body: strings.Repeat("A", 17000)},
		{Path: "second", Body: strings.Repeat("B", 5000)},
		{Path: "large", Body: strings.Repeat("界🧠", 7000)},
	}}
	if err := testMemoryBatch(task); err != nil || len(task.batch) != 1 || task.batch[0].Next != nil || task.batchEnd != (memoryPosition{Item: 1}) {
		t.Fatal("ordinary record was split to fill remaining space", task.batchEnd, err)
	}
	task.cp.Position = task.batchEnd
	if err := testMemoryBatch(task); err != nil || task.batch[0].Body != task.required[1].Body || task.batch[0].Next != nil {
		t.Fatal("next batch did not contain the whole ordinary record", err)
	}
	var restored strings.Builder
	for {
		for _, page := range task.batch {
			if page.Source == "large" {
				restored.WriteString(page.Body)
			}
		}
		if task.batchEnd.Item == len(task.required) {
			break
		}
		if task.batchEnd == task.cp.Position {
			t.Fatal("oversized record made no progress")
		}
		task.cp.Position = task.batchEnd
		if err := testMemoryBatch(task); err != nil {
			t.Fatal(err)
		}
	}
	if restored.String() != task.required[2].Body {
		t.Fatal("oversized Unicode record was lost or repeated")
	}
}

func TestMemoryCandidateContinuationUsesReadableSource(t *testing.T) {
	_, svc, project, _, view := newMemorySoftwareFixture(t)
	entries := []memory.DraftEntry{
		{ID: "mem-first", Topic: "First", Conditions: "test", Experience: strings.Repeat("A", 10000), Evidence: []string{"[workflow:" + view.Workflow.ID + "]"}},
		{ID: "mem-second", Topic: "Second", Conditions: "test", Experience: strings.Repeat("B🙂", 9000), Evidence: []string{"[workflow:" + view.Workflow.ID + "]"}},
	}
	var tasks []*memoryTask
	svc.buildModel = func(ctx context.Context, p llm.Provider, _ string) (kernel.Model, error) {
		m := kernel.NewMockChatModel()
		if p.Options["max_tokens"] == 32768 {
			m.SetScript(memorySubmission(map[string]any{"upserts": entries, "summary": "Two candidates", "complete_batch": true, "done": true}))
		} else {
			tasks = append(tasks, ctx.Value(memoryTaskKey{}).(*memoryTask))
			m.SetResponse("interrupt")
		}
		return m, nil
	}
	ctx := context.Background()
	if err := svc.memoryBatch(ctx, project.ID, nil, false); err == nil || len(tasks) != 1 {
		t.Fatal("expected paused consolidation", err)
	}
	task := tasks[0]
	var firstPage memory.Page
	for _, page := range task.batch {
		if page.EntryID == "mem-second" {
			firstPage = page
		}
	}
	if firstPage.Next == nil {
		t.Fatal("second candidate must span pages", task.batch)
	}
	input, err := task.input()
	if err != nil {
		t.Fatal(err)
	}
	state := memoryModelState(t, input)
	nextReads := state["batch_next_reads"].([]any)
	args, _ := json.Marshal(nextReads[0])
	var nextRead memoryReadArgs
	if err := json.Unmarshal(args, &nextRead); err != nil {
		t.Fatal(err)
	}
	if nextRead.Path != firstPage.Source || nextRead.Offset != *firstPage.Next || nextRead.Reference != "" {
		t.Fatal("batch continuation requires a guessed path or invalid reference", nextRead)
	}
	if _, err := task.read(nextRead); err != nil {
		t.Fatal("batch continuation is not callable", err)
	}
	expected, err := memory.RenderEntries(entries[1:], task.allowed)
	if err != nil {
		t.Fatal(err)
	}
	check := func(task *memoryTask, start memory.Page) {
		t.Helper()
		var restored strings.Builder
		restored.WriteString(firstPage.Body)
		for start.Next != nil {
			raw, err := task.read(memoryReadArgs{Action: "read", Path: start.Source, Offset: *start.Next})
			if err != nil {
				t.Fatal(err)
			}
			var next memory.Page
			if err := json.Unmarshal([]byte(raw), &next); err != nil {
				t.Fatal(err)
			}
			restored.WriteString(next.Body)
			start = next
		}
		if restored.String() != expected {
			t.Fatal("source+next returned a different candidate")
		}
	}
	check(task, firstPage)
	if err := task.submit(memorySubmitArgs{Note: "Keep reading the second candidate."}); err != nil {
		t.Fatal(err)
	}
	if err := svc.memoryBatch(ctx, project.ID, nil, true); err == nil || len(tasks) != 2 {
		t.Fatal("expected resumed consolidation", err)
	}
	for _, page := range tasks[1].cp.ReadPages {
		if page.EntryID == "mem-second" {
			check(tasks[1], page)
			return
		}
	}
	t.Fatal("saved continuation was not restored")
}

func TestMemorySubmitRejectsUnusableNextInput(t *testing.T) {
	ctx := context.Background()
	task := &memoryTask{directory: t.TempDir(), phase: "memory_extract", sources: map[string]memorySource{}, summaryLimit: 6000, readLimit: 12000, inputLimit: 24000, allowed: map[string]bool{"workflow:w": true}, cp: memoryCheckpoint{TokenLimit: 1000000, CallLimit: 40}}
	task.required = []memoryMaterial{{Path: "input", Body: strings.Repeat("source ", 3000)}}
	system := []*schema.Message{schema.SystemMessage("system")}
	if _, err := task.modelInput(ctx, system, nil, 24000); err != nil {
		t.Fatal(err)
	}
	_ = task.afterModel(ctx)
	if err := task.save(); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(filepath.Join(task.directory, "checkpoint.json"))
	if err != nil {
		t.Fatal(err)
	}
	oldIndex := task.sources["draft/index"].body
	summary := strings.Repeat("s", 16000)
	entry := memory.DraftEntry{ID: "mem-prospective", Topic: "Prospective", Conditions: "test", Experience: "test", Evidence: []string{"[workflow:w]"}}
	if err := task.submit(memorySubmitArgs{Upserts: []memory.DraftEntry{entry}, Summary: &summary, Note: strings.Repeat("n", 8192)}); err == nil {
		t.Fatal("accepted a checkpoint that cannot fit the next input")
	}
	after, _ := os.ReadFile(filepath.Join(task.directory, "checkpoint.json"))
	if string(before) != string(after) || task.cp.Revision != 0 || task.sources["draft/index"].body != oldIndex {
		t.Fatal("rejected preview changed durable or live state")
	}
	summary = "Condensed progress."
	if err := task.submit(memorySubmitArgs{Summary: &summary, CompleteBatch: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := task.modelInput(ctx, system, nil, 24000); err != nil {
		t.Fatal("corrected checkpoint cannot continue", err)
	}
}

func TestMemoryConfigChangesPreserveLatestUsage(t *testing.T) {
	_, svc, project, _, view := newMemorySoftwareFixture(t)
	stage := 0
	var restarted []*kernel.MockChatModel
	svc.buildModel = func(_ context.Context, p llm.Provider, _ string) (kernel.Model, error) {
		m := kernel.NewMockChatModel()
		if p.Options["max_tokens"] == 24576 {
			m.SetScript(memorySubmission(map[string]any{"upserts": []any{}, "complete_batch": true, "done": true}))
		} else if stage == 0 {
			m.SetScript(memorySubmission(map[string]any{"upserts": []any{}, "summary": "Old config progress", "note": "Old config note", "complete_batch": true, "done": false}), kernel.MockReply{Content: "interrupt"})
		} else if stage == 1 {
			restarted = append(restarted, m)
			m.SetResponse("interrupt again")
		} else {
			restarted = append(restarted, m)
			m.SetScript(memorySubmission(map[string]any{"upserts": []any{}, "summary": "Completed", "complete_batch": true, "done": true}))
		}
		return m, nil
	}
	latest := func() (memoryCheckpoint, string) {
		t.Helper()
		records, err := scanMemoryRecords(svc.memory.files.OutputRoot, view.Workflow.ID, "extraction.md", project.ID)
		if err != nil || len(records) == 0 {
			t.Fatal(records, err)
		}
		record := records[len(records)-1]
		name := record.ID
		if record.Result != "success" {
			name = ".pending-" + name
		}
		path := filepath.Join(svc.memory.files.OutputRoot, view.Workflow.ID, name, "checkpoint.json")
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var cp memoryCheckpoint
		if err := json.Unmarshal(data, &cp); err != nil {
			t.Fatal(err)
		}
		return cp, path
	}
	ctx := context.Background()
	if err := svc.memoryBatch(ctx, project.ID, nil, false); err == nil {
		t.Fatal("expected interruption")
	}
	before, path := latest()
	if before.Calls != 2 || before.Tokens != 60 {
		t.Fatal(before)
	}
	// Model a previous attempt whose final usage never arrived.
	before.UnknownTokens = 777
	data, _ := json.Marshal(before)
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	stage = 1
	svc.memory.extractionMaxTokens = 32769
	if err := svc.memoryBatch(ctx, project.ID, nil, true); err == nil {
		t.Fatal("expected second interruption")
	}
	changed, _ := latest()
	if changed.Calls != 3 || changed.Tokens != 90 || changed.UnknownTokens != 777 || changed.TokenLimit != before.TokenLimit || changed.CallLimit != before.CallLimit || changed.ResumedFrom != before.Record.ID {
		t.Fatal("config change reset usage or limits", changed)
	}
	stage = 2
	svc.memory.extractionMaxTokens = 32768
	if err := svc.memoryBatch(ctx, project.ID, nil, true); err != nil {
		t.Fatal(err)
	}
	final, _ := latest()
	if final.Calls != 4 || final.Tokens != 120 || final.UnknownTokens != 777 || final.ResumedFrom != changed.Record.ID {
		t.Fatal("returning to an older config rolled usage back", final)
	}
	for _, model := range restarted {
		state := memoryModelState(t, model.CallInputs()[0])
		if len(state["batch"].([]any)) == 0 || state["progress_note"] != "" {
			t.Fatal("incompatible draft was reused", state)
		}
	}
}

func testMemoryBatch(task *memoryTask) error {
	var err error
	task.batch, task.batchEnd, err = memoryBatchPages(task.required, task.cp.Position, task.inputLimit)
	return err
}
