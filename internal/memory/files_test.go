// Copyright 2026 InsightOS
// SPDX-License-Identifier: Apache-2.0

package memory

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestModelEntryFormatMatchesPublicationParser(t *testing.T) {
	body := strings.NewReplacer(
		"<唯一ID>", "format-check",
		"<主题>", "检查抓取证据",
		"<适用条件正文>", "测试场景中的抓取任务。",
		"<经验正文>", "先检查持有证据，再判断抓取结果。",
		"<kind>", "run",
		"<输入记录ID>", "run-example",
	).Replace(EntryFormat)
	for _, heading := range []string{"## mem-format-check", "## mem-format-check   "} {
		invalid := strings.Replace(body, "## mem-format-check 检查抓取证据", heading, 1)
		if _, err := ParseEntries(invalid); err == nil || !strings.Contains(err.Error(), heading) || !strings.Contains(err.Error(), "lacks a topic") {
			t.Fatalf("missing topic needs actionable heading feedback: %v", err)
		}
	}
	entries, err := ParseEntries(body)
	if err != nil || len(entries) != 1 {
		t.Fatalf("model format must be publishable: %v, %v", entries, err)
	}
	if entries[0].ID != "mem-format-check" || entries[0].Topic != "检查抓取证据" || entries[0].Conditions != "测试场景中的抓取任务。" {
		t.Fatalf("format lost required fields: %+v", entries[0])
	}
	if err := ValidateCitations(entries, map[string]bool{"run:run-example": true}); err != nil {
		t.Fatal(err)
	}
}

func TestDerivedNavigationKeepsWholeConditions(t *testing.T) {
	entries := []DraftEntry{
		{ID: "mem-one", Topic: "Observed order, not a required order", Conditions: "Simulation only.\n\nVersion 2; hardware and other versions untested."},
		{ID: "mem-two", Topic: "Conditional result", Conditions: "Synthetic fixture; multiple workers untested."},
	}
	ids := NavigationEntryIDs("- mem-two old wording\n- mem-one old wording; see mem-two")
	got, err := RenderNavigation(entries, ids, 6000)
	want := "## mem-two Conditional result\n适用条件：Synthetic fixture; multiple workers untested.\n\n## mem-one Observed order, not a required order\n适用条件：Simulation only.\n\nVersion 2; hardware and other versions untested."
	if err != nil || got != want {
		t.Fatal("navigation changed fields, order or multiline conditions", got, err)
	}
	if exact, err := RenderNavigation(entries, ids, utf8.RuneCountInString(want)); err != nil || exact != want {
		t.Fatal("exact Unicode budget rejected", err)
	}
	if partial, err := RenderNavigation(entries, ids, utf8.RuneCountInString(want)-1); err == nil || partial != "" {
		t.Fatal("overflow must not return partial conditions", partial, err)
	}
	files := Files{SummaryLimit: 6000}
	version := Version{ID: "test-version", Summary: got}
	heading := files.Navigation(Version{ID: version.ID})
	files.SummaryLimit = utf8.RuneCountInString(heading) + 140
	limited := files.Navigation(version)
	if strings.Contains(limited, "mem-one") || strings.Contains(limited, "mem-two") || !strings.Contains(limited, "memory.read(entry_id=summary)") {
		t.Fatal("smaller caller budget exposed incomplete recommendations", limited)
	}
}

func TestMemoryPublicationReadSearchAndIsolation(t *testing.T) {
	files := Files{Root: t.TempDir(), OutputRoot: t.TempDir(), SummaryLimit: 6000, ReadLimit: 1200}
	now := time.Now().UTC()
	record := Record{ID: "version-one", ProjectID: "project-one", SessionID: "session-one", StartedAt: now, SourceCutoffAt: now, PromptVersion: PromptVersion, RetryGroup: "retry-one"}
	candidate, err := files.Candidate(record.ProjectID, record)
	if err != nil {
		t.Fatal(err)
	}
	body := "## mem-one Check Grasp\n\n适用条件\n目标场景 R1 Pro。\n\n经验正文\n" + strings.Repeat("先检查证据，再验证实际结果。\n", 400) + "\n证据引用\n- [run:run-one]\n"
	summary := "- mem-one Check Grasp。检索词 R1 Pro、抓取。"
	if err := Validate(body, summary, map[string]bool{"run:run-one": true}, 6000); err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{"MEMORY.md": body, "memory_summary.md": summary} {
		if err := WriteAtomic(filepath.Join(candidate, name), []byte(text)); err != nil {
			t.Fatal(err)
		}
	}
	if err := files.Publish(candidate, record); err != nil {
		t.Fatal(err)
	}
	version, err := files.Current(record.ProjectID)
	if err != nil || version.ID != record.ID || len(version.Entries) != 1 {
		t.Fatal(version, err)
	}
	var assembled strings.Builder
	for offset := 0; ; {
		encoded, err := files.ReadPage(record.ProjectID, record.ID, "mem-one", offset)
		if err != nil {
			t.Fatal(err)
		}
		if utf8.RuneCountInString(encoded) > files.ReadLimit {
			t.Fatal("page exceeds full JSON budget")
		}
		var page Page
		if err := json.Unmarshal([]byte(encoded), &page); err != nil {
			t.Fatal(err)
		}
		if page.Start != offset || page.Conditions == "" || len(page.EvidenceRefs) != 1 || !page.PriorMemory {
			t.Fatal(page)
		}
		assembled.WriteString(page.Body)
		if page.Next == nil {
			break
		}
		if *page.Next <= offset {
			t.Fatal("nonadvancing pagination")
		}
		offset = *page.Next
	}
	if assembled.String() != version.Entries[0].Body {
		t.Fatal("pagination lost or repeated content")
	}
	for _, query := range []string{"check grasp", "目标场景", "实际结果"} {
		encoded, err := files.Search(record.ProjectID, record.ID, query, 0)
		if err != nil || !strings.Contains(encoded, "mem-one") {
			t.Fatal(encoded, err)
		}
	}
	encoded, err := files.Search(record.ProjectID, record.ID, "Check.*Grasp", 0)
	if err != nil || strings.Contains(encoded, "mem-one") {
		t.Fatal("search interpreted a regex", encoded, err)
	}
	if _, err := files.Search(record.ProjectID, record.ID, " ", 0); err == nil {
		t.Fatal("blank query accepted")
	}
	if _, err := files.ReadPage(record.ProjectID, record.ID, "mem-one", -1); err == nil {
		t.Fatal("negative offset accepted")
	}
	if _, err := files.Load("../project-one", record.ID); err == nil {
		t.Fatal("path traversal accepted")
	}
	if _, err := files.Load("project-two", record.ID); err == nil {
		t.Fatal("foreign project memory read")
	}
	outside := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(outside, []byte("secret"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(files.Root, "escape")); err != nil {
		t.Fatal(err)
	}
	if _, err := Read(files.Root, "escape"); err == nil {
		t.Fatal("symlink escaped memory root")
	}
	next := record
	next.ID = "version-two"
	next.BaseVersion = record.ID
	directory, err := files.Candidate(next.ProjectID, next)
	if err != nil {
		t.Fatal(err)
	}
	if err := files.Publish(directory, next); err == nil {
		t.Fatal("incomplete candidate published")
	}
	current, err := files.Current(record.ProjectID)
	if err != nil || current.ID != record.ID {
		t.Fatal("failed publication replaced current", current, err)
	}
	if err := Validate(body, "mem-one and mem-unknown", map[string]bool{"run:run-one": true}, 6000); err == nil {
		t.Fatal("unknown navigation entry accepted")
	}
	if err := Validate(body, summary, map[string]bool{}, 6000); err == nil {
		t.Fatal("invented source accepted")
	}
	observation := "\n\n## mem-observation 单次观察\n### 适用条件\n本次范围。\n### 经验正文\n单次观察，尚待独立执行支持。\n### 证据引用\n[run:run-one]"
	if err := Validate(body+observation, summary, map[string]bool{"run:run-one": true}, 6000); err != nil {
		t.Fatal("selected navigation must allow unlisted observations", err)
	}
	if err := Validate(body+observation, "暂无默认推荐经验；可搜索历史观察。", map[string]bool{"run:run-one": true}, 6000); err != nil {
		t.Fatal("observation-only memory must allow navigation without entry IDs", err)
	}
}

func TestMemoryRejectsEmptyExperience(t *testing.T) {
	malformed := "## mem-invalid 主题\n\n适用条件\n条件。\n\n经验正文\n\n证据引用\n- [workflow:wf]\n"
	if _, err := ParseEntries(malformed); err == nil {
		t.Fatal("empty experience body accepted")
	}
}

func TestMemoryMediaProjectionRetainsOriginalAndSourceLocations(t *testing.T) {
	payload := strings.Repeat("QUJD", 10000)
	inner := `{"messages":[{"role":"user","multi_content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,` + payload + `"}},{"type":"audio_url","audio":{"base64data":"` + payload + `","mime_type":"audio/wav"}}]}],"id":9007199254740993}`
	wrapper, _ := json.Marshal(map[string]any{"span_id": 12, "body": inner})
	original := Snapshot{ProjectID: "project-one", Evidence: []Evidence{{Kind: "artifact", ID: "art-one", Body: wrapper}}}
	projected, err := MediaReferences(original)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(original.Evidence[0].Body), payload) {
		t.Fatal("source representation was changed")
	}
	text := string(projected.Evidence[0].Body)
	if strings.Contains(text, payload) || !strings.Contains(text, "media_reference") || !strings.Contains(text, "9007199254740993") || len(projected.Gaps) != 2 || !strings.Contains(text, "/messages/0/multi_content/0/image_url/url") {
		t.Fatal("invalid media projection", text, projected.Gaps)
	}
}
