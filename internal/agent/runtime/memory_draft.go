// Copyright 2026 InsightOS
// SPDX-License-Identifier: Apache-2.0
package runtime

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"insightos.cn/semantic-framework/internal/memory"
	"insightos.cn/semantic-framework/internal/store"
)

// Draft and progress commit together. Source reads never mutate this state.
func (t *memoryTask) save() error {
	body, err := json.Marshal(t.cp)
	if err != nil {
		return err
	}
	return memory.WriteAtomic(filepath.Join(t.directory, "checkpoint.json"), []byte(store.RedactSpanIO(string(body))))
}

func (t *memoryTask) submit(input memorySubmitArgs) error {
	if !t.inputDelivered {
		return errors.New("current batch has not reached the model")
	}
	if len(t.receipts) > t.delivered {
		return errors.New("new evidence has not reached the model; inspect it before submitting")
	}
	if input.BatchID != "" && input.BatchID != fmt.Sprintf("%d:%d", t.cp.Position.Item, t.cp.Position.Offset) {
		return errors.New("stale batch_id")
	}
	if len(input.RemoveIDs) > 0 && strings.TrimSpace(input.Note) == "" {
		return errors.New("removal requires a reason and evidence in note")
	}
	if len(input.Note) > 8192 {
		return errors.New("progress note exceeds 8192 bytes; retain only unresolved facts and references")
	}
	next := t.cp
	next.ReadPages = append([]memory.Page(nil), t.cp.ReadPages...)
	next.Review = slices.Clone(t.reviewNext)
	var err error
	next.Entries, err = memory.UpdateDraft(t.cp.Entries, input.Upserts, input.RemoveIDs, t.allowed)
	if err != nil {
		return err
	}
	if input.Summary != nil {
		next.Summary = *input.Summary
	}
	if len(next.Summary) > 16000 {
		return errors.New("cumulative rollout summary exceeds 16000 bytes; condense process details, preserve outcomes and gaps")
	}
	if input.NavigationIDs != nil && t.phase != "memory_consolidate" {
		return errors.New("navigation_ids is only valid for consolidation")
	}
	if t.phase == "memory_consolidate" {
		next.NavigationIDs = []string{}
		if input.NavigationIDs != nil {
			next.NavigationIDs = append(next.NavigationIDs, (*input.NavigationIDs)...)
		} else {
			for _, id := range t.cp.NavigationIDs {
				if !slices.Contains(input.RemoveIDs, id) {
					next.NavigationIDs = append(next.NavigationIDs, id)
				}
			}
		}
		next.Navigation, err = memory.RenderNavigation(next.Entries, next.NavigationIDs, t.summaryLimit)
		if err != nil {
			return err
		}
		t.queueReview(&next)
	}
	next.Note = input.Note
	if input.CompleteBatch {
		next.Position = t.batchEnd
	}
	if input.Done {
		if next.Position.Item != len(t.required) {
			return errors.New("required input batches remain; save progress and continue")
		}
		if t.phase == "memory_extract" && strings.TrimSpace(next.Summary) == "" {
			return errors.New("extraction requires a nonempty cumulative summary")
		}
		if t.phase == "memory_consolidate" {
			if len(next.Review) > 0 {
				return errors.New("saved draft review remains; inspect saved_review and save with done=false to receive the next page")
			}
			if len(next.Entries) > 0 && (!sameMemoryJSON(next.Entries, t.cp.Entries) || next.Navigation != t.cp.Navigation) {
				return errors.New("changed consolidation draft must be saved with done=false; inspect the saved entries and navigation before finalizing without further changes")
			}
			body, err := memory.RenderEntries(next.Entries, t.allowed)
			if err != nil {
				return err
			}
			if body == "" {
				body = "暂无可复用经验。"
			}
			if err := memory.Validate(body, next.Navigation, t.allowed, t.summaryLimit); err != nil {
				return err
			}
		}
	}
	for _, page := range t.batch {
		recordMemoryRead(&next, page)
	}
	for _, page := range t.reviewPages {
		recordMemoryRead(&next, page)
	}
	for _, receipt := range t.receipts[:t.delivered] {
		var value struct {
			Result memory.Page `json:"result"`
		}
		if json.Unmarshal([]byte(receipt), &value) == nil && value.Result.Source != "" {
			recordMemoryRead(&next, value.Result)
		}
	}
	if !sameMemoryJSON(t.cp.Entries, next.Entries) {
		previousEntries := make(map[string]memory.DraftEntry, len(t.cp.Entries))
		for _, entry := range t.cp.Entries {
			previousEntries[entry.ID] = entry
		}
		unchanged := make(map[string]bool, len(next.Entries))
		for _, entry := range next.Entries {
			old, exists := previousEntries[entry.ID]
			unchanged[entry.ID] = exists && sameMemoryJSON(old, entry)
		}
		// Invalidate after merging receipts, which still describe the pre-save draft.
		next.ReadPages = slices.DeleteFunc(next.ReadPages, func(page memory.Page) bool {
			return page.Source == "draft/index" || page.Source == "MEMORY.md" && !unchanged[page.EntryID]
		})
	}
	if !input.Done && sameMemoryJSON(t.cp, next) {
		return errors.New("submission made no change; complete if finished, otherwise update the unresolved work or inspect new evidence")
	}

	if !input.Done {
		// Validate the post-save input without exposing an uncommitted draft or
		// changing the live source index. Final submissions need no further call.
		if _, err := t.prepareInput(next, memoryInputState{}); err != nil {
			return fmt.Errorf("submission cannot fit the next input; shorten summary, note or navigation: %w", err)
		}
	}
	next.Done = input.Done
	next.FinalCallLimit = 0
	next.Revision++
	previous := t.cp
	t.cp = next
	if err := t.save(); err != nil {
		t.cp = previous
		return err
	}
	t.receipts = nil
	t.delivered = 0
	t.inputDelivered = false
	t.reviewPages, t.reviewNext = nil, nil
	t.mustSave = false
	t.saveReason = ""
	t.feedback = ""
	t.rejected = ""
	return nil
}

func recordMemoryRead(cp *memoryCheckpoint, page memory.Page) {
	for _, old := range cp.ReadPages {
		if old.Source == page.Source && old.EntryID == page.EntryID && old.Start == page.Start && old.End == page.End {
			return
		}
	}
	page.Body = ""
	cp.ReadPages = append(cp.ReadPages, page)
}
