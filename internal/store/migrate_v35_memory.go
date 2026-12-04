// Copyright 2026 InsightOS
// SPDX-License-Identifier: Apache-2.0

package store

import "database/sql"

// migrateV35Memory adds the storage used by project memory: complete trace
// bodies, Run-to-version bindings, memory task trace ownership, the approved
// Plan Proposal source of a Workflow, and confirmed memory sources on summaries.
func migrateV35Memory(tx *sql.Tx) error {
	_, err := tx.Exec(`ALTER TABLE trace_span_io ADD COLUMN capture_error TEXT NOT NULL DEFAULT '';
CREATE TABLE memory_run_bindings (
 run_id TEXT PRIMARY KEY,project_id TEXT NOT NULL,version_id TEXT NOT NULL,
 error TEXT NOT NULL DEFAULT '',bound_at TIMESTAMP NOT NULL);
CREATE TABLE workflow_plan_sources (
 workflow_id TEXT PRIMARY KEY,proposal_id TEXT NOT NULL,
 proposal_revision INTEGER NOT NULL,proposal_json TEXT NOT NULL);
CREATE TABLE memory_task_traces (trace_id TEXT PRIMARY KEY,project_id TEXT NOT NULL,session_id TEXT NOT NULL,record_id TEXT NOT NULL);
CREATE INDEX idx_memory_task_traces_project ON memory_task_traces(project_id);
ALTER TABLE context_summaries ADD COLUMN memory_sources TEXT NOT NULL DEFAULT '[]';`)
	return err
}
