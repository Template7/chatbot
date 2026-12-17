// Package llm is the chatbot's view of a chat model, independent of provider.
//
// The agent speaks in these types; internal/llm/claude and internal/llm/gemini
// translate them to each provider's API. Which one runs is chosen once, when the
// server starts (CHAT_PROVIDER).
package llm

import (
	"context"
	"encoding/json"
	"errors"
)

// Tool is a function the model may call. Its input is a JSON object with these
// properties; properties not listed are rejected.
type Tool struct {
	Name        string
	Description string
	Properties  map[string]any // JSON Schema for each property
	Required    []string
}

// ToolCall is the model asking to run a tool.
type ToolCall struct {
	ID    string // may be empty: not every provider numbers its calls
	Name  string
	Input json.RawMessage // unvalidated: the tool must check it
}

// ToolResult answers one ToolCall.
type ToolResult struct {
	CallID  string
	Name    string
	Content string // JSON or an error message
	IsError bool
}

// Role says who wrote a message.
type Role string

const (
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
)

// Message is one entry in a conversation. A user message carries Text or
// ToolResults; an assistant message carries Text and/or ToolCalls.
type Message struct {
	Role        Role
	Text        string
	ToolCalls   []ToolCall
	ToolResults []ToolResult

	// Native is the provider's own copy of an assistant message. Providers send
	// it back unchanged on later requests, which keeps what the neutral fields
	// can't hold (Claude's thinking blocks, Gemini's thought signatures). A
	// conversation never changes provider, so it is always the right type.
	Native any
}

// Stop says why the model stopped.
type Stop string

const (
	StopEnd       Stop = "end"        // the reply is complete
	StopToolUse   Stop = "tool_use"   // the reply asks for tool calls
	StopMaxTokens Stop = "max_tokens" // the reply hit the output limit
	StopRefusal   Stop = "refusal"    // the model or its safety filter declined
)

// Request is one model call.
type Request struct {
	System   string
	Tools    []Tool
	Messages []Message
}

// Model sends one request, streams its visible text to onText, and returns the
// assistant message.
type Model interface {
	Stream(ctx context.Context, req Request, onText func(string)) (Message, Stop, error)
}

// ErrRateLimited wraps a provider's "too many requests" (HTTP 429) error.
var ErrRateLimited = errors.New("model rate limited")
