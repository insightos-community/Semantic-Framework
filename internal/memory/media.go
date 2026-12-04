// Copyright 2026 InsightOS
// SPDX-License-Identifier: Apache-2.0

package memory

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

var inlineMediaURL = regexp.MustCompile(`data:(?:image|audio|video)/[A-Za-z0-9.+-]+;base64,[A-Za-z0-9+/=_\r\n-]+`)

// MediaReferences changes only extraction material. Original trace artifacts
// retain the representation, while references identify its source and location.
func MediaReferences(snapshot Snapshot) (Snapshot, error) {
	snapshot.Evidence = append([]Evidence{}, snapshot.Evidence...)
	snapshot.Gaps = append([]string{}, snapshot.Gaps...)
	for index, evidence := range snapshot.Evidence {
		decoder := json.NewDecoder(strings.NewReader(string(evidence.Body)))
		decoder.UseNumber()
		var value any
		if err := decoder.Decode(&value); err != nil {
			return snapshot, err
		}
		source := evidence.Kind + ":" + evidence.ID
		var project func(any, string, bool) (any, bool, error)
		reference := func(location, mime string) string {
			snapshot.Gaps = append(snapshot.Gaps, fmt.Sprintf("媒体未重新解读，原表示可回查 [%s] JSON 位置 %s，类型 %s。", source, location, mime))
			return fmt.Sprintf("[media_reference source=%s location=%s mime=%s 本轮未重新解读]", source, location, mime)
		}
		project = func(value any, location string, media bool) (any, bool, error) {
			switch v := value.(type) {
			case map[string]any:
				mime, _ := v["mime_type"].(string)
				kind, _ := v["type"].(string)
				media = media || strings.HasPrefix(mime, "image/") || strings.HasPrefix(mime, "audio/") || strings.HasPrefix(mime, "video/") || kind == "image" || kind == "audio" || kind == "video" || kind == "image_url" || kind == "audio_url" || kind == "video_url"
				keys := make([]string, 0, len(v))
				for key := range v {
					keys = append(keys, key)
				}
				sort.Strings(keys)
				changed := false
				for _, key := range keys {
					path := location + "/" + strings.ReplaceAll(strings.ReplaceAll(key, "~", "~0"), "/", "~1")
					if text, ok := v[key].(string); ok && text != "" && (key == "base64data" || media && (key == "data" || key == "base64")) {
						v[key] = reference(path, mime)
						changed = true
						continue
					}
					if text, ok := v[key].(string); ok && text != "" && media && (key == "url" || key == "uri") && !inlineMediaURL.MatchString(text) {
						_ = reference(path, mime)
					}
					childMedia := media || key == "image" || key == "audio" || key == "video" || key == "image_url" || key == "audio_url" || key == "video_url"
					child, updated, err := project(v[key], path, childMedia)
					if err != nil {
						return nil, false, err
					}
					v[key] = child
					changed = changed || updated
				}
				return v, changed, nil
			case []any:
				changed := false
				for index, child := range v {
					next, updated, err := project(child, fmt.Sprintf("%s/%d", location, index), media)
					if err != nil {
						return nil, false, err
					}
					v[index] = next
					changed = changed || updated
				}
				return v, changed, nil
			case string:
				if json.Valid([]byte(v)) {
					decoder := json.NewDecoder(strings.NewReader(v))
					decoder.UseNumber()
					var nested any
					if err := decoder.Decode(&nested); err != nil {
						return nil, false, err
					}
					path := location + "/@decoded_json"
					if evidence.Kind == "artifact" && location == "/body" {
						path = ""
					}
					nested, changed, err := project(nested, path, media)
					if err != nil {
						return nil, false, err
					}
					if changed {
						encoded, err := json.Marshal(nested)
						return string(encoded), true, err
					}
				}
				changed := false
				text := inlineMediaURL.ReplaceAllStringFunc(v, func(data string) string {
					changed = true
					mime := strings.SplitN(strings.TrimPrefix(data, "data:"), ";", 2)[0]
					return reference(location, mime)
				})
				return text, changed, nil
			}
			return value, false, nil
		}
		projected, changed, err := project(value, "", false)
		if err != nil {
			return snapshot, err
		}
		if changed {
			body, err := json.Marshal(projected)
			if err != nil {
				return snapshot, err
			}
			snapshot.Evidence[index].Body = body
		}
	}
	return snapshot, nil
}
