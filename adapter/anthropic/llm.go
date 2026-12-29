package anthropic

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/cavos-io/rtp-agent/core/llm"
	"github.com/cavos-io/rtp-agent/library/telemetry"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

type LLM struct {
	apiKey               string
	model                string
	baseURL              string
	user                 string
	userSet              bool
	maxTokens            int
	maxTokensSet         bool
	temperature          float64
	tempSet              bool
	topK                 int
	topKSet              bool
	caching              string
	cachingSet           bool
	toolChoice           llm.ToolChoice
	toolChoiceSet        bool
	strictToolSchema     bool
	parallelToolCalls    bool
	parallelToolCallsSet bool
	readTimeout          time.Duration
	httpClient           *http.Client
}

type anthropicToolSpecProvider interface {
	AnthropicToolSpec() map[string]interface{}
}

type anthropicBetaToolProvider interface {
	AnthropicBetaFlag() string
}

type functionToolSchemaParser interface {
	ParseFunctionTools(format string) (map[string]interface{}, error)
}

const (
	anthropicAPIKeyEnv             = "ANTHROPIC_API_KEY"
	defaultAnthropicURL            = "https://api.anthropic.com"
	defaultAnthropicMode           = "claude-sonnet-4-6"
	defaultAnthropicConnectTimeout = 5 * time.Second
	defaultAnthropicReadTimeout    = 30 * time.Second
)

var anthropicPrefillModelPrefixes = []string{
	"claude-3-",
	"claude-sonnet-4-0",
	"claude-sonnet-4-2",
	"claude-sonnet-4-5",
	"claude-opus-4-0",
	"claude-opus-4-1",
	"claude-opus-4-2",
	"claude-opus-4-5",
	"claude-haiku-4-5",
}

type LLMOption func(*LLM)

func WithAnthropicBaseURL(baseURL string) LLMOption {
	return func(l *LLM) {
		if baseURL != "" {
			l.baseURL = strings.TrimRight(baseURL, "/")
		}
	}
}

func WithAnthropicUser(user string) LLMOption {
	return func(l *LLM) {
		l.user = user
		l.userSet = true
	}
}

func WithAnthropicMaxTokens(maxTokens int) LLMOption {
	return func(l *LLM) {
		l.maxTokens = maxTokens
		l.maxTokensSet = true
	}
}

func WithAnthropicTemperature(temperature float64) LLMOption {
	return func(l *LLM) {
		l.temperature = temperature
		l.tempSet = true
	}
}

func WithAnthropicTopK(topK int) LLMOption {
	return func(l *LLM) {
		l.topK = topK
		l.topKSet = true
	}
}

func WithAnthropicCaching(caching string) LLMOption {
	return func(l *LLM) {
		l.caching = caching
		l.cachingSet = true
	}
}

func WithAnthropicToolChoice(choice llm.ToolChoice) LLMOption {
	return func(l *LLM) {
		l.toolChoice = choice
		l.toolChoiceSet = true
	}
}

func WithAnthropicStrictToolSchema(strict bool) LLMOption {
	return func(l *LLM) {
		l.strictToolSchema = strict
	}
}

func WithAnthropicParallelToolCalls(parallel bool) LLMOption {
	return func(l *LLM) {
		l.parallelToolCalls = parallel
		l.parallelToolCallsSet = true
	}
}

func WithAnthropicReadTimeout(timeout time.Duration) LLMOption {
	return func(l *LLM) {
		if timeout > 0 {
			l.readTimeout = timeout
			l.httpClient = newAnthropicHTTPClient(http.DefaultTransport, defaultAnthropicConnectTimeout, timeout)
		}
	}
}

func NewLLM(apiKey string, model string, opts ...LLMOption) (*LLM, error) {
	if model == "" {
		model = defaultAnthropicMode
	}
	if apiKey == "" {
		apiKey = os.Getenv(anthropicAPIKeyEnv)
	}
	if apiKey == "" {
		return nil, errors.New("anthropic API key is required, either as argument or set ANTHROPIC_API_KEY environment variable")
	}
	llm := &LLM{
		apiKey:           apiKey,
		model:            model,
		baseURL:          defaultAnthropicURL,
		strictToolSchema: true,
		readTimeout:      defaultAnthropicReadTimeout,
		httpClient:       newAnthropicHTTPClient(http.DefaultTransport, defaultAnthropicConnectTimeout, defaultAnthropicReadTimeout),
	}
	for _, opt := range opts {
		opt(llm)
	}
	return llm, nil
}

func (l *LLM) Model() string {
	return l.model
}

func (l *LLM) Provider() string {
	u, err := url.Parse(l.baseURL)
	if err != nil || u.Host == "" {
		return "anthropic"
	}
	return u.Host
}

type anthropicMessage struct {
	Role    string                  `json:"role"`
	Content []anthropicContentBlock `json:"content"`
}

type anthropicContentBlock struct {
	Type         string         `json:"type"`
	Text         string         `json:"text,omitempty"`
	Source       map[string]any `json:"source,omitempty"`
	ID           string         `json:"id,omitempty"`
	Name         string         `json:"name,omitempty"`
	Input        any            `json:"input,omitempty"`
	ToolUseID    string         `json:"tool_use_id,omitempty"`
	Content      any            `json:"content,omitempty"`
	IsError      *bool          `json:"is_error,omitempty"`
	CacheControl map[string]any `json:"cache_control,omitempty"`
}

func (l *LLM) Chat(ctx context.Context, chatCtx *llm.ChatContext, opts ...llm.ChatOption) (llm.LLMStream, error) {
	options := &llm.ChatOptions{}
	for _, opt := range opts {
		opt(options)
	}

	connectOptions, err := options.EffectiveConnectOptions()
	if err != nil {
		return nil, err
	}
	connectTimeout := anthropicConnectTimeout(options.ConnectOptions)

	messages, systemMessages, err := buildAnthropicMessagesE(chatCtx)
	if err != nil {
		return nil, err
	}
	if anthropicModelDisablesPrefill(l.model) {
		messages = appendAnthropicTrailingUserMessage(messages)
	}
	cacheControl := l.anthropicEphemeralCacheControl()
	if cacheControl != nil {
		applyAnthropicMessageCacheControl(messages, cacheControl)
	}
	if err := validateAnthropicExtraParams(options.ExtraParams); err != nil {
		return nil, err
	}

	maxTokens := 1024
	if l.maxTokensSet {
		maxTokens = l.maxTokens
	}
	body := map[string]interface{}{
		"model":      l.model,
		"messages":   messages,
		"max_tokens": maxTokens,
		"stream":     true,
	}
	applyAnthropicExtraParams(body, options.ExtraParams)
	if len(systemMessages) > 0 {
		body["system"] = anthropicSystemBlocks(systemMessages, cacheControl)
	}
	applyAnthropicSystemCacheControl(body, cacheControl)
	applyAnthropicToolsCacheControl(body, cacheControl)
	if l.userSet {
		body["user"] = l.user
	}
	if l.tempSet {
		body["temperature"] = l.temperature
	}
	if l.topKSet {
		body["top_k"] = l.topK
	}

	var betaFlag string
	// Tool support
	if len(options.Tools) > 0 {
		tools := make([]map[string]interface{}, 0)
		for _, tool := range options.Tools {
			if _, providerOnly := tool.(llm.ProviderTool); providerOnly {
				if providerTool, ok := tool.(anthropicToolSpecProvider); ok {
					tools = append(tools, providerTool.AnthropicToolSpec())
					if betaTool, ok := tool.(anthropicBetaToolProvider); ok {
						if flag := betaTool.AnthropicBetaFlag(); flag != "" {
							betaFlag = flag
						}
					}
				}
				continue
			} else {
				if rawTool, ok := tool.(functionToolSchemaParser); ok {
					toolSpec, err := anthropicRawFunctionToolSpec(rawTool)
					if err != nil {
						return nil, err
					}
					tools = append(tools, toolSpec)
					continue
				}
				toolSpec := map[string]interface{}{
					"name":         tool.Name(),
					"description":  tool.Description(),
					"input_schema": llm.ToolParameters(tool),
				}
				if l.strictToolSchema {
					toolSpec["strict"] = true
				}
				tools = append(tools, toolSpec)
			}
		}
		if cacheControl != nil && len(tools) > 0 {
			tools[len(tools)-1]["cache_control"] = cacheControl
		}
		body["tools"] = tools
		toolChoice := options.ToolChoice
		if toolChoice == nil && l.toolChoiceSet {
			toolChoice = l.toolChoice
		}
		if anthropicToolChoiceNone(toolChoice) {
			body["tools"] = []map[string]interface{}{}
		}
		parallelToolCalls := options.ParallelToolCalls
		parallelToolCallsSet := options.ParallelToolCallsSet
		if !parallelToolCallsSet && l.parallelToolCallsSet {
			parallelToolCalls = l.parallelToolCalls
			parallelToolCallsSet = true
		}
		if providerToolChoice := buildAnthropicToolChoice(toolChoice, parallelToolCalls, parallelToolCallsSet); providerToolChoice != nil {
			body["tool_choice"] = providerToolChoice
		}
	}

	jsonBody, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	var lastErr error
	for attempt := 0; attempt <= connectOptions.MaxRetry; attempt++ {
		attemptCtx, attemptSpan := telemetry.StartSpan(ctx, "llm_request_run", trace.WithAttributes(attribute.Int(telemetry.AttrRetryCount, attempt), attribute.String(telemetry.AttrGenAIRequestModel, l.model), attribute.String(telemetry.AttrGenAIProviderName, "anthropic")))
		resp, err := l.startAnthropicStream(attemptCtx, jsonBody, betaFlag, connectTimeout)
		if err == nil {
			return &anthropicStream{
				attemptSpan:    attemptSpan,
				llm:            l,
				ctx:            ctx,
				jsonBody:       jsonBody,
				betaFlag:       betaFlag,
				connectOptions: connectOptions,
				connectTimeout: connectTimeout,
				retryAttempt:   attempt,
				resp:           resp,
				reader:         bufio.NewReader(resp.Body),
			}, nil
		}
		telemetry.RecordAttemptError(attemptSpan, err)
		attemptSpan.End()
		lastErr = err
		var statusErr *llm.APIStatusError
		if errors.As(lastErr, &statusErr) && statusErr.StatusCode == 499 {
			return anthropicEOFStream{}, nil
		}
		if attempt == connectOptions.MaxRetry || !anthropicShouldRetryError(lastErr) {
			if connectOptions.MaxRetry > 0 && attempt == connectOptions.MaxRetry && anthropicShouldRetryError(lastErr) {
				return nil, llm.NewAPIConnectionError(
					fmt.Sprintf("failed to generate LLM completion after %d attempts", connectOptions.MaxRetry+1),
				)
			}
			return nil, lastErr
		}
		if err := waitAnthropicRetryInterval(ctx, connectOptions.IntervalForRetry(attempt)); err != nil {
			return nil, err
		}
	}

	return nil, lastErr
}

type anthropicEOFStream struct{}

func (anthropicEOFStream) Next() (*llm.ChatChunk, error) {
	return nil, io.EOF
}

func (anthropicEOFStream) Close() error {
	return nil
}

func (l *LLM) startAnthropicStream(ctx context.Context, jsonBody []byte, betaFlag string, connectTimeout time.Duration) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, "POST", l.baseURL+"/v1/messages", bytes.NewBuffer(jsonBody))
	if err != nil {
		return nil, err
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", l.apiKey)
	req.Header.Set("anthropic-version", "2023-06-01")
	if betaFlag != "" {
		req.Header.Set("anthropic-beta", betaFlag)
	}

	client := l.httpClient
	if connectTimeout != defaultAnthropicConnectTimeout {
		client = newAnthropicHTTPClient(http.DefaultTransport, connectTimeout, l.readTimeout)
	}
	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, llm.NewAPITimeoutError("")
		}
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			return nil, llm.NewAPITimeoutError("")
		}
		return nil, llm.NewAPIConnectionError(anthropicConnectionErrorMessage(err))
	}
	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		message, body := parseAnthropicErrorBody(respBody)
		return nil, llm.CreateAPIErrorFromHTTP(message, resp.StatusCode, anthropicRequestID(resp.Header), body)
	}
	return resp, nil
}

type anthropicTimeoutRoundTripper struct {
	*http.Transport
	connectTimeout time.Duration
	readTimeout    time.Duration
}

type anthropicReadTimeoutConn struct {
	net.Conn
	readTimeout time.Duration
}

func (c *anthropicReadTimeoutConn) Read(p []byte) (int, error) {
	if c.readTimeout > 0 {
		_ = c.Conn.SetReadDeadline(time.Now().Add(c.readTimeout))
	}
	return c.Conn.Read(p)
}

func newAnthropicHTTPClient(base http.RoundTripper, connectTimeout time.Duration, readTimeout time.Duration) *http.Client {
	if connectTimeout <= 0 {
		connectTimeout = defaultAnthropicConnectTimeout
	}
	if readTimeout <= 0 {
		readTimeout = defaultAnthropicReadTimeout
	}
	if transport, ok := base.(*http.Transport); ok {
		cloned := transport.Clone()
		dialer := &net.Dialer{
			Timeout:   connectTimeout,
			KeepAlive: 30 * time.Second,
		}
		cloned.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
			conn, err := dialer.DialContext(ctx, network, address)
			if err != nil {
				return nil, err
			}
			return &anthropicReadTimeoutConn{Conn: conn, readTimeout: readTimeout}, nil
		}
		cloned.ResponseHeaderTimeout = readTimeout
		return &http.Client{Transport: &anthropicTimeoutRoundTripper{
			Transport:      cloned,
			connectTimeout: connectTimeout,
			readTimeout:    readTimeout,
		}}
	}
	return &http.Client{Transport: base}
}

func anthropicConnectTimeout(options *llm.APIConnectOptions) time.Duration {
	if options == nil || options.Timeout <= 0 {
		return defaultAnthropicConnectTimeout
	}
	return options.Timeout
}

func parseAnthropicErrorBody(respBody []byte) (string, any) {
	bodyText := strings.TrimSpace(string(respBody))
	if bodyText == "" {
		return "", nil
	}
	var parsed map[string]any
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return bodyText, bodyText
	}
	message := bodyText
	if errorBody, ok := parsed["error"].(map[string]any); ok {
		if nestedMessage, ok := errorBody["message"].(string); ok && nestedMessage != "" {
			message = nestedMessage
		}
	} else if topLevelMessage, ok := parsed["message"].(string); ok && topLevelMessage != "" {
		message = topLevelMessage
	}
	return message, parsed
}

func anthropicConnectionErrorMessage(err error) string {
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Err != nil {
		return urlErr.Err.Error()
	}
	return err.Error()
}

func anthropicShouldRetryError(err error) bool {
	var apiErr *llm.APIError
	return errors.As(err, &apiErr) && apiErr.Retryable
}

func waitAnthropicRetryInterval(ctx context.Context, interval time.Duration) error {
	if interval <= 0 {
		return nil
	}
	timer := time.NewTimer(interval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func applyAnthropicExtraParams(body map[string]any, params map[string]any) {
	for key, value := range params {
		if key == "max_tokens" {
			continue
		}
		body[key] = value
	}
}

func applyAnthropicSystemCacheControl(body map[string]any, cacheControl map[string]any) {
	if cacheControl == nil {
		return
	}
	switch system := body["system"].(type) {
	case []map[string]any:
		if len(system) > 0 {
			system[len(system)-1]["cache_control"] = cacheControl
		}
	case []any:
		if len(system) == 0 {
			return
		}
		if block, ok := system[len(system)-1].(map[string]any); ok {
			block["cache_control"] = cacheControl
		}
	}
}

func applyAnthropicToolsCacheControl(body map[string]any, cacheControl map[string]any) {
	if cacheControl == nil {
		return
	}
	switch tools := body["tools"].(type) {
	case []map[string]any:
		if len(tools) > 0 {
			tools[len(tools)-1]["cache_control"] = cacheControl
		}
	case []any:
		if len(tools) == 0 {
			return
		}
		if tool, ok := tools[len(tools)-1].(map[string]any); ok {
			tool["cache_control"] = cacheControl
		}
	}
}

func validateAnthropicExtraParams(params map[string]any) error {
	for _, key := range []string{"model", "messages", "stream", "timeout"} {
		if _, ok := params[key]; ok {
			return fmt.Errorf("extra param %q conflicts with reserved Anthropic request field", key)
		}
	}
	return nil
}

func (l *LLM) anthropicEphemeralCacheControl() map[string]any {
	if l.cachingSet && l.caching == "ephemeral" {
		return map[string]any{"type": "ephemeral"}
	}
	return nil
}

func anthropicRequestID(header http.Header) string {
	if requestID := header.Get("request-id"); requestID != "" {
		return requestID
	}
	for key, values := range header {
		if strings.EqualFold(key, "request-id") && len(values) > 0 {
			return values[0]
		}
	}
	return ""
}

func anthropicRawFunctionToolSpec(tool functionToolSchemaParser) (map[string]interface{}, error) {
	schema, err := tool.ParseFunctionTools("anthropic")
	if err != nil {
		return nil, err
	}
	spec := map[string]interface{}{}
	if name, ok := schema["name"]; ok {
		spec["name"] = name
	}
	if description, ok := schema["description"]; ok {
		spec["description"] = description
	} else {
		spec["description"] = ""
	}
	if parameters, ok := schema["parameters"]; ok {
		spec["input_schema"] = parameters
	} else {
		spec["input_schema"] = map[string]interface{}{}
	}
	return spec, nil
}

func buildAnthropicToolChoice(choice llm.ToolChoice, parallelToolCalls bool, parallelToolCallsSet bool) map[string]any {
	var toolChoice map[string]any
	switch tc := choice.(type) {
	case string:
		toolChoice = map[string]any{"type": "auto"}
		switch tc {
		case "auto":
			toolChoice = map[string]any{"type": "auto"}
		case "required":
			toolChoice = map[string]any{"type": "any"}
		case "none":
			return nil
		}
	case map[string]any:
		if tc["type"] != "function" {
			return nil
		}
		function, ok := tc["function"].(map[string]any)
		if !ok {
			return nil
		}
		name, ok := function["name"].(string)
		if !ok || name == "" {
			return nil
		}
		toolChoice = map[string]any{"type": "tool", "name": name}
	}
	if toolChoice == nil {
		return nil
	}
	if parallelToolCallsSet {
		toolChoice["disable_parallel_tool_use"] = !parallelToolCalls
	}
	return toolChoice
}

func anthropicToolChoiceNone(choice llm.ToolChoice) bool {
	tc, ok := choice.(string)
	return ok && tc == "none"
}

func anthropicModelDisablesPrefill(model string) bool {
	for _, prefix := range anthropicPrefillModelPrefixes {
		if strings.HasPrefix(model, prefix) {
			return false
		}
	}
	return true
}

func appendAnthropicTrailingUserMessage(messages []anthropicMessage) []anthropicMessage {
	if len(messages) == 0 || messages[len(messages)-1].Role != "assistant" {
		return messages
	}
	return append(messages, anthropicMessage{
		Role: "user",
		Content: []anthropicContentBlock{
			{Type: "text", Text: "(continue)"},
		},
	})
}

func applyAnthropicMessageCacheControl(messages []anthropicMessage, cacheControl map[string]any) {
	seenAssistant := false
	for i := len(messages) - 1; i >= 0; i-- {
		if len(messages[i].Content) == 0 {
			continue
		}
		switch messages[i].Role {
		case "assistant":
			if !seenAssistant {
				last := len(messages[i].Content) - 1
				messages[i].Content[last].CacheControl = cacheControl
				seenAssistant = true
			}
		case "user":
			if seenAssistant {
				last := len(messages[i].Content) - 1
				messages[i].Content[last].CacheControl = cacheControl
				return
			}
		}
	}
}

// TracesRequestAttempts reports that Chat records each provider attempt.
func (*LLM) TracesRequestAttempts() bool { return true }

type anthropicStream struct {
	attemptSpan    trace.Span
	llm            *LLM
	ctx            context.Context
	jsonBody       []byte
	betaFlag       string
	connectOptions llm.APIConnectOptions
	connectTimeout time.Duration
	retryAttempt   int

	resp   *http.Response
	reader *bufio.Reader
	cancel context.CancelFunc
	closed bool

	// internal states for tracking tool calls over multiple chunks
	toolCallActive      bool
	toolCallID          string
	toolName            string
	toolArgs            string
	requestID           string
	inputTokens         int
	outputTokens        int
	cacheCreationTokens int
	cacheReadTokens     int
	ignoringCoT         bool
	emittedChunk        bool
	emittedFinalUsage   bool
}

func buildAnthropicMessages(chatCtx *llm.ChatContext) ([]anthropicMessage, string) {
	messages, systemMessages, _ := buildAnthropicMessagesE(chatCtx)
	return messages, strings.Join(systemMessages, "\n")
}

func buildAnthropicMessagesE(chatCtx *llm.ChatContext) ([]anthropicMessage, []string, error) {
	messages := make([]anthropicMessage, 0, len(chatCtx.Items))
	systemMessages := make([]string, 0)
	var currentRole string
	instructionSeen := false
	content := make([]anthropicContentBlock, 0)

	flush := func() {
		if currentRole == "" || len(content) == 0 {
			return
		}
		messages = append(messages, anthropicMessage{
			Role:    currentRole,
			Content: content,
		})
		content = nil
	}

	appendBlocks := func(role string, blocks ...anthropicContentBlock) {
		if currentRole == "" || currentRole != role {
			flush()
			currentRole = role
			content = make([]anthropicContentBlock, 0, len(blocks))
		}
		content = append(content, blocks...)
	}

	groups, err := groupAnthropicChatItems(chatCtx.Items)
	if err != nil {
		return nil, nil, err
	}
	for _, group := range groups {
		for _, item := range group.flatten() {
			switch msg := item.(type) {
			case *llm.ChatMessage:
				if msg.Role == llm.ChatRoleSystem || msg.Role == llm.ChatRoleDeveloper {
					if text := msg.TextContent(); text != "" {
						if msg.Role == llm.ChatRoleSystem && !instructionSeen {
							systemMessages = append(systemMessages, text)
							instructionSeen = true
							continue
						}
						if instructionSeen {
							appendBlocks("user", anthropicContentBlock{
								Type: "text",
								Text: inlineAnthropicInstructions(text),
							})
							continue
						}
					}
					instructionSeen = true
					if msg.Role == llm.ChatRoleSystem {
						continue
					}
				}
				role := "user"
				if msg.Role == llm.ChatRoleAssistant {
					role = "assistant"
				}
				blocks, err := anthropicMessageContentBlocks(msg)
				if err != nil {
					return nil, nil, err
				}
				if len(blocks) > 0 {
					appendBlocks(role, blocks...)
				}
			case *llm.FunctionCall:
				block, err := anthropicToolUseBlock(msg)
				if err != nil {
					return nil, nil, err
				}
				appendBlocks("assistant", block)
			case *llm.FunctionCallOutput:
				appendBlocks("user", anthropicToolResultBlock(msg))
			}
		}
	}
	flush()

	if len(messages) == 0 || messages[0].Role != "user" {
		messages = append([]anthropicMessage{
			{
				Role: "user",
				Content: []anthropicContentBlock{
					{Type: "text", Text: "(empty)"},
				},
			},
		}, messages...)
	}

	return messages, systemMessages, nil
}

func inlineAnthropicInstructions(text string) string {
	return "<instructions>\n" + text + "\n</instructions>"
}

func anthropicSystemBlocks(systemMessages []string, cacheControl map[string]any) []anthropicContentBlock {
	blocks := make([]anthropicContentBlock, 0, len(systemMessages))
	for _, text := range systemMessages {
		blocks = append(blocks, anthropicContentBlock{Type: "text", Text: text})
	}
	if cacheControl != nil && len(blocks) > 0 {
		blocks[len(blocks)-1].CacheControl = cacheControl
	}
	return blocks
}

func anthropicMessageContentBlocks(msg *llm.ChatMessage) ([]anthropicContentBlock, error) {
	blocks := make([]anthropicContentBlock, 0, len(msg.Content))
	for _, c := range msg.Content {
		if strings.TrimSpace(c.Text) != "" {
			blocks = append(blocks, anthropicContentBlock{Type: "text", Text: c.Text})
		}
		if c.Image != nil {
			block, err := anthropicImageBlock(c.Image)
			if err != nil {
				return nil, err
			}
			blocks = append(blocks, block)
		}
	}
	return blocks, nil
}

func anthropicImageBlock(image *llm.ImageContent) (anthropicContentBlock, error) {
	img, err := llm.SerializeImage(image)
	if err != nil {
		return anthropicContentBlock{}, err
	}
	if img.ExternalURL != "" {
		return anthropicContentBlock{
			Type: "image",
			Source: map[string]any{
				"type": "url",
				"url":  img.ExternalURL,
			},
		}, nil
	}
	return anthropicContentBlock{
		Type: "image",
		Source: map[string]any{
			"type":       "base64",
			"data":       base64.StdEncoding.EncodeToString(img.DataBytes),
			"media_type": img.MIMEType,
		},
	}, nil
}

func anthropicToolUseBlock(fc *llm.FunctionCall) (anthropicContentBlock, error) {
	arguments := fc.Arguments
	if arguments == "" {
		arguments = "{}"
	}
	var input any
	if err := json.Unmarshal([]byte(arguments), &input); err != nil {
		return anthropicContentBlock{}, err
	}
	return anthropicContentBlock{
		Type:  "tool_use",
		ID:    fc.CallID,
		Name:  fc.Name,
		Input: input,
	}, nil
}

func anthropicToolResultBlock(fco *llm.FunctionCallOutput) anthropicContentBlock {
	isError := fco.IsError
	return anthropicContentBlock{
		Type:      "tool_result",
		ToolUseID: fco.CallID,
		Content:   anthropicToolResultContent(fco.Output),
		IsError:   &isError,
	}
}

func anthropicToolResultContent(output string) any {
	var parsed any
	if err := json.Unmarshal([]byte(output), &parsed); err == nil {
		if list, ok := parsed.([]any); ok {
			return list
		}
	}
	return output
}

type anthropicChatItemGroup struct {
	message     *llm.ChatMessage
	toolCalls   []*llm.FunctionCall
	toolOutputs []*llm.FunctionCallOutput
}

func groupAnthropicChatItems(items []llm.ChatItem) ([]*anthropicChatItemGroup, error) {
	groups := make([]*anthropicChatItemGroup, 0)
	groupsByID := make(map[string]*anthropicChatItemGroup)
	toolOutputs := make([]*llm.FunctionCallOutput, 0)

	addToGroup := func(groupID string, item llm.ChatItem) error {
		group := groupsByID[groupID]
		if group == nil {
			group = &anthropicChatItemGroup{}
			groupsByID[groupID] = group
			groups = append(groups, group)
		}
		return group.add(item)
	}

	replaceGroup := func(groupID string, item llm.ChatItem) error {
		group := &anthropicChatItemGroup{}
		if err := group.add(item); err != nil {
			return err
		}
		if existing := groupsByID[groupID]; existing != nil {
			for i, candidate := range groups {
				if candidate == existing {
					groups[i] = group
					break
				}
			}
		} else {
			groups = append(groups, group)
		}
		groupsByID[groupID] = group
		return nil
	}

	for _, item := range items {
		switch it := item.(type) {
		case *llm.ChatMessage:
			if it.Role == llm.ChatRoleAssistant {
				if err := addToGroup(anthropicGroupID(it.ID, nil), it); err != nil {
					return nil, err
				}
			} else {
				if err := replaceGroup(it.ID, it); err != nil {
					return nil, err
				}
			}
		case *llm.FunctionCall:
			if err := addToGroup(anthropicGroupID(it.ID, it.GroupID), it); err != nil {
				return nil, err
			}
		case *llm.FunctionCallOutput:
			toolOutputs = append(toolOutputs, it)
		}
	}

	groupsByCallID := make(map[string]*anthropicChatItemGroup)
	for _, group := range groups {
		for _, toolCall := range group.toolCalls {
			groupsByCallID[toolCall.CallID] = group
		}
	}
	for _, toolOutput := range toolOutputs {
		if group := groupsByCallID[toolOutput.CallID]; group != nil {
			if err := group.add(toolOutput); err != nil {
				return nil, err
			}
		}
	}
	for _, group := range groups {
		group.removeInvalidToolItems()
	}
	return groups, nil
}

func (g *anthropicChatItemGroup) add(item llm.ChatItem) error {
	switch it := item.(type) {
	case *llm.ChatMessage:
		if g.message != nil {
			return fmt.Errorf("only one message is allowed in a group")
		}
		g.message = it
	case *llm.FunctionCall:
		g.toolCalls = append(g.toolCalls, it)
	case *llm.FunctionCallOutput:
		g.toolOutputs = append(g.toolOutputs, it)
	}
	return nil
}

func (g *anthropicChatItemGroup) flatten() []llm.ChatItem {
	items := make([]llm.ChatItem, 0, 1+len(g.toolCalls)+len(g.toolOutputs))
	if g.message != nil {
		items = append(items, g.message)
	}
	for _, toolCall := range g.toolCalls {
		items = append(items, toolCall)
	}
	for _, toolOutput := range g.toolOutputs {
		items = append(items, toolOutput)
	}
	return items
}

func (g *anthropicChatItemGroup) removeInvalidToolItems() {
	if len(g.toolCalls) == len(g.toolOutputs) {
		return
	}

	outputCallIDs := make(map[string]bool)
	for _, toolOutput := range g.toolOutputs {
		outputCallIDs[toolOutput.CallID] = true
	}

	validCalls := make([]*llm.FunctionCall, 0, len(g.toolCalls))
	validOutputs := make([]*llm.FunctionCallOutput, 0, len(g.toolOutputs))
	validCallIDs := make(map[string]bool)
	for _, toolCall := range g.toolCalls {
		if outputCallIDs[toolCall.CallID] {
			validCalls = append(validCalls, toolCall)
			validCallIDs[toolCall.CallID] = true
		}
	}
	for _, toolOutput := range g.toolOutputs {
		if validCallIDs[toolOutput.CallID] {
			validOutputs = append(validOutputs, toolOutput)
		}
	}

	g.toolCalls = validCalls
	g.toolOutputs = validOutputs
}

func anthropicGroupID(itemID string, groupID *string) string {
	if groupID != nil && *groupID != "" {
		return *groupID
	}
	for i, r := range itemID {
		if r == '/' {
			return itemID[:i]
		}
	}
	return itemID
}

func (s *anthropicStream) Next() (chunk *llm.ChatChunk, nextErr error) {
	defer func() {
		if nextErr != nil && s.attemptSpan != nil {
			telemetry.RecordAttemptError(s.attemptSpan, nextErr)
			s.attemptSpan.End()
		}
	}()
	for {
		if s.closed {
			return nil, io.EOF
		}

		line, err := s.reader.ReadString('\n')
		if err != nil {
			if err == io.EOF {
				if chunk := s.finalUsageChunk(); chunk != nil && !s.closed {
					s.closeResponseBody()
					return markAnthropicStreamChunk(s, chunk), nil
				}
				s.closeResponseBody()
				return nil, io.EOF
			}
			if s.closed {
				return nil, io.EOF
			}
			wrappedErr := s.wrapReadError(err)
			if retryErr := s.retryBeforeOutput(wrappedErr); retryErr == nil {
				continue
			} else if retryErr != wrappedErr {
				return nil, retryErr
			}
			return nil, wrappedErr
		}

		line = strings.TrimSpace(line)
		data, ok := anthropicSSEData(line)
		if line == "" || !ok {
			continue
		}

		data, err = s.completeAnthropicSSEData(data)
		if err != nil {
			if s.closed {
				return nil, io.EOF
			}
			wrappedErr := s.wrapReadError(err)
			if retryErr := s.retryBeforeOutput(wrappedErr); retryErr == nil {
				continue
			} else if retryErr != wrappedErr {
				return nil, retryErr
			}
			return nil, wrappedErr
		}

		var event struct {
			Type string `json:"type"`

			// message_start fields
			Message *struct {
				ID    *string `json:"id"`
				Usage *struct {
					InputTokens              *int `json:"input_tokens"`
					OutputTokens             int  `json:"output_tokens"`
					CacheCreationInputTokens int  `json:"cache_creation_input_tokens"`
					CacheReadInputTokens     int  `json:"cache_read_input_tokens"`
				} `json:"usage"`
			} `json:"message"`

			// message_delta fields
			Usage *struct {
				OutputTokens *int `json:"output_tokens"`
			} `json:"usage"`

			// content_block_start fields
			ContentBlock *struct {
				Type *string `json:"type"`
				ID   *string `json:"id"`
				Name *string `json:"name"`
			} `json:"content_block"`

			// content_block_delta fields
			Delta *struct {
				Type        *string `json:"type"`
				Text        *string `json:"text"`
				PartialJson *string `json:"partial_json"`
			} `json:"delta"`
		}

		if err := json.Unmarshal([]byte(data), &event); err != nil {
			wrappedErr := s.wrapReadError(err)
			if retryErr := s.retryBeforeOutput(wrappedErr); retryErr == nil {
				continue
			} else if retryErr != wrappedErr {
				return nil, retryErr
			}
			return nil, wrappedErr
		}

		switch event.Type {
		case "message_start":
			if event.Message == nil || event.Message.Usage == nil {
				wrappedErr := s.wrapReadError(errors.New("message_start missing message usage"))
				if retryErr := s.retryBeforeOutput(wrappedErr); retryErr == nil {
					continue
				} else if retryErr != wrappedErr {
					return nil, retryErr
				}
				return nil, wrappedErr
			}
			if event.Message.ID == nil {
				wrappedErr := s.wrapReadError(errors.New("message_start missing message id"))
				if retryErr := s.retryBeforeOutput(wrappedErr); retryErr == nil {
					continue
				} else if retryErr != wrappedErr {
					return nil, retryErr
				}
				return nil, wrappedErr
			}
			if event.Message.Usage.InputTokens == nil {
				wrappedErr := s.wrapReadError(errors.New("message_start missing input_tokens"))
				if retryErr := s.retryBeforeOutput(wrappedErr); retryErr == nil {
					continue
				} else if retryErr != wrappedErr {
					return nil, retryErr
				}
				return nil, wrappedErr
			}
			s.requestID = *event.Message.ID
			if s.attemptSpan != nil {
				s.attemptSpan.SetAttributes(attribute.StringSlice(telemetry.AttrProviderRequestIDs, []string{s.requestID}))
			}
			s.inputTokens = *event.Message.Usage.InputTokens
			s.outputTokens = event.Message.Usage.OutputTokens
			s.cacheCreationTokens = event.Message.Usage.CacheCreationInputTokens
			s.cacheReadTokens = event.Message.Usage.CacheReadInputTokens

		case "content_block_start":
			if event.ContentBlock == nil {
				wrappedErr := s.wrapReadError(errors.New("content_block_start missing content_block"))
				if retryErr := s.retryBeforeOutput(wrappedErr); retryErr == nil {
					continue
				} else if retryErr != wrappedErr {
					return nil, retryErr
				}
				return nil, wrappedErr
			}
			if event.ContentBlock.Type == nil {
				wrappedErr := s.wrapReadError(errors.New("content_block_start missing content_block type"))
				if retryErr := s.retryBeforeOutput(wrappedErr); retryErr == nil {
					continue
				} else if retryErr != wrappedErr {
					return nil, retryErr
				}
				return nil, wrappedErr
			}
			if *event.ContentBlock.Type == "tool_use" {
				if event.ContentBlock.ID == nil {
					wrappedErr := s.wrapReadError(errors.New("tool_use content_block missing id"))
					if retryErr := s.retryBeforeOutput(wrappedErr); retryErr == nil {
						continue
					} else if retryErr != wrappedErr {
						return nil, retryErr
					}
					return nil, wrappedErr
				}
				if event.ContentBlock.Name == nil {
					wrappedErr := s.wrapReadError(errors.New("tool_use content_block missing name"))
					if retryErr := s.retryBeforeOutput(wrappedErr); retryErr == nil {
						continue
					} else if retryErr != wrappedErr {
						return nil, retryErr
					}
					return nil, wrappedErr
				}
				s.toolCallActive = true
				s.toolCallID = *event.ContentBlock.ID
				s.toolName = *event.ContentBlock.Name
				s.toolArgs = ""
			}

		case "content_block_delta":
			if event.Delta == nil {
				wrappedErr := s.wrapReadError(errors.New("content_block_delta missing delta"))
				if retryErr := s.retryBeforeOutput(wrappedErr); retryErr == nil {
					continue
				} else if retryErr != wrappedErr {
					return nil, retryErr
				}
				return nil, wrappedErr
			}
			if event.Delta.Type == nil {
				wrappedErr := s.wrapReadError(errors.New("content_block_delta missing delta type"))
				if retryErr := s.retryBeforeOutput(wrappedErr); retryErr == nil {
					continue
				} else if retryErr != wrappedErr {
					return nil, retryErr
				}
				return nil, wrappedErr
			}
			if *event.Delta.Type == "text_delta" {
				if event.Delta.Text == nil {
					wrappedErr := s.wrapReadError(errors.New("text_delta missing text"))
					if retryErr := s.retryBeforeOutput(wrappedErr); retryErr == nil {
						continue
					} else if retryErr != wrappedErr {
						return nil, retryErr
					}
					return nil, wrappedErr
				}
				text, emit := s.visibleAnthropicTextDelta(*event.Delta.Text)
				if !emit {
					continue
				}
				return markAnthropicStreamChunk(s, &llm.ChatChunk{
					ID: s.requestID,
					Delta: &llm.ChoiceDelta{
						Role:    llm.ChatRoleAssistant,
						Content: text,
					},
				}), nil
			} else if *event.Delta.Type == "input_json_delta" {
				if !s.toolCallActive {
					wrappedErr := s.wrapReadError(errors.New("input_json_delta without tool_use content block"))
					if retryErr := s.retryBeforeOutput(wrappedErr); retryErr == nil {
						continue
					} else if retryErr != wrappedErr {
						return nil, retryErr
					}
					return nil, wrappedErr
				}
				if event.Delta.PartialJson == nil {
					wrappedErr := s.wrapReadError(errors.New("input_json_delta missing partial_json"))
					if retryErr := s.retryBeforeOutput(wrappedErr); retryErr == nil {
						continue
					} else if retryErr != wrappedErr {
						return nil, retryErr
					}
					return nil, wrappedErr
				}
				s.toolArgs += *event.Delta.PartialJson
			}

		case "content_block_stop":
			if s.toolCallActive {
				chunk := &llm.ChatChunk{
					ID: s.requestID,
					Delta: &llm.ChoiceDelta{
						Role: llm.ChatRoleAssistant,
						ToolCalls: []llm.FunctionToolCall{
							{
								CallID:    s.toolCallID,
								Name:      s.toolName,
								Arguments: s.toolArgs,
								Type:      "function",
							},
						},
					},
				}
				s.toolCallActive = false
				s.toolCallID = ""
				s.toolName = ""
				s.toolArgs = ""
				return markAnthropicStreamChunk(s, chunk), nil
			}

		case "message_delta":
			if event.Usage == nil {
				wrappedErr := s.wrapReadError(errors.New("message_delta missing usage"))
				if retryErr := s.retryBeforeOutput(wrappedErr); retryErr == nil {
					continue
				} else if retryErr != wrappedErr {
					return nil, retryErr
				}
				return nil, wrappedErr
			}
			if event.Usage.OutputTokens == nil {
				wrappedErr := s.wrapReadError(errors.New("message_delta missing output_tokens"))
				if retryErr := s.retryBeforeOutput(wrappedErr); retryErr == nil {
					continue
				} else if retryErr != wrappedErr {
					return nil, retryErr
				}
				return nil, wrappedErr
			}
			s.outputTokens = *event.Usage.OutputTokens

		case "message_stop":
			if chunk := s.finalUsageChunk(); chunk != nil {
				s.closeResponseBody()
				return markAnthropicStreamChunk(s, chunk), nil
			}

		case "error":
			message, body := parseAnthropicErrorBody([]byte(data))
			apiErr := llm.NewAPIError(message, body, !s.emittedChunk)
			if retryErr := s.retryBeforeOutput(apiErr); retryErr == nil {
				continue
			} else if retryErr != apiErr {
				return nil, retryErr
			}
			return nil, apiErr
		}
	}
}

func anthropicSSEData(line string) (string, bool) {
	if !strings.HasPrefix(line, "data:") {
		return "", false
	}
	data := strings.TrimPrefix(line, "data:")
	data = strings.TrimPrefix(data, " ")
	return data, true
}

func (s *anthropicStream) completeAnthropicSSEData(data string) (string, error) {
	if json.Valid([]byte(data)) {
		return data, nil
	}

	parts := []string{data}
	for {
		line, err := s.reader.ReadString('\n')
		if err != nil {
			if err == io.EOF {
				return strings.Join(parts, "\n"), nil
			}
			return "", err
		}
		line = strings.TrimSpace(line)
		if line == "" {
			return strings.Join(parts, "\n"), nil
		}
		dataPart, ok := anthropicSSEData(line)
		if !ok {
			continue
		}
		parts = append(parts, dataPart)
		joined := strings.Join(parts, "\n")
		if json.Valid([]byte(joined)) {
			return joined, nil
		}
	}
}

func (s *anthropicStream) retryBeforeOutput(err error) error {
	if s.attemptSpan != nil {
		telemetry.RecordAttemptError(s.attemptSpan, err)
		s.attemptSpan.End()
	}
	if s.emittedChunk || s.llm == nil || s.retryAttempt >= s.connectOptions.MaxRetry {
		if !s.emittedChunk && s.connectOptions.MaxRetry > 0 && s.retryAttempt >= s.connectOptions.MaxRetry && anthropicShouldRetryError(err) {
			return llm.NewAPIConnectionError(
				fmt.Sprintf("failed to generate LLM completion after %d attempts", s.connectOptions.MaxRetry+1),
			)
		}
		return err
	}
	if s.resp != nil && s.resp.Body != nil {
		_ = s.resp.Body.Close()
	}
	if waitErr := waitAnthropicRetryInterval(s.ctx, s.connectOptions.IntervalForRetry(s.retryAttempt)); waitErr != nil {
		if s.closed {
			return io.EOF
		}
		return waitErr
	}
	for s.retryAttempt < s.connectOptions.MaxRetry {
		s.retryAttempt++
		attemptCtx, attemptSpan := telemetry.StartSpan(s.ctx, "llm_request_run", trace.WithAttributes(attribute.Int(telemetry.AttrRetryCount, s.retryAttempt), attribute.String(telemetry.AttrGenAIProviderName, "anthropic"), attribute.String(telemetry.AttrGenAIRequestModel, s.llm.model)))
		s.attemptSpan = attemptSpan
		resp, startErr := s.llm.startAnthropicStream(attemptCtx, s.jsonBody, s.betaFlag, s.connectTimeout)
		if startErr == nil {
			s.resetAttempt(resp)
			return nil
		}
		telemetry.RecordAttemptError(attemptSpan, startErr)
		attemptSpan.End()
		var statusErr *llm.APIStatusError
		if errors.As(startErr, &statusErr) && statusErr.StatusCode == 499 {
			s.closed = true
			return io.EOF
		}
		if s.retryAttempt == s.connectOptions.MaxRetry || !anthropicShouldRetryError(startErr) {
			if s.connectOptions.MaxRetry > 0 && s.retryAttempt == s.connectOptions.MaxRetry && anthropicShouldRetryError(startErr) {
				return llm.NewAPIConnectionError(
					fmt.Sprintf("failed to generate LLM completion after %d attempts", s.connectOptions.MaxRetry+1),
				)
			}
			return startErr
		}
		if waitErr := waitAnthropicRetryInterval(s.ctx, s.connectOptions.IntervalForRetry(s.retryAttempt)); waitErr != nil {
			if s.closed {
				return io.EOF
			}
			return waitErr
		}
	}
	return llm.NewAPIConnectionError(
		fmt.Sprintf("failed to generate LLM completion after %d attempts", s.connectOptions.MaxRetry+1),
	)
}

func (s *anthropicStream) resetAttempt(resp *http.Response) {
	s.resp = resp
	s.reader = bufio.NewReader(resp.Body)
	s.toolCallActive = false
	s.toolCallID = ""
	s.toolName = ""
	s.toolArgs = ""
	s.requestID = ""
	s.inputTokens = 0
	s.outputTokens = 0
	s.cacheCreationTokens = 0
	s.cacheReadTokens = 0
	s.ignoringCoT = false
	s.emittedFinalUsage = false
}

func (s *anthropicStream) finalUsageChunk() *llm.ChatChunk {
	if s.emittedFinalUsage {
		return nil
	}
	s.emittedFinalUsage = true
	promptTokens := s.inputTokens + s.cacheCreationTokens + s.cacheReadTokens
	return &llm.ChatChunk{
		ID: s.requestID,
		Usage: &llm.CompletionUsage{
			PromptTokens:        promptTokens,
			CompletionTokens:    s.outputTokens,
			TotalTokens:         promptTokens + s.outputTokens,
			PromptCachedTokens:  s.cacheReadTokens,
			CacheCreationTokens: s.cacheCreationTokens,
			CacheReadTokens:     s.cacheReadTokens,
		},
	}
}

func markAnthropicStreamChunk(s *anthropicStream, chunk *llm.ChatChunk) *llm.ChatChunk {
	s.emittedChunk = true
	return chunk
}

func (s *anthropicStream) wrapReadError(err error) error {
	retryable := !s.emittedChunk
	if errors.Is(err, context.DeadlineExceeded) {
		return llm.NewAPITimeoutErrorWithRetryable("", retryable)
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return llm.NewAPITimeoutErrorWithRetryable("", retryable)
	}
	return llm.NewAPIConnectionErrorWithRetryable(err.Error(), retryable)
}

func (s *anthropicStream) visibleAnthropicTextDelta(text string) (string, bool) {
	if strings.HasPrefix(text, "<thinking>") {
		s.ignoringCoT = true
		return "", false
	}
	if s.ignoringCoT {
		if _, after, ok := strings.Cut(text, "</thinking>"); ok {
			s.ignoringCoT = false
			return after, true
		}
		return "", false
	}
	return text, true
}

func (s *anthropicStream) Close() error {
	if s.attemptSpan != nil {
		s.attemptSpan.End()
	}
	if s.closed {
		return nil
	}
	s.closed = true
	var err error
	if s.resp != nil && s.resp.Body != nil {
		err = s.resp.Body.Close()
	}
	if s.cancel != nil {
		s.cancel()
		s.cancel = nil
	}
	return err
}

func (s *anthropicStream) closeResponseBody() {
	if s.attemptSpan != nil {
		s.attemptSpan.End()
	}
	if s.closed {
		return
	}
	s.closed = true
	if s.resp != nil && s.resp.Body != nil {
		_ = s.resp.Body.Close()
	}
	if s.cancel != nil {
		s.cancel()
		s.cancel = nil
	}
}

// Deprecated: use LLM.
type AnthropicLLM = LLM

// Deprecated: use LLMOption.
type AnthropicOption = LLMOption

// Deprecated: use NewLLM.
func NewAnthropicLLM(apiKey string, model string, opts ...LLMOption) (*LLM, error) {
	return NewLLM(apiKey, model, opts...)
}
