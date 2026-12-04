// Copyright 2026 InsightOS
// SPDX-License-Identifier: Apache-2.0

package memory

import (
	"encoding/json"
	"time"
)

type Evidence struct {
	TaskID string          `json:"task_id,omitempty"`
	Kind   string          `json:"kind"`
	ID     string          `json:"id"`
	Body   json.RawMessage `json:"body"`
}

type Snapshot struct {
	MemoryVersions []string
	ProjectID      string
	WorkflowID     string
	SessionID      string
	Cutoff         time.Time
	InputRefs      []InputRef
	Evidence       []Evidence
	Gaps           []string
	UpdatedAt      time.Time
}
