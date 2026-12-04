// Copyright 2026 InsightOS
// SPDX-License-Identifier: Apache-2.0
package memory

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

// DraftEntry is an internal model/checkpoint contract. Published files retain
// their existing five-field Markdown representation.
type DraftEntry struct {
	ID         string   `json:"id"`
	Topic      string   `json:"topic"`
	Conditions string   `json:"conditions"`
	Experience string   `json:"experience"`
	Evidence   []string `json:"evidence"`
}

// RenderNavigation projects saved fields; selection and their meaning remain
// the model's decision. Never shorten a selected entry's conditions to fit.
func RenderNavigation(entries []DraftEntry, ids []string, limit int) (string, error) {
	byID := make(map[string]DraftEntry, len(entries))
	for _, entry := range entries {
		byID[entry.ID] = entry
	}
	seen := make(map[string]bool, len(ids))
	var blocks []string
	for _, id := range ids {
		entry, ok := byID[id]
		if !ok || seen[id] {
			return "", fmt.Errorf("navigation requires unique existing entry IDs: %s", id)
		}
		seen[id] = true
		blocks = append(blocks, fmt.Sprintf("## %s %s\n适用条件：%s", id, entry.Topic, entry.Conditions))
	}
	navigation := strings.Join(blocks, "\n\n")
	if len(ids) == 0 {
		navigation = "暂无可复用经验。"
		if len(entries) > 0 {
			navigation = "暂无默认推荐经验；可按当前任务搜索历史观察，使用前核对适用条件和证据范围。"
		}
	}
	if utf8.RuneCountInString(navigation) > limit {
		return "", fmt.Errorf("generated navigation exceeds %d characters; select fewer navigation_ids without truncating conditions", limit)
	}
	return navigation, nil
}

func DraftEntries(body string) ([]DraftEntry, error) {
	entries, err := ParseEntries(body)
	if err != nil {
		return nil, err
	}
	result := make([]DraftEntry, 0, len(entries))
	for _, entry := range entries {
		result = append(result, DraftEntry{ID: entry.ID, Topic: entry.Topic, Conditions: entry.Conditions, Experience: entry.experience, Evidence: []string{entry.Evidence}})
	}
	return result, nil
}

func RenderEntries(entries []DraftEntry, allowed map[string]bool) (string, error) {
	var blocks []string
	seen := map[string]bool{}
	for _, entry := range entries {
		if !ValidID(entry.ID) || entry.ID == "summary" || seen[entry.ID] || strings.TrimSpace(entry.Topic) == "" || strings.ContainsAny(entry.Topic, "\r\n") {
			return "", errors.New("entry requires a unique ID and a single-line topic")
		}
		seen[entry.ID] = true
		if strings.TrimSpace(entry.Conditions) == "" || strings.TrimSpace(entry.Experience) == "" || len(entry.Evidence) == 0 {
			return "", fmt.Errorf("entry %s lacks conditions, experience or evidence", entry.ID)
		}
		for _, ref := range entry.Evidence {
			if Citation.FindString(ref) == "" {
				return "", fmt.Errorf("entry %s has an invalid reference", entry.ID)
			}
		}
		body := fmt.Sprintf("## %s %s\n### 适用条件\n%s\n### 经验正文\n%s\n### 证据引用\n%s", entry.ID, entry.Topic, entry.Conditions, entry.Experience, strings.Join(entry.Evidence, "\n"))
		parsed, err := ParseEntries(body)
		if err != nil {
			return "", err
		}
		if len(parsed) != 1 || parsed[0].ID != entry.ID || parsed[0].Conditions != strings.TrimSpace(entry.Conditions) || parsed[0].experience != strings.TrimSpace(entry.Experience) || parsed[0].Evidence != strings.Join(entry.Evidence, "\n") {
			return "", fmt.Errorf("entry %s contains conflicting Markdown section headings", entry.ID)
		}
		if err := ValidateCitations(parsed, allowed); err != nil {
			return "", err
		}
		blocks = append(blocks, body)
	}
	return strings.Join(blocks, "\n\n"), nil
}

func UpdateDraft(entries, upserts []DraftEntry, remove []string, allowed map[string]bool) ([]DraftEntry, error) {
	if _, err := RenderEntries(upserts, allowed); err != nil {
		return nil, err
	}
	next := append([]DraftEntry(nil), entries...)
	removed := map[string]bool{}
	for _, id := range remove {
		if removed[id] {
			return nil, fmt.Errorf("duplicate removal %s", id)
		}
		removed[id] = true
		found := false
		for i, e := range next {
			if e.ID == id {
				next = append(next[:i], next[i+1:]...)
				found = true
				break
			}
		}
		if !found {
			return nil, fmt.Errorf("cannot remove unknown entry %s", id)
		}
	}
	for _, entry := range upserts {
		if removed[entry.ID] {
			return nil, fmt.Errorf("cannot remove and update %s together", entry.ID)
		}
		found := false
		for i, old := range next {
			if old.ID == entry.ID {
				next[i] = entry
				found = true
				break
			}
		}
		if !found {
			if !strings.HasPrefix(entry.ID, "mem-") {
				return nil, fmt.Errorf("new entry %s must use mem- prefix", entry.ID)
			}
			next = append(next, entry)
		}
	}
	return next, nil
}
