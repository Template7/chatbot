package gemini

import (
	"encoding/json"
	"strings"
	"testing"

	"google.golang.org/genai"

	"github.com/Template7/chatbot/internal/llm"
)

func TestConfigTools(t *testing.T) {
	m := &Model{Model: "gemini-3.5-flash-lite", Effort: "low", MaxTokens: 100}
	cfg := m.Config(llm.Request{System: "sys", Tools: []llm.Tool{
		{Name: "get_wallet_history", Description: "d", Properties: map[string]any{"walletId": map[string]any{"type": "string"}}, Required: []string{"walletId"}},
		{Name: "list_wallets", Description: "d"},
	}})
	b, _ := json.Marshal(cfg.Tools)
	for _, want := range []string{`"required":["walletId"]`, `"additionalProperties":false`, `"name":"list_wallets","parametersJsonSchema":{"additionalProperties":false,"properties":{},"type":"object"}`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("tools lack %s: %s", want, b)
		}
	}
	if cfg.SystemInstruction.Parts[0].Text != "sys" || cfg.ThinkingConfig.ThinkingLevel != genai.ThinkingLevelLow || cfg.MaxOutputTokens != 100 {
		t.Fatalf("config = %+v", cfg)
	}
	if (&Model{Model: "gemini-2.5-flash", Effort: "low"}).Config(llm.Request{}).ThinkingConfig != nil {
		t.Error("gemini 2.5 got a thinking level")
	}
}

// A streamed reply goes back exactly as sent: thought signatures included,
// or Gemini rejects the next request.
func TestReplyRoundTripsWithSignature(t *testing.T) {
	var col Collector
	chunks := []*genai.GenerateContentResponse{
		{Candidates: []*genai.Candidate{{Content: &genai.Content{Role: "model", Parts: []*genai.Part{{Text: "Check"}}}}}},
		{Candidates: []*genai.Candidate{{Content: &genai.Content{Role: "model", Parts: []*genai.Part{{Text: "ing."}, {
			FunctionCall:     &genai.FunctionCall{Name: "list_wallets", Args: map[string]any{"walletId": "w1"}},
			ThoughtSignature: []byte("SIG"),
		}}}, FinishReason: genai.FinishReasonStop}}},
	}
	var text string
	for _, c := range chunks {
		text += col.Add(c)
	}
	msg, stop, err := col.Result()
	if err != nil || stop != llm.StopToolUse || text != "Checking." || msg.Text != "Checking." ||
		len(msg.ToolCalls) != 1 || string(msg.ToolCalls[0].Input) != `{"walletId":"w1"}` {
		t.Fatalf("msg=%+v stop=%s err=%v text=%q", msg, stop, err, text)
	}
	results := llm.Message{Role: llm.RoleUser, ToolResults: []llm.ToolResult{
		{Name: "list_wallets", Content: `[{"id":"w1"}]`},
		{Name: "list_wallets", Content: "wallet not found", IsError: true},
	}}
	contents, err := Contents([]llm.Message{{Role: llm.RoleUser, Text: "hi"}, msg, results})
	if err != nil {
		t.Fatal(err)
	}
	if len(contents) != 3 || contents[1].Role != "model" || len(contents[1].Parts) != 2 || contents[1].Parts[0].Text != "Checking." || string(contents[1].Parts[1].ThoughtSignature) != "SIG" {
		t.Fatalf("contents = %+v", contents)
	}
	b, _ := json.Marshal(contents[2])
	for _, want := range []string{`"output":[{"id":"w1"}]`, `"error":"wallet not found"`, `"role":"user"`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("tool results lack %s: %s", want, b)
		}
	}
}

func TestStops(t *testing.T) {
	cases := map[string]struct {
		chunk *genai.GenerateContentResponse
		want  llm.Stop
	}{
		"end":      {&genai.GenerateContentResponse{Candidates: []*genai.Candidate{{Content: &genai.Content{Parts: []*genai.Part{{Text: "hi"}}}, FinishReason: genai.FinishReasonStop}}}, llm.StopEnd},
		"max":      {&genai.GenerateContentResponse{Candidates: []*genai.Candidate{{Content: &genai.Content{Parts: []*genai.Part{{Text: "hi"}}}, FinishReason: genai.FinishReasonMaxTokens}}}, llm.StopMaxTokens},
		"safety":   {&genai.GenerateContentResponse{Candidates: []*genai.Candidate{{FinishReason: genai.FinishReasonSafety}}}, llm.StopRefusal},
		"blocked":  {&genai.GenerateContentResponse{PromptFeedback: &genai.GenerateContentResponsePromptFeedback{BlockReason: genai.BlockedReasonSafety}}, llm.StopRefusal},
		"thoughts": {&genai.GenerateContentResponse{Candidates: []*genai.Candidate{{Content: &genai.Content{Parts: []*genai.Part{{Text: "plan", Thought: true}, {Text: "hi"}}}, FinishReason: genai.FinishReasonStop}}}, llm.StopEnd},
	}
	for name, c := range cases {
		var col Collector
		visible := col.Add(c.chunk)
		msg, stop, err := col.Result()
		if err != nil || stop != c.want {
			t.Errorf("%s: stop=%s err=%v", name, stop, err)
		}
		if name == "thoughts" && (visible != "hi" || msg.Text != "hi") {
			t.Errorf("thought text leaked: %q %q", visible, msg.Text)
		}
	}
	var col Collector
	col.Add(&genai.GenerateContentResponse{Candidates: []*genai.Candidate{{FinishReason: genai.FinishReasonMalformedFunctionCall}}})
	if _, _, err := col.Result(); err == nil {
		t.Error("malformed function call: no error")
	}
}

// An empty reply is kept in history but never sent back (Gemini rejects empty content).
func TestEmptyReplySkipped(t *testing.T) {
	contents, _ := Contents([]llm.Message{{Role: llm.RoleUser, Text: "hi"}, {Role: llm.RoleAssistant, Native: &genai.Content{Role: "model"}}})
	if len(contents) != 1 {
		t.Fatalf("contents = %+v", contents)
	}
}

// Streaming splits text across chunks and can send the thought signature alone
// in a final empty-text chunk. Gemini rejects an empty part sent back, so the
// pieces join into one part that carries the signature.
func TestStreamedPartsMerge(t *testing.T) {
	var col Collector
	for _, parts := range [][]*genai.Part{
		{{Text: "You have "}},
		{{Text: "100 usd."}},
		{{Text: "", ThoughtSignature: []byte("SIG")}},
	} {
		col.Add(&genai.GenerateContentResponse{Candidates: []*genai.Candidate{{Content: &genai.Content{Role: "model", Parts: parts}}}})
	}
	msg, stop, _ := col.Result()
	c := msg.Native.(*genai.Content)
	if stop != llm.StopEnd || len(c.Parts) != 1 || c.Parts[0].Text != "You have 100 usd." || string(c.Parts[0].ThoughtSignature) != "SIG" {
		t.Fatalf("parts = %+v", c.Parts)
	}

	// text, then a signed function call, then more text: three parts, none empty
	col = Collector{}
	for _, parts := range [][]*genai.Part{
		{{Text: "Checking."}},
		{{FunctionCall: &genai.FunctionCall{Name: "list_wallets"}, ThoughtSignature: []byte("S1")}},
		{{Text: ""}},
	} {
		col.Add(&genai.GenerateContentResponse{Candidates: []*genai.Candidate{{Content: &genai.Content{Role: "model", Parts: parts}}}})
	}
	msg, stop, _ = col.Result()
	c = msg.Native.(*genai.Content)
	if stop != llm.StopToolUse || len(c.Parts) != 2 || string(c.Parts[1].ThoughtSignature) != "S1" || string(msg.ToolCalls[0].Input) != "{}" {
		t.Fatalf("parts = %+v calls = %+v", c.Parts, msg.ToolCalls)
	}
	for i, p := range c.Parts {
		if plainText(p) && p.Text == "" {
			t.Errorf("part %d is empty", i)
		}
	}
}
