// Copyright 2026 InsightOS
// SPDX-License-Identifier: Apache-2.0

package store

import (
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
var quotedCredential = regexp.MustCompile(`(?i)((?:x[-_]?api[-_]?key|api[-_]?key|access[-_]?token|refresh[-_]?token|client[-_]?secret|authorization|proxy[-_]?authorization|password|passwd|secret|cookie|set[-_]?cookie)["']?\s*[:=]\s*)("(?:\\.|[^"\\])*"?|'(?:\\.|[^'\\])*'?)`)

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


func captureBoundedBody(body string) (string, bool) {
	redacted := quotedCredential.ReplaceAllString(RedactSpanIO(body), `${1}"***"`)
	if len(redacted) <= SpanIOCompleteMaxBytes {
		return redacted, false
	}
	cut := SpanIOCompleteMaxBytes
	for cut > 0 && !utf8.RuneStart(redacted[cut]) {
		cut--
	}
	return redacted[:cut], true
}
