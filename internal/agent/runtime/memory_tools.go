// Copyright 2026 InsightOS
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"insightos.cn/semantic-framework/internal/tool"
)

type projectMemoryTool struct {
	service *Service
	name    string
}

func (t *projectMemoryTool) Def() tool.Definition {
	properties := `"query":{"type":"string","minLength":1}`
	required := "query"
	description := "在当前 Run 固定版本的项目经验中按完整字面短语搜索。英文忽略大小写，中文连续匹配，offset 使用返回的 next。无匹配不代表不存在，可改用较短的关键短语；已知条目 ID 时直接 memory.read。"
	if t.name == "memory.read" {
		properties = `"entry_id":{"type":"string","minLength":1}`
		required = "entry_id"
		description = "读取当前 Run 固定版本的一个经验条目，或用 entry_id=summary 读取完整导航。offset 是 Unicode 字符位置，使用返回的 next 续读。"
	}
	return tool.Definition{Name: t.name, Namespace: "memory", Description: description, Annotations: tool.Annotations{Risk: tool.RiskLow, Idempotent: true}, ParametersJSON: `{"type":"object","properties":{` + properties + `,"offset":{"type":"integer","minimum":0}},"required":["` + required + `"],"additionalProperties":false}`}
}

func (t *projectMemoryTool) Run(ctx context.Context, args string) (string, error) {
	scope, ok := tool.ExecutionScopeFromContext(ctx)
	if !ok || scope.RunID == "" || t.service.memory == nil {
		return "", errors.New("memory read lacks an authorized Run")
	}
	if err := t.service.st.ProjectOwnedByUser(scope.OwnerID, scope.ProjectID); err != nil {
		return "", err
	}
	run, err := t.service.st.GetRunSession(scope.RunID)
	if err != nil || run.ProjectID != scope.ProjectID || run.ChatSessionID != scope.SessionID {
		return "", errors.New("memory Run ownership mismatch")
	}
	binding, err := t.service.st.GetMemoryBinding(scope.RunID)
	if err != nil {
		return "", err
	}
	if binding.ProjectID != scope.ProjectID {
		return "", errors.New("memory binding project mismatch")
	}

	var input struct {
		Query   string `json:"query"`
		EntryID string `json:"entry_id"`
		Offset  int    `json:"offset"`
	}
	decoder := json.NewDecoder(strings.NewReader(args))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil {
		return "", err
	}
	if input.Offset < 0 {
		return "", errors.New("offset must be nonnegative")
	}
	if t.name == "memory.search" && (strings.TrimSpace(input.Query) == "" || input.EntryID != "") {
		return "", errors.New("search requires a nonempty query")
	}
	if t.name == "memory.read" && (input.Query != "" || input.EntryID == "") {
		return "", errors.New("read requires entry_id")
	}
	if binding.VersionID == "" {
		body, _ := json.Marshal(map[string]any{"prior_memory": true, "memory_version_id": "", "unavailable": true, "reason": binding.Error})
		return string(body), nil
	}
	if t.name == "memory.search" {
		if input.EntryID != "" {
			return "", errors.New("search does not accept entry_id")
		}
		return t.service.memory.files.Search(scope.ProjectID, binding.VersionID, input.Query, input.Offset)
	}
	if input.Query != "" || input.EntryID == "" {
		return "", errors.New("read requires entry_id")
	}
	return t.service.memory.files.ReadPage(scope.ProjectID, binding.VersionID, input.EntryID, input.Offset)
}
