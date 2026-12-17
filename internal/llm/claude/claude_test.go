package claude

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/anthropics/anthropic-sdk-go/v2"

	"github.com/Template7/chatbot/internal/llm"
)

var tool = llm.Tool{Name: "list_wallets", Description: "d", Properties: map[string]any{"walletId": map[string]any{"type": "string"}}, Required: []string{"walletId"}}

func TestParamsToolsAreStrict(t *testing.T) {
	m := &Model{Model: "claude-opus-5-5", Effort: "low", MaxTokens: 100}
	p := m.Params(llm.Request{System: "sys", Tools: []llm.Tool{tool}})
	b, _ := json.Marshal(p.Tools[0])
	var d struct {
		Strict bool `json:"strict"`
		Eager  bool `json:"eager_input_streaming"`
		Schema struct {
			AP       *bool    `json:"additionalProperties"`
			Required []string `json:"required"`
		} `json:"input_schema"`
	}
	_ = json.Unmarshal(b, &d)
	if !d.Strict || !d.Eager || d.Schema.AP == nil || *d.Schema.AP || len(d.Schema.Required) != 1 {
		t.Fatalf("tool = %s", b)
	}
	if p.OutputConfig.Effort != "low" || p.System[0].Text != "sys" || string(p.Model) != "claude-opus-5-5" {
		t.Fatalf("params = %+v", p)
	}
}

// A reply goes back exactly as Claude sent it: thinking blocks included.
func TestReplyRoundTripsWithThinking(t *testing.T) {
	var resp anthropic.BetaMessage
	raw := `{"id":"m","type":"message","role":"assistant","model":"x","stop_reason":"tool_use","usage":{"input_tokens":1,"output_tokens":1},"content":[
		{"type":"thinking","thinking":"","signature":"SIG"},
		{"type":"text","text":"Checking."},
		{"type":"tool_use","id":"t1","name":"list_wallets","input":{"walletId":"w1"}}]}`
	if err := json.Unmarshal([]byte(raw), &resp); err != nil {
		t.Fatal(err)
	}
	msg, stop := FromMessage(&resp)
	if stop != llm.StopToolUse || msg.Text != "Checking." || len(msg.ToolCalls) != 1 ||
		msg.ToolCalls[0].ID != "t1" || string(msg.ToolCalls[0].Input) != `{"walletId":"w1"}` {
		t.Fatalf("msg = %+v stop = %s", msg, stop)
	}
	results := llm.Message{Role: llm.RoleUser, ToolResults: []llm.ToolResult{{CallID: "t1", Name: "list_wallets", Content: `[]`}}}
	p := (&Model{}).Params(llm.Request{Messages: []llm.Message{{Role: llm.RoleUser, Text: "hi"}, msg, results}})
	b, _ := json.Marshal(p.Messages)
	for _, want := range []string{`"signature":"SIG"`, `"tool_use_id":"t1"`, `"type":"tool_result"`, `"role":"assistant"`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("messages lack %s: %s", want, b)
		}
	}
}

func TestStopReasons(t *testing.T) {
	for reason, want := range map[string]llm.Stop{"end_turn": llm.StopEnd, "refusal": llm.StopRefusal, "max_tokens": llm.StopMaxTokens, "tool_use": llm.StopToolUse} {
		var resp anthropic.BetaMessage
		_ = json.Unmarshal([]byte(`{"stop_reason":"`+reason+`","content":[]}`), &resp)
		if _, got := FromMessage(&resp); got != want {
			t.Errorf("%s: got %s want %s", reason, got, want)
		}
	}
}
