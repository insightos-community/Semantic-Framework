// Copyright 2026 InsightOS
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

type MemoryBinding struct {
	RunID     string    `json:"run_id"`
	ProjectID string    `json:"project_id"`
	VersionID string    `json:"memory_version_id"`
	Error     string    `json:"error,omitempty"`
	BoundAt   time.Time `json:"bound_at"`
}

func (s *Store) GetMemoryBinding(runID string) (MemoryBinding, error) {
	var value MemoryBinding
	err := s.db.QueryRow(`SELECT run_id,project_id,version_id,error,bound_at FROM memory_run_bindings WHERE run_id=?`, runID).
		Scan(&value.RunID, &value.ProjectID, &value.VersionID, &value.Error, &value.BoundAt)
	if errors.Is(err, sql.ErrNoRows) {
		return value, ErrNotFound
	}
	return value, err
}

// BindMemory is first-writer-wins, including an explicitly unavailable version.
func (s *Store) BindMemory(value MemoryBinding) (MemoryBinding, error) {
	_, err := s.db.Exec(`INSERT INTO memory_run_bindings(run_id,project_id,version_id,error,bound_at)
	 SELECT ?,?,?,?,? WHERE EXISTS(SELECT 1 FROM run_sessions WHERE id=? AND project_id=?)
	 ON CONFLICT(run_id) DO NOTHING`, value.RunID, value.ProjectID, value.VersionID, RedactSpanIO(value.Error), time.Now().UTC(), value.RunID, value.ProjectID)
	if err != nil {
		return MemoryBinding{}, err
	}
	return s.GetMemoryBinding(value.RunID)
}

const traceProjectsSQL = `SELECT trace_id,project_id FROM run_sessions UNION SELECT trace_id,project_id FROM memory_task_traces`

// RegisterMemoryTrace records ownership only. Memory task status and retry state
// remain in their stage record files and do not occupy a business Conversation.
func (s *Store) RegisterMemoryTrace(traceID, projectID, sessionID, recordID string) error {
	if traceID == "" || projectID == "" || sessionID == "" || recordID == "" {
		return ErrInvalidState
	}
	result, err := s.db.Exec(`INSERT INTO memory_task_traces(trace_id,project_id,session_id,record_id)
      SELECT ?,?,?,? WHERE EXISTS(SELECT 1 FROM projects p JOIN chat_sessions c ON c.project_id=p.id
      WHERE p.id=? AND p.archived_at IS NULL AND c.id=?)`, traceID, projectID, sessionID, recordID, projectID, sessionID)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) TraceProjectID(traceID string) (string, error) {
	rows, err := s.db.Query(`SELECT DISTINCT project_id FROM (`+traceProjectsSQL+`) WHERE trace_id=?`, traceID)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var result string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return "", err
		}
		if result != "" && result != id {
			return "", fmt.Errorf("ambiguous trace ownership: %w", ErrNotFound)
		}
		result = id
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if result == "" {
		return "", ErrNotFound
	}
	return result, nil
}

