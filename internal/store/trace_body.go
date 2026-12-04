// Copyright 2026 InsightOS
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

// SpanIOCompleteMaxRunes bounds one stored body. Memory extraction reads these
// bodies as evidence, so the capture bound is deliberately much larger than the
// preview bound while still preventing unbounded rows.
const SpanIOCompleteMaxRunes = 1 << 20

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

// GetFullSpanIO returns the captured bodies of a span belonging to traceID and
// reports gaps explicitly instead of falling back to a truncated preview.
func (s *Store) GetFullSpanIO(traceID string, spanID int64) (SpanIO, error) {
	rec, err := s.GetSpanIO(traceID, spanID)
	if err != nil {
		return SpanIO{}, err
	}
	var gaps []string
	if rec.Input == "" {
		gaps = append(gaps, "request: complete body was not captured")
	}
	if rec.Output == "" {
		gaps = append(gaps, "response: complete body was not captured")
	}
	if len(gaps) > 0 {
		rec.CaptureError = strings.TrimSpace(rec.CaptureError + "\n" + strings.Join(gaps, "\n"))
	}
	return rec, nil
}

func captureBoundedBody(body string) (string, bool) {
	redacted := RedactSpanIO(body)
	if utf8.RuneCountInString(redacted) <= SpanIOCompleteMaxRunes {
		return redacted, false
	}
	runes := []rune(redacted)
	return string(runes[:SpanIOCompleteMaxRunes]), true
}
