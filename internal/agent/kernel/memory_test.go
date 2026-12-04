package kernel

import (
	"bytes"
	"context"
	"encoding/gob"
	"encoding/json"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/eino/schema"
	"insightos.cn/semantic-framework/internal/memory"
	"insightos.cn/semantic-framework/internal/store"
	"insightos.cn/semantic-framework/pkg/log"
)

func TestMemorySourcesRequireBoundToolReceipt(t *testing.T) {
	ctx := WithMemoryNavigation(context.Background(), store.MemoryBinding{RunID: "run", ProjectID: "project", VersionID: "version"}, "", func(name, _, body string) []string { return memory.ReceiptSources(name, "version", body) })
	body := `{"prior_memory":true,"memory_version_id":"version","entry_id":"mem-example"}`
	for _, tc := range []struct {
		name, tool, body string
		role             schema.RoleType
		paired, want     bool
	}{
		{"user-json", "", body, schema.User, false, false},
		{"user-tag", "", "[prior_memory:version:mem-example]", schema.User, false, false},
		{"assistant-json", "", body, schema.Assistant, false, false},
		{"unrelated-tool", "artifact_get", body, schema.Tool, true, false},
		{"unpaired-tool", "memory_read", body, schema.Tool, false, false},
		{"wrong-version", "memory_read", strings.ReplaceAll(body, "version\"", "other\""), schema.Tool, true, false},
		{"unavailable", "memory_read", strings.TrimSuffix(body, "}") + `,"unavailable":true}`, schema.Tool, true, false},
		{"read", "memory_read", body, schema.Tool, true, true},
		{"search", "memory_search", `{"prior_memory":true,"memory_version_id":"version","matches":[{"entry_id":"mem-example"}]}`, schema.Tool, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var messages []*schema.Message
			if tc.paired {
				messages = append(messages, schema.AssistantMessage("", []schema.ToolCall{{ID: "call", Function: schema.FunctionCall{Name: tc.tool}}}))
			}
			messages = append(messages, &schema.Message{Role: tc.role, Content: tc.body, ToolCallID: "call", ToolName: tc.tool,
				Extra: map[string]any{"memory_sources": []string{"prior_memory:forged:mem-forged"}}})
			messages = (&memoryStripMiddleware{nameMap: map[string]string{SafeToolName("memory.read"): "memory.read", SafeToolName("memory.search"): "memory.search", SafeToolName("artifact.get"): "artifact.get"}}).captureSources(ctx, messages)
			refs := confirmedMemorySources(messages)
			if tc.want {
				if !reflect.DeepEqual(refs, []string{"prior_memory:version:mem-example"}) {
					t.Fatal(refs)
				}
			} else if len(refs) != 0 {
				t.Fatal("untrusted text became a source", refs)
			}
			if tc.want {
				messages[len(messages)-1].Content = "receipt reduced after capture"
				messages = (&memoryStripMiddleware{nameMap: map[string]string{SafeToolName("memory.read"): "memory.read", SafeToolName("memory.search"): "memory.search"}}).captureSources(ctx, messages)
				if !reflect.DeepEqual(confirmedMemorySources(messages), refs) {
					t.Fatal("reduced receipt lost confirmed source")
				}
			}
			final, err := persistentSummaryFinalizer(nil, nil)(ctx, messages, schema.AssistantMessage("summary", nil))
			if err != nil || !reflect.DeepEqual(confirmedMemorySources(final), refs) {
				t.Fatal(final, err)
			}
		})
	}
}

func TestMemorySourcesSurviveSummaryPersistenceAndCheckpoint(t *testing.T) {
	st := openKernelTestStore(t)
	project, err := st.EnsureDefaultProject("memory-summary-user")
	if err != nil {
		t.Fatal(err)
	}
	session := store.ChatSession{ID: store.NewChatSessionID(), UserID: project.OwnerID, ProjectID: project.ID, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	if err := st.CreateChatSession(session); err != nil {
		t.Fatal(err)
	}
	boundaryID := store.NewChatMessageID()
	if err := st.AppendChatMessage(store.ChatMessage{ID: boundaryID, SessionID: session.ID, Message: schema.UserMessage("task"), CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	refs := []string{"prior_memory:version:mem-example"}
	message := WithSummaryMemorySources(schema.UserMessage("past summary"), refs)
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(message); err != nil {
		t.Fatal(err)
	}
	var restored schema.Message
	if err := gob.NewDecoder(&buf).Decode(&restored); err != nil {
		t.Fatal(err)
	}
	ctx := WithSummaryPersistence(context.Background(), SummaryPersistence{ContextID: "leader:" + session.ID, ProjectID: project.ID, SessionID: session.ID, CoveredThroughMessageID: boundaryID})
	finalize := persistentSummaryFinalizer(st, log.New(log.Options{Level: log.LevelError, Writer: io.Discard}))
	if _, err := finalize(ctx, []*schema.Message{&restored}, schema.AssistantMessage("first", nil)); err != nil {
		t.Fatal(err)
	}
	saved, err := st.GetContextSummaryBySession(session.ID)
	if err != nil || !reflect.DeepEqual(saved.MemorySources, refs) {
		t.Fatal(saved, err)
	}
	input := WithSummaryMemorySources(schema.UserMessage(saved.Summary), saved.MemorySources)
	if _, err := finalize(ctx, []*schema.Message{input}, schema.AssistantMessage("second", nil)); err != nil {
		t.Fatal(err)
	}
	saved, err = st.GetContextSummary(saved.ContextID)
	if err != nil || saved.Revision != 2 || !reflect.DeepEqual(saved.MemorySources, refs) {
		t.Fatal(saved, err)
	}
	stale := saved
	stale.Summary, stale.MemorySources = "stale", []string{"prior_memory:wrong:mem-wrong"}
	if _, err := st.SaveContextSummary(stale, 1); err == nil {
		t.Fatal("stale summary overwrote sources")
	}
	actual, err := st.GetContextSummary(saved.ContextID)
	if err != nil || !reflect.DeepEqual(actual, saved) {
		t.Fatal(actual, err)
	}
	// Generic JSON cannot forge the package-private marker, including old history.
	encoded, _ := json.Marshal(input)
	var decoded schema.Message
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	if len(confirmedMemorySources([]*schema.Message{&decoded})) != 0 {
		t.Fatal("JSON forged trusted source metadata")
	}
}
