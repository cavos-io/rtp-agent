package openai

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/cavos-io/rtp-agent/core/llm"
)

func TestNewOpenAILLMWithBaseURLProviderUsesReferenceHost(t *testing.T) {
	model := NewOpenAILLMWithBaseURL("test-key", "gpt-4o", "https://gateway.openai.test/v1")

	if got := model.Provider(); got != "gateway.openai.test" {
		t.Fatalf("Provider() = %q, want gateway.openai.test", got)
	}
}

func TestBuildOpenAIChatMessagesSendsContentForSilentToolResult(t *testing.T) {
	call := llm.FunctionCall{ID: "turn/tool-1", CallID: "call_end", Name: "end_call", Arguments: `{}`}
	result := llm.MakeFunctionCallOutput(call, "", llm.StopResponse{})
	ctx := llm.NewChatContext()
	ctx.Items = []llm.ChatItem{&call, result.FncCallOut}

	messages := buildOpenAIChatMessages(ctx)
	if len(messages) != 2 || messages[1].Role != "tool" {
		t.Fatalf("messages = %#v, want tool call and tool result", messages)
	}
	raw, err := json.Marshal(messages[1])
	if err != nil {
		t.Fatal(err)
	}
	var sent map[string]any
	if err := json.Unmarshal(raw, &sent); err != nil {
		t.Fatal(err)
	}
	if _, ok := sent["content"].(string); !ok {
		t.Fatalf("tool message = %s, want a string content; the provider rejects null", raw)
	}
}

func TestBuildOpenAIChatMessagesGroupsToolCallsWithOutputs(t *testing.T) {
	ctx := llm.NewChatContext()
	groupID := "assistant-turn"
	ctx.Items = []llm.ChatItem{
		&llm.ChatMessage{ID: groupID, Role: llm.ChatRoleAssistant, Content: []llm.ChatContent{{Text: "checking"}}},
		&llm.FunctionCall{ID: groupID + "/tool-1", CallID: "call_lookup", Name: "lookup", Arguments: `{"city":"Paris"}`},
		&llm.FunctionCall{ID: groupID + "/tool-2", CallID: "call_weather", Name: "weather", Arguments: `{"city":"Paris"}`},
		&llm.FunctionCallOutput{ID: "lookup-output", CallID: "call_lookup", Name: "lookup", Output: "Paris"},
		&llm.FunctionCallOutput{ID: "weather-output", CallID: "call_weather", Name: "weather", Output: "sunny"},
	}

	messages := buildOpenAIChatMessages(ctx)

	if len(messages) != 3 {
		t.Fatalf("len(messages) = %d, want 3: %#v", len(messages), messages)
	}
	if messages[0].Role != "assistant" || messages[0].Content != "checking" {
		t.Fatalf("assistant message = %#v", messages[0])
	}
	if len(messages[0].ToolCalls) != 2 {
		t.Fatalf("len(ToolCalls) = %d, want 2", len(messages[0].ToolCalls))
	}
	if messages[0].ToolCalls[0].ID != "call_lookup" || messages[0].ToolCalls[1].ID != "call_weather" {
		t.Fatalf("ToolCalls = %#v", messages[0].ToolCalls)
	}
	if messages[1].Role != "tool" || messages[1].ToolCallID != "call_lookup" || messages[1].Content != "Paris" {
		t.Fatalf("first tool output = %#v", messages[1])
	}
	if messages[2].Role != "tool" || messages[2].ToolCallID != "call_weather" || messages[2].Content != "sunny" {
		t.Fatalf("second tool output = %#v", messages[2])
	}
}

func TestBuildOpenAIChatMessagesFiltersUnmatchedToolItems(t *testing.T) {
	ctx := llm.NewChatContext()
	ctx.Items = []llm.ChatItem{
		&llm.ChatMessage{ID: "user", Role: llm.ChatRoleUser, Content: []llm.ChatContent{{Text: "hello"}}},
		&llm.FunctionCall{ID: "orphan-call", CallID: "call_missing_output", Name: "lookup", Arguments: `{}`},
		&llm.FunctionCallOutput{ID: "orphan-output", CallID: "call_missing_call", Name: "lookup", Output: "ignored"},
	}

	messages := buildOpenAIChatMessages(ctx)

	if len(messages) != 1 {
		t.Fatalf("len(messages) = %d, want 1: %#v", len(messages), messages)
	}
	if messages[0].Role != "user" || messages[0].Content != "hello" {
		t.Fatalf("message = %#v, want user hello", messages[0])
	}
}

func TestBuildOpenAIChatMessagesSerializesEmptyTextAsBlankString(t *testing.T) {
	ctx := llm.NewChatContext()
	ctx.Items = []llm.ChatItem{
		&llm.ChatMessage{ID: "empty", Role: llm.ChatRoleUser},
	}

	messages := buildOpenAIChatMessages(ctx)

	if len(messages) != 1 {
		t.Fatalf("len(messages) = %d, want 1: %#v", len(messages), messages)
	}
	data, err := json.Marshal(messages[0])
	if err != nil {
		t.Fatalf("json.Marshal error = %v", err)
	}
	if got, want := string(data), `{"role":"user","content":" "}`; got != want {
		t.Fatalf("message JSON = %s, want %s", got, want)
	}
}

func TestBuildOpenAIChatMessagesCombinesTextOnlyParts(t *testing.T) {
	ctx := llm.NewChatContext()
	ctx.Items = []llm.ChatItem{
		&llm.ChatMessage{
			ID:   "multi-text",
			Role: llm.ChatRoleUser,
			Content: []llm.ChatContent{
				{Text: "first"},
				{Text: "second"},
			},
		},
	}

	messages := buildOpenAIChatMessages(ctx)

	if len(messages) != 1 {
		t.Fatalf("len(messages) = %d, want 1: %#v", len(messages), messages)
	}
	if got, want := messages[0].Content, "first\nsecond"; got != want {
		t.Fatalf("Content = %q, want combined text string %q", got, want)
	}
	if len(messages[0].MultiContent) != 0 {
		t.Fatalf("MultiContent = %#v, want text-only message serialized as string content", messages[0].MultiContent)
	}
}

func TestBuildOpenAIChatMessagesSerializesInstructionsAsText(t *testing.T) {
	ctx := llm.NewChatContext()
	ctx.Append(&llm.ChatMessage{
		Role: llm.ChatRoleSystem,
		Content: []llm.ChatContent{{
			Instructions: llm.NewInstructions("Follow the system policy."),
		}},
	})

	messages := buildOpenAIChatMessages(ctx)

	if len(messages) != 1 {
		t.Fatalf("len(messages) = %d, want 1: %#v", len(messages), messages)
	}
	if got, want := messages[0].Content, "Follow the system policy."; got != want {
		t.Fatalf("Content = %q, want instructions text %q", got, want)
	}
}

func TestOpenAIChatReasoningEffortRequestBody(t *testing.T) {
	high := []LLMOption{WithOpenAILLMReasoningEffort("high")}
	tools := llm.WithTools([]llm.Tool{requestTestTool{}})
	callHigh := llm.WithExtraParams(map[string]any{"reasoning_effort": "high"})

	cases := []struct {
		name  string
		model string
		opts  []LLMOption
		chat  []llm.ChatOption
		want  string
	}{
		{name: "tools override provider effort", model: "gpt-6-luna", opts: high, chat: []llm.ChatOption{tools}, want: "none"},
		{name: "tools override call effort", model: "gpt-6-luna", chat: []llm.ChatOption{tools, callHigh}, want: "none"},
		{name: "tools without config", model: "gpt-6-luna", chat: []llm.ChatOption{tools}, want: "none"},
		{name: "tools with default reasoning disabled", model: "gpt-6-luna", opts: []LLMOption{WithOpenAILLMDefaultReasoning(false)}, chat: []llm.ChatOption{tools}, want: "none"},
		{name: "no tools without config", model: "gpt-6-luna", want: "none"},
		{name: "no tools keeps provider effort", model: "gpt-6-luna", opts: high, want: "high"},
		{name: "gpt-5.5", model: "gpt-5.5", opts: high, chat: []llm.ChatOption{tools}, want: "none"},
		{name: "gpt-5.6", model: "gpt-5.6", opts: high, chat: []llm.ChatOption{tools}, want: "none"},
		{name: "gpt-5.6-luna", model: "gpt-5.6-luna", opts: high, chat: []llm.ChatOption{tools}, want: "none"},
		{name: "gpt-5.6-sol", model: "gpt-5.6-sol", opts: high, chat: []llm.ChatOption{tools}, want: "none"},
		{name: "gpt-5.6-terra", model: "gpt-5.6-terra", opts: high, chat: []llm.ChatOption{tools}, want: "none"},
		{name: "gpt-6-sol", model: "gpt-6-sol", opts: high, chat: []llm.ChatOption{tools}, want: "none"},
		{name: "gpt-6.1-terra", model: "gpt-6.1-terra", opts: high, chat: []llm.ChatOption{tools}, want: "none"},
		{name: "responses-only model without tools", model: "gpt-6-astra", opts: high, want: "high"},
		{name: "unlisted name keeps provider effort", model: "openai/gpt-6-luna", opts: high, chat: []llm.ChatOption{tools}, want: "high"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			capture := &captureDeadlineHTTPClient{statusCode: http.StatusBadRequest}
			model := NewOpenAILLMWithBaseURLAndHTTPClient("test-key", tc.model, "https://openai.test/v1", capture, tc.opts...)
			chat := append([]llm.ChatOption{llm.WithConnectOptions(llm.APIConnectOptions{MaxRetry: 0})}, tc.chat...)

			_, _ = startOpenAIChat(t, model, context.Background(), llm.NewChatContext(), chat...)

			var body map[string]any
			if err := json.Unmarshal([]byte(capture.requestBody), &body); err != nil {
				t.Fatalf("request body = %q: %v", capture.requestBody, err)
			}
			if got := body["reasoning_effort"]; got != tc.want {
				t.Fatalf("reasoning_effort = %v, want %q", got, tc.want)
			}
		})
	}
}

func TestOpenAIChatRejectsToolsForResponsesOnlyModels(t *testing.T) {
	for _, name := range []string{"gpt-6-astra", "gpt-6.1-sol", "gpt-6.2-astra", "gpt-6.2-sol"} {
		t.Run(name, func(t *testing.T) {
			capture := &captureDeadlineHTTPClient{}
			model := NewOpenAILLMWithBaseURLAndHTTPClient("test-key", name, "https://openai.test/v1", capture)

			_, err := startOpenAIChat(t, model, context.Background(), llm.NewChatContext(), llm.WithTools([]llm.Tool{requestTestTool{}}))

			var apiErr *llm.APIError
			if !errors.As(err, &apiErr) || apiErr.Retryable {
				t.Fatalf("error = %#v, want non-retryable API error", err)
			}
			if capture.requestBody != "" {
				t.Fatalf("request body = %s, want no request sent", capture.requestBody)
			}
		})
	}
}
