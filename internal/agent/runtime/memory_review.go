// Copyright 2026 InsightOS
// SPDX-License-Identifier: Apache-2.0
package runtime

import (
	"encoding/json"
	"errors"
	"slices"

	"insightos.cn/semantic-framework/internal/memory"
)

// Review only changed/newly recommended entries and their existing source
// summaries. The checkpoint stores locators, not another copy of the evidence.
func (t *memoryTask) queueReview(next *memoryCheckpoint) {
	if len(next.Entries) == 0 {
		next.Review = nil
		return
	}
	old := map[string]memory.DraftEntry{}
	for _, e := range t.cp.Entries {
		old[e.ID] = e
	}
	current := map[string]bool{}
	refs := map[string]bool{}
	add := func(route memoryReadArgs) {
		next.Review = slices.DeleteFunc(next.Review, func(r memoryReadArgs) bool {
			return r.Path == route.Path && r.EntryID == route.EntryID && r.Reference == route.Reference
		})
		next.Review = append(next.Review, route)
	}
	for _, e := range next.Entries {
		current[e.ID] = true
		before, exists := old[e.ID]
		newlyRecommended := slices.Contains(next.NavigationIDs, e.ID) && !slices.Contains(t.cp.NavigationIDs, e.ID)
		if exists && sameMemoryJSON(before, e) && !newlyRecommended {
			continue
		}
		add(memoryReadArgs{Action: "read", Path: "MEMORY.md", EntryID: e.ID})
		for _, evidence := range e.Evidence {
			for _, ref := range memory.Citation.FindAllString(evidence, -1) {
				refs[ref] = true
			}
		}
	}
	next.Review = slices.DeleteFunc(next.Review, func(r memoryReadArgs) bool { return r.Path == "MEMORY.md" && r.EntryID != "" && !current[r.EntryID] })
	removed := false
	for id := range old {
		removed = removed || !current[id]
	}
	if removed || len(next.Entries) > 0 && next.Navigation != t.cp.Navigation {
		add(memoryReadArgs{Action: "read", Path: "draft/index"})
	}
	for _, source := range t.catalog {
		path, _ := source["path"].(string)
		summary, _ := source["summary"].(string)
		if summary == "" {
			continue
		}
		for _, e := range t.sources[path].refs {
			if refs["["+e.Kind+":"+e.ID+"]"] {
				add(memoryReadArgs{Action: "read", Path: summary})
				break
			}
		}
	}
}

// Reuse the same reader and bounded pages as explicit reads. A successful
// submission acknowledges delivery; reading a page does not certify its claims.
func (t *memoryTask) reviewFor(cp memoryCheckpoint, sources map[string]memorySource) ([]memory.Page, []memoryReadArgs, error) {
	var pages []memory.Page
	next := slices.Clone(cp.Review)
	remaining := min(12000, t.inputLimit/4)
	for len(next) > 0 && remaining > 512 {
		route := next[0]
		route.Limit = remaining
		var result string
		var err error
		for {
			result, err = t.readState(cp, sources, route)
			if err != nil || len(result) <= remaining {
				break
			}
			route.Limit = route.Limit * remaining / len(result)
		}
		if err != nil {
			if len(pages) > 0 {
				break
			}
			return nil, nil, err
		}
		var page memory.Page
		if err := json.Unmarshal([]byte(result), &page); err != nil {
			return nil, nil, err
		}
		pages = append(pages, page)
		remaining -= len(result)
		if page.Next == nil {
			next = next[1:]
		} else {
			next[0].Offset = *page.Next
		}
	}
	if len(cp.Review) > 0 && len(pages) == 0 {
		return nil, nil, errors.New("saved review cannot fit input budget")
	}
	return pages, next, nil
}
