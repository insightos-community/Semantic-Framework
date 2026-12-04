// Copyright 2026 InsightOS
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"insightos.cn/semantic-framework/internal/agent/kernel"
	"insightos.cn/semantic-framework/internal/agent/profile"
	"insightos.cn/semantic-framework/internal/memory"
	"insightos.cn/semantic-framework/internal/store"
	"insightos.cn/semantic-framework/pkg/config"
)

type memoryRuntime struct {
	files                  memory.Files
	enabledAt              time.Time
	extractionMaxTokens    int
	consolidationMaxTokens int
	maxTotalTokens         int
	mu                     sync.Mutex
	jobs                   map[string]*memoryJob
}

type memoryJob struct {
	again    bool
	backfill map[string]bool
	retry    bool
}

// ConfigureMemory is startup wiring, before requests and recovery wakeups.
func (s *Service) ConfigureMemory(cfg config.MemoryConfig) error {
	if !cfg.Enabled {
		return nil
	}
	if cfg.Root == "" || cfg.OutputRoot == "" || cfg.SummaryMaxRunes <= 0 || cfg.ToolMaxRunes <= 0 {
		return errors.New("memory roots and length budgets must be configured")
	}
	if cfg.ExtractionMaxTokens < 0 {
		return errors.New("memory extraction_max_tokens must be nonnegative")
	}
	if cfg.ConsolidationMaxTokens < 0 {
		return errors.New("memory consolidation_max_tokens must be nonnegative")
	}
	if cfg.MaxTotalTokens < 0 {
		return errors.New("memory max_total_tokens must be nonnegative")
	}
	if cfg.MaxTotalTokens == 0 {
		cfg.MaxTotalTokens = 1000000
	}
	root, err := filepath.Abs(cfg.Root)
	if err != nil {
		return err
	}
	output, err := filepath.Abs(cfg.OutputRoot)
	if err != nil {
		return err
	}
	for _, path := range []string{root, output} {
		if err := os.MkdirAll(path, 0700); err != nil {
			return err
		}
	}
	activation := filepath.Join(root, "enabled.md")
	body, err := memory.Read(root, "enabled.md")
	if errors.Is(err, fs.ErrNotExist) {
		body = time.Now().UTC().Format(time.RFC3339Nano) + "\n"
		err = memory.WriteAtomic(activation, []byte(body))
	}
	if err != nil {
		return err
	}
	enabledAt, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(body))
	if err != nil {
		return fmt.Errorf("invalid memory activation time: %w", err)
	}
	s.memory = &memoryRuntime{files: memory.Files{Root: root, OutputRoot: output, SummaryLimit: cfg.SummaryMaxRunes, ReadLimit: cfg.ToolMaxRunes}, enabledAt: enabledAt, extractionMaxTokens: cfg.ExtractionMaxTokens, consolidationMaxTokens: cfg.ConsolidationMaxTokens, maxTotalTokens: cfg.MaxTotalTokens, jobs: map[string]*memoryJob{}}
	if s.registry != nil {
		for _, name := range []string{"memory.search", "memory.read"} {
			if err := s.registry.Register(&projectMemoryTool{service: s, name: name}); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Service) memoryRunContext(ctx context.Context, run store.RunSession) context.Context {
	if s.memory == nil || kernel.HasMemoryNavigation(ctx) {
		return ctx
	}
	binding, err := s.st.GetMemoryBinding(run.ID)
	if errors.Is(err, store.ErrNotFound) {
		binding = store.MemoryBinding{RunID: run.ID, ProjectID: run.ProjectID}
		spans, spanErr := s.st.QuerySpans(run.TraceID)
		if spanErr != nil || len(spans) > 0 {
			binding.Error = "original Run memory binding is unavailable"
		} else if version, readErr := s.memory.files.Current(run.ProjectID); readErr == nil {
			binding.VersionID = version.ID
		} else {
			binding.Error = readErr.Error()
		}
		binding, err = s.st.BindMemory(binding)
	}
	if err != nil {
		s.logger.WithError(err).Warn("保存记忆版本绑定失败", "run_id", run.ID)
		return kernel.WithMemoryNavigation(ctx, store.MemoryBinding{RunID: run.ID, ProjectID: run.ProjectID, Error: err.Error()}, "", nil)
	}
	if binding.ProjectID != run.ProjectID {
		s.logger.Warn("记忆版本绑定项目不一致", "run_id", run.ID)
		return kernel.WithMemoryNavigation(ctx, store.MemoryBinding{RunID: run.ID, ProjectID: run.ProjectID, Error: "binding project mismatch"}, "", nil)
	}
	navigation := ""
	if binding.VersionID != "" {
		version, readErr := s.memory.files.Load(run.ProjectID, binding.VersionID)
		if readErr == nil {
			navigation = s.memory.files.Navigation(version)
		} else {
			s.logger.WithError(readErr).Warn("读取固定版本记忆失败", "run_id", run.ID, "memory_version_id", binding.VersionID)
		}
	}
	return kernel.WithMemoryNavigation(ctx, binding, navigation, s.memorySourceResolver(binding))
}

// Existing business purposes opt in; new auxiliary purposes keep their own
// input/tool contract until their assembly explicitly adopts memory.
func memoryEligiblePurpose(purpose string) bool {
	switch purpose {
	case "", interactionModePlan, "conversation_task", runtimePurposeTaskRecovery:
		return true
	default:
		return false
	}
}

func addMemoryTools(prof *profile.Profile) {
	prof.Tools.Namespaces = append(append([]string{}, prof.Tools.Namespaces...), "memory.search", "memory.read")
	prof.Tools.Pinned = append(append([]string{}, prof.Tools.Pinned...), "memory.search", "memory.read")
}

// Binding lookup belongs to runtime, shared by live receipts and history replay.
func (s *Service) memorySourceResolver(current store.MemoryBinding) kernel.MemorySourceResolver {
	return func(name, sourceRunID, body string) []string {
		if name != "memory.read" && name != "memory.search" {
			return nil
		}
		binding := current
		if sourceRunID != "" && sourceRunID != current.RunID {
			var err error
			binding, err = s.st.GetMemoryBinding(sourceRunID)
			if err != nil {
				return nil
			}
		}
		if binding.ProjectID != current.ProjectID {
			return nil
		}
		return memory.ReceiptSources(name, binding.VersionID, body)
	}
}
