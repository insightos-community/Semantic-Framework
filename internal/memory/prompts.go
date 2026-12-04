// Copyright 2026 InsightOS
// SPDX-License-Identifier: Apache-2.0

package memory

import _ "embed"

//go:embed prompts/extract.md
var ExtractionPrompt string

//go:embed prompts/consolidate.md
var ConsolidationPrompt string

// PromptVersion identifies extraction requests and reusable checkpoints.
const PromptVersion = "mem-2026-11-14-selective-v10"

// ConsolidationPromptVersion can change while successful extractions remain reusable.
const ConsolidationPromptVersion = "mem-consolidate-2026-11-14-mechanism-v22"

// EntryFormat documents the published Markdown contract accepted by ParseEntries.
const EntryFormat = `经验条目使用以下 Markdown 结构。尖括号内为需要替换的占位文字。
ID 与主题共同组成一行二级标题，适用条件、经验正文、证据引用各占一个独立三级标题。
单次观察、独立支持范围、限制与待验证事项写入经验正文，原始引用集中写入证据引用。
正文允许保留可检索的单次观察；默认导航只精选有充分支持和执行价值的经验，不要求覆盖全部条目。
每个条目使用唯一 ID。引用的 kind 和记录 ID 必须来自当前输入。

## mem-<唯一ID> <主题>
### 适用条件
<适用条件正文>
### 经验正文
<经验正文>
### 证据引用
[<kind>:<输入记录ID>]
`
