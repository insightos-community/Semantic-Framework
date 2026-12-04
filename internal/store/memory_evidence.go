// Copyright 2026 InsightOS
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"insightos.cn/semantic-framework/internal/memory"
)

func (s *Store) MemoryWorkflowIDs(projectID string) ([]string, error) {
	rows, err := s.db.Query(`SELECT id FROM workflows WHERE project_id=? AND status IN ('completed','failed','stopped') ORDER BY created_at,id`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// MemoryWorkflowSnapshot reads one SQLite snapshot. Explicit message links may
// add later feedback, but another Workflow in the conversation is never inferred.
func (s *Store) MemoryWorkflowSnapshot(ctx context.Context, workflowID string) (memory.Snapshot, error) {
	return s.memoryWorkflowSnapshot(ctx, workflowID, true)
}

func (s *Store) MemoryWorkflowInputs(ctx context.Context, workflowID string) (memory.Snapshot, error) {
	return s.memoryWorkflowSnapshot(ctx, workflowID, false)
}

func (s *Store) memoryWorkflowSnapshot(ctx context.Context, workflowID string, readBodies bool) (memory.Snapshot, error) {
	snapshot := memory.Snapshot{WorkflowID: workflowID, Cutoff: time.Now().UTC()}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return snapshot, err
	}
	defer func() { _ = tx.Rollback() }()
	var status string
	var updated time.Time
	if err := tx.QueryRow(`SELECT project_id,conversation_id,status,updated_at FROM workflows WHERE id=?`, workflowID).Scan(&snapshot.ProjectID, &snapshot.SessionID, &status, &updated); err != nil {
		return snapshot, err
	}
	if status != WorkflowStatusCompleted && status != WorkflowStatusFailed && status != WorkflowStatusStopped {
		return snapshot, ErrInvalidState
	}
	snapshot.Cutoff = time.Now().UTC()
	snapshot.UpdatedAt = updated
	related := map[string]bool{"workflow:" + workflowID: true}
	runIDs := map[string]bool{}
	taskIDs := map[string]bool{}
	appendRow := func(kind string, row map[string]any) error {
		if projectID, ok := row["project_id"].(string); ok && projectID != "" && projectID != snapshot.ProjectID {
			return ErrNotFound
		}
		id := fmt.Sprint(row["id"])
		if row["id"] == nil {
			return errors.New("memory evidence has no source ID")
		}
		body, err := json.Marshal(row)
		if err != nil {
			return err
		}
		revision := fmt.Sprint(row["revision"], row["updated_at"], row["status"], row["answered_at"], row["expired_at"])
		bodyRef := ""
		if row["response_artifact_id"] != nil {
			bodyRef = fmt.Sprint(row["response_artifact_id"])
		}
		if row["request_artifact_id"] != nil {
			revision += " " + fmt.Sprint(row["request_artifact_id"])
		}
		if row["capture_error"] != nil {
			revision += " " + fmt.Sprint(row["capture_error"])
		}
		snapshot.InputRefs = append(snapshot.InputRefs, memory.InputRef{Kind: kind, ID: id, Revision: revision, BodyRef: bodyRef})
		snapshot.Evidence = append(snapshot.Evidence, memory.Evidence{Kind: kind, ID: id, Body: json.RawMessage(RedactSpanIO(string(body))), TaskID: func() string {
			if kind == "task" {
				return id
			}
			value, _ := row["task_id"].(string)
			return value
		}()})
		related[kind+":"+id] = true
		if at, ok := row["updated_at"].(time.Time); ok && at.After(snapshot.UpdatedAt) {
			snapshot.UpdatedAt = at
		}
		if at, ok := row["created_at"].(time.Time); ok && at.After(snapshot.UpdatedAt) {
			snapshot.UpdatedAt = at
		}
		return nil
	}
	for _, source := range []struct{ kind, query string }{
		{"workflow", `SELECT * FROM workflows WHERE id=?`},
		{"task", `SELECT * FROM tasks WHERE workflow_id=? ORDER BY position,id`},
		{"workflow_revision", `SELECT *,workflow_id||':'||revision AS id FROM workflow_revisions WHERE workflow_id=? ORDER BY revision`},
		{"dependency", `SELECT *,task_id||':'||depends_on_task_id AS id FROM task_dependencies WHERE workflow_id=? ORDER BY task_id,depends_on_task_id`},
		{"subtask", `SELECT * FROM subtasks WHERE task_id IN (SELECT id FROM tasks WHERE workflow_id=?) ORDER BY task_id,position,id`},
		{"context_message", `SELECT * FROM context_messages WHERE task_id IN (SELECT id FROM tasks WHERE workflow_id=?) ORDER BY created_at,id`},
		{"execution", `SELECT *,json_extract(body,'$.task_id') AS task_id FROM robot_executions WHERE json_extract(body,'$.workflow_id')=? ORDER BY updated_at,id`},
		{"execution_event", `SELECT e.*,e.execution_id||':'||e.sequence AS id,json_extract(r.body,'$.task_id') AS task_id FROM robot_execution_events e JOIN robot_executions r ON r.id=e.execution_id WHERE json_extract(r.body,'$.workflow_id')=? ORDER BY e.execution_id,e.sequence`},
	} {
		rows, err := memoryRows(tx, source.query, workflowID)
		if err != nil {
			return snapshot, err
		}
		for _, row := range rows {
			if err := appendRow(source.kind, row); err != nil {
				return snapshot, err
			}
			if source.kind == "task" {
				taskIDs[fmt.Sprint(row["id"])] = true
			}
		}
	}
	var proposalID, proposalBody string
	var proposalRevision int64
	err = tx.QueryRow(`SELECT proposal_id,proposal_revision,proposal_json FROM workflow_plan_sources WHERE workflow_id=?`, workflowID).Scan(&proposalID, &proposalRevision, &proposalBody)
	if errors.Is(err, sql.ErrNoRows) {
		snapshot.Gaps = append(snapshot.Gaps, "历史 Workflow 缺少批准来源的 Plan Proposal 关联，未推测同会话提案。")
	} else if err != nil {
		return snapshot, err
	} else {
		if err := appendRow("proposal", map[string]any{"id": proposalID, "revision": proposalRevision, "snapshot": json.RawMessage(proposalBody)}); err != nil {
			return snapshot, err
		}
	}
	runs, err := memoryRows(tx, `SELECT * FROM run_sessions WHERE
      (workflow_id=? OR id IN (SELECT run_id FROM plan_proposal_submissions WHERE proposal_id=? AND proposal_revision<=?))
      AND context_id NOT LIKE 'memory:%' AND context_id NOT LIKE 'workflow-summary:%' ORDER BY started_at,id`, workflowID, proposalID, proposalRevision)
	if err != nil {
		return snapshot, err
	}
	var traceIDs []string
	traceTasks := map[string]string{}
	memoryVersions := map[string]bool{}
	for _, row := range runs {
		state := fmt.Sprint(row["status"])
		if state == RunStatusQueued || state == RunStatusRunning || state == RunStatusCancelling || state == RunStatusWaitingInput {
			return snapshot, ErrInvalidState
		}
		delete(row, "checkpoint")
		if err := appendRow("run", row); err != nil {
			return snapshot, err
		}
		runIDs[fmt.Sprint(row["id"])] = true
		bindings, bindingErr := memoryRows(tx, `SELECT run_id AS id,project_id,version_id,error,bound_at FROM memory_run_bindings WHERE run_id=?`, row["id"])
		if bindingErr != nil {
			return snapshot, bindingErr
		}
		for _, binding := range bindings {
			if err := appendRow("memory_binding", binding); err != nil {
				return snapshot, err
			}
			if version, ok := binding["version_id"].(string); ok && version != "" {
				memoryVersions[version] = true
			}
		}
		if traceID, ok := row["trace_id"].(string); ok && traceID != "" {
			traceIDs = append(traceIDs, traceID)
			traceTasks[traceID], _ = row["task_id"].(string)
		}
	}
	messages, err := memoryRows(tx, `SELECT * FROM chat_messages WHERE session_id=? ORDER BY created_at,id`, snapshot.SessionID)
	if err != nil {
		return snapshot, err
	}
	selected := map[string]bool{}
	for changed := true; changed; {
		changed = false
		for _, row := range messages {
			id := fmt.Sprint(row["id"])
			if selected[id] {
				continue
			}
			var link memoryMessageLink
			if encoded, ok := row["metadata"].(string); ok {
				_ = json.Unmarshal([]byte(encoded), &link)
			}
			linked := runIDs[fmt.Sprint(row["run_id"])] || runIDs[link.RunID] || taskIDs[link.TaskID] || selected[link.ReplyToMessageID]
			for _, ref := range link.References {
				if ref.ProjectID == snapshot.ProjectID && related[ref.Kind+":"+ref.ID] {
					linked = true
				}
			}
			if !linked {
				continue
			}
			selected[id] = true
			changed = true
		}
	}
	for _, row := range messages {
		if selected[fmt.Sprint(row["id"])] {
			if err := appendRow("message", row); err != nil {
				return snapshot, err
			}
		}
	}
	interactions, err := memoryRows(tx, `SELECT * FROM interactions WHERE workflow_id=? OR task_id IN (SELECT id FROM tasks WHERE workflow_id=?) OR run_id IN (SELECT id FROM run_sessions WHERE workflow_id=?) ORDER BY created_at,id`, workflowID, workflowID, workflowID)
	if err != nil {
		return snapshot, err
	}
	for _, row := range interactions {
		if err := appendRow("interaction", row); err != nil {
			return snapshot, err
		}
	}
	var spanRows []map[string]any
	for _, traceID := range traceIDs {
		spans, err := memoryRows(tx, `SELECT s.*,i.input_text,i.output_text,i.input_truncated,i.output_truncated,i.capture_error
          FROM trace_spans s LEFT JOIN trace_span_io i ON i.span_id=s.id WHERE s.trace_id=? ORDER BY s.id`, traceID)
		if err != nil {
			return snapshot, err
		}
		for _, row := range spans {
			row["task_id"] = traceTasks[traceID]
			if err := appendRow("span", row); err != nil {
				return snapshot, err
			}
			spanRows = append(spanRows, row)
		}
	}
	if err := tx.Commit(); err != nil {
		return snapshot, err
	}
	for _, row := range spanRows {
		if (row["kind"] == "ChatModel" || row["kind"] == "Tool" && row["input_text"] != nil) && (row["input_text"] == nil || fmt.Sprint(row["input_text"]) == "") {
			snapshot.Gaps = append(snapshot.Gaps, fmt.Sprintf("span %v 仅有旧预览或未记录完整请求。", row["id"]))
		}
	}
	for version := range memoryVersions {
		snapshot.MemoryVersions = append(snapshot.MemoryVersions, version)
	}
	sort.Strings(snapshot.MemoryVersions)
	sort.Slice(snapshot.InputRefs, func(i, j int) bool {
		a, b := snapshot.InputRefs[i], snapshot.InputRefs[j]
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		return a.ID < b.ID
	})
	return snapshot, nil
}

func memoryRows(tx *sql.Tx, query string, args ...any) ([]map[string]any, error) {
	rows, err := tx.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	var result []map[string]any
	for rows.Next() {
		values := make([]any, len(columns))
		pointers := make([]any, len(columns))
		for index := range values {
			pointers[index] = &values[index]
		}
		if err := rows.Scan(pointers...); err != nil {
			return nil, err
		}
		row := map[string]any{}
		for index, name := range columns {
			value := values[index]
			if body, ok := value.([]byte); ok {
				if json.Valid(body) {
					value = json.RawMessage(body)
				} else {
					value = string(body)
				}
			}
			if strings.HasSuffix(name, "_json") {
				if body, ok := value.(string); ok && json.Valid([]byte(body)) {
					value = json.RawMessage(body)
				}
			}
			row[name] = value
		}
		result = append(result, row)
	}
	return result, rows.Err()
}

func (s *Store) MemoryProjectIDs() ([]string, error) {
	rows, err := s.db.Query(`SELECT id FROM projects WHERE archived_at IS NULL ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// memoryMessageLink mirrors the delivery fields memory needs from chat message
// metadata. This baseline has no full Delivery type, so only the linkage fields
// used to select evidence are decoded.
type memoryMessageLink struct {
	RunID            string `json:"delivery_run_id,omitempty"`
	TaskID           string `json:"task_id,omitempty"`
	ReplyToMessageID string `json:"reply_to_message_id,omitempty"`
	References       []struct {
		ProjectID string `json:"project_id"`
		Kind      string `json:"kind"`
		ID        string `json:"id,omitempty"`
	} `json:"references,omitempty"`
}
