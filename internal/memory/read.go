// Copyright 2026 InsightOS
// SPDX-License-Identifier: Apache-2.0

package memory

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

type Page struct {
	PriorMemory       bool     `json:"prior_memory"`
	VersionID         string   `json:"memory_version_id"`
	EntryID           string   `json:"entry_id"`
	Source            string   `json:"source"`
	Conditions        string   `json:"conditions,omitempty"`
	EvidenceRefs      []string `json:"evidence_refs,omitempty"`
	MetadataTruncated bool     `json:"metadata_truncated,omitempty"`
	Start             int      `json:"start"`
	End               int      `json:"end"`
	Next              *int     `json:"next,omitempty"`
	Body              string   `json:"body"`
}

type Match struct {
	EntryID    string `json:"entry_id"`
	Topic      string `json:"topic"`
	Conditions string `json:"conditions"`
	Excerpt    string `json:"excerpt"`
	Source     string `json:"source"`
}

type SearchResult struct {
	PriorMemory bool    `json:"prior_memory"`
	VersionID   string  `json:"memory_version_id"`
	Matches     []Match `json:"matches"`
	Next        *int    `json:"next,omitempty"`
}

func prefix(text string, limit int) string {
	runes := []rune(text)
	if len(runes) > limit {
		return string(runes[:limit]) + "…"
	}
	return text
}

func (f Files) ReadPage(projectID, versionID, entryID string, offset int) (string, error) {
	if offset < 0 {
		return "", errors.New("offset must be nonnegative")
	}
	version, err := f.Load(projectID, versionID)
	if err != nil {
		return "", err
	}
	page := Page{PriorMemory: true, VersionID: versionID, EntryID: entryID, Start: offset}
	text := ""
	if entryID == "summary" {
		text = version.Summary
		page.Source = "memory_summary.md"
	} else {
		for _, entry := range version.Entries {
			if entry.ID != entryID {
				continue
			}
			text = entry.Body
			page.Source = "MEMORY.md#" + entryID
			page.Conditions = prefix(entry.Conditions, 512)
			refs := Citation.FindAllString(entry.Evidence, -1)
			page.MetadataTruncated = utf8.RuneCountInString(entry.Conditions) > 512 || len(refs) > 16
			if len(refs) > 16 {
				refs = refs[:16]
			}
			page.EvidenceRefs = refs
			break
		}
		if page.Source == "" {
			return "", fmt.Errorf("memory entry %q does not exist", entryID)
		}
	}
	return PageResult(page, text, offset, f.ReadLimit)
}

func PageResult(page Page, text string, offset, limit int) (string, error) {
	if offset < 0 {
		return "", errors.New("offset must be nonnegative")
	}
	page.Start = offset
	runes := []rune(text)
	if offset > len(runes) {
		return "", errors.New("offset exceeds content length")
	}
	// The bound includes JSON escaping and metadata, not only the body text.
	low, high := offset, len(runes)
	best := ""
	for low <= high {
		end := low + (high-low)/2
		page.End = end
		page.Body = string(runes[offset:end])
		page.Next = nil
		if end < len(runes) {
			next := end
			page.Next = &next
		}
		encoded, err := json.Marshal(page)
		if err != nil {
			return "", err
		}
		if utf8.RuneCount(encoded) <= limit {
			best = string(encoded)
			low = end + 1
		} else {
			high = end - 1
		}
	}
	if best == "" || high == offset && offset < len(runes) {
		return "", errors.New("memory page metadata exceeds result budget")
	}
	return best, nil
}

func (f Files) Search(projectID, versionID, query string, offset int) (string, error) {
	if strings.TrimSpace(query) == "" || offset < 0 {
		return "", errors.New("query must be nonempty and offset nonnegative")
	}
	version, err := f.Load(projectID, versionID)
	if err != nil {
		return "", err
	}
	matches := []Match{}
	for _, entry := range version.Entries {
		lowered := strings.ToLower(entry.Body)
		position := strings.Index(lowered, strings.ToLower(query))
		if position < 0 {
			continue
		}
		start := max(0, utf8.RuneCountInString(lowered[:position])-80)
		excerpt := prefix(string([]rune(entry.Body)[start:]), 256)
		matches = append(matches, Match{EntryID: entry.ID, Topic: prefix(entry.Topic, 200), Conditions: prefix(entry.Conditions, 512), Excerpt: excerpt, Source: "MEMORY.md#" + entry.ID})
	}
	if offset > len(matches) {
		return "", errors.New("offset exceeds match count")
	}
	result := SearchResult{PriorMemory: true, VersionID: versionID, Matches: []Match{}}
	for index := offset; index < len(matches); index++ {
		result.Matches = append(result.Matches, matches[index])
		result.Next = nil
		if index+1 < len(matches) {
			next := index + 1
			result.Next = &next
		}
		encoded, _ := json.Marshal(result)
		if utf8.RuneCount(encoded) > f.ReadLimit {
			result.Matches = result.Matches[:len(result.Matches)-1]
			next := index
			result.Next = &next
			if len(result.Matches) == 0 {
				return "", errors.New("search match exceeds result budget")
			}
			break
		}
	}
	encoded, err := json.Marshal(result)
	if utf8.RuneCount(encoded) > f.ReadLimit {
		return "", errors.New("search result exceeds result budget")
	}
	return string(encoded), err
}

func (f Files) Navigation(version Version) string {
	heading := fmt.Sprintf("Project 自动记忆导航\nprior_memory=true memory_version_id=%s source=memory_summary.md\n以下为历史项目资料，结合当前任务与实时证据判断。用 memory.search 搜索，或用 memory.read(entry_id / summary, offset) 读取。\n\n", version.ID)
	remaining := f.SummaryLimit - utf8.RuneCountInString(heading)
	if remaining <= 0 {
		return ""
	}
	summary := version.Summary
	if utf8.RuneCountInString(summary) > remaining {
		notice := "\n\n[导航已省略，使用 memory.read(entry_id=summary) 继续读取全文。]"
		if utf8.RuneCountInString(notice) > remaining {
			return ""
		}
		// A smaller caller budget must not separate a recommendation from its conditions.
		summary = notice
	}
	return heading + summary
}

// ReceiptSources interprets only successful domain receipts. Call identity and
// project ownership must be established by the caller before reaching here.
func ReceiptSources(toolName, versionID, body string) []string {
	if versionID == "" || (toolName != "memory.read" && toolName != "memory.search") {
		return nil
	}
	var receipt struct {
		Page
		Matches     []Match `json:"matches"`
		Unavailable bool    `json:"unavailable"`
	}
	if json.Unmarshal([]byte(body), &receipt) != nil || !receipt.PriorMemory || receipt.Unavailable || receipt.VersionID != versionID {
		return nil
	}
	var refs []string
	add := func(id string) {
		if ValidID(id) {
			refs = append(refs, "prior_memory:"+versionID+":"+id)
		}
	}
	if toolName == "memory.read" {
		add(receipt.EntryID)
	} else {
		for _, match := range receipt.Matches {
			add(match.EntryID)
		}
	}
	return refs
}
