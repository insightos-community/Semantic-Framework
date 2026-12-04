// Copyright 2026 InsightOS
// SPDX-License-Identifier: Apache-2.0
package runtime

import (
	"encoding/json"
	"errors"
	"strings"
	"unicode/utf8"

	"insightos.cn/semantic-framework/internal/memory"
)

// read projects a fixed source into bounded pages without access to the draft,
// checkpoint, model or publishing machinery. The caller owns loading/admission.
func (source memorySource) read(args memoryReadArgs, limit int) (string, error) {
	if args.Action == "search" {
		if args.Reference != "" || source.evidence == nil {
			return "", errors.New("search requires an evidence source (or history/summaries during consolidation); sources.md and draft/index support read only")
		}
		terms := strings.Fields(strings.ToLower(args.Query))
		matches := []map[string]any{}
		for _, e := range source.evidence {
			if args.Kind != "" && e.Kind != args.Kind {
				continue
			}
			text := strings.ToLower(e.Kind + " " + e.ID + " " + e.TaskID + " " + string(e.Body))
			matched := true
			for _, term := range terms {
				if !strings.Contains(text, term) {
					matched = false
					break
				}
			}
			if !matched {
				continue
			}
			ref := "[" + e.Kind + ":" + e.ID + "]"
			body := string(e.Body)
			lower := strings.ToLower(body)
			first, last := utf8.RuneCountInString(body), 0
			fields := map[string]string{}
			for _, term := range terms {
				if pos := strings.Index(lower, term); pos >= 0 {
					start := utf8.RuneCountInString(lower[:pos])
					first, last = min(first, start), max(last, start+utf8.RuneCountInString(term))
				}
				for key, value := range map[string]string{"kind": e.Kind, "id": e.ID, "task_id": e.TaskID} {
					if strings.Contains(strings.ToLower(value), term) {
						fields[key] = value
					}
				}
			}
			start := 0
			if last > 0 {
				start = max(0, first-80)
				if last-first <= 240 {
					start = max(start, last-240)
				}
			}
			runes := []rune(body)
			end := min(len(runes), start+240)
			preview := string(runes[start:end])
			var omitted []string
			for _, term := range terms {
				visible := strings.Contains(strings.ToLower(preview), term)
				for _, value := range fields {
					visible = visible || strings.Contains(strings.ToLower(value), term)
				}
				if !visible {
					omitted = append(omitted, term)
				}
			}
			match := map[string]any{"reference": ref, "task_id": e.TaskID, "preview": preview, "preview_start": start, "preview_end": end,
				"read": memoryReadArgs{Action: "read", Path: args.Path, Reference: ref, Offset: start, Limit: min(1200, limit)}}
			if args.Path == "history/summaries" {
				row := memoryJSONObject(e.Body)
				match["workflow_id"], match["extraction_id"] = row["workflow_id"], row["extraction_id"]
			}
			if len(fields) > 0 {
				match["matched_fields"] = fields
			}
			if len(omitted) > 0 {
				match["preview_omitted_terms"] = omitted
			}
			if e.Kind == "artifact" {
				var a struct {
					Side string `json:"side"`
					Body string `json:"body"`
				}
				if json.Unmarshal(e.Body, &a) == nil {
					var header struct {
						Format string `json:"format"`
					}
					_ = json.Unmarshal([]byte(a.Body), &header)
					match["artifact_side"] = a.Side
					if header.Format == "model_input" || header.Format == "model_output" {
						match["artifact_format"] = header.Format
					}
				}
			}
			matches = append(matches, match)
		}
		if args.Offset > len(matches) {
			return "", errors.New("search offset exceeds match count")
		}
		end := args.Offset
		var result []byte
		acceptedEnd := end
		for end <= len(matches) {
			value := map[string]any{"matches": matches[args.Offset:end], "count": len(matches)}
			if end < len(matches) {
				value["next"] = end
			}
			encoded, _ := json.Marshal(value)
			if utf8.RuneCount(encoded) > limit {
				break
			}
			result = encoded
			acceptedEnd = end
			if end == len(matches) {
				break
			}
			end++
		}
		if result == nil || acceptedEnd == args.Offset && args.Offset < len(matches) {
			return "", errors.New("search result cannot fit; narrow query")
		}
		return string(result), nil
	}
	body := source.body
	if source.evidence != nil {
		if args.Reference == "" {
			return source.read(memoryReadArgs{Action: "search", Path: args.Path, Offset: args.Offset}, limit)
		}
		found := false
		for _, e := range source.evidence {
			if args.Reference == "["+e.Kind+":"+e.ID+"]" {
				body = string(e.Body)
				found = true
				break
			}
		}
		if !found {
			return "", errors.New("reference is absent from this fixed source")
		}
	} else if args.Reference != "" {
		return "", errors.New("target record is not in this source; copy the complete locator returned by sources or search")
	}
	return memory.PageResult(memory.Page{Source: args.Path, EntryID: args.Reference}, body, args.Offset, limit)
}
