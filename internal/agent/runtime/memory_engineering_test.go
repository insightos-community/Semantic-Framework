// Copyright 2026 InsightOS
// SPDX-License-Identifier: Apache-2.0
package runtime

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"insightos.cn/semantic-framework/internal/agent/kernel"
	"insightos.cn/semantic-framework/internal/memory"
	"insightos.cn/semantic-framework/internal/store"
	"insightos.cn/semantic-framework/internal/workflow"
	"insightos.cn/semantic-framework/pkg/config"
	"insightos.cn/semantic-framework/pkg/llm"
)

func TestMemoryReextractWithoutAcceptedCandidates(t *testing.T) {
	_, svc, project, _, view := newMemorySoftwareFixture(t)
	calls := 0
	var models []*kernel.MockChatModel
	svc.buildModel = func(ctx context.Context, _ llm.Provider, _ string) (kernel.Model, error) {
		calls++
		m := kernel.NewMockChatModel()
		models = append(models, m)
		change := map[string]any{"upserts": []any{}, "complete_batch": true, "done": true}
		if ctx.Value(memoryTaskKey{}).(*memoryTask).phase == "memory_extract" {
			change["summary"] = "No reusable finding."
		}
		m.SetScript(memorySubmission(change))
		return m, nil
	}
	ctx := context.Background()
	if err := svc.memoryBatch(ctx, project.ID, nil, false); err != nil {
		t.Fatal(err)
	}
	before, err := svc.memory.files.Current(project.ID)
	if err != nil {
		t.Fatal(err)
	}
	old := before.Record.InputVersions[view.Workflow.ID]
	if err := os.Remove(filepath.Join(svc.memory.files.OutputRoot, view.Workflow.ID, old, "raw_memory.md")); err != nil {
		t.Fatal(err)
	}
	if err := svc.memoryBatch(ctx, project.ID, nil, false); err != nil || calls != 2 {
		t.Fatal("unchanged input", calls, err)
	}
	if err := svc.memoryBatch(ctx, project.ID, map[string]bool{view.Workflow.ID: true}, true); err != nil {
		t.Fatal("complete reflection blocked by optional seed", err)
	}
	after, err := svc.memory.files.Current(project.ID)
	if err != nil || calls != 4 || after.Record.InputVersions[view.Workflow.ID] == old {
		t.Fatal("reextraction not executed", calls, err)
	}
	inputs := models[2].CallInputs()
	if len(inputs) == 0 {
		t.Fatal("reextraction never reached provider")
	}
	var content strings.Builder
	for _, message := range inputs[0] {
		content.WriteString(message.Content)
	}
	if !strings.Contains(content.String(), view.Workflow.Goal) || !strings.Contains(content.String(), view.Tasks[0].Goal) {
		t.Fatal("full reflection lost required material")
	}
}

func TestMemoryOptionalSeedIsAtomic(t *testing.T) {
	_, svc, _, _, _ := newMemorySoftwareFixture(t)
	old := memory.Record{ID: "old", WorkflowID: "workflow", Result: "success", PromptVersion: memory.PromptVersion, InputRefs: []memory.InputRef{{Kind: "task", ID: "t", Revision: "1"}}}
	root := filepath.Join(svc.memory.files.OutputRoot, old.WorkflowID, old.ID)
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	validBody := "## mem-one Topic\n### 适用条件\nLocal\n### 经验正文\nCheck\n### 证据引用\n[task:t]"
	for _, name := range []string{"missing", "malformed", "missing-summary", "invalid-reference", "removed-source", "valid"} {
		t.Run(name, func(t *testing.T) {
			body := validBody
			if name == "malformed" {
				body = "not a valid entry"
			}
			if name == "invalid-reference" {
				body = strings.ReplaceAll(body, "[task:t]", "[task:unavailable]")
			}
			if err := os.WriteFile(filepath.Join(root, "raw_memory.md"), []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "rollout_summary.md"), []byte("old summary"), 0600); err != nil {
				t.Fatal(err)
			}
			snapshot := memory.Snapshot{InputRefs: []memory.InputRef{{Kind: "task", ID: "t", Revision: "2"}}}
			task := &memoryTask{sources: map[string]memorySource{}, allowed: map[string]bool{"task:t": true}, required: []memoryMaterial{{Reference: "[task:t]", Body: "changed"}, {Reference: "[message:other]", Body: "retain on full reflection"}}}
			if name == "removed-source" {
				snapshot.InputRefs = nil
			}
			if name == "missing" || name == "removed-source" {
				if err := os.Remove(filepath.Join(root, "raw_memory.md")); err != nil {
					t.Fatal(err)
				}
			}
			if name == "missing-summary" {
				if err := os.Remove(filepath.Join(root, "rollout_summary.md")); err != nil {
					t.Fatal(err)
				}
			}
			if err := svc.seedMemoryExtraction(task, snapshot, []memory.Record{old}); err != nil {
				t.Fatal(err)
			}
			if name != "valid" {
				if task.cp.Summary != "" || len(task.cp.Entries) != 0 || len(task.required) != 2 || task.required[1].Body != "retain on full reflection" || len(task.sources) != 0 {
					t.Fatal("partial seed escaped", task.cp, task.required)
				}
			} else if task.cp.Summary != "old summary" || len(task.cp.Entries) != 1 || len(task.required) != 2 || task.required[0].Path != "changes.md" {
				t.Fatal("valid seed lost", task.cp, task.required)
			}
		})
	}
}

func TestMemoryPreviewDoesNotChangeActiveState(t *testing.T) {
	task := &memoryTask{directory: t.TempDir(), phase: "memory_extract", sources: map[string]memorySource{}, allowed: map[string]bool{}, summaryLimit: 6000, readLimit: 12000, inputLimit: 24000, cp: memoryCheckpoint{TokenLimit: 1000000, CallLimit: 40}, mustSave: true, saveReason: "original", feedback: "original"}
	before, _ := json.Marshal(task.cp)
	next := task.cp
	next.Summary = "proposed"
	preview, err := task.prepareInput(next, memoryInputState{})
	if err != nil {
		t.Fatal(err)
	}
	after, _ := json.Marshal(task.cp)
	if string(before) != string(after) || len(task.sources) != 0 || !task.mustSave || task.saveReason != "original" || task.feedback != "original" || len(task.reviewPages) != 0 {
		t.Fatal("preview mutated active task")
	}
	task.cp = next
	task.mustSave = false
	task.saveReason = ""
	task.feedback = ""
	actual, err := task.modelInput(context.Background(), nil, nil, 24000)
	if err != nil || !reflect.DeepEqual(preview.messages, actual) {
		t.Fatal("preview disagrees with real input", err)
	}
	task.inputDelivered = true
	if err := os.WriteFile(filepath.Join(task.directory, "checkpoint.json"), []byte("old state"), 0600); err != nil {
		t.Fatal(err)
	}
	task.directory = filepath.Join(task.directory, "checkpoint.json") // parent is a file: real save failure
	summary := "new proposal"
	before, _ = json.Marshal(task.cp)
	if err := task.submit(memorySubmitArgs{Summary: &summary, CompleteBatch: true}); err == nil {
		t.Fatal("save failure accepted")
	}
	after, _ = json.Marshal(task.cp)
	if string(before) != string(after) || !task.inputDelivered {
		t.Fatal("failed save advanced state")
	}
}

func TestMemoryAttemptCumulativeAccounting(t *testing.T) {
	task := &memoryTask{directory: t.TempDir(), mustSave: true, outputLimit: 100, cp: memoryCheckpoint{TokenLimit: 10000, CallLimit: 10}}
	ctx := context.WithValue(context.Background(), memoryTaskKey{}, task)
	a, err := beginMemoryCall(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	firstReserve := task.cp.UnknownTokens
	if firstReserve == 0 {
		t.Fatal("no conservative reservation")
	}
	// First call produces no usage, second call does; first reserve stays charged.
	b, err := beginMemoryCall(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = a
	for _, total := range []int{30, 30, 40, 35} {
		if err := b.Usage(total); err != nil {
			t.Fatal(err)
		}
	}
	if task.cp.Tokens != 40 || task.cp.UnknownTokens != firstReserve || task.cp.Calls != 2 {
		t.Fatal(task.cp)
	}
}

func TestMemorySourcesRestoreAfterDatabaseReopen(t *testing.T) {
	fx := newTestFixture(t)
	cfg := config.StoreConfig{Driver: "sqlite", SQLitePath: filepath.Join(t.TempDir(), "memory.db")}
	st, err := store.Open(cfg, fx.logger)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Migrate(); err != nil {
		t.Fatal(err)
	}
	foreign, err := st.CreateProject("other-owner", "foreign")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.ActivateProject(foreign.OwnerID, foreign.ID); err != nil {
		t.Fatal(err)
	}
	otherSession := store.ChatSession{ID: "foreign-session", ProjectID: foreign.ID, UserID: foreign.OwnerID, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	if err := st.CreateChatSession(otherSession); err != nil {
		t.Fatal(err)
	}
	project, err := st.CreateProject("restore-owner", "restore")
	if err != nil {
		t.Fatal(err)
	}
	if project, err = st.ActivateProject(project.OwnerID, project.ID); err != nil {
		t.Fatal(err)
	}
	session := store.ChatSession{ID: "restore-session", UserID: project.OwnerID, ProjectID: project.ID, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	if err := st.CreateChatSession(session); err != nil {
		t.Fatal(err)
	}
	view := approveRuntimeWorkflow(t, st, project, session, store.WorkflowDraft{Goal: "restore", Tasks: []store.TaskDraft{{ID: "restore-task", RequiredRole: "developer", Goal: "restore"}}}, time.Now())
	refs := []string{"prior_memory:old-version:mem-one"}
	for _, taskID := range []string{"", view.Tasks[0].ID} {
		contextID := "leader:" + session.ID
		if taskID != "" {
			contextID = view.Tasks[0].ContextID
		}
		if _, err := st.SaveContextSummary(store.ContextSummary{ContextID: contextID, ProjectID: project.ID, SessionID: session.ID, TaskID: taskID, Summary: "saved source", MemorySources: refs}, 0); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"old-run", "foreign-run"} {
		p := project.ID
		runSession := session.ID
		// BindMemory validates the Run project; use another project for the rejection case.
		if id == "foreign-run" {
			p, runSession = foreign.ID, otherSession.ID
		}
		if err := st.CreateRunSession(store.RunSession{ID: id, ProjectID: p, ChatSessionID: runSession, TraceID: id + "-trace", Status: store.RunStatusRunning}); err != nil {
			t.Fatal(err)
		}
		if _, err := st.BindMemory(store.MemoryBinding{RunID: id, ProjectID: p, VersionID: "old-version"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st, err = store.Open(cfg, fx.logger)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	svc := &Service{st: st, logger: fx.logger}
	history, err := svc.loadContextHistory(session.ID, false, "")
	if err != nil {
		t.Fatal(err)
	}
	taskMessages, _, err := svc.loadTaskContextPrelude(workflow.TaskExecution{Project: project, Task: view.Tasks[0]})
	if err != nil {
		t.Fatal(err)
	}
	for _, messages := range [][]*kernel.Message{history.Messages, taskMessages} {
		found := false
		for _, message := range messages {
			body, _ := json.Marshal(message.Extra["memory_sources"])
			if string(body) == `["prior_memory:old-version:mem-one"]` {
				found = true
			}
		}
		if !found {
			t.Fatal("reopened history lost confirmed sources", messages)
		}
	}
	resolve := svc.memorySourceResolver(store.MemoryBinding{RunID: "new-run", ProjectID: project.ID, VersionID: "new-version"})
	body := `{"prior_memory":true,"memory_version_id":"old-version","entry_id":"mem-one"}`
	if !reflect.DeepEqual(resolve("memory.read", "old-run", body), refs) {
		t.Fatal("historical binding lost")
	}
	for _, id := range []string{"foreign-run", "missing-run", ""} {
		if len(resolve("memory.read", id, body)) != 0 {
			t.Fatal("invalid binding accepted", id)
		}
	}
	if len(resolve("artifact.get", "old-run", body)) != 0 || len(resolve("memory.read", "old-run", strings.ReplaceAll(body, "old-version", "wrong"))) != 0 {
		t.Fatal("wrong receipt accepted")
	}
}
