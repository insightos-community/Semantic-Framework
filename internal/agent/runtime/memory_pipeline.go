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
	"sort"
	"strings"
	"time"

	"insightos.cn/semantic-framework/internal/agent/kernel"
	"insightos.cn/semantic-framework/internal/memory"
	"insightos.cn/semantic-framework/internal/store"
)

func (s *Service) TryStartMemoryPipeline(projectID string) {
	_ = s.queueMemory(projectID, nil, false)
}

// RequestMemoryPipeline is the same serialized entry for explicit backfill/retry.
func (s *Service) RequestMemoryPipeline(userID, projectID string, workflowIDs []string, retry bool) error {
	if err := s.st.ProjectOwnedByUser(userID, projectID); err != nil {
		return err
	}
	project, err := s.st.GetProject(projectID)
	if err != nil {
		return err
	}
	if project.ArchivedAt != nil {
		return store.ErrProjectArchived
	}
	for _, id := range workflowIDs {
		workflow, err := s.st.GetWorkflow(id)
		if err != nil || workflow.ProjectID != projectID {
			return store.ErrNotFound
		}
		if workflow.Status != store.WorkflowStatusCompleted && workflow.Status != store.WorkflowStatusFailed && workflow.Status != store.WorkflowStatusStopped {
			return store.ErrInvalidState
		}
	}
	return s.queueMemory(projectID, workflowIDs, retry)
}

func (s *Service) queueMemory(projectID string, workflowIDs []string, retry bool) error {
	if s.memory == nil {
		return errors.New("automatic memory is disabled")
	}
	if !memory.ValidID(projectID) {
		return errors.New("invalid memory project ID")
	}
	s.memory.mu.Lock()
	defer s.memory.mu.Unlock()
	job, exists := s.memory.jobs[projectID]
	if !exists {
		job = &memoryJob{backfill: map[string]bool{}}
		s.memory.jobs[projectID] = job
	}
	for _, id := range workflowIDs {
		job.backfill[id] = true
	}
	job.retry = job.retry || retry
	job.again = true
	if exists {
		return nil
	}
	s.mu.Lock()
	if s.deliveryStopping {
		s.mu.Unlock()
		delete(s.memory.jobs, projectID)
		return context.Canceled
	}
	s.deliveryWG.Add(1)
	s.mu.Unlock()
	go s.memoryWorker(projectID)
	return nil
}

func (s *Service) memoryWorker(projectID string) {
	defer s.deliveryWG.Done()
	for {
		s.memory.mu.Lock()
		job := s.memory.jobs[projectID]
		backfill, retry := job.backfill, job.retry
		job.backfill = map[string]bool{}
		job.retry = false
		job.again = false
		s.memory.mu.Unlock()
		if err := s.memoryBatch(s.deliveryContext, projectID, backfill, retry); err != nil && !errors.Is(err, context.Canceled) {
			s.logger.WithError(err).Warn("项目记忆后台处理失败", "project_id", projectID)
		}
		s.memory.mu.Lock()
		if !job.again || s.deliveryContext.Err() != nil {
			delete(s.memory.jobs, projectID)
			s.memory.mu.Unlock()
			return
		}
		s.memory.mu.Unlock()
	}
}

func (s *Service) RecoverMemory() error {
	if s.memory == nil {
		return nil
	}
	ids, err := s.st.MemoryProjectIDs()
	if err != nil {
		return err
	}
	for _, id := range ids {
		s.TryStartMemoryPipeline(id)
	}
	return nil
}

func scanMemoryRecords(root, directory, file, projectID string) ([]memory.Record, error) {
	entries, err := os.ReadDir(filepath.Join(root, directory))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var records []memory.Record
	var failures []error
	for _, entry := range entries {
		name := entry.Name()
		id := strings.TrimPrefix(name, ".pending-")
		if !entry.IsDir() || !memory.ValidID(id) {
			continue
		}
		record, err := memory.LoadRecord(root, filepath.Join(directory, name, file))
		if err != nil {
			failures = append(failures, fmt.Errorf("memory run %s: %w", name, err))
			continue
		}
		if record.ID != id || record.ProjectID != projectID {
			continue
		}
		records = append(records, record)
	}
	sort.Slice(records, func(i, j int) bool {
		if records[i].StartedAt.Equal(records[j].StartedAt) {
			return records[i].ID < records[j].ID
		}
		return records[i].StartedAt.Before(records[j].StartedAt)
	})
	return records, errors.Join(failures...)
}

func sameMemoryInput(a, b memory.Record) bool {
	return a.PromptVersion == b.PromptVersion && reflect.DeepEqual(a.InputRefs, b.InputRefs) && reflect.DeepEqual(a.InputVersions, b.InputVersions) && a.BaseVersion == b.BaseVersion
}

func memoryAttempt(records []memory.Record, next memory.Record, manual bool, now time.Time) (memory.Record, bool) {
	next.ID = memory.NewID()
	next.StartedAt = now
	next.Result = "running"
	next.RetryGroup = memory.NewID()
	for index := len(records) - 1; index >= 0; index-- {
		previous := records[index]
		if !sameMemoryInput(previous, next) {
			continue
		}
		if previous.Result == "success" {
			return next, false
		}
		if manual {
			return next, true
		}
		if previous.Paused || previous.RetryCount >= 3 || previous.Result == "running" || now.Before(previous.RetryAt) {
			return next, false
		}
		next.RetryCount = previous.RetryCount + 1
		next.RetryGroup = previous.RetryGroup
		break
	}
	return next, true
}

func finishMemoryFailure(directory, file string, record memory.Record, err error) error {
	record.Result = "error"
	record.Error = store.RedactSpanIO(err.Error())
	var configError *memoryConfigurationError
	record.Paused = errors.As(err, &configError) || errors.Is(err, errMemoryBudget) || errors.Is(err, errMemoryProtocol)
	delays := []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute}
	if record.RetryCount < len(delays) {
		record.RetryAt = time.Now().UTC().Add(delays[record.RetryCount])
	}
	if retryAt, paused := kernel.ModelRetryInfo(err); !retryAt.IsZero() || paused {
		record.Paused = record.Paused || paused
		if retryAt.After(record.RetryAt) {
			record.RetryAt = retryAt
		}
	}
	return memory.SaveRecord(directory, file, record)
}

func recoverMemoryAttempts(root, directory, file, projectID string) ([]memory.Record, error) {
	records, err := scanMemoryRecords(root, directory, file, projectID)
	if err != nil {
		return records, err
	}
	for index := range records {
		record := records[index]
		if record.Result != "running" && record.Result != "success" {
			continue
		}
		path := filepath.Join(root, directory, ".pending-"+record.ID)
		_, statErr := os.Stat(path)
		if record.Result == "success" && errors.Is(statErr, fs.ErrNotExist) {
			continue
		}
		if statErr != nil {
			return records, statErr
		}
		failure := errors.New("memory task interrupted before publication")
		if err := finishMemoryFailure(path, file, record, failure); err != nil {
			return records, err
		}
		recovered, err := memory.LoadRecord(root, filepath.Join(directory, ".pending-"+record.ID, file))
		if err != nil {
			return records, err
		}
		records[index] = recovered
	}
	return records, nil
}

func (s *Service) memoryBatch(ctx context.Context, projectID string, backfill map[string]bool, retry bool) error {
	project, err := s.st.GetProject(projectID)
	if err != nil {
		return err
	}
	if project.ArchivedAt != nil {
		return nil
	}
	base, err := s.memory.files.Current(projectID)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	ids, err := s.st.MemoryWorkflowIDs(projectID)
	if err != nil {
		return err
	}
	var published []memory.Record
	var batchErrors []error
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return err
		}
		records, recordError := recoverMemoryAttempts(s.memory.files.OutputRoot, id, "extraction.md", projectID)
		if accepted := base.Record.InputVersions[id]; accepted != "" {
			found := false
			for _, record := range records {
				found = found || record.ID == accepted && record.WorkflowID == id && record.Result == "success"
			}
			if !found {
				return errors.Join(append(batchErrors, recordError, fmt.Errorf("active extraction %s is unavailable; refusing to fall back to older input", accepted))...)
			}
		}
		valid := []memory.Record{}
		for index, record := range records {
			if record.Result != "success" {
				continue
			}
			path := filepath.Join(id, record.ID)
			summary, e1 := memory.Read(s.memory.files.OutputRoot, filepath.Join(path, "rollout_summary.md"))
			if base.Record.InputVersions[id] == record.ID && (e1 != nil || strings.TrimSpace(summary) == "") {
				return errors.Join(append(batchErrors, fmt.Errorf("active extraction %s requires a readable nonempty summary: %v", record.ID, e1))...)
			}
			// The active version already accepted this extraction. Missing optional
			// originals must not silently discard it or trigger automatic re-learning.
			inputValid := true
			var e2 error
			if base.Record.InputVersions[id] != record.ID {
				inputValid = memory.CheckReadable(s.memory.files.OutputRoot, filepath.Join(path, "extraction_input.md")) == nil
				_, e2 = memory.Read(s.memory.files.OutputRoot, filepath.Join(path, "raw_memory.md"))
			}
			if e1 == nil && e2 == nil && inputValid && strings.TrimSpace(summary) != "" {
				valid = append(valid, record)
			} else {
				records[index].Result = "error"
			}
		}
		published = append(published, valid...)
		if recordError != nil {
			batchErrors = append(batchErrors, recordError)
			if !retry {
				continue
			}
		}
		snapshot, err := s.st.MemoryWorkflowInputs(ctx, id)
		if errors.Is(err, store.ErrInvalidState) {
			continue
		}
		if err != nil {
			batchErrors = append(batchErrors, err)
			continue
		}
		if !backfill[id] && len(records) == 0 && snapshot.UpdatedAt.Before(s.memory.enabledAt) {
			continue
		}
		covered := memory.Latest(valid)
		if !(retry && backfill[id]) && len(covered) > 0 {
			originalRefs := []memory.InputRef{}
			for _, ref := range covered[0].InputRefs {
				if ref.Kind != "prior_memory" {
					originalRefs = append(originalRefs, ref)
				}
			}
			if reflect.DeepEqual(snapshot.InputRefs, originalRefs) {
				continue
			}
		}
		snapshot, err = s.st.MemoryWorkflowSnapshot(ctx, id)
		if errors.Is(err, store.ErrInvalidState) {
			continue
		}
		if err != nil {
			batchErrors = append(batchErrors, err)
			continue
		}
		if err := s.addPriorMemoryEvidence(&snapshot); err != nil {
			batchErrors = append(batchErrors, err)
			continue
		}
		snapshot, err = memory.MediaReferences(snapshot)
		if err != nil {
			batchErrors = append(batchErrors, err)
			continue
		}
		record := memory.Record{ProjectID: projectID, WorkflowID: id, SessionID: snapshot.SessionID, SourceCutoffAt: snapshot.Cutoff, InputRefs: snapshot.InputRefs, PromptVersion: memory.PromptVersion, Gaps: snapshot.Gaps}
		attemptRecords := records
		if retry && backfill[id] {
			attemptRecords = nil
		}
		next, eligible := memoryAttempt(attemptRecords, record, retry, time.Now().UTC())
		if !eligible {
			continue
		}
		result, err := s.extractMemory(ctx, snapshot, next)
		if err != nil {
			batchErrors = append(batchErrors, err)
			continue
		}
		published = append(published, result)
	}
	latest := memory.Latest(published)
	if len(latest) > 0 || len(base.Record.InputVersions) > 0 {
		if err := s.consolidateMemory(ctx, project, latest, retry); err != nil {
			batchErrors = append(batchErrors, err)
		}
	}
	return errors.Join(batchErrors...)
}

func (s *Service) memoryAllowedSources(records []memory.Record, base memory.Version) map[string]bool {
	allowed := map[string]bool{}
	for _, record := range records {
		for _, ref := range record.InputRefs {
			allowed[ref.Kind+":"+ref.ID] = true
		}
	}
	for _, entry := range base.Entries {
		allowed["prior_memory:"+base.ID+":"+entry.ID] = true
		for _, citation := range memory.Citation.FindAllStringSubmatch(entry.Evidence, -1) {
			allowed[citation[1]+":"+citation[2]] = true
		}
	}
	return allowed
}

func memoryJSON(value any) (string, error) {
	body, err := json.MarshalIndent(value, "", "  ")
	return string(body), err
}

func (s *Service) addPriorMemoryEvidence(snapshot *memory.Snapshot) error {
	for _, versionID := range snapshot.MemoryVersions {
		version, err := s.memory.files.Load(snapshot.ProjectID, versionID)
		if err != nil {
			snapshot.Gaps = append(snapshot.Gaps, "无法回查已绑定旧记忆 "+versionID+": "+err.Error())
			continue
		}
		summaryID := versionID + ":summary"
		snapshot.InputRefs = append(snapshot.InputRefs, memory.InputRef{Kind: "prior_memory", ID: summaryID, BodyRef: "memory_summary.md"})
		summaryBody, err := json.Marshal(map[string]any{"prior_memory": true, "memory_version_id": versionID, "entry_id": "summary", "body": version.Summary, "visibility": "旧导航回查材料，本轮不作为新的执行或验证"})
		if err != nil {
			return err
		}
		snapshot.Evidence = append(snapshot.Evidence, memory.Evidence{Kind: "prior_memory", ID: summaryID, Body: summaryBody})
		for _, entry := range version.Entries {
			id := versionID + ":" + entry.ID
			snapshot.InputRefs = append(snapshot.InputRefs, memory.InputRef{Kind: "prior_memory", ID: id, BodyRef: "MEMORY.md#" + entry.ID})
			body, err := json.Marshal(map[string]any{"prior_memory": true, "memory_version_id": versionID, "entry_id": entry.ID, "body": entry.Body, "visibility": "关联旧记忆回查材料，业务 Agent 实际可见范围以 trace 中的实际请求为准"})
			if err != nil {
				return err
			}
			snapshot.Evidence = append(snapshot.Evidence, memory.Evidence{Kind: "prior_memory", ID: id, Body: body})
		}
	}
	sort.Slice(snapshot.InputRefs, func(i, j int) bool {
		a, b := snapshot.InputRefs[i], snapshot.InputRefs[j]
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		return a.ID < b.ID
	})
	return nil
}
