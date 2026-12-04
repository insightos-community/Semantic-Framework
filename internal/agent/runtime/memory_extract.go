// Copyright 2026 InsightOS
// SPDX-License-Identifier: Apache-2.0
package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"insightos.cn/semantic-framework/internal/memory"
	"insightos.cn/semantic-framework/internal/store"
)

// Preserve the original snapshot shape for legacy evidence readers. Actual
// ordered model requests are captured by the existing native trace callbacks.
type memoryExtractionInput struct {
	Snapshot       memory.Snapshot `json:"snapshot"`
	Requests       []memoryRequest `json:"requests,omitempty"`
	ActualRequests string          `json:"actual_requests,omitempty"`
}

func (s *Service) extractMemory(ctx context.Context, snapshot memory.Snapshot, record memory.Record) (result memory.Record, runError error) {
	directory := filepath.Join(s.memory.files.OutputRoot, record.WorkflowID, ".pending-"+record.ID)
	if err := os.MkdirAll(filepath.Dir(directory), 0700); err != nil {
		return record, err
	}
	if err := os.Mkdir(directory, 0700); err != nil {
		return record, err
	}
	if err := memory.SaveRecord(directory, "extraction.md", record); err != nil {
		return record, err
	}
	defer func() {
		if runError != nil {
			if _, err := os.Stat(directory); errors.Is(err, os.ErrNotExist) {
				directory = filepath.Join(filepath.Dir(directory), record.ID)
			}
			runError = errors.Join(runError, finishMemoryFailure(directory, "extraction.md", record, runError))
		}
	}()
	input, err := json.MarshalIndent(memoryExtractionInput{Snapshot: snapshot, ActualRequests: "extraction.md trace_ids -> native full model request/response artifacts"}, "", "  ")
	if err != nil {
		return record, err
	}
	if err := memory.WriteAtomic(filepath.Join(directory, "extraction_input.md"), []byte(store.RedactSpanIO(string(input)))); err != nil {
		return record, err
	}
	records, err := scanMemoryRecords(s.memory.files.OutputRoot, record.WorkflowID, "extraction.md", record.ProjectID)
	if err != nil {
		return record, err
	}
	task := &memoryTask{directory: directory, phase: "memory_extract", workflowID: record.WorkflowID, sources: map[string]memorySource{}, allowed: s.memoryAllowedSources([]memory.Record{record}, memory.Version{}), readLimit: s.memory.files.ReadLimit, summaryLimit: s.memory.files.SummaryLimit}
	task.addSnapshot("extraction_input.md", snapshot, true)
	if err := s.seedMemoryExtraction(task, snapshot, records); err != nil {
		return record, err
	}
	sortMemoryMaterials(task.required)
	if err := s.runMemoryTask(ctx, task, &record, records); err != nil {
		return record, err
	}
	raw, err := memory.RenderEntries(task.cp.Entries, task.allowed)
	if err != nil {
		return record, err
	}
	if strings.TrimSpace(task.cp.Summary) == "" {
		return record, errors.New("extraction has no summary")
	}
	for name, body := range map[string]string{"rollout_summary.md": task.cp.Summary, "raw_memory.md": raw} {
		if err := memory.WriteAtomic(filepath.Join(directory, name), []byte(store.RedactSpanIO(body))); err != nil {
			return record, err
		}
	}
	record.Result = "success"
	if err := memory.SaveRecord(directory, "extraction.md", record); err != nil {
		return record, err
	}
	final := filepath.Join(filepath.Dir(directory), record.ID)
	if err := os.Rename(directory, final); err != nil {
		return record, err
	}
	if err := memory.SyncDirectory(filepath.Dir(final)); err != nil {
		return record, err
	}
	return record, nil
}

func (s *Service) seedMemoryExtraction(t *memoryTask, snapshot memory.Snapshot, records []memory.Record) error {
	latest := memory.Latest(records)
	if len(latest) == 0 {
		return nil
	}
	old := latest[0]
	if old.PromptVersion != memory.PromptVersion {
		return nil
	}
	refs := map[string]memory.InputRef{}
	for _, ref := range old.InputRefs {
		refs[ref.Kind+":"+ref.ID] = ref
	}
	changed := map[string]bool{}
	var changes []memory.InputRef
	present := map[string]bool{}
	for _, ref := range snapshot.InputRefs {
		key := ref.Kind + ":" + ref.ID
		present[key] = true
		if previous, ok := refs[key]; !ok || !reflect.DeepEqual(previous, ref) {
			changed["["+key+"]"] = true
			changes = append(changes, ref)
		}
	}
	var removed []memory.InputRef
	for key, ref := range refs {
		if !present[key] {
			removed = append(removed, ref)
		}
	}
	if len(removed) > 0 {
		return nil
	} // Removed context can invalidate uncited summary claims too.
	if len(changes) == 0 {
		return nil
	} // Explicit re-extraction remains a full reflection.
	root := filepath.Join(s.memory.files.OutputRoot, old.WorkflowID, old.ID)
	raw, err := memory.Read(root, "raw_memory.md")
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			s.logger.WithError(err).Warn("旧抽取草稿不可用，使用完整快照反思", "extraction_id", old.ID)
			return nil
		}
		return err
	}
	entries, err := memory.DraftEntries(raw)
	if err != nil {
		s.logger.WithError(err).Warn("旧抽取候选格式无效，使用完整快照反思", "extraction_id", old.ID)
		return nil
	}
	if _, err := memory.RenderEntries(entries, t.allowed); err != nil {
		s.logger.WithError(err).Warn("旧抽取引用失效，使用完整快照反思", "extraction_id", old.ID)
		return nil
	} // Removed sources require a fresh reflection.
	summary, err := memory.Read(root, "rollout_summary.md")
	if errors.Is(err, os.ErrNotExist) || err == nil && strings.TrimSpace(summary) == "" {
		s.logger.Warn("旧抽取摘要不可用，使用完整快照反思", "extraction_id", old.ID)
		return nil
	}
	if err != nil {
		return err
	}
	t.cp.Entries, t.cp.Summary = entries, summary
	t.cp.Note = "已有草稿来自上次成功抽取。检查 changes.md；新反馈可能修订旧结论，影响不明确时复核整个 Workflow 的候选。"
	encoded, _ := memoryJSON(changes)
	t.sources["changes.md"] = memorySource{body: encoded}
	t.catalog = append(t.catalog, map[string]any{"path": "changes.md", "changed_records": len(changes)})
	required := t.required[:0]
	for _, item := range t.required {
		if changed[item.Reference] || strings.HasPrefix(item.Reference, "[workflow:") || strings.HasPrefix(item.Reference, "[task:") {
			required = append(required, item)
		}
	}
	t.required = append([]memoryMaterial{{Path: "changes.md", Body: encoded}}, required...)
	return nil
}
