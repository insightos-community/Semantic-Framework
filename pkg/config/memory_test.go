// Copyright 2026 InsightOS
// SPDX-License-Identifier: Apache-2.0

package config

import "testing"

func TestMemoryDefaultsAndEnvironment(t *testing.T) {
	cfg := Default()
	if !cfg.Memory.Enabled || cfg.Memory.SummaryMaxRunes != 6000 || cfg.Memory.ToolMaxRunes != 12000 || cfg.Memory.MaxTotalTokens != 1000000 {
		t.Fatal(cfg.Memory)
	}
		t.Setenv("SEMANTIC_MEMORY_ROOT", "/selected-memory")
	t.Setenv("SEMANTIC_MEMORY_ENABLED", "false")
	t.Setenv("SEMANTIC_MEMORY_SUMMARY_MAX_RUNES", "3000")
	t.Setenv("SEMANTIC_MEMORY_MAX_TOTAL_TOKENS", "200000")
	cfg, err := Load("")
	if err != nil || cfg.Memory.Root != "/selected-memory" || cfg.Memory.OutputRoot != ".output/memory-extractions" || cfg.Memory.Enabled || cfg.Memory.SummaryMaxRunes != 3000 || cfg.Memory.MaxTotalTokens != 200000 {
		t.Fatal(cfg.Memory, err)
	}
}
