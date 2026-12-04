// Copyright 2026 InsightOS
// SPDX-License-Identifier: Apache-2.0

package handlers

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"
	"insightos.cn/semantic-framework/internal/server/auth"
	"insightos.cn/semantic-framework/internal/store"
)

func (h *ProjectsHandler) HandleMemoryPipeline(w http.ResponseWriter, r *http.Request) {
	runtime, ok := h.runtime.(interface {
		RequestMemoryPipeline(string, string, []string, bool) error
	})
	if !ok {
		writeError(w, http.StatusServiceUnavailable, CodeInternal, "自动记忆未装配")
		return
	}
	var input struct {
		WorkflowIDs []string `json:"workflow_ids"`
		Retry       bool     `json:"retry"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil {
		writeError(w, http.StatusBadRequest, CodeBadRequest, "请求必须包含 workflow_ids 和/或 retry")
		return
	}
	err := runtime.RequestMemoryPipeline(auth.UserIDFromContext(r.Context()), chi.URLParam(r, "id"), input.WorkflowIDs, input.Retry)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "PROJECT_NOT_FOUND", "Project 或 Workflow 不存在")
			return
		}
		writeError(w, http.StatusConflict, CodeBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"queued": true})
}
