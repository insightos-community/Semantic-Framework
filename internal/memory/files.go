// Copyright 2026 InsightOS
// SPDX-License-Identifier: Apache-2.0

package memory

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"gopkg.in/yaml.v3"
)

type Files struct {
	Root         string
	OutputRoot   string
	SummaryLimit int
	ReadLimit    int
}

type InputRef struct {
	Kind     string `yaml:"kind" json:"kind"`
	ID       string `yaml:"id" json:"id"`
	Revision string `yaml:"revision,omitempty" json:"revision,omitempty"`
	BodyRef  string `yaml:"body_ref,omitempty" json:"body_ref,omitempty"`
}

type Record struct {
	ID             string            `yaml:"id"`
	ProjectID      string            `yaml:"project_id"`
	WorkflowID     string            `yaml:"workflow_id,omitempty"`
	SessionID      string            `yaml:"session_id"`
	SourceCutoffAt time.Time         `yaml:"source_cutoff_at"`
	StartedAt      time.Time         `yaml:"started_at"`
	InputRefs      []InputRef        `yaml:"input_refs,omitempty"`
	InputVersions  map[string]string `yaml:"input_versions,omitempty"`
	BaseVersion    string            `yaml:"base_version,omitempty"`
	PromptVersion  string            `yaml:"prompt_version"`
	TraceIDs       []string          `yaml:"trace_ids,omitempty"`
	Result         string            `yaml:"result"`
	Error          string            `yaml:"error,omitempty"`
	RetryGroup     string            `yaml:"retry_group"`
	RetryCount     int               `yaml:"retry_count"`
	RetryAt        time.Time         `yaml:"retry_at,omitempty"`
	Paused         bool              `yaml:"paused,omitempty"`
	Gaps           []string          `yaml:"gaps,omitempty"`
}

type Entry struct {
	ID         string `json:"entry_id"`
	Topic      string `json:"topic"`
	Conditions string `json:"conditions"`
	Evidence   string `json:"evidence"`
	Body       string `json:"body"`
	experience string
}

type Version struct {
	ID      string
	Record  Record
	Body    string
	Summary string
	Entries []Entry
}

func ValidID(id string) bool {
	return id != "" && id != "." && !strings.HasPrefix(id, ".") && filepath.IsLocal(id) && filepath.Base(id) == id && !strings.ContainsAny(id, "\\/:\x00\n\r")
}

// openConfined 在 root 内打开 name，拒绝绝对路径以及解析后落在 root 之外的
// 符号链接。root 允许位于符号链接目标上，但最终路径必须重新回到 root 内。
func openConfined(root, name string) (*os.File, error) {
	if !filepath.IsLocal(name) {
		return nil, fs.ErrPermission
	}
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	rootReal, err := filepath.EvalSymlinks(rootAbs)
	if err != nil {
		return nil, err
	}
	resolved, err := filepath.EvalSymlinks(filepath.Join(rootReal, name))
	if err != nil {
		return nil, err
	}
	relative, err := filepath.Rel(rootReal, resolved)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return nil, fs.ErrPermission
	}
	return os.Open(resolved)
}

// Read confines accesses, including symbolic links, to an administrator-owned root.
func Read(root, name string) (string, error) {
	file, err := openConfined(root, name)
	if err != nil {
		return "", err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("memory path must be a regular file")
	}
	body, err := io.ReadAll(file)
	return string(body), err
}

func CheckReadable(root, name string) error {
	file, err := openConfined(root, name)
	if err != nil {
		return err
	}
	defer file.Close()
	var first [1]byte
	_, err = file.Read(first[:])
	return err
}

func WriteAtomic(name string, body []byte) error {
	directory := filepath.Dir(name)
	if err := os.MkdirAll(directory, 0700); err != nil {
		return err
	}
	file, err := os.CreateTemp(directory, ".write-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if _, err = file.Write(body); err != nil {
		file.Close()
		return err
	}
	if err = file.Sync(); err != nil {
		file.Close()
		return err
	}
	if err = file.Close(); err != nil {
		return err
	}
	if err = os.Rename(file.Name(), name); err != nil {
		return err
	}
	return SyncDirectory(directory)
}

func SyncDirectory(directory string) error {
	parent, err := os.Open(directory)
	if err != nil {
		return err
	}
	defer parent.Close()
	return parent.Sync()
}

func SaveRecord(directory, name string, record Record) error {
	data, err := yaml.Marshal(record)
	if err != nil {
		return err
	}
	return WriteAtomic(filepath.Join(directory, name), append(append([]byte("---\n"), data...), []byte("---\n")...))
}

func LoadRecord(root, name string) (Record, error) {
	body, err := Read(root, name)
	if err != nil {
		return Record{}, err
	}
	if !strings.HasPrefix(body, "---\n") {
		return Record{}, errors.New("memory record lacks front matter")
	}
	parts := strings.SplitN(strings.TrimPrefix(body, "---\n"), "\n---", 2)
	if len(parts) != 2 {
		return Record{}, errors.New("memory record is incomplete")
	}
	var record Record
	decoder := yaml.NewDecoder(strings.NewReader(parts[0]))
	decoder.KnownFields(true)
	if err := decoder.Decode(&record); err != nil {
		return Record{}, err
	}
	if !ValidID(record.ID) || !ValidID(record.ProjectID) || record.PromptVersion == "" || record.StartedAt.IsZero() {
		return Record{}, errors.New("memory record identity is invalid")
	}
	return record, nil
}

func (f Files) Current(projectID string) (Version, error) {
	if !ValidID(projectID) {
		return Version{}, errors.New("invalid project ID")
	}
	pointer, err := Read(f.Root, filepath.Join(projectID, "current.md"))
	if err != nil {
		return Version{}, err
	}
	versionID := strings.TrimSpace(pointer)
	version, err := f.Load(projectID, versionID)
	if errors.Is(err, fs.ErrNotExist) {
		// ErrNotExist means no current pointer, never a broken active version.
		// Do not unwrap this missing child into a first-publication signal.
		return Version{}, fmt.Errorf("active memory version %s is incomplete: %v", versionID, err)
	}
	return version, err
}

func (f Files) Load(projectID, versionID string) (Version, error) {
	if !ValidID(projectID) || !ValidID(versionID) {
		return Version{}, errors.New("invalid memory binding")
	}
	name := filepath.Join(projectID, "runs", versionID)
	record, err := LoadRecord(f.Root, filepath.Join(name, "consolidation.md"))
	if err != nil {
		return Version{}, err
	}
	if record.ID != versionID || record.ProjectID != projectID || record.Result != "success" {
		return Version{}, errors.New("memory version is not published successfully")
	}
	body, err := Read(f.Root, filepath.Join(name, "MEMORY.md"))
	if err != nil {
		return Version{}, err
	}
	summary, err := Read(f.Root, filepath.Join(name, "memory_summary.md"))
	if err != nil {
		return Version{}, err
	}
	entries, err := ParseEntries(body)
	if err != nil {
		return Version{}, err
	}
	return Version{ID: versionID, Record: record, Body: body, Summary: summary, Entries: entries}, nil
}

func NewID() string { return "mem-" + uuid.NewString() }

func (f Files) Candidate(projectID string, record Record) (string, error) {
	if !ValidID(projectID) || !ValidID(record.ID) || record.ProjectID != projectID {
		return "", errors.New("invalid memory candidate identity")
	}
	directory := filepath.Join(f.Root, projectID, "runs", ".pending-"+record.ID)
	if err := os.MkdirAll(filepath.Dir(directory), 0700); err != nil {
		return "", err
	}
	if err := os.Mkdir(directory, 0700); err != nil {
		return "", err
	}
	if err := SaveRecord(directory, "consolidation.md", record); err != nil {
		return "", err
	}
	return directory, nil
}

func (f Files) Publish(directory string, record Record) error {
	expected := filepath.Join(f.Root, record.ProjectID, "runs", ".pending-"+record.ID)
	if !ValidID(record.ProjectID) || !ValidID(record.ID) || filepath.Clean(directory) != filepath.Clean(expected) {
		return errors.New("invalid memory publication path")
	}
	body, err := Read(directory, "MEMORY.md")
	if err != nil {
		return err
	}
	summary, err := Read(directory, "memory_summary.md")
	if err != nil {
		return err
	}
	if strings.TrimSpace(body) == "" || strings.TrimSpace(summary) == "" {
		return errors.New("incomplete memory candidate")
	}
	if _, err := ParseEntries(body); err != nil {
		return err
	}
	record.Result = "success"
	if err := SaveRecord(directory, "consolidation.md", record); err != nil {
		return err
	}
	final := filepath.Join(f.Root, record.ProjectID, "runs", record.ID)
	if _, err := os.Stat(final); !errors.Is(err, fs.ErrNotExist) {
		return errors.New("memory version already exists or cannot be inspected")
	}
	if err := os.Rename(directory, final); err != nil {
		return err
	}
	if err := SyncDirectory(filepath.Dir(final)); err != nil {
		return err
	}
	if _, err := f.Load(record.ProjectID, record.ID); err != nil {
		return err
	}
	return WriteAtomic(filepath.Join(f.Root, record.ProjectID, "current.md"), []byte(record.ID+"\n"))
}

func ParseEntries(body string) ([]Entry, error) {
	var entries []Entry
	var current *Entry
	var lines []string
	finish := func() error {
		if current == nil {
			return nil
		}
		current.Body = strings.TrimSpace(strings.Join(lines, "\n"))
		section := ""
		var conditions, experience, evidence []string
		sectionFence := ""
		for _, line := range lines[1:] {
			fenceLine := strings.HasPrefix(strings.TrimSpace(line), "```") || strings.HasPrefix(strings.TrimSpace(line), "~~~")
			if fenceLine {
				if sectionFence == "" {
					sectionFence = strings.TrimSpace(line)[:3]
				} else if strings.HasPrefix(strings.TrimSpace(line), sectionFence) {
					sectionFence = ""
				}
			}
			label := strings.Trim(strings.TrimSpace(line), "#* ：:")
			if sectionFence == "" && !fenceLine {
				switch label {
				case "适用条件", "经验正文", "证据引用":
					section = label
					continue
				}
			}
			switch section {
			case "适用条件":
				conditions = append(conditions, line)
			case "证据引用":
				evidence = append(evidence, line)
			case "经验正文":
				experience = append(experience, line)
			}
		}
		current.Conditions = strings.TrimSpace(strings.Join(conditions, "\n"))
		current.Evidence = strings.TrimSpace(strings.Join(evidence, "\n"))
		current.experience = strings.TrimSpace(strings.Join(experience, "\n"))
		if current.Conditions == "" || current.Evidence == "" || strings.TrimSpace(strings.Join(experience, "\n")) == "" {
			return fmt.Errorf("entry %s lacks required fields", current.ID)
		}
		entries = append(entries, *current)
		return nil
	}
	seen := map[string]bool{}
	fence := ""
	for _, line := range strings.Split(body, "\n") {
		trimmed := strings.TrimSpace(line)
		fenceLine := strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~")
		if fenceLine {
			if fence == "" {
				fence = trimmed[:3]
			} else if strings.HasPrefix(trimmed, fence) {
				fence = ""
			}
		}
		if fence == "" && !fenceLine && strings.HasPrefix(line, "## ") {
			if err := finish(); err != nil {
				return nil, err
			}
			parts := strings.SplitN(strings.TrimSpace(strings.TrimPrefix(line, "## ")), " ", 2)
			if len(parts) != 2 || strings.TrimSpace(parts[1]) == "" {
				return nil, fmt.Errorf("entry heading %q lacks a topic; use ## <entry-ID> <topic>, separated by a space", line)
			}
			if !ValidID(parts[0]) || parts[0] == "summary" || seen[parts[0]] {
				return nil, errors.New("invalid or duplicate entry heading")
			}
			seen[parts[0]] = true
			current = &Entry{ID: parts[0], Topic: strings.TrimSpace(parts[1])}
			lines = []string{line}
		} else if current != nil {
			lines = append(lines, line)
		}
	}
	if err := finish(); err != nil {
		return nil, err
	}
	if len(entries) == 0 && !strings.Contains(body, "暂无可复用经验") && strings.TrimSpace(body) != "" {
		return nil, errors.New("memory has no valid entries or explicit empty state")
	}
	return entries, nil
}

var Citation = regexp.MustCompile(`\[([a-z_]+):([^\]\n]+)\]`)

// ValidateCitations 校验抽取、候选编辑和发布使用的原始引用属于固定输入。
func ValidateCitations(entries []Entry, allowed map[string]bool) error {
	for _, entry := range entries {
		citations := Citation.FindAllStringSubmatch(entry.Evidence, -1)
		if len(citations) == 0 {
			return fmt.Errorf("entry %s has no source citation", entry.ID)
		}
		for _, citation := range citations {
			key := citation[1] + ":" + citation[2]
			if !allowed[key] {
				return fmt.Errorf("entry %s cites unavailable source %s", entry.ID, key)
			}
		}
	}
	return nil
}

var navigationEntryID = regexp.MustCompile(`\bmem-[A-Za-z0-9_-]+\b`)

// NavigationEntryIDs imports the ordered selection from a published navigation,
// including legacy free-text navigations. New checkpoints store the IDs directly.
func NavigationEntryIDs(summary string) []string {
	ids := []string{}
	seen := map[string]bool{}
	for _, id := range navigationEntryID.FindAllString(summary, -1) {
		if !seen[id] {
			ids = append(ids, id)
			seen[id] = true
		}
	}
	return ids
}

func Validate(body, summary string, allowed map[string]bool, summaryLimit int) error {
	if strings.TrimSpace(body) == "" || strings.TrimSpace(summary) == "" {
		return errors.New("memory body and navigation must be nonempty")
	}
	entries, err := ParseEntries(body)
	if err != nil {
		return err
	}
	if utf8.RuneCountInString(summary) > summaryLimit {
		return fmt.Errorf("navigation exceeds %d Unicode characters", summaryLimit)
	}
	if err := ValidateCitations(entries, allowed); err != nil {
		return err
	}
	for _, match := range NavigationEntryIDs(summary) {
		found := false
		for _, entry := range entries {
			if match == entry.ID {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("navigation references unknown entry %s", match)
		}
	}
	return nil
}

func Latest(records []Record) []Record {
	latest := map[string]Record{}
	for _, record := range records {
		if record.Result != "success" {
			continue
		}
		previous, ok := latest[record.WorkflowID]
		if !ok || record.SourceCutoffAt.After(previous.SourceCutoffAt) || record.SourceCutoffAt.Equal(previous.SourceCutoffAt) && record.ID > previous.ID {
			latest[record.WorkflowID] = record
		}
	}
	result := make([]Record, 0, len(latest))
	for _, record := range latest {
		result = append(result, record)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].WorkflowID < result[j].WorkflowID })
	return result
}
