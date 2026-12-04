// Copyright 2026 InsightOS
// SPDX-License-Identifier: Apache-2.0
package runtime

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/eino/schema"
	"insightos.cn/semantic-framework/internal/agent/kernel"
	"insightos.cn/semantic-framework/internal/memory"
	"insightos.cn/semantic-framework/internal/store"
	"insightos.cn/semantic-framework/pkg/llm"
)

func TestMemoryAncestorBodiesDoNotBlockRecovery(t *testing.T) {
	fx, svc, project, session, _ := newMemorySoftwareFixture(t)
	calls := 0
	svc.buildModel = func(ctx context.Context, _ llm.Provider, _ string) (kernel.Model, error) {
		calls++
		model := kernel.NewMockChatModel()
		change := map[string]any{"upserts": []any{}, "complete_batch": true, "done": true}
		if ctx.Value(memoryTaskKey{}).(*memoryTask).phase == "memory_extract" {
			change["summary"] = "No reusable finding."
		}
		model.SetScript(memorySubmission(change))
		return model, nil
	}
	ctx := context.Background()
	if err := svc.memoryBatch(ctx, project.ID, nil, false); err != nil {
		t.Fatal(err)
	}
	ancestor, err := svc.memory.files.Current(project.ID)
	if err != nil {
		t.Fatal(err)
	}
	child := ancestor.Record
	child.ID, child.BaseVersion = memory.NewID(), ancestor.ID
	child.StartedAt = time.Now().UTC()
	dir, err := svc.memory.files.Candidate(project.ID, child)
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"MEMORY.md": ancestor.Body, "memory_summary.md": ancestor.Summary} {
		if err := memory.WriteAtomic(filepath.Join(dir, name), []byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := svc.memory.files.Publish(dir, child); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"MEMORY.md", "memory_summary.md"} {
		if err := os.Remove(filepath.Join(svc.memory.files.Root, project.ID, "runs", ancestor.ID, name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := svc.memoryBatch(ctx, project.ID, nil, false); err != nil || calls != 2 {
		t.Fatal("old bodies blocked unchanged input", err, calls)
	}
	// A complete orphan still cannot become current after a crash before activation.
	orphan := child
	orphan.ID, orphan.BaseVersion = memory.NewID(), child.ID
	orphanDir := filepath.Join(svc.memory.files.Root, project.ID, "runs", orphan.ID)
	if err := os.MkdirAll(orphanDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := memory.SaveRecord(orphanDir, "consolidation.md", orphan); err != nil {
		t.Fatal(err)
	}
	if err := svc.memoryBatch(ctx, project.ID, nil, false); err != nil {
		t.Fatal(err)
	}
	current, err := svc.memory.files.Current(project.ID)
	if err != nil || current.ID != child.ID {
		t.Fatal("orphan activated", current.ID, err)
	}
	recovered, err := memory.LoadRecord(svc.memory.files.Root, filepath.Join(project.ID, "runs", orphan.ID, "consolidation.md"))
	if err != nil || recovered.Result != "error" {
		t.Fatal("orphan was not recorded as interrupted", recovered, err)
	}
	next := approveRuntimeWorkflow(t, fx.st, project, session, store.WorkflowDraft{Goal: "New observation", Tasks: []store.TaskDraft{{ID: "ancestor-new-task", RequiredRole: "developer", Goal: "Inspect"}}}, time.Now())
	stopping, err := fx.st.TransitionWorkflow(next.Workflow.ID, next.Workflow.Revision, store.WorkflowStatusStopping, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fx.st.TransitionWorkflow(stopping.ID, stopping.Revision, store.WorkflowStatusStopped, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := svc.memoryBatch(ctx, project.ID, nil, false); err != nil || calls != 4 {
		t.Fatal("old bodies blocked new learning", err, calls)
	}
	current, err = svc.memory.files.Current(project.ID)
	if err != nil || current.Record.BaseVersion != child.ID {
		t.Fatal("new version lost its base", current, err)
	}
}

// Exercise the public pipeline entry too: fixing only consolidateMemory would
// still let missing originals invalidate an already-covered extraction upstream.
func TestMemoryHistoricalOriginalsAreOptionalUntilRead(t *testing.T) {
	for _, damage := range []string{"none", "missing", "malformed", "foreign"} {
		t.Run(damage, func(t *testing.T) {
			fx, svc, project, session, view := newMemorySoftwareFixture(t)
			ctx := context.Background()
			wave := 0
			var tasks []*memoryTask
			var models []*kernel.MockChatModel
			svc.buildModel = func(ctx context.Context, _ llm.Provider, _ string) (kernel.Model, error) {
				task := ctx.Value(memoryTaskKey{}).(*memoryTask)
				tasks = append(tasks, task)
				model := kernel.NewMockChatModel()
				models = append(models, model)
				change := map[string]any{"upserts": []any{}, "complete_batch": true, "done": true}
				if task.phase == "memory_extract" {
					change["summary"] = "Original summary: controlled local observation; production unverified."
				} else if wave == 1 {
					change["upserts"] = []memory.DraftEntry{{ID: "mem-scoped", Topic: "Scoped observation", Conditions: "Controlled local observation only", Experience: "Production remains unverified.", Evidence: []string{"[workflow:" + view.Workflow.ID + "] observation, not independent validation"}}}
					change["done"] = false
				}
				model.SetScript(memorySubmission(change), memorySubmission(map[string]any{"upserts": []any{}, "complete_batch": true, "done": true}))
				return model, nil
			}
			if err := svc.memoryBatch(ctx, project.ID, nil, false); err != nil {
				t.Fatal(err)
			}
			base, err := svc.memory.files.Current(project.ID)
			if err != nil {
				t.Fatal(err)
			}
			extraction := base.Record.InputVersions[view.Workflow.ID]
			actual := filepath.Join(svc.memory.files.OutputRoot, view.Workflow.ID, extraction)
			original := filepath.Join(actual, "extraction_input.md")
			switch damage {
			case "missing":
				if err := os.Remove(original); err != nil {
					t.Fatal(err)
				}
			case "malformed":
				if err := os.WriteFile(original, []byte("{broken"), 0600); err != nil {
					t.Fatal(err)
				}
			case "foreign":
				body, _ := json.Marshal(memoryExtractionInput{Snapshot: memory.Snapshot{ProjectID: "foreign", WorkflowID: view.Workflow.ID}})
				if err := os.WriteFile(original, body, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := svc.memoryBatch(ctx, project.ID, nil, false); err != nil || len(models) != 2 {
				t.Fatal("covered history triggered re-learning", err, len(models))
			}
			next := approveRuntimeWorkflow(t, fx.st, project, session, store.WorkflowDraft{Goal: "Unrelated new observation", Tasks: []store.TaskDraft{{ID: "new-task", RequiredRole: "developer", Goal: "New observation"}}}, time.Now())
			stopping, err := fx.st.TransitionWorkflow(next.Workflow.ID, next.Workflow.Revision, store.WorkflowStatusStopping, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := fx.st.TransitionWorkflow(stopping.ID, stopping.Revision, store.WorkflowStatusStopped, time.Now()); err != nil {
				t.Fatal(err)
			}
			wave = 1
			if err := svc.memoryBatch(ctx, project.ID, nil, false); err != nil {
				t.Fatal("unneeded original blocked new learning", err)
			}
			current, err := svc.memory.files.Current(project.ID)
			if err != nil || len(models) != 4 || current.Record.InputVersions[view.Workflow.ID] != extraction {
				t.Fatal("lost the accepted historical input", err, len(models))
			}
			task := tasks[3]
			state := memoryModelState(t, models[3].CallInputs()[1])
			review, _ := json.Marshal(state["saved_review"])
			if !strings.Contains(string(review), "Original summary:") {
				t.Fatal("source summary review depended on decoding raw evidence", string(review))
			}
			path := filepath.Join("extractions", view.Workflow.ID, extraction, "extraction_input.md")
			if task.sources[path].load == nil || task.sources[path+"/index"].load == nil {
				t.Fatal("original or full index loaded without a read")
			}
			route := memoryReadArgs{Action: "read", Path: path, Reference: "[workflow:" + view.Workflow.ID + "]"}
			body, readErr := task.read(route)
			if damage != "none" {
				if readErr == nil || body != "" || !strings.Contains(readErr.Error(), "unavailable") {
					t.Fatal("missing/corrupt/foreign original became evidence", body, readErr)
				}
				if _, err := task.read(memoryReadArgs{Action: "read", Path: path + "/index"}); err == nil {
					t.Fatal("index bypassed source validation")
				}
			} else {
				if readErr != nil || !strings.Contains(body, view.Workflow.ID) {
					t.Fatal(body, readErr)
				}
				// The immutable snapshot is decoded once per task; reading its index and
				// subsequent pages must retain that same loaded content.
				if err := os.Remove(original); err != nil {
					t.Fatal(err)
				}
				index, err := task.read(memoryReadArgs{Action: "read", Path: path + "/index", Limit: 12000})
				if err != nil || !strings.Contains(index, view.Workflow.ID) {
					t.Fatal(index, err)
				}
				if again, err := task.read(route); err != nil || again != body {
					t.Fatal("snapshot reloaded between pages", err)
				}
			}
			// Required changed candidates still fail closed, before any provider call.
			record, err := memory.LoadRecord(svc.memory.files.OutputRoot, filepath.Join(view.Workflow.ID, extraction, "extraction.md"))
			if err != nil {
				t.Fatal(err)
			}
			record.ID = memory.NewID()
			broken := filepath.Join(svc.memory.files.OutputRoot, record.WorkflowID, record.ID)
			if err := os.MkdirAll(broken, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(broken, "rollout_summary.md"), []byte("New required summary"), 0600); err != nil {
				t.Fatal(err)
			}
			inputs := []memory.Record{record}
			for workflowID, extractionID := range current.Record.InputVersions {
				if workflowID == record.WorkflowID {
					continue
				}
				other, err := memory.LoadRecord(svc.memory.files.OutputRoot, filepath.Join(workflowID, extractionID, "extraction.md"))
				if err != nil {
					t.Fatal(err)
				}
				inputs = append(inputs, other)
			}
			if err := svc.consolidateMemory(ctx, project, inputs, false); err == nil || len(models) != 4 {
				t.Fatal("missing required candidate was published or dispatched", err, len(models))
			}
			after, err := svc.memory.files.Current(project.ID)
			if err != nil || after.ID != current.ID {
				t.Fatal("failure replaced the active version", err)
			}
		})
	}
}

// Measure materialization, not a timing threshold. Untouched raw histories have
// no decoded payload, even when model input and automatic review are assembled.
func TestMemoryLazySourceScale(t *testing.T) {
	for _, count := range []int{10, 100, 1000} {
		task := &memoryTask{sources: map[string]memorySource{}, inputLimit: 24000, readLimit: 12000, cp: memoryCheckpoint{TokenLimit: 1000000, CallLimit: 40}}
		root := t.TempDir()
		body, _ := json.Marshal(memoryExtractionInput{Snapshot: memory.Snapshot{ProjectID: "p", WorkflowID: "w", Evidence: []memory.Evidence{{Kind: "run", ID: "r", Body: json.RawMessage(`{"name":"known-run","version":"v2","text":"bounded evidence"}`)}}}})
		if err := os.WriteFile(filepath.Join(root, "extraction_input.md"), body, 0600); err != nil {
			t.Fatal(err)
		}
		var paths []string
		for i := 0; i < count; i++ {
			prefix := memory.NewID()
			task.addExtractionSource(root, prefix, memory.Record{ProjectID: "p", WorkflowID: "w", InputRefs: []memory.InputRef{{Kind: "run", ID: "r"}}})
			paths = append(paths, filepath.Join(prefix, "extraction_input.md"))
		}
		started := time.Now()
		if _, err := task.modelInput(context.Background(), []*schema.Message{schema.SystemMessage("Fixed scope")}, nil, 24000); err != nil {
			t.Fatal(err)
		}
		loaded := 0
		for _, path := range paths {
			if task.sources[path].load == nil {
				loaded++
			}
		}
		if loaded != 0 {
			t.Fatal("input eagerly loaded originals", loaded)
		}
		value, err := task.read(memoryReadArgs{Action: "read", Path: paths[0] + "/index"})
		if err != nil || !strings.Contains(value, "known-run") || !strings.Contains(value, "v2") {
			t.Fatal("lazy index lost identity", value, err)
		}
		if _, err := task.read(memoryReadArgs{Action: "read", Path: paths[0], Reference: "[run:r]"}); err != nil {
			t.Fatal(err)
		}
		for _, path := range paths {
			if task.sources[path].load == nil {
				loaded++
			}
		}
		if loaded != 1 {
			t.Fatal("one read loaded unrelated histories", loaded)
		}
		t.Logf("histories=%d raw_sources_loaded=%d input_and_one_read=%s", count, loaded, time.Since(started))
	}
}

func TestMemoryDamagedActiveInputsPreservePublication(t *testing.T) {
	for _, name := range []string{"MEMORY.md", "memory_summary.md", "consolidation.md", "rollout_summary.md", "extraction.md"} {
		t.Run(name, func(t *testing.T) {
			fx, svc, project, session, view := newMemorySoftwareFixture(t)
			calls := 0
			svc.buildModel = func(_ context.Context, _ llm.Provider, _ string) (kernel.Model, error) {
				calls++
				m := kernel.NewMockChatModel()
				m.SetScript(memorySubmission(map[string]any{"upserts": []any{}, "summary": "Fixed completed summary", "complete_batch": true, "done": true}))
				return m, nil
			}
			sibling := approveRuntimeWorkflow(t, fx.st, project, session, store.WorkflowDraft{Goal: "Unrelated accepted input", Tasks: []store.TaskDraft{{ID: "sibling-task", RequiredRole: "developer", Goal: "Independent result"}}}, time.Now())
			stopping, err := fx.st.TransitionWorkflow(sibling.Workflow.ID, sibling.Workflow.Revision, store.WorkflowStatusStopping, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := fx.st.TransitionWorkflow(stopping.ID, stopping.Revision, store.WorkflowStatusStopped, time.Now()); err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			if err := svc.memoryBatch(ctx, project.ID, nil, false); err != nil {
				t.Fatal(err)
			}
			// Retain an older successful extraction too: a missing accepted record
			// must not silently fall back to that older version and republish it.
			if err := svc.memoryBatch(ctx, project.ID, map[string]bool{view.Workflow.ID: true}, true); err != nil {
				t.Fatal(err)
			}
			initialCalls := calls
			base, err := svc.memory.files.Current(project.ID)
			if err != nil {
				t.Fatal(err)
			}
			pointer := filepath.Join(svc.memory.files.Root, project.ID, "current.md")
			before, err := os.ReadFile(pointer)
			if err != nil {
				t.Fatal(err)
			}
			extraction := filepath.Join(view.Workflow.ID, base.Record.InputVersions[view.Workflow.ID])
			record, err := memory.LoadRecord(svc.memory.files.OutputRoot, filepath.Join(extraction, "extraction.md"))
			if err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(svc.memory.files.Root, project.ID, "runs", base.ID, name)
			if name == "rollout_summary.md" || name == "extraction.md" {
				target = filepath.Join(svc.memory.files.OutputRoot, extraction, name)
			}
			if err := os.Remove(target); err != nil {
				t.Fatal(err)
			}
			if err := svc.memoryBatch(ctx, project.ID, nil, false); err == nil {
				t.Fatal("damaged accepted input was treated as absent history")
			}
			if calls != initialCalls {
				t.Fatal("damage triggered automatic re-learning", calls)
			}
			if name == "MEMORY.md" || name == "memory_summary.md" || name == "consolidation.md" {
				if _, err := svc.memory.files.Current(project.ID); err == nil || os.IsNotExist(err) {
					t.Fatal("active corruption looks like no pointer", err)
				}
				if err := svc.consolidateMemory(ctx, project, []memory.Record{record}, false); err == nil {
					t.Fatal("direct consolidation reset a damaged base")
				}
			}
			after, err := os.ReadFile(pointer)
			if err != nil || string(after) != string(before) {
				t.Fatal("failure changed the active pointer", err)
			}
			if name != "consolidation.md" {
				published, err := memory.LoadRecord(svc.memory.files.Root, filepath.Join(project.ID, "runs", base.ID, "consolidation.md"))
				if err != nil || published.Result != "success" {
					t.Fatal("failure rewrote an active publication", err, published.Result)
				}
			}
		})
	}
}
