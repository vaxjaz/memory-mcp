package server

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/vaxjaz/memory-mcp/internal/memory"
)

func connected(t *testing.T, store *memory.Store) *mcp.ClientSession {
	t.Helper()
	clientTransport, serverTransport := mcp.NewInMemoryTransports()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = New(store, "test").Run(context.Background(), serverTransport)
	}()
	t.Cleanup(func() { <-done })
	client := mcp.NewClient(&mcp.Implementation{Name: "review-test", Version: "1"}, nil)
	session, err := client.Connect(context.Background(), clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

// call returns the tool's text. A tool error is returned as an error with it.
func call(t *testing.T, session *mcp.ClientSession, name string, args map[string]any) (string, error) {
	t.Helper()
	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		return "", err
	}
	texts := []string{}
	for _, content := range result.Content {
		if text, ok := content.(*mcp.TextContent); ok {
			texts = append(texts, text.Text)
		}
	}
	joined := strings.Join(texts, "\n")
	if result.IsError {
		return joined, errors.New(joined)
	}
	return joined, nil
}

// The recall review is reachable through the cleanup tool: its schema names
// the review arguments down to the cue samples, and each action works.
func TestRecallReviewRunsThroughTheCleanupTool(t *testing.T) {
	store, err := memory.Open(filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	project := t.TempDir()
	if err = store.HookBind(context.Background(), project, "project:demo"); err != nil {
		t.Fatal(err)
	}
	session := connected(t, store)
	tools, err := session.ListTools(context.Background(), nil)
	if err != nil || len(tools.Tools) != 7 {
		t.Fatal(len(tools.Tools), err)
	}
	var schema []byte
	for _, tool := range tools.Tools {
		if tool.Name == "memory_cleanup" {
			schema, _ = json.Marshal(tool.InputSchema)
		}
	}
	for _, path := range []string{`"review_code"`, `"decisions"`, `"cueMatch"`, `"samples"`, `"tool_input"`, `"non_derivable"`} {
		if !strings.Contains(string(schema), path) {
			t.Fatal("cleanup schema lacks", path)
		}
	}
	// A record written now waits for the review; it does not interrupt.
	written, err := call(t, session, "memory_experience_record", map[string]any{"scope": "project:demo", "project": project, "title": "待审的合成事实",
		"admission": map[string]any{"future_decision": "动结算入口前先核对各环境配置来源。", "evidence_ref": "pending fixture"},
		"experience": map[string]any{"fact": "结算编码由各环境的线下系统分别配置，代码里没有默认值。",
			"evidence": []any{map[string]any{"kind": "business", "reference": "pending fixture", "observation": "合成事实"}},
			"cues": []any{map[string]any{"cue_id": "settlement", "label": "结算编码", "evidence_refs": []string{"pending fixture"},
				"matches": []any{map[string]any{"op": "token", "normalize": "whitespace", "entrances": []string{"settlementCode"}}}}}}})
	if err != nil {
		t.Fatal(err)
	}
	var receipt memory.ExperienceReceipt
	if err = json.Unmarshal([]byte(written), &receipt); err != nil || receipt.ID == "" {
		t.Fatal(written, err)
	}
	// The session-start hook issues the code; here the store stands in for it.
	claim, waiting, err := store.IssueReviewClaim(context.Background(), "zcode", "project:demo")
	if err != nil || claim.Code == "" || waiting != 1 {
		t.Fatal(claim.Code, waiting, err)
	}
	if _, err = call(t, session, "memory_cleanup", map[string]any{"action": "review_claim", "scope": "project:demo", "review_code": strings.Repeat("0", 32)}); err == nil {
		t.Fatal("an invented code was accepted")
	}
	out, err := call(t, session, "memory_cleanup", map[string]any{"action": "review_claim", "scope": "project:demo", "review_code": claim.Code})
	var output struct {
		Batch memory.ReviewBatch `json:"batch"`
	}
	if err = json.Unmarshal([]byte(out), &output); err != nil || len(output.Batch.Items) != 1 || output.Batch.Items[0].ID != receipt.ID || output.Batch.Complete {
		t.Fatal("batch was not returned", out, err)
	}
	cue := func(miss string) map[string]any {
		return map[string]any{"cue_id": "reviewed", "label": "结算入口", "evidence_refs": []string{"pending fixture"},
			"matches": []any{map[string]any{"op": "token", "normalize": "whitespace", "entrances": []string{"settlementCode"}}},
			"samples": map[string]any{
				"hit":  map[string]any{"tool_name": "Grep", "tool_input": map[string]any{"pattern": "settlementCode"}},
				"miss": map[string]any{"tool_name": "Grep", "tool_input": map[string]any{"pattern": miss}}}}
	}
	decision := func(miss string) map[string]any {
		return map[string]any{"entry_id": receipt.ID, "verdict": "recall",
			"evidence":      []any{map[string]any{"reference": "pending fixture", "supports": "结算编码的来源", "scope": "测试环境"}},
			"non_derivable": "各环境由运维分别配置，代码里看不到。",
			"changes":       "先确认当前环境的配置来源。",
			"cues":          []any{cue(miss)}}
	}
	// The decision holds the record back as a shadow: the cue is what the
	// replay has to judge against the live calls, so the record only counts.
	heldBack := decision("invoice")
	heldBack["shadow"] = true
	submit := func(d map[string]any) (string, error) {
		return call(t, session, "memory_cleanup", map[string]any{"action": "review_submit", "scope": "project:demo", "review_code": claim.Code, "decisions": []any{d}})
	}
	if refused, err := submit(decision("settlementCode")); err == nil || !strings.Contains(refused, "miss sample") {
		t.Fatal("a cue whose miss fires was admitted", refused, err)
	}
	if refused, err := submit(map[string]any{"entry_id": receipt.ID, "verdict": "recall"}); err == nil || !strings.Contains(refused, "non_derivable") {
		t.Fatal("a recall without its three answers was admitted", refused, err)
	}
	out, err = submit(heldBack)
	var submitted struct {
		Review memory.ReviewSubmitResult `json:"review"`
	}
	if err = json.Unmarshal([]byte(out), &submitted); err != nil || submitted.Review.Outcomes[0].RecallState != memory.RecallShadow {
		t.Fatal("review_submit", out, err)
	}
	out, err = call(t, session, "memory_cleanup", map[string]any{"action": "review_stats", "scope": "project:demo"})
	var stats struct {
		RecallStats memory.RecallStats `json:"recall_stats"`
	}
	if err = json.Unmarshal([]byte(out), &stats); err != nil || stats.RecallStats.Shadow != 1 || stats.RecallStats.ActiveClaim == nil {
		t.Fatal("review_stats", out, err)
	}
	if _, err = call(t, session, "memory_cleanup", map[string]any{"action": "review_release", "scope": "project:demo", "review_code": claim.Code}); err != nil {
		t.Fatal("review_release", err)
	}
	if active, err := store.ActiveReviewClaim(context.Background(), "project:demo"); err != nil || active != nil {
		t.Fatal("claim survived its release", active, err)
	}
	// A record may come without cues. It is stored, stays readable and silent,
	// and is NOT claimable: nothing nominated it for the review queue.
	bare, err := call(t, session, "memory_experience_record", map[string]any{"scope": "project:demo", "project": project, "title": "没有入口词的合成事实",
		"admission": map[string]any{"future_decision": "动对账任务前先确认节假日安排。", "evidence_ref": "bare fixture"},
		"experience": map[string]any{"fact": "对账文件在节假日的次日合并生成。",
			"evidence": []any{map[string]any{"kind": "business", "reference": "bare fixture", "observation": "合成事实"}}}})
	var plain memory.ExperienceReceipt
	if err = json.Unmarshal([]byte(bare), &plain); err != nil || plain.ID == "" || plain.TriggerPreview.RecordStatus != "pending" || plain.TriggerPreview.EntranceCount != 0 {
		t.Fatal("a record without cues was not stored", bare, err)
	}
	out, err = call(t, session, "memory_cleanup", map[string]any{"action": "review_claim", "scope": "project:demo"})
	// The cue-less record is not in the queue, and the shadow record has no
	// hit yet: with no observation to re-read, nothing is claimable and the
	// call says so. A plain W without recall rules waits for an explicit
	// nomination (a resubmission with cues); the shadow waits for its first
	// hit before a second review reads what it matched.
	if err == nil || !strings.Contains(out, "nothing is waiting for a review in this project") {
		t.Fatal("the queue was not empty after the shadow was held back", out, err)
	}
	// The shadow's first hit brings it back for its second review, and the
	// cue-less record is still not in that batch.
	if err = store.RecordRecallHits(context.Background(), []memory.ExperienceMatch{{ID: receipt.ID}}); err != nil {
		t.Fatal(err)
	}
	out, err = call(t, session, "memory_cleanup", map[string]any{"action": "review_claim", "scope": "project:demo"})
	output = struct {
		Batch memory.ReviewBatch `json:"batch"`
	}{}
	if err = json.Unmarshal([]byte(out), &output); err != nil || output.Batch.Code == "" || len(output.Batch.Items) != 1 || output.Batch.Items[0].ID != receipt.ID {
		t.Fatal("the shadow record did not return for its second review", out, err)
	}
	if output.Batch.Items[0].ID == plain.ID {
		t.Fatal("the cue-less record reached a review", out)
	}
	if output.Batch.Items[0].RecallStatus != "shadow" {
		t.Fatal("the returning record is not the shadow", output.Batch.Items)
	}
}
