// Copyright 2026 InsightOS
// SPDX-License-Identifier: Apache-2.0
package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"

	"insightos.cn/semantic-framework/internal/agent/kernel"
	"insightos.cn/semantic-framework/internal/memory"
	"insightos.cn/semantic-framework/internal/tool"
)

type memoryTaskKey struct{}

var errMemoryBudget = errors.New("memory stage budget exhausted; checkpoint retained; explicit retry or a larger budget is required")
var errMemoryProtocol = errors.New("memory operation did not recover within its correction allowance; checkpoint retained; explicit retry is required")

const memoryInputHeadroom = 4096 // Room for validation feedback and budget metadata.

type memoryPosition struct {
	Item   int `json:"item"`
	Offset int `json:"offset"`
}
type memoryMaterial struct {
	Path      string `json:"path"`
	Reference string `json:"reference,omitempty"`
	TaskID    string `json:"task_id,omitempty"`
	Body      string `json:"body"`
}
type memorySource struct {
	evidence []memory.Evidence
	body     string
	refs     []memory.InputRef
	load     func() (memorySource, error)
}

// One atomic file owns both draft and cursor. Published records/current.md
// remain the only evidence that a stage completed successfully.
type memoryCheckpoint struct {
	Record        memory.Record       `json:"record"`
	Config        map[string]any      `json:"config"`
	Position      memoryPosition      `json:"position"`
	Entries       []memory.DraftEntry `json:"entries"`
	Summary       string              `json:"summary"`
	Navigation    string              `json:"navigation"`
	NavigationIDs []string            `json:"navigation_ids"`
	Note          string              `json:"note"`
	Done          bool                `json:"done"`
	Revision      int                 `json:"revision"`
	Calls         int                 `json:"calls"`
	// Persisted protocol-attempt cutoff; retain the key to honor older checkpoints.
	FinalCallLimit int              `json:"final_call_limit,omitempty"`
	Tokens         int              `json:"tokens"`
	UnknownTokens  int              `json:"unknown_tokens_reserved"`
	TokenLimit     int              `json:"token_limit"`
	BudgetBlocked  bool             `json:"budget_blocked"`
	ResumedFrom    string           `json:"resumed_from,omitempty"`
	CallLimit      int              `json:"call_limit"`
	ReadPages      []memory.Page    `json:"read_pages,omitempty"`
	Review         []memoryReadArgs `json:"review,omitempty"`
}

type memoryTask struct {
	workflowID     string
	directory      string
	phase          string
	cp             memoryCheckpoint
	sources        map[string]memorySource
	required       []memoryMaterial
	catalog        []map[string]any
	allowed        map[string]bool
	readLimit      int
	summaryLimit   int
	inputLimit     int
	outputLimit    int
	system         []*kernel.Message
	tools          []*kernel.ToolInfo
	receipts       []string
	delivered      int
	batch          []memory.Page
	batchEnd       memoryPosition
	inputDelivered bool
	feedback       string
	rejected       string
	submissions    int
	mustSave       bool
	saveReason     string
	reviewPages    []memory.Page
	reviewNext     []memoryReadArgs
}

func (t *memoryTask) remainingTokens() int {
	return max(0, t.cp.TokenLimit-t.cp.Tokens-t.cp.UnknownTokens)
}

func (t *memoryTask) canAffordCalls(size, calls int) bool {
	return t.cp.CallLimit-t.cp.Calls >= calls && size+t.outputLimit <= t.remainingTokens()/calls
}

func (t *memoryTask) limitCorrection(calls int) {
	limit := t.cp.Calls + calls
	if t.cp.FinalCallLimit == 0 || limit < t.cp.FinalCallLimit {
		t.cp.FinalCallLimit = limit
	}
}

func decodeMemoryJSON(text string, value any) error {
	if !strings.HasPrefix(strings.TrimSpace(text), "{") {
		return errors.New("expected one JSON object")
	}
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		return err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return errors.New("expected one JSON object")
	}
	return nil
}

func memoryJSONObject(raw json.RawMessage) map[string]json.RawMessage {
	var row map[string]json.RawMessage
	if json.Unmarshal(raw, &row) != nil {
		var text string
		if json.Unmarshal(raw, &text) == nil {
			_ = json.Unmarshal([]byte(text), &row)
		}
	}
	return row
}

func (t *memoryTask) addSnapshot(path string, snapshot memory.Snapshot, primary bool) {
	refs := make([]memory.InputRef, 0, len(snapshot.Evidence))
	for _, e := range snapshot.Evidence {
		refs = append(refs, memory.InputRef{Kind: e.Kind, ID: e.ID})
	}
	t.sources[path] = memorySource{evidence: snapshot.Evidence, refs: refs}
	for _, e := range snapshot.Evidence {
		if !primary {
			continue
		}
		required := true
		switch e.Kind {
		case "artifact", "span", "run", "memory_binding", "prior_memory", "workflow_revision", "context_message", "execution", "execution_event":
			required = false
		case "message":
			row := memoryJSONObject(e.Body)
			var role string
			_ = json.Unmarshal(row["role"], &role)
			if role == "" {
				_ = json.Unmarshal(memoryJSONObject(row["message_json"])["role"], &role)
			}
			required = role != "assistant" && role != "tool"
		}
		if required {
			t.required = append(t.required, memoryMaterial{Path: path, Reference: "[" + e.Kind + ":" + e.ID + "]", TaskID: e.TaskID, Body: string(e.Body)})
		}
	}
	index, catalog := memorySnapshotIndex(path, snapshot)
	t.sources[path+"/index"] = memorySource{body: index}
	t.catalog = append(t.catalog, catalog)
}

func memorySnapshotIndex(path string, snapshot memory.Snapshot) (string, map[string]any) {
	counts := map[string]int{}
	// The full directory retains each occurrence, its native ordering and
	// existing relationships. Never infer success or relevance from payload text.
	index := make([]map[string]any, 0, len(snapshot.Evidence))
	var episodes []map[string]any
	for order, e := range snapshot.Evidence {
		counts[e.Kind]++
		item := map[string]any{"reference": "[" + e.Kind + ":" + e.ID + "]", "order": order, "task_id": e.TaskID}
		row := memoryJSONObject(e.Body)
		if e.Kind == "message" {
			if role, ok := memoryJSONObject(row["message_json"])["role"]; ok {
				item["role"] = role
			}
		}
		for _, key := range []string{"run_id", "execution_id", "sequence", "status", "role", "created_at", "updated_at", "started_at", "finished_at", "name", "kind", "parent_id", "trace_id", "request_artifact_id", "response_artifact_id"} {
			if v, ok := row[key]; ok {
				item[key] = v
			}
		}
		identityRows := []map[string]json.RawMessage{row}
		if e.Kind == "execution_event" || e.Kind == "execution" {
			body := memoryJSONObject(row["body"])
			identityRows = append(identityRows, body)
			for _, key := range []string{"type", "state", "status", "execution_id", "run_id", "task_id", "timestamp"} {
				if v, ok := body[key]; ok {
					item[key] = v
				}
			}
		}
		// Copy explicit identity only; labels and versions do not prove a claim.
		for _, identity := range identityRows {
			for _, key := range []string{"workflow_id", "task_id", "subtask_id", "run_id", "execution_id", "name", "version", "operation", "skill_name", "skill_version", "origin_id"} {
				if value, ok := identity[key]; ok && string(value) != "null" && string(value) != `""` {
					item[key] = value
				}
			}
			if origin, ok := memoryJSONObject(identity["source"])["origin_id"]; ok && string(origin) != "null" && string(origin) != `""` {
				item["origin_id"] = origin
			}
		}
		item["read"] = memoryReadArgs{Action: "read", Path: path, Reference: "[" + e.Kind + ":" + e.ID + "]"}
		index = append(index, item)
		if e.Kind == "task" || e.Kind == "run" || e.Kind == "execution" {
			episodes = append(episodes, item)
		}
	}
	encoded, _ := memoryJSON(index)
	return encoded, map[string]any{"path": path, "index": path + "/index", "workflow_id": snapshot.WorkflowID, "records_by_kind": counts, "related_runs_and_executions": episodes, "gaps": snapshot.Gaps}
}

func memoryBatchPages(required []memoryMaterial, start memoryPosition, inputLimit int) ([]memory.Page, memoryPosition, error) {
	position := start
	var batch []memory.Page
	batchLimit := min(20000, inputLimit/4)
	remaining := batchLimit
	for position.Item < len(required) && remaining > 1024 {
		item := required[position.Item]
		// Keep an ordinary record whole; only oversized records need splitting.
		if len(batch) > 0 && position.Offset == 0 && len(item.Body) <= batchLimit {
			whole, _ := json.Marshal(memory.Page{Source: item.Path, EntryID: item.Reference, End: utf8.RuneCountInString(item.Body), Body: item.Body})
			if len(whole) > remaining && len(whole) <= batchLimit {
				break
			}
		}
		var encoded string
		for allowance := remaining; ; {
			var err error
			encoded, err = memory.PageResult(memory.Page{Source: item.Path, EntryID: item.Reference}, item.Body, position.Offset, allowance)
			if err != nil {
				return nil, start, err
			}
			if len(encoded) <= remaining {
				break
			}
			allowance = allowance * remaining / len(encoded)
		}
		var page memory.Page
		if err := json.Unmarshal([]byte(encoded), &page); err != nil {
			return nil, start, err
		}
		batch = append(batch, page)
		remaining -= len(encoded)
		if page.Next != nil {
			position.Offset = *page.Next
			break
		}
		position.Item++
		position.Offset = 0
	}
	if position == start && position.Item < len(required) {
		return nil, start, errors.New("memory input budget cannot deliver primary evidence")
	}
	return batch, position, nil
}

func (t *memoryTask) renderInput(cp memoryCheckpoint, state memoryInputState) (memoryPreparedInput, error) {
	prepared := memoryPreparedInput{sources: maps.Clone(t.sources), state: state}
	var err error
	prepared.batch, prepared.batchEnd, err = memoryBatchPages(t.required, cp.Position, t.inputLimit)
	if err != nil {
		return prepared, err
	}
	index := []map[string]any{}
	for _, e := range cp.Entries {
		index = append(index, map[string]any{"id": e.ID, "topic": e.Topic, "read": memoryReadArgs{Action: "read", Path: "MEMORY.md", EntryID: e.ID}})
	}
	indexText, _ := memoryJSON(index)
	catalogText, _ := memoryJSON(t.catalog)
	// Large indices remain readable through the same restricted source tool.
	prepared.sources["draft/index"] = memorySource{body: indexText}
	prepared.sources["sources.md"] = memorySource{body: catalogText}
	progress, _ := memoryJSON(cp.ReadPages)
	prepared.sources["read-progress.json"] = memorySource{body: progress}
	prepared.reviewPages, prepared.reviewNext, err = t.reviewFor(cp, prepared.sources)
	if err != nil {
		return prepared, err
	}
	preview := func(body, path string) any {
		if len(body) <= 6000 {
			return json.RawMessage(body)
		}
		return map[string]any{"preview_omitted": true, "read": memoryReadArgs{Action: "read", Path: path}}
	}
	sources, readProgress := t.continuationFor(cp, prepared.batch, prepared.batchEnd)
	var receipts []json.RawMessage
	for _, receipt := range state.receipts {
		receipts = append(receipts, json.RawMessage(receipt))
	}
	// Batch continuations use the exact source path, including extraction version.
	var continuations []memoryReadArgs
	for _, page := range prepared.batch {
		if page.Next != nil {
			read := memoryReadArgs{Action: "read", Path: page.Source, Offset: *page.Next}
			if prepared.sources[page.Source].evidence != nil {
				read.Reference = page.EntryID
			}
			continuations = append(continuations, read)
		}
	}
	// Keep the current batch before mutable progress so partial saves retain its
	// cacheable prefix. Within a segment, only append receipts; counters go last.
	// RawMessage avoids serializing already-encoded receipts as escaped JSON strings.
	value := struct {
		Phase           string            `json:"phase"`
		ProjectID       string            `json:"project_id"`
		WorkflowID      string            `json:"workflow_id"`
		BaseVersion     string            `json:"base_version"`
		SummaryLimit    int               `json:"summary_limit"`
		BatchID         string            `json:"batch_id"`
		BatchEnd        memoryPosition    `json:"batch_end"`
		RequiredItems   int               `json:"required_items"`
		LastBatch       bool              `json:"last_batch"`
		Batch           []memory.Page     `json:"batch"`
		BatchNextReads  []memoryReadArgs  `json:"batch_next_reads,omitempty"`
		Sources         any               `json:"sources"`
		Summary         string            `json:"summary"`
		Navigation      string            `json:"navigation"`
		NavigationIDs   []string          `json:"navigation_ids"`
		ProgressNote    string            `json:"progress_note"`
		DraftIndex      any               `json:"draft_index"`
		SavedReview     []memory.Page     `json:"saved_review,omitempty"`
		ReviewRemaining bool              `json:"review_remaining"`
		ReadProgress    any               `json:"read_progress"`
		SourceReceipts  []json.RawMessage `json:"source_receipts"`
		Feedback        string            `json:"validation_feedback"`
		Rejected        string            `json:"rejected_submission"`
		RemainingCalls  int               `json:"remaining_calls"`
		RemainingTokens int               `json:"remaining_budget_tokens"`
		MustSave        bool              `json:"must_save"`
		SaveReason      string            `json:"save_reason,omitempty"`
	}{
		Phase: t.phase, ProjectID: cp.Record.ProjectID, WorkflowID: cp.Record.WorkflowID, BaseVersion: cp.Record.BaseVersion,
		SummaryLimit: t.summaryLimit, Sources: sources, Summary: cp.Summary, Navigation: cp.Navigation, NavigationIDs: cp.NavigationIDs, ProgressNote: cp.Note,
		DraftIndex: preview(indexText, "draft/index"), ReadProgress: readProgress,
		SavedReview: prepared.reviewPages, ReviewRemaining: len(prepared.reviewNext) > 0,
		BatchID: fmt.Sprintf("%d:%d", cp.Position.Item, cp.Position.Offset), BatchEnd: prepared.batchEnd, RequiredItems: len(t.required), LastBatch: prepared.batchEnd.Item == len(t.required), Batch: prepared.batch,
		BatchNextReads: continuations,
		SourceReceipts: receipts, Feedback: state.feedback, Rejected: state.rejected, RemainingCalls: max(0, cp.CallLimit-cp.Calls), RemainingTokens: max(0, cp.TokenLimit-cp.Tokens-cp.UnknownTokens), MustSave: state.mustSave,
		SaveReason: state.saveReason,
	}
	body, err := json.Marshal(value)
	if err != nil {
		return prepared, err
	}
	prepared.messages = append(append([]*kernel.Message(nil), t.system...), &kernel.Message{Role: "user", Content: string(body)})
	return prepared, nil
}

// These are bounded views of existing state, not a second persisted ledger.
func (t *memoryTask) continuationFor(cp memoryCheckpoint, batch []memory.Page, batchEnd memoryPosition) (any, any) {
	paths := map[string]bool{}
	tasks := map[string]bool{}
	// Extraction can still resolve specific gaps after its primary cursor ends.
	for _, source := range t.catalog {
		if t.phase == "memory_extract" && source["workflow_id"] == cp.Record.WorkflowID {
			if path, _ := source["path"].(string); path != "" {
				paths[path] = true
			}
		}
	}
	for _, page := range batch {
		paths[page.Source] = true
	}
	for i := cp.Position.Item; i < len(t.required) && i <= batchEnd.Item; i++ {
		if i < batchEnd.Item || batchEnd.Offset > 0 {
			if id := t.required[i].TaskID; id != "" {
				tasks[id] = true
			}
		}
	}
	for _, page := range cp.ReadPages {
		if strings.Contains(cp.Note, page.Source) || page.EntryID != "" && strings.Contains(cp.Note, page.EntryID) {
			paths[page.Source] = true
		}
	}
	limit := min(6000, max(1024, t.inputLimit/12))
	var related []map[string]any
	for _, source := range t.catalog {
		path, _ := source["path"].(string)
		relevant := paths[path] || path != "" && strings.Contains(cp.Note, path)
		for current := range paths {
			if dir := filepath.Dir(path); dir != "." && strings.HasPrefix(current, dir+string(filepath.Separator)) {
				relevant = true
			}
		}
		if !relevant {
			continue
		}
		entry := map[string]any{}
		for _, key := range []string{"path", "index", "workflow_id", "summary", "candidates", "records_by_kind", "gaps"} {
			if value, ok := source[key]; ok {
				entry[key] = value
			}
		}
		entry["related_records_omitted"] = false
		entry["related_records"] = []map[string]any{}
		encoded, _ := json.Marshal(append(related, entry))
		if len(encoded) > limit {
			// Keep actionable routes even when gap descriptions are very large.
			delete(entry, "gaps")
			delete(entry, "records_by_kind")
			entry["details_omitted"] = true
			encoded, _ = json.Marshal(append(related, entry))
		}
		if len(encoded) <= limit {
			// Only expose existing relationships for the current task; the full
			// directory remains available when more context is needed.
			episodes, _ := source["related_runs_and_executions"].([]map[string]any)
			var routes []map[string]any
			for _, episode := range episodes {
				var id string
				raw, _ := json.Marshal(episode["task_id"])
				_ = json.Unmarshal(raw, &id)
				if !tasks[id] {
					continue
				}
				route := map[string]any{"task_id": id, "read": episode["read"]}
				for _, key := range []string{"reference", "workflow_id", "subtask_id", "run_id", "execution_id", "name", "version", "operation", "skill_name", "skill_version", "origin_id"} {
					if value, ok := episode[key]; ok {
						route[key] = value
					}
				}
				entry["related_records"] = append(routes, route)
				encoded, _ = json.Marshal(append(related, entry))
				if len(encoded) > limit {
					// Keep the read route when optional identity needs the full index.
					route = map[string]any{"task_id": id, "read": episode["read"], "identity_omitted": true}
					entry["related_records"] = append(routes, route)
					encoded, _ = json.Marshal(append(related, entry))
				}
				if len(encoded) > limit {
					entry["related_records"] = routes
					entry["related_records_omitted"] = true
					break
				}
				routes = append(routes, route)
			}
			related = append(related, entry)
		}
	}
	var ranges []map[string]any
	for i := len(cp.ReadPages) - 1; i >= 0; i-- {
		page := cp.ReadPages[i]
		if !paths[page.Source] {
			continue
		}
		entry := map[string]any{"source": page.Source, "entry_id": page.EntryID, "start": page.Start, "end": page.End}
		if page.Next != nil {
			read := memoryReadArgs{Action: "read", Path: page.Source, Offset: *page.Next}
			if page.Source == "MEMORY.md" {
				read.EntryID = page.EntryID
			} else if t.sources[page.Source].evidence != nil {
				read.Reference = page.EntryID
			}
			entry["next_read"] = read
		}
		encoded, _ := json.Marshal(append(ranges, entry))
		if len(encoded) <= limit {
			ranges = append(ranges, entry)
		}
	}
	sources := map[string]any{"related": related, "omitted": len(t.catalog) - len(related), "read": memoryReadArgs{Action: "read", Path: "sources.md"}}
	if _, exists := t.sources["history/summaries"]; exists {
		sources["history_search"] = memoryReadArgs{Action: "search", Path: "history/summaries"}
	}
	return sources,
		map[string]any{"delivered_ranges": ranges, "omitted": len(cp.ReadPages) - len(ranges), "read": memoryReadArgs{Action: "read", Path: "read-progress.json"}}
}

// Input projections contain no persistence or provider operations. Both a
// proposed draft and the active state go through this same renderer.
type memoryInputState struct {
	receipts                       []string
	feedback, rejected, saveReason string
	mustSave                       bool
}
type memoryPreparedInput struct {
	messages    []*kernel.Message
	sources     map[string]memorySource
	batch       []memory.Page
	batchEnd    memoryPosition
	reviewPages []memory.Page
	reviewNext  []memoryReadArgs
	state       memoryInputState
}

func (t *memoryTask) inputState() memoryInputState {
	return memoryInputState{receipts: t.receipts, feedback: t.feedback, rejected: t.rejected, mustSave: t.mustSave, saveReason: t.saveReason}
}
func (t *memoryTask) prepareInput(cp memoryCheckpoint, state memoryInputState) (memoryPreparedInput, error) {
	prepared, err := t.renderInput(cp, state)
	if err != nil {
		return prepared, err
	}
	size, err := kernel.BoundedModelInputSize(prepared.messages, t.tools)
	if err != nil {
		return prepared, err
	}
	if size > t.inputLimit {
		return prepared, fmt.Errorf("memory draft/index or required evidence exceeds input budget: %d/%d", size, t.inputLimit)
	}
	receiptBytes := 0
	for _, receipt := range state.receipts {
		receiptBytes += len(receipt)
	}
	remaining := max(0, cp.TokenLimit-cp.Tokens-cp.UnknownTokens)
	if cp.CallLimit-cp.Calls < 2 || size+memoryInputHeadroom+t.outputLimit > remaining/2 {
		state.saveReason = "stage_budget"
	} else if state.mustSave || receiptBytes >= 2*min(20000, t.inputLimit/4) {
		state.saveReason = "segment_full"
	} else {
		state.saveReason = ""
	}
	if state.saveReason != "" {
		state.mustSave = true
	}
	prepared, err = t.renderInput(cp, state)
	if err != nil {
		return prepared, err
	}
	size, err = kernel.BoundedModelInputSize(prepared.messages, t.tools)
	if err != nil {
		return prepared, err
	}
	if size > t.inputLimit {
		return prepared, fmt.Errorf("memory input including save state exceeds budget: %d/%d", size, t.inputLimit)
	}
	return prepared, nil
}
func (t *memoryTask) applyInput(prepared memoryPreparedInput) {
	t.sources = prepared.sources
	t.batch, t.batchEnd = prepared.batch, prepared.batchEnd
	t.reviewPages, t.reviewNext = prepared.reviewPages, prepared.reviewNext
	t.mustSave, t.saveReason = prepared.state.mustSave, prepared.state.saveReason
}
func (t *memoryTask) input() ([]*kernel.Message, error) {
	prepared, err := t.renderInput(t.cp, t.inputState())
	if err == nil {
		t.applyInput(prepared)
	}
	return prepared.messages, err
}
func (t *memoryTask) modelInput(_ context.Context, original []*kernel.Message, tools []*kernel.ToolInfo, limit int) ([]*kernel.Message, error) {
	t.inputLimit, t.tools = limit, tools
	t.system = nil
	for _, m := range original {
		if m != nil && m.Role == "system" {
			t.system = append(t.system, m)
		}
	}
	prepared, err := t.prepareInput(t.cp, t.inputState())
	if err == nil {
		t.applyInput(prepared)
	}
	return prepared.messages, err
}

func (t *memoryTask) afterModel(context.Context) error {
	t.delivered = len(t.receipts)
	t.inputDelivered = true
	// Feedback describes the previous attempt, not every subsequent operation.
	// New tool failures below will supply their own feedback for the next call.
	t.feedback, t.rejected = "", ""
	return nil
}

type memoryReadArgs struct {
	Action    string `json:"action"`
	Path      string `json:"path"`
	Reference string `json:"reference,omitempty"`
	EntryID   string `json:"entry_id,omitempty"`
	Query     string `json:"query,omitempty"`
	Kind      string `json:"kind,omitempty"`
	Offset    int    `json:"offset,omitempty"`
	Limit     int    `json:"limit,omitempty"`
}

// The model copies one locator; source/record distinctions stay inside this
// module. URL escaping preserves native IDs without another lookup registry.
type memoryReadRequest struct {
	Action string `json:"action"`
	Target string `json:"target"`
	Query  string `json:"query,omitempty"`
	Kind   string `json:"kind,omitempty"`
	Offset int    `json:"offset,omitempty"`
	Limit  int    `json:"limit,omitempty"`
}

func (a memoryReadArgs) MarshalJSON() ([]byte, error) {
	fragment := a.Reference
	if a.Path == "MEMORY.md" {
		fragment = a.EntryID
	}
	target := (&url.URL{Path: a.Path, Fragment: fragment}).String()
	return json.Marshal(memoryReadRequest{Action: a.Action, Target: target, Query: a.Query, Kind: a.Kind, Offset: a.Offset, Limit: a.Limit})
}

func (a *memoryReadArgs) UnmarshalJSON(data []byte) error {
	var request memoryReadRequest
	if err := decodeMemoryJSON(string(data), &request); err != nil {
		return err
	}
	u, err := url.Parse(request.Target)
	if err != nil || u.Scheme != "" || u.Host != "" || u.User != nil || u.Opaque != "" || u.RawQuery != "" || u.ForceQuery || u.Path == "" {
		return errors.New("target must be a locator returned by this task's sources or search")
	}
	*a = memoryReadArgs{Action: request.Action, Path: u.Path, Query: request.Query, Kind: request.Kind, Offset: request.Offset, Limit: request.Limit}
	if u.Path == "MEMORY.md" {
		a.EntryID = u.Fragment
	} else {
		a.Reference = u.Fragment
	}
	return nil
}

type memorySubmitArgs struct {
	BatchID       string              `json:"batch_id,omitempty"`
	Upserts       []memory.DraftEntry `json:"upserts"`
	RemoveIDs     []string            `json:"remove_ids,omitempty"`
	Summary       *string             `json:"summary,omitempty"`
	NavigationIDs *[]string           `json:"navigation_ids,omitempty"`
	Note          string              `json:"note,omitempty"`
	CompleteBatch bool                `json:"complete_batch"`
	Done          bool                `json:"done"`
}

type memoryTaskTool struct {
	task   *memoryTask
	submit bool
}

func (t *memoryTaskTool) Def() tool.Definition {
	if t.submit {
		navigationParameter := ""
		if t.task.phase == "memory_consolidate" {
			navigationParameter = `"navigation_ids":{"type":"array","items":{"type":"string"},"uniqueItems":true},`
		}
		return tool.Definition{Name: "memory.submit", Namespace: "memory", Description: "原子保存条目变更与进度，结束本段并释放回执。complete_batch 只表示当前已提供范围是否处理完；处理完可设 true、done=false，last_batch=false 或后续批次问题不阻止推进。仅当前范围仍有具体缺口时设 false，并在 note 区分当前缺口、后续事项及续读位置。done=true 仅用于所有批次完成且整体问题已解决或有依据地限定。整合变更先 done=false 保存；后续输入的 saved_review 提供实际草稿和相关来源摘要，检查后才以无变更 done=true 完成；review_remaining=true 须先 done=false 保存以接收下一页；抽取须有非空累计 summary。整合仅提交有序 navigation_ids；省略保留选择，[] 清空，撤回条目自动移出推荐。navigation 是从已保存 topic/conditions 生成的只读导航；超预算须减少推荐，不能截断条件。完成具体核验或候选处置即可保存，不必等 must_save。删除需说明依据；不能依赖同轮新读取。", Annotations: tool.Annotations{Risk: tool.RiskLow}, ParametersJSON: `{"type":"object","properties":{"batch_id":{"type":"string"},"upserts":{"type":"array","items":{"type":"object","properties":{"id":{"type":"string"},"topic":{"type":"string"},"conditions":{"type":"string"},"experience":{"type":"string"},"evidence":{"type":"array","items":{"type":"string"}}},"required":["id","topic","conditions","experience","evidence"],"additionalProperties":false}},"remove_ids":{"type":"array","items":{"type":"string"}},"summary":{"type":"string"},` + navigationParameter + `"note":{"type":"string"},"complete_batch":{"type":"boolean"},"done":{"type":"boolean"}},"required":["upserts","complete_batch","done"],"additionalProperties":false}`}
	}
	return tool.Definition{Name: "memory.files", Namespace: "memory", Description: "只读本次固定项目材料。复制 sources、搜索结果或 batch_next_reads 返回的完整 target，不拼路径或引用。read 读取记录/摘要/草稿，集合 target 返回可读目录；search 在集合内按 query 的全部关键词和可选 kind 搜索，空 query 可列出来源。offset 沿返回 next 续读，limit 限制完整回执字符数。history/summaries 可按需搜索旧摘要，不强制每轮检索；摘要定位符不是原始证据。目录和预览不表示已核验，must_save 时仅可提交。", Annotations: tool.Annotations{Risk: tool.RiskLow, Idempotent: true}, ParametersJSON: `{"type":"object","properties":{"action":{"type":"string","enum":["read","search"]},"target":{"type":"string"},"kind":{"type":"string"},"query":{"type":"string"},"offset":{"type":"integer","minimum":0},"limit":{"type":"integer","minimum":0}},"required":["action","target"],"additionalProperties":false}`}
}

func (t *memoryTaskTool) Run(ctx context.Context, args string) (result string, err error) {
	defer func() {
		if err != nil {
			message := []rune(err.Error())
			if len(message) > 1000 {
				message = message[:1000]
			}
			t.task.feedback = string(message)
			if ctx.Err() == nil && !t.task.cp.Done {
				// One corrective provider attempt, not another unbounded agent loop.
				t.task.limitCorrection(1)
				err = errors.Join(err, t.task.save())
			}
		}
	}()
	if err = ctx.Err(); err != nil {
		return "", err
	}
	if t.task.cp.Done {
		return "", errors.New("memory stage already completed")
	}
	if t.submit {
		t.task.submissions++
		var input memorySubmitArgs
		if err = decodeMemoryJSON(args, &input); err == nil {
			err = t.task.submit(input)
		}
		if err != nil {
			t.task.rejected = ""
			if len(args) <= min(16000, t.task.inputLimit/4) {
				t.task.rejected = args
				messages, inputErr := t.task.input()
				size, sizeErr := kernel.BoundedModelInputSize(messages, t.task.tools)
				if inputErr != nil || sizeErr != nil || size+memoryInputHeadroom > t.task.inputLimit || !t.task.canAffordCalls(size+memoryInputHeadroom, 1) {
					t.task.rejected = ""
				}
			}
			return "", err
		}
		return tool.OKResult(map[string]any{"saved": true, "done": t.task.cp.Done, "revision": t.task.cp.Revision})
	}
	if t.task.mustSave {
		return "", errors.New("读取未执行、没有返回新证据：must_save=true 只要求保存，不表示任务完成或来源没有证据。把本次仍必要的问题和读取参数记入 note，先以 complete_batch=false、done=false 提交，下一段继续；不能把本次拒绝当作未确认的依据结束任务")
	}
	var input memoryReadArgs
	if err = decodeMemoryJSON(args, &input); err != nil {
		return "", err
	}
	result, err = t.task.read(input)
	if err != nil {
		return "", err
	}
	// Admission is bounded against the exact next input, with room for errors.
	encoded, _ := json.Marshal(map[string]any{"arguments": input, "result": json.RawMessage(result)})
	for _, prior := range t.task.receipts {
		if prior == string(encoded) {
			return result, nil
		}
	}
	t.task.receipts = append(t.task.receipts, string(encoded))
	messages, inputErr := t.task.input()
	size, sizeErr := kernel.BoundedModelInputSize(messages, t.task.tools)
	if inputErr != nil || sizeErr != nil || size+memoryInputHeadroom > t.task.inputLimit || !t.task.canAffordCalls(size+memoryInputHeadroom, 1) {
		t.task.receipts = t.task.receipts[:len(t.task.receipts)-1]
		t.task.mustSave = true
		t.task.saveReason = "segment_full"
		t.task.feedback = "读取未送达：先用 memory.submit 保存已核验进展与未解决事项，再继续读取；不能将未返回原文视为已核验。"
		return "", errors.New(t.task.feedback)
	}
	if !t.task.mustSave {
		t.task.cp.FinalCallLimit = 0
	}
	return result, nil
}

func (t *memoryTask) read(args memoryReadArgs) (string, error) {
	return t.readState(t.cp, t.sources, args)
}
func (t *memoryTask) readState(cp memoryCheckpoint, sources map[string]memorySource, args memoryReadArgs) (string, error) {
	if args.Offset < 0 {
		return "", errors.New("offset must be nonnegative")
	}
	if args.Limit < 0 {
		return "", errors.New("limit must be nonnegative")
	}
	if args.Action != "read" && args.Action != "search" {
		return "", errors.New("only read/search are supported")
	}
	limit := min(t.readLimit, max(1024, t.inputLimit/12))
	if args.Limit > 0 {
		limit = min(limit, args.Limit)
	}
	if args.Path == "MEMORY.md" {
		if args.Action != "read" || args.Reference != "" {
			return "", errors.New("draft supports read by entry_id")
		}
		entries := cp.Entries
		if args.EntryID != "" {
			entries = nil
			for _, entry := range cp.Entries {
				if entry.ID == args.EntryID {
					entries = []memory.DraftEntry{entry}
					break
				}
			}
			if len(entries) == 0 {
				return "", errors.New("unknown draft entry")
			}
		}
		body, err := memory.RenderEntries(entries, t.allowed)
		if err != nil {
			return "", err
		}
		return memory.PageResult(memory.Page{Source: args.Path, EntryID: args.EntryID}, body, args.Offset, limit)
	}
	source, ok := sources[args.Path]
	if !ok {
		return "", errors.New("target is absent from this fixed project; copy a locator from sources.related or read target=sources.md")
	}
	if args.EntryID != "" {
		return "", errors.New("entry_id is only valid for MEMORY.md")
	}
	if source.load != nil {
		loaded, err := source.load()
		if err != nil {
			return "", fmt.Errorf("source %s unavailable: %w", args.Path, err)
		}
		source = loaded
		sources[args.Path] = source
	}
	return source.read(args, limit)
}

func (s *Service) runMemoryTask(ctx context.Context, t *memoryTask, record *memory.Record, records []memory.Record) error {
	registry := tool.NewRegistry()
	var defs []tool.Definition
	for _, submit := range []bool{false, true} {
		item := &memoryTaskTool{task: t, submit: submit}
		if err := registry.Register(item); err != nil {
			return err
		}
		defs = append(defs, item.Def())
	}
	adapted, err := kernel.AdaptTools(defs, tool.NewExecutor(registry, tool.ExecutorOptions{Logger: s.logger, SerialNamespaces: []string{"memory"}}))
	if err != nil {
		return err
	}
	ctx = context.WithValue(ctx, memoryTaskKey{}, t)
	instruction := memory.ExtractionPrompt
	if t.phase == "memory_consolidate" {
		instruction = memory.ConsolidationPrompt
	}
	prepared, err := s.prepareMemoryModel(ctx, record.SessionID, t.workflowID, t.phase, instruction, adapted)
	if err != nil {
		return err
	}
	config := prepared.request("", "").Model
	config["instruction"] = prepared.instruction
	config["read_limit"] = t.readLimit
	config["summary_limit"] = t.summaryLimit
	t.cp.Config = config
	t.cp.TokenLimit = s.memory.maxTotalTokens
	t.cp.CallLimit = prepared.maxTurns
	for i := len(records) - 1; i >= 0; i-- {
		old := records[i]
		if old.ID == record.ID || !sameMemoryInput(old, *record) {
			continue
		}
		// A completed attempt supersedes earlier failures for this input.
		if old.Result == "success" {
			break
		}
		root := s.memory.files.OutputRoot
		parent := old.WorkflowID
		if t.phase == "memory_consolidate" {
			root = s.memory.files.Root
			parent = filepath.Join(old.ProjectID, "runs")
		}
		name := old.ID
		if old.Result != "success" {
			name = ".pending-" + name
		}
		body, readErr := memory.Read(root, filepath.Join(parent, name, "checkpoint.json"))
		if errors.Is(readErr, os.ErrNotExist) && name != old.ID {
			body, readErr = memory.Read(root, filepath.Join(parent, old.ID, "checkpoint.json"))
		}
		if errors.Is(readErr, os.ErrNotExist) {
			continue
		}
		if readErr != nil {
			return readErr
		}
		var saved memoryCheckpoint
		if err := decodeMemoryJSON(body, &saved); err != nil {
			return fmt.Errorf("invalid memory checkpoint: %w", err)
		}
		if !sameMemoryInput(saved.Record, *record) {
			continue
		}
		if sameMemoryJSON(saved.Config, config) {
			if saved.Position.Item < 0 || saved.Position.Item > len(t.required) || saved.Position.Offset < 0 {
				return errors.New("checkpoint cursor is invalid")
			}
			if saved.Position.Item == len(t.required) {
				if saved.Position.Offset != 0 {
					return errors.New("completed checkpoint has a nonzero offset")
				}
			} else if saved.Done || saved.Position.Offset > utf8.RuneCountInString(t.required[saved.Position.Item].Body) {
				return errors.New("checkpoint completion or source offset is invalid")
			}
			if _, err := memory.RenderEntries(saved.Entries, t.allowed); err != nil {
				return err
			}
			t.cp = saved
		} else {
			// Invalidate draft progress, not spending. Use the newest checkpoint even
			// when an older one matches this config, so counters cannot move backwards.
			t.cp.Calls, t.cp.Tokens, t.cp.UnknownTokens = saved.Calls, saved.Tokens, saved.UnknownTokens
			t.cp.TokenLimit, t.cp.CallLimit, t.cp.BudgetBlocked = saved.TokenLimit, saved.CallLimit, saved.BudgetBlocked
			t.cp.FinalCallLimit = saved.FinalCallLimit
		}
		// Explicit retry grants another window only when the previous one was
		// exhausted. Cumulative counters are never reset by wakeups or retries.
		t.cp.ResumedFrom = old.ID
		if record.RetryGroup != old.RetryGroup {
			if saved.BudgetBlocked {
				t.cp.TokenLimit += s.memory.maxTotalTokens
				calls := prepared.maxTurns
				if calls <= 0 {
					calls = 20
				}
				t.cp.CallLimit += calls
			}
			t.cp.BudgetBlocked = false
			t.cp.FinalCallLimit = 0
		}
		break
	}

	if s.memory.maxTotalTokens > t.cp.TokenLimit {
		t.cp.FinalCallLimit = 0
		t.cp.BudgetBlocked = false
	}
	t.cp.TokenLimit = max(t.cp.TokenLimit, s.memory.maxTotalTokens)
	t.cp.Record = *record
	t.inputLimit = prepared.inputBytes
	t.outputLimit = prepared.outputTokens
	if t.cp.CallLimit <= 0 {
		t.cp.CallLimit = 20
	}
	if err := t.save(); err != nil {
		return err
	}
	for !t.cp.Done {
		if err := ctx.Err(); err != nil {
			return err
		}
		revision := t.cp.Revision
		submissions := t.submissions
		err := s.invokeMemory(ctx, prepared, record, []*kernel.Message{{Role: "user", Content: "继续本次固定输入的记忆任务；通过 memory.submit 保存进度或完成。"}}, func() error {
			t.cp.Record = *record
			if err := t.save(); err != nil {
				return err
			}
			file := "extraction.md"
			if t.phase == "memory_consolidate" {
				file = "consolidation.md"
			}
			return memory.SaveRecord(t.directory, file, *record)
		})
		if err != nil {
			return err
		}
		if t.cp.Revision == revision && t.submissions == submissions {
			return errors.New("memory task ended without a structured submission")
		}
	}
	return nil
}

func sortMemoryMaterials(items []memoryMaterial) {
	sort.SliceStable(items, func(i, j int) bool { return items[i].TaskID < items[j].TaskID })
}
