// Copyright 2026 InsightOS
// SPDX-License-Identifier: Apache-2.0
package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"time"
	"unicode/utf8"

	"insightos.cn/semantic-framework/internal/memory"
	"insightos.cn/semantic-framework/internal/store"
)

func (s *Service) consolidateMemory(ctx context.Context, project store.Project, inputs []memory.Record, manualRetry bool) (runError error) {
	files := s.memory.files
	base, err := files.Current(project.ID)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if errors.Is(err, fs.ErrNotExist) {
		base = memory.Version{}
	}
	versions := map[string]string{}
	for _, record := range inputs {
		versions[record.WorkflowID] = record.ID
	}
	for workflowID := range base.Record.InputVersions {
		if versions[workflowID] == "" {
			return fmt.Errorf("active memory input for Workflow %s is unavailable; retaining current version", workflowID)
		}
	}
	if len(inputs) == 0 {
		return nil
	}

	records, err := recoverMemoryAttempts(files.Root, filepath.Join(project.ID, "runs"), "consolidation.md", project.ID)
	if err != nil {
		return err
	}
	// Success without an active pointer can be an interrupted publication. Older
	// active versions remain reachable through the immutable base-version chain.
	// Recovery needs publication ancestry, not the old memory bodies. Reuse
	// records already read above so optional historical text cannot block learning.
	byID := make(map[string]memory.Record, len(records))
	for _, record := range records {
		byID[record.ID] = record
	}
	active := map[string]bool{}
	for record := base.Record; record.ID != ""; {
		if active[record.ID] {
			return errors.New("memory version base chain contains a cycle")
		}
		active[record.ID] = true
		if record.BaseVersion == "" {
			break
		}
		parent, exists := byID[record.BaseVersion]
		if !exists || parent.Result != "success" {
			return fmt.Errorf("memory ancestor publication record %s is unavailable", record.BaseVersion)
		}
		record = parent
	}
	for index := range records {
		record := records[index]
		if record.Result != "success" || active[record.ID] {
			continue
		}
		directory := filepath.Join(files.Root, project.ID, "runs", record.ID)
		if err := finishMemoryFailure(directory, "consolidation.md", record, errors.New("memory publication interrupted before current pointer activation")); err != nil {
			return err
		}
		recovered, err := memory.LoadRecord(files.Root, filepath.Join(project.ID, "runs", record.ID, "consolidation.md"))
		if err != nil {
			return err
		}
		records[index] = recovered
	}
	if base.ID != "" && reflect.DeepEqual(base.Record.InputVersions, versions) {
		return nil
	}
	newest := inputs[0]
	for _, record := range inputs {
		if record.SourceCutoffAt.After(newest.SourceCutoffAt) {
			newest = record
		}
	}
	attempt := memory.Record{ProjectID: project.ID, SessionID: newest.SessionID, InputVersions: versions, BaseVersion: base.ID, PromptVersion: memory.ConsolidationPromptVersion, SourceCutoffAt: time.Now().UTC()}
	record, eligible := memoryAttempt(records, attempt, manualRetry, time.Now().UTC())
	if !eligible {
		return nil
	}
	directory, err := files.Candidate(project.ID, record)
	if err != nil {
		return err
	}
	defer func() {
		if runError == nil {
			return
		}
		current, currentErr := files.Current(project.ID)
		if currentErr == nil && current.ID == record.ID {
			s.logger.WithError(runError).Warn("记忆已生效，发布后的持久化检查报告缺口", "project_id", project.ID)
			runError = nil
			return
		}
		if _, err := os.Stat(directory); errors.Is(err, fs.ErrNotExist) {
			directory = filepath.Join(files.Root, project.ID, "runs", record.ID)
		}
		runError = errors.Join(runError, finishMemoryFailure(directory, "consolidation.md", record, runError))
	}()
	entries, err := memory.DraftEntries(base.Body)
	if err != nil {
		return err
	}
	task := &memoryTask{directory: directory, phase: "memory_consolidate", sources: map[string]memorySource{}, allowed: s.memoryAllowedSources(inputs, base), readLimit: files.ReadLimit,
		summaryLimit: files.SummaryLimit - utf8.RuneCountInString(files.Navigation(memory.Version{ID: record.ID})), cp: memoryCheckpoint{Entries: entries, Navigation: base.Summary, NavigationIDs: memory.NavigationEntryIDs(base.Summary)}}
	if task.summaryLimit <= 0 {
		return errors.New("navigation wrapping exceeds configured budget")
	}
	var summaries []memory.Evidence
	for _, input := range inputs {
		prefix := filepath.Join("extractions", input.WorkflowID, input.ID)
		actual := filepath.Join(files.OutputRoot, input.WorkflowID, input.ID)
		summary, err := memory.Read(actual, "rollout_summary.md")
		if err != nil {
			return err
		}
		task.addExtractionSource(actual, prefix, input)
		task.sources[filepath.Join(prefix, "raw_memory.md")] = memorySource{load: func() (memorySource, error) {
			raw, err := memory.Read(actual, "raw_memory.md")
			return memorySource{body: raw}, err
		}}
		task.sources[filepath.Join(prefix, "rollout_summary.md")] = memorySource{body: summary}
		// A transient search view of existing summaries, not another memory store.
		body, err := json.Marshal(map[string]any{"workflow_id": input.WorkflowID, "extraction_id": input.ID,
			"summary": summary, "summary_path": filepath.Join(prefix, "rollout_summary.md"),
			"candidates_path": filepath.Join(prefix, "raw_memory.md"), "evidence_path": filepath.Join(prefix, "extraction_input.md")})
		if err != nil {
			return err
		}
		summaries = append(summaries, memory.Evidence{Kind: "summary", ID: input.WorkflowID, Body: body})
		if base.Record.InputVersions[input.WorkflowID] != input.ID {
			raw, err := memory.Read(actual, "raw_memory.md")
			if err != nil {
				return err
			}
			task.sources[filepath.Join(prefix, "raw_memory.md")] = memorySource{body: raw}
			candidates, err := memory.ParseEntries(raw)
			if err != nil {
				return err
			}
			// Candidates can omit support or counterexamples already in the summary.
			task.required = append(task.required, memoryMaterial{Path: filepath.Join(prefix, "rollout_summary.md"), Body: summary})
			for _, candidate := range candidates {
				// Each page and its read continuation address the same entry body.
				path := filepath.Join(prefix, "entries", candidate.ID)
				task.sources[path] = memorySource{body: candidate.Body}
				task.required = append(task.required, memoryMaterial{Path: path, Reference: candidate.ID, Body: candidate.Body})
			}
		}
	}
	task.sources["history/summaries"] = memorySource{evidence: summaries}
	// Model selection still uses the most recent Workflow's Developer/session.
	task.workflowID = newest.WorkflowID
	if err := s.runMemoryTask(ctx, task, &record, records); err != nil {
		return err
	}
	body, err := memory.RenderEntries(task.cp.Entries, task.allowed)
	if err != nil {
		return err
	}
	if body == "" {
		body = "暂无可复用经验。"
	}
	if err := memory.Validate(body, task.cp.Navigation, task.allowed, task.summaryLimit); err != nil {
		return err
	}
	for name, content := range map[string]string{"MEMORY.md": body, "memory_summary.md": task.cp.Navigation} {
		if err := memory.WriteAtomic(filepath.Join(directory, name), []byte(store.RedactSpanIO(content))); err != nil {
			return err
		}
	}
	return files.Publish(directory, record)
}

// Register immutable published locators. Summaries and input_refs suffice for
// discovery and saved-draft review; decoding raw evidence waits for a read.
func (t *memoryTask) addExtractionSource(root, prefix string, record memory.Record) {
	path := filepath.Join(prefix, "extraction_input.md")
	var snapshot *memory.Snapshot
	load := func() (*memory.Snapshot, error) {
		if snapshot != nil {
			return snapshot, nil
		}
		body, err := memory.Read(root, "extraction_input.md")
		if err != nil {
			return nil, err
		}
		var input memoryExtractionInput
		if err := json.Unmarshal([]byte(body), &input); err != nil {
			return nil, err
		}
		if input.Snapshot.ProjectID != record.ProjectID || input.Snapshot.WorkflowID != record.WorkflowID {
			return nil, errors.New("extraction snapshot ownership mismatch")
		}
		snapshot = &input.Snapshot
		return snapshot, nil
	}
	t.sources[path] = memorySource{evidence: []memory.Evidence{}, refs: record.InputRefs, load: func() (memorySource, error) {
		snapshot, err := load()
		if err != nil {
			return memorySource{}, err
		}
		return memorySource{evidence: append([]memory.Evidence{}, snapshot.Evidence...), refs: record.InputRefs}, nil
	}}
	t.sources[path+"/index"] = memorySource{load: func() (memorySource, error) {
		snapshot, err := load()
		if err != nil {
			return memorySource{}, err
		}
		index, _ := memorySnapshotIndex(path, *snapshot)
		return memorySource{body: index}, nil
	}}
	counts := map[string]int{}
	for _, ref := range record.InputRefs {
		counts[ref.Kind]++
	}
	t.catalog = append(t.catalog, map[string]any{"path": path, "index": path + "/index", "workflow_id": record.WorkflowID,
		"records_by_kind": counts, "gaps": record.Gaps, "summary": filepath.Join(prefix, "rollout_summary.md"),
		"candidates": filepath.Join(prefix, "raw_memory.md")})
}
