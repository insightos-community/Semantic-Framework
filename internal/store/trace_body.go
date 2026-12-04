// Copyright 2026 InsightOS
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

// SpanIOCompleteMaxBytes bounds one stored body. Memory extraction reads these
// bodies as evidence, so the capture bound is deliberately much larger than the
// 16 KiB preview bound while still preventing unbounded rows.
const SpanIOCompleteMaxBytes = 1 << 20

// JSON 结构里的密钥是 "api_key":"..."：键与值都带引号，预览路径的
// RedactSpanIO 只覆盖纯文本形态。该规则只用于记忆读取的完整正文，避免改变
// 公共 trace 的既有脱敏结果。
var quotedCredential = regexp.MustCompile(`(?i)((?:x[-_]?api[-_]?key|api[-_]?key|access[-_]?token|refresh[-_]?token|client[-_]?secret|authorization|proxy[-_]?authorization|password|passwd|secret|cookie|set[-_]?cookie)\s*\\?["']?\s*[:=]\s*)(\\?"(?:\\.|[^"\\])*\\?"|\\?'(?:\\.|[^'\\])*\\?')`)

// CaptureSpanIO stores the complete redacted request and response bodies of a
// span before its preview is refreshed. An interrupted call keeps the request
// and the last captured response instead of losing both.
func (s *Store) CaptureSpanIO(traceID string, spanID int64, input, output, captureError string) error {
	previous, err := s.GetSpanIO(traceID, spanID)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	if errors.Is(err, ErrNotFound) {
		var found int64
		if err := s.db.QueryRow(`SELECT id FROM trace_spans WHERE id=? AND trace_id=?`, spanID, traceID).Scan(&found); err != nil {
			return fmt.Errorf("trace span ownership: %w", err)
		}
	}
	rec := SpanIO{SpanID: spanID}
	var notes []string
	if captureError != "" {
		notes = append(notes, captureError)
	}
	rec.Input, rec.InputTruncated = captureBoundedBody(input)
	rec.Output, rec.OutputTruncated = captureBoundedBody(output)
	if rec.InputTruncated {
		notes = append(notes, "request: body exceeds storage bound")
	}
	if rec.OutputTruncated {
		notes = append(notes, "response: body exceeds storage bound")
	}
	if rec.Input == "" {
		rec.Input, rec.InputTruncated = previous.Input, previous.InputTruncated
	}
	if rec.Output == "" {
		rec.Output, rec.OutputTruncated = previous.Output, previous.OutputTruncated
	}
	rec.InputSHA256 = sha256Hex(input)
	rec.OutputSHA256 = sha256Hex(output)
	rec.CaptureError = strings.TrimSpace(strings.Join(notes, "\n"))
	return s.UpsertSpanIO(rec)
}

// redactQuotedCredential 按原引号形态替换密钥值：正文里可能是普通 JSON，
// 也可能是被 JSON 字符串二次转义的形态，替换后的引号必须保持同样转义，
// 否则会破坏外层 JSON。
func redactQuotedCredential(text string) string {
	return quotedCredential.ReplaceAllStringFunc(text, func(match string) string {
		parts := quotedCredential.FindStringSubmatch(match)
		prefix, value := parts[1], parts[2]
		switch {
		case strings.HasPrefix(value, `\"`):
			return prefix + `\"***\"`
		case strings.HasPrefix(value, `\'`):
			return prefix + `\'***\'`
		case strings.HasPrefix(value, `"`):
			return prefix + `"***"`
		case strings.HasPrefix(value, `'`):
			return prefix + `'***'`
		default:
			return prefix + `***`
		}
	})
}

// sensitiveMemoryKey 判断 JSON 字段是否保存凭证。工具参数里的同名字段
// 也会被掩码，这是安全优先的取舍。
func sensitiveMemoryKey(key string) bool {
	switch strings.ToLower(strings.ReplaceAll(key, "-", "_")) {
	case "x_api_key", "api_key", "apikey", "access_token", "refresh_token",
		"client_secret", "authorization", "proxy_authorization",
		"password", "passwd", "secret", "token", "cookie", "set_cookie":
		return true
	}
	return false
}

func redactMemoryValue(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		for key, item := range typed {
			if sensitiveMemoryKey(key) {
				typed[key] = "***"
				continue
			}
			typed[key] = redactMemoryValue(item)
		}
		return typed
	case []any:
		for index, item := range typed {
			typed[index] = redactMemoryValue(item)
		}
		return typed
	case string:
		trimmed := strings.TrimSpace(typed)
		if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
			var nested any
			if err := json.Unmarshal([]byte(trimmed), &nested); err == nil {
				if body, err := json.Marshal(redactMemoryValue(nested)); err == nil {
					return string(body)
				}
			}
		}
		return typed
	default:
		return value
	}
}

// redactCompleteBody 对结构化正文做 JSON 感知的凭证掩码：工具回执里常嵌
// 一段被转义的 JSON，纯正则无法区分内层引号，会破坏外层结构。
func redactCompleteBody(text string) string {
	var value any
	if err := json.Unmarshal([]byte(text), &value); err == nil {
		if body, err := json.Marshal(redactMemoryValue(value)); err == nil {
			return RedactSpanIO(string(body))
		}
	}
	return redactQuotedCredential(RedactSpanIO(text))
}

func captureBoundedBody(body string) (string, bool) {
	redacted := redactCompleteBody(body)
	if len(redacted) <= SpanIOCompleteMaxBytes {
		return redacted, false
	}
	cut := SpanIOCompleteMaxBytes
	for cut > 0 && !utf8.RuneStart(redacted[cut]) {
		cut--
	}
	return redacted[:cut], true
}
