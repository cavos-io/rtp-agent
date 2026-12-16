package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/cavos-io/rtp-agent/core/audio"
	"github.com/cavos-io/rtp-agent/core/audio/model"
	"github.com/cavos-io/rtp-agent/core/llm"
	"github.com/cavos-io/rtp-agent/core/tts"
	cavosmath "github.com/cavos-io/rtp-agent/library/math"
	"github.com/cavos-io/rtp-agent/library/telemetry"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

const (
	llmFinishReasonError     = "error"
	llmFinishReasonCancelled = "cancelled"
	llmFinishReasonStop      = "stop"
	llmFinishReasonToolCall  = "tool_call"
	traceJSONKeyArguments    = "arguments"
	traceJSONKeyContent      = "content"
	traceJSONKeyName         = "name"
	traceJSONKeyParts        = "parts"
	traceJSONKeyRole         = "role"
	traceJSONKeyType         = "type"
	traceJSONRoleAssistant   = "assistant"
	traceJSONTypeText        = "text"
)

type LLMGenerationData struct {
	TextCh             chan string
	TextEventCh        chan LLMTextEvent
	FunctionCh         chan *llm.FunctionToolCall
	Done               chan struct{}
	GeneratedText      string
	GeneratedFunctions []llm.FunctionToolCall
	GeneratedExtra     map[string]any
	ID                 string
	TTFT               time.Duration
	TTFTSet            bool
	Duration           time.Duration
	RequestID          string
	Usage              *llm.CompletionUsage
	StreamErr          error
}

type LLMTextEvent struct {
	Text  string
	Flush bool
}

func PerformLLMInference(
	ctx context.Context,
	l llm.LLM,
	chatCtx *llm.ChatContext,
	tools []llm.Tool,
	options ...llm.ChatOption,
) (*LLMGenerationData, error) {
	return performLLMInference(ctx, l, chatCtx, tools, false, options...)
}

func PerformLLMInferenceWithTextEvents(
	ctx context.Context,
	l llm.LLM,
	chatCtx *llm.ChatContext,
	tools []llm.Tool,
	options ...llm.ChatOption,
) (*LLMGenerationData, error) {
	return performLLMInference(ctx, l, chatCtx, tools, true, options...)
}

func excludeTranscriptOnlyItems(chatCtx *llm.ChatContext) *llm.ChatContext {
	if chatCtx == nil {
		return chatCtx
	}
	hasTranscriptOnly := false
	for _, item := range chatCtx.Items {
		if msg, ok := item.(*llm.ChatMessage); ok && msg.TranscriptOnly {
			hasTranscriptOnly = true
			break
		}
	}
	if !hasTranscriptOnly {
		return chatCtx
	}
	return chatCtx.Copy(llm.ChatContextCopyOptions{ExcludeTranscriptOnly: true})
}

func performLLMInference(
	ctx context.Context,
	l llm.LLM,
	chatCtx *llm.ChatContext,
	tools []llm.Tool,
	emitTextEvents bool,
	options ...llm.ChatOption,
) (*LLMGenerationData, error) {
	data := &LLMGenerationData{
		TextCh:         make(chan string, 100),
		FunctionCh:     make(chan *llm.FunctionToolCall, 10),
		Done:           make(chan struct{}),
		GeneratedExtra: make(map[string]any),
		ID:             cavosmath.ShortUUID("item_"),
	}
	if emitTextEvents {
		data.TextEventCh = make(chan LLMTextEvent, 100)
	}

	chatCtx = excludeTranscriptOnlyItems(chatCtx)

	chatOptions := make([]llm.ChatOption, 0, len(options)+1)
	toolItems := make([]interface{}, 0, len(tools))
	for _, tool := range tools {
		toolItems = append(toolItems, tool)
	}
	toolCtx := llm.NewToolContext(toolItems)
	chatOptions = append(chatOptions, llm.WithTools(toolCtx.Flatten()))
	chatOptions = append(chatOptions, options...)
	nodeAttrs := []attribute.KeyValue{
		attribute.String(telemetry.AttrGenAIRequestModel, llm.Model(l)),
		attribute.String(telemetry.AttrGenAIProviderName, llm.Provider(l)),
	}
	nodeAttrs = append(nodeAttrs, llmToolSpanAttributes(toolCtx)...)
	ctx, nodeSpan := telemetry.StartSpan(ctx, "llm_node", trace.WithAttributes(nodeAttrs...))

	requestAttrs := []attribute.KeyValue{
		attribute.String(telemetry.AttrGenAIOperationName, "chat"),
		attribute.String(telemetry.AttrGenAIProviderName, normalizeGenAIProvider(llm.Provider(l))),
		attribute.String(telemetry.AttrGenAIRequestModel, llm.Model(l)),
		attribute.Bool(telemetry.AttrGenAIRequestStream, true),
		attribute.String(telemetry.AttrGenAIOutputType, "text"),
	}
	if telemetry.CaptureGenAIContent(ctx) {
		requestAttrs = append(requestAttrs, llmRequestContentAttributes(chatCtx, tools)...)
	}

	requestCtx, requestSpan := telemetry.StartSpan(ctx, "llm_request", trace.WithAttributes(requestAttrs...))
	runCtx, runSpan := telemetry.StartProviderAttempt(requestCtx, "llm_request_run", l, 0)

	startTime := time.Now()
	stream, err := l.Chat(runCtx, chatCtx, chatOptions...)
	if err != nil {
		recordInferenceSpanError(runCtx, runSpan, err)
		recordInferenceSpanError(requestCtx, requestSpan, err)
		runSpan.End()
		requestSpan.End()
		nodeSpan.End()
		return nil, err
	}

	providerRequestIDs := make([]string, 0, 1)

	go func() {
		defer close(data.TextCh)
		if data.TextEventCh != nil {
			defer close(data.TextEventCh)
		}
		defer close(data.FunctionCh)
		defer close(data.Done)
		defer stream.Close()
		defer func() {
			attrs := make([]attribute.KeyValue, 0, 1)
			if data.TTFTSet || data.TTFT > 0 {
				attrs = append(attrs, attribute.Float64(telemetry.AttrResponseTTFT, data.TTFT.Seconds()))
			}
			nodeSpan.SetAttributes(attrs...)

			finishReason := llmFinishReasonStop
			if len(data.GeneratedFunctions) > 0 {
				finishReason = llmFinishReasonToolCall
			}

			if isInferenceCancellation(requestCtx, data.StreamErr) {
				finishReason = llmFinishReasonCancelled
			} else if data.StreamErr != nil {
				finishReason = llmFinishReasonError

				recordInferenceSpanError(requestCtx, requestSpan, data.StreamErr)
				recordInferenceSpanError(runCtx, runSpan, data.StreamErr)
			}

			requestSpan.SetAttributes(
				attribute.String(telemetry.AttrGenAIResponseModel, llm.Model(l)),
				attribute.StringSlice(telemetry.AttrGenAIResponseReasons, []string{finishReason}),
			)

			if data.RequestID != "" {
				requestSpan.SetAttributes(attribute.String(telemetry.AttrGenAIResponseID, data.RequestID))
			}

			if len(providerRequestIDs) > 0 {
				runSpan.SetAttributes(attribute.StringSlice(telemetry.AttrProviderRequestIDs, providerRequestIDs))
			}

			if data.TTFTSet || data.TTFT > 0 {
				requestSpan.SetAttributes(attribute.Float64(telemetry.AttrGenAIResponseTTFC, data.TTFT.Seconds()))
			}

			if data.Usage != nil {
				setLLMUsageSpanAttributes(requestSpan, data.Usage, data.RequestID, llm.Model(l), llm.Provider(l), data.TTFT, data.Duration, errors.Is(data.StreamErr, context.Canceled) || ctx.Err() != nil)
			}

			if telemetry.CaptureGenAIContent(requestCtx) {
				if output := llmOutputMessagesJSON(data.GeneratedText, data.GeneratedFunctions, finishReason); output != "" {
					requestSpan.SetAttributes(attribute.String(telemetry.AttrGenAIOutputMessages, output))
				}
			}

			runSpan.End()
			requestSpan.End()
			nodeSpan.End()
		}()

		for {
			chunk, err := nextLLMChunk(ctx, stream)
			if err != nil {
				if err != io.EOF {
					data.StreamErr = err
				}
				break
			}

			if !data.TTFTSet && chunk.Delta != nil && (chunk.Delta.Content != "" || len(chunk.Delta.ToolCalls) > 0) {
				data.TTFT = time.Since(startTime)
				data.TTFTSet = true
			}
			data.Duration = time.Since(startTime)
			if chunk.ID != "" {
				data.RequestID = chunk.ID
				if !slices.Contains(providerRequestIDs, chunk.ID) {
					providerRequestIDs = append(providerRequestIDs, chunk.ID)
				}
			}
			if chunk.Usage != nil {
				usage := *chunk.Usage
				data.Usage = &usage
			}

			if chunk.Delta != nil {
				for key, value := range chunk.Delta.Extra {
					data.GeneratedExtra[key] = value
				}
				if chunk.Delta.Content != "" {
					data.GeneratedText += chunk.Delta.Content
					select {
					case data.TextCh <- chunk.Delta.Content:
					case <-ctx.Done():
						return
					}
					if data.TextEventCh != nil {
						select {
						case data.TextEventCh <- LLMTextEvent{Text: chunk.Delta.Content}:
						case <-ctx.Done():
							return
						}
					}
				}
				if chunk.Delta.Flush && data.TextEventCh != nil {
					select {
					case data.TextEventCh <- LLMTextEvent{Flush: true}:
					case <-ctx.Done():
						return
					}
				}
				for _, fc := range chunk.Delta.ToolCalls {
					if fc.Type != "function" {
						continue
					}
					f := fc
					f.ID = fmt.Sprintf("%s/fnc_%d", data.ID, len(data.GeneratedFunctions))
					data.GeneratedFunctions = append(data.GeneratedFunctions, f)
					select {
					case data.FunctionCh <- &f:
					case <-ctx.Done():
						return
					}
				}
			}
		}
	}()

	return data, nil
}

// Some provider adapters preserve cancellation text but discard its error cause.
// Require both the connection-error type and a canceled request in that case.
func isInferenceCancellation(ctx context.Context, err error) bool {
	if errors.Is(err, context.Canceled) {
		return true
	}
	var connectionErr *llm.APIConnectionError
	return ctx != nil && errors.Is(ctx.Err(), context.Canceled) &&
		errors.As(err, &connectionErr) && connectionErr.Message == context.Canceled.Error()
}

func recordInferenceSpanError(ctx context.Context, span trace.Span, err error) {
	if span == nil || err == nil || isInferenceCancellation(ctx, err) {
		return
	}

	span.SetAttributes(attribute.String(telemetry.AttrErrorType, fmt.Sprintf("%T", err)))

	if telemetry.RedactionEnabled(ctx) {
		span.SetStatus(codes.Error, "")

		return
	}

	span.RecordError(err)
	span.SetStatus(codes.Error, err.Error())
}

func setLLMUsageSpanAttributes(span trace.Span, usage *llm.CompletionUsage, requestID, modelName, modelProvider string, ttft, duration time.Duration, cancelled bool) {
	if span == nil || usage == nil {
		return
	}

	attrs := []attribute.KeyValue{
		attribute.Int(telemetry.AttrGenAIUsageInputTokens, usage.PromptTokens),
		attribute.Int(telemetry.AttrGenAIUsageOutputTokens, usage.CompletionTokens),
	}

	cacheRead := usage.CacheReadTokens
	if cacheRead == 0 {
		cacheRead = usage.PromptCachedTokens
	}

	if cacheRead != 0 {
		attrs = append(attrs,
			attribute.Int(telemetry.AttrGenAIUsageCacheRead, cacheRead),
			attribute.Int(telemetry.AttrGenAIInputCachedTokens, cacheRead),
		)
	}

	if usage.CacheCreationTokens != 0 {
		attrs = append(attrs, attribute.Int(telemetry.AttrGenAIUsageCacheWrite, usage.CacheCreationTokens))
	}

	span.SetAttributes(attrs...)

	metrics := &telemetry.LLMMetrics{
		RequestID:          requestID,
		TTFT:               ttft.Seconds(),
		Duration:           duration.Seconds(),
		Cancelled:          cancelled,
		CompletionTokens:   usage.CompletionTokens,
		PromptTokens:       usage.PromptTokens,
		PromptCachedTokens: usage.PromptCachedTokens,
		TotalTokens:        usage.TotalTokens,
		Metadata:           &telemetry.Metadata{ModelName: modelName, ModelProvider: modelProvider},
	}
	if payload, err := json.Marshal(metrics); err == nil {
		span.SetAttributes(attribute.String(telemetry.AttrLLMMetrics, string(payload)))
	}
}

func normalizeGenAIProvider(provider string) string {
	return telemetry.NormalizeGenAIProvider(provider)
}

func llmRequestContentAttributes(chatCtx *llm.ChatContext, tools []llm.Tool) []attribute.KeyValue {
	var attrs []attribute.KeyValue
	if payload := llmSystemInstructionsJSON(chatCtx); payload != "" {
		attrs = append(attrs, attribute.String(telemetry.AttrGenAISystemInstructions, payload))
	}

	if payload := llmInputMessagesJSON(chatCtx); payload != "" {
		attrs = append(attrs, attribute.String(telemetry.AttrGenAIInputMessages, payload))
	}

	definitions := make([]map[string]any, 0, len(tools))
	for _, tool := range tools {
		if tool == nil {
			continue
		}

		definition := map[string]any{traceJSONKeyType: "function", traceJSONKeyName: tool.Name()}
		if description := tool.Description(); description != "" {
			definition["description"] = description
		}

		definitions = append(definitions, definition)
	}

	if payload := marshalTraceJSON(definitions); payload != "" {
		attrs = append(attrs, attribute.String(telemetry.AttrGenAIToolDefinitions, payload))
	}

	return attrs
}

func llmSystemInstructionsJSON(chatCtx *llm.ChatContext) string {
	if chatCtx == nil {
		return ""
	}

	parts := make([]map[string]any, 0)

	for _, item := range chatCtx.Items {
		message, ok := item.(*llm.ChatMessage)
		if !ok || (message.Role != llm.ChatRoleSystem && message.Role != llm.ChatRoleDeveloper) {
			continue
		}

		if text := message.TextContent(); text != "" {
			parts = append(parts, map[string]any{traceJSONKeyType: traceJSONTypeText, traceJSONKeyContent: text})
		}
	}

	return marshalTraceJSON(parts)
}

func llmInputMessagesJSON(chatCtx *llm.ChatContext) string {
	if chatCtx == nil {
		return ""
	}

	messages := make([]map[string]any, 0, len(chatCtx.Items))
	for _, item := range chatCtx.Items {
		role, parts := llmInputMessageParts(item)
		if role == "" || len(parts) == 0 {
			continue
		}

		if appendLLMInputMessageParts(messages, item, parts) {
			continue
		}

		messages = append(messages, map[string]any{traceJSONKeyRole: role, traceJSONKeyParts: parts})
	}

	return marshalTraceJSON(messages)
}

func llmInputMessageParts(item llm.ChatItem) (string, []map[string]any) {
	switch value := item.(type) {
	case *llm.ChatMessage:
		if value.Role == llm.ChatRoleSystem || value.Role == llm.ChatRoleDeveloper {
			return "", nil
		}

		if text := value.TextContent(); text != "" {
			return string(value.Role), []map[string]any{{traceJSONKeyType: traceJSONTypeText, traceJSONKeyContent: text}}
		}
	case *llm.FunctionCall:
		return traceJSONRoleAssistant, []map[string]any{{traceJSONKeyType: llmFinishReasonToolCall, "id": value.CallID, traceJSONKeyName: value.Name, traceJSONKeyArguments: traceJSONValue(value.Arguments)}}
	case *llm.FunctionCallOutput:
		return "tool", []map[string]any{{traceJSONKeyType: "tool_call_response", "id": value.CallID, "response": traceJSONValue(value.Output)}}
	}

	return "", nil
}

func appendLLMInputMessageParts(messages []map[string]any, item llm.ChatItem, parts []map[string]any) bool {
	if _, ok := item.(*llm.FunctionCall); !ok || len(messages) == 0 {
		return false
	}

	previous := messages[len(messages)-1]

	previousParts, ok := previous[traceJSONKeyParts].([]map[string]any)
	if previous[traceJSONKeyRole] != traceJSONRoleAssistant || !ok {
		return false
	}

	previous[traceJSONKeyParts] = append(previousParts, parts...)

	return true
}

func llmOutputMessagesJSON(text string, calls []llm.FunctionToolCall, finishReason string) string {
	parts := make([]map[string]any, 0, len(calls)+1)
	if text != "" {
		parts = append(parts, map[string]any{traceJSONKeyType: traceJSONTypeText, traceJSONKeyContent: text})
	}

	for _, call := range calls {
		parts = append(parts, map[string]any{traceJSONKeyType: llmFinishReasonToolCall, "id": call.CallID, traceJSONKeyName: call.Name, traceJSONKeyArguments: traceJSONValue(call.Arguments)})
	}

	if len(parts) == 0 {
		return ""
	}

	return marshalTraceJSON([]map[string]any{{traceJSONKeyRole: traceJSONRoleAssistant, traceJSONKeyParts: parts, "finish_reason": finishReason}})
}

func traceJSONValue(raw string) any {
	var value any
	if raw != "" && json.Unmarshal([]byte(raw), &value) == nil {
		return value
	}

	return raw
}

func marshalTraceJSON(value any) string {
	v := reflect.ValueOf(value)
	if !v.IsValid() {
		return ""
	}
	switch v.Kind() {
	case reflect.Slice, reflect.Map, reflect.String, reflect.Array:
		if v.Len() == 0 {
			return ""
		}
	}

	payload, err := json.Marshal(value)
	if err != nil {
		return ""
	}

	return string(payload)
}

type llmChunkResult struct {
	chunk *llm.ChatChunk
	err   error
}

func nextLLMChunk(ctx context.Context, stream llm.LLMStream) (*llm.ChatChunk, error) {
	if ctx.Err() != nil {
		return stream.Next()
	}

	resultCh := make(chan llmChunkResult, 1)
	go func() {
		chunk, err := stream.Next()
		resultCh <- llmChunkResult{chunk: chunk, err: err}
	}()

	select {
	case result := <-resultCh:
		return result.chunk, result.err
	case <-ctx.Done():
		timer := time.NewTimer(time.Millisecond)
		defer timer.Stop()
		select {
		case result := <-resultCh:
			return result.chunk, result.err
		case <-timer.C:
		}
		_ = stream.Close()
		return nil, ctx.Err()
	}
}

func llmToolSpanAttributes(toolCtx *llm.ToolContext) []attribute.KeyValue {
	if toolCtx == nil {
		return nil
	}

	functionTools := toolCtx.FunctionTools()
	functionToolNames := make([]string, 0, len(functionTools))
	for name := range functionTools {
		functionToolNames = append(functionToolNames, name)
	}
	sort.Strings(functionToolNames)

	providerTools := toolCtx.ProviderTools()
	providerToolTypes := make([]string, 0, len(providerTools))
	for _, tool := range providerTools {
		providerToolTypes = append(providerToolTypes, typeName(tool))
	}

	toolsets := toolCtx.Toolsets()
	toolsetTypes := make([]string, 0, len(toolsets))
	for _, toolset := range toolsets {
		toolsetTypes = append(toolsetTypes, typeName(toolset))
	}

	return []attribute.KeyValue{
		attribute.StringSlice(telemetry.AttrFunctionTools, functionToolNames),
		attribute.StringSlice(telemetry.AttrProviderTools, providerToolTypes),
		attribute.StringSlice(telemetry.AttrToolSets, toolsetTypes),
	}
}

func typeName(v any) string {
	t := reflect.TypeOf(v)
	for t != nil && t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	if t == nil {
		return ""
	}
	return t.Name()
}

type TTSGenerationData struct {
	audioReceivedNanos  atomic.Int64
	AudioCh             chan *model.AudioFrame
	TimedTextCh         chan tts.TimedString
	TTFB                time.Duration
	TTFBSet             bool
	StreamErr           error
	ForwardedAudio      bool
	StartedSpeakingAt   float64
	StoppedSpeakingAt   float64
	PublishedTranscript string
	playbackTiming      *playbackTiming
	stopPlaybackTiming  func()
	timedTextDone       <-chan struct{}
}

type TTSInferenceOptions struct {
	StreamPacer             *tts.SentenceStreamPacerOptions
	TextTransforms          []tts.TextTransform
	PreserveTimedTranscript bool
	RequireAudio            bool
	textTransformsSet       bool
	metricsHandler          func(*telemetry.TTSMetrics)
}

type TTSInferenceOption func(*TTSInferenceOptions)

func WithTTSStreamPacer(opts tts.SentenceStreamPacerOptions) TTSInferenceOption {
	return func(options *TTSInferenceOptions) {
		options.StreamPacer = &opts
	}
}

func WithTTSTextTransforms(transforms []tts.TextTransform) TTSInferenceOption {
	return func(options *TTSInferenceOptions) {
		options.TextTransforms = append([]tts.TextTransform(nil), transforms...)
		if transforms != nil && len(transforms) == 0 {
			options.TextTransforms = []tts.TextTransform{}
		}
		options.textTransformsSet = true
	}
}

func WithTTSPreserveTimedTranscript() TTSInferenceOption {
	return func(options *TTSInferenceOptions) {
		options.PreserveTimedTranscript = true
	}
}

func WithTTSRequireAudio() TTSInferenceOption {
	return func(options *TTSInferenceOptions) {
		options.RequireAudio = true
	}
}

func withTTSMetricsHandler(handler func(*telemetry.TTSMetrics)) TTSInferenceOption {
	return func(options *TTSInferenceOptions) {
		options.metricsHandler = handler
	}
}

type ttsInferenceMetrics struct {
	mu            sync.Mutex
	provider      tts.TTS
	handler       func(*telemetry.TTSMetrics)
	streamed      bool
	requestID     string
	segmentID     string
	startedAt     time.Time
	firstAudioAt  time.Time
	text          strings.Builder
	audioDuration float64
	providerData  []*telemetry.TTSMetrics
	unsubscribe   func()
	requestSpan   trace.Span
	runSpan       trace.Span
	recordInput   bool

	// releaseAdapter gives back the shared stream adapter this inference holds.
	releaseAdapter func()
	releaseOnce    sync.Once
}

func newTTSInferenceMetrics(provider tts.TTS, streamed bool, handler func(*telemetry.TTSMetrics), requestSpan, runSpan trace.Span, recordInput bool) *ttsInferenceMetrics {
	metrics := &ttsInferenceMetrics{
		provider:    provider,
		handler:     handler,
		streamed:    streamed,
		requestSpan: requestSpan,
		runSpan:     runSpan,
		recordInput: recordInput,
	}
	metrics.subscribe(provider)
	return metrics
}

func (m *ttsInferenceMetrics) subscribe(source tts.TTS) {
	if m.unsubscribe != nil {
		m.unsubscribe()
		m.unsubscribe = nil
	}
	if collector, ok := source.(ttsMetricsCollector); ok {
		m.unsubscribe = collector.OnMetricsCollected(func(providerMetrics *telemetry.TTSMetrics) {
			if providerMetrics == nil {
				return
			}
			m.mu.Lock()
			copy := *providerMetrics
			m.providerData = append(m.providerData, &copy)
			m.mu.Unlock()
		})
	}
}

func (m *ttsInferenceMetrics) startAt(startedAt time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.startedAt.IsZero() {
		m.startedAt = startedAt
	}
}

func (m *ttsInferenceMetrics) addText(text string) {
	if text == "" {
		return
	}
	m.mu.Lock()
	_, _ = m.text.WriteString(text)
	m.mu.Unlock()
}

func (m *ttsInferenceMetrics) observeAudio(synthesized *tts.SynthesizedAudio) {
	if synthesized == nil || synthesized.Frame == nil || len(synthesized.Frame.Data) == 0 {
		return
	}
	m.mu.Lock()
	if m.firstAudioAt.IsZero() {
		m.firstAudioAt = time.Now()
		if !synthesized.SynthesisStartedAt.IsZero() && !synthesized.SynthesisStartedAt.After(m.firstAudioAt) {
			m.startedAt = synthesized.SynthesisStartedAt
		}
	}
	if synthesized.RequestID != "" {
		m.requestID = synthesized.RequestID
	}
	if synthesized.SegmentID != "" {
		m.segmentID = synthesized.SegmentID
	}
	m.audioDuration += audio.CalculateFrameDuration(synthesized.Frame)
	m.mu.Unlock()
}

// Observe frames before Collect combines them, so TTFB excludes the response tail.
type observedTTSChunkedStream struct {
	tts.ChunkedStream
	observe func(*tts.SynthesizedAudio)
}

func (s observedTTSChunkedStream) Next() (*tts.SynthesizedAudio, error) {
	audio, err := s.ChunkedStream.Next()
	if err == nil && audio != nil && audio.Frame != nil && len(audio.Frame.Data) > 0 {
		s.observe(audio)
	}
	return audio, err
}

func (m *ttsInferenceMetrics) emit(cancelled bool) {
	if m == nil {
		return
	}
	defer m.close()
	m.mu.Lock()
	startedAt := m.startedAt
	firstAudioAt := m.firstAudioAt
	text := m.text.String()
	metrics := &telemetry.TTSMetrics{
		Label:           m.provider.Label(),
		RequestID:       m.requestID,
		SegmentID:       m.segmentID,
		Timestamp:       time.Now(),
		TTFB:            -1,
		AudioDuration:   m.audioDuration,
		Cancelled:       cancelled,
		CharactersCount: utf8.RuneCountInString(text),
		Streamed:        m.streamed,
		Metadata: &telemetry.Metadata{
			ModelName:     tts.Model(m.provider),
			ModelProvider: tts.Provider(m.provider),
		},
	}
	providerData := append([]*telemetry.TTSMetrics(nil), m.providerData...)
	m.mu.Unlock()
	if startedAt.IsZero() || strings.TrimSpace(text) == "" {
		return
	}
	metrics.Duration = time.Since(startedAt).Seconds()
	if !firstAudioAt.IsZero() && !firstAudioAt.Before(startedAt) {
		metrics.TTFB = firstAudioAt.Sub(startedAt).Seconds()
	}
	mergeProviderTTSMetrics(metrics, providerData)

	providerRequestID := metrics.RequestID
	if metrics.RequestID == "" {
		metrics.RequestID = cavosmath.ShortUUID("")
	}

	if m.requestSpan != nil {
		if payload, err := json.Marshal(metrics); err == nil {
			m.requestSpan.SetAttributes(attribute.String(telemetry.AttrTTSMetrics, string(payload)))
		}

		if m.recordInput {
			m.requestSpan.SetAttributes(attribute.String(telemetry.AttrTTSInputText, text))
		}
	}

	if m.runSpan != nil && providerRequestID != "" {
		m.runSpan.SetAttributes(attribute.StringSlice(telemetry.AttrProviderRequestIDs, []string{providerRequestID}))
	}

	if m.handler != nil {
		m.handler(metrics)
	}
}

func (m *ttsInferenceMetrics) close() {
	if m == nil {
		return
	}
	if m.unsubscribe != nil {
		m.unsubscribe()
	}
	if m.releaseAdapter != nil {
		m.releaseOnce.Do(m.releaseAdapter)
	}
}

// sharedStreamAdapters lets inferences that overlap on one provider share one
// stream adapter. A provider reports each metric to every adapter wrapped around
// it, and each adapter attributes it to its own wrapper, so a separate adapter
// per inference would count the same provider usage once per inference.
var sharedStreamAdapters = struct {
	sync.Mutex
	adapters map[tts.TTS]*sharedStreamAdapter
}{adapters: map[tts.TTS]*sharedStreamAdapter{}}

type sharedStreamAdapter struct {
	adapter *tts.StreamAdapter
	refs    int
}

// acquireStreamAdapter returns the stream adapter for provider, shared with
// every inference that is running on it, and a function that gives it back. The
// adapter is dropped when the last inference releases it, so nothing outlives
// the replies that use it.
func acquireStreamAdapter(provider tts.TTS) (*tts.StreamAdapter, func()) {
	if provider == nil || !reflect.TypeOf(provider).Comparable() {
		return tts.NewStreamAdapter(provider), func() {}
	}
	sharedStreamAdapters.Lock()
	defer sharedStreamAdapters.Unlock()
	shared := sharedStreamAdapters.adapters[provider]
	if shared == nil {
		shared = &sharedStreamAdapter{adapter: tts.NewStreamAdapter(provider)}
		sharedStreamAdapters.adapters[provider] = shared
	}
	shared.refs++
	return shared.adapter, func() {
		sharedStreamAdapters.Lock()
		defer sharedStreamAdapters.Unlock()
		shared.refs--
		if shared.refs == 0 && sharedStreamAdapters.adapters[provider] == shared {
			delete(sharedStreamAdapters.adapters, provider)
		}
	}
}

func mergeProviderTTSMetrics(metrics *telemetry.TTSMetrics, providerData []*telemetry.TTSMetrics) {
	if metrics == nil {
		return
	}
	ambiguousRequestID := false
	if metrics.RequestID == "" {
		requestIDs := make(map[string]struct{})
		for _, providerMetrics := range providerData {
			if providerMetrics != nil && providerMetrics.RequestID != "" {
				requestIDs[providerMetrics.RequestID] = struct{}{}
			}
		}
		if len(requestIDs) == 1 {
			for requestID := range requestIDs {
				metrics.RequestID = requestID
			}
		} else if len(requestIDs) > 1 {
			ambiguousRequestID = true
		}
	}

	for _, providerMetrics := range providerData {
		if providerMetrics == nil {
			continue
		}
		if ambiguousRequestID && providerMetrics.RequestID != "" {
			continue
		}
		if providerMetrics.RequestID != "" && metrics.RequestID != "" && providerMetrics.RequestID != metrics.RequestID {
			continue
		}
		if providerMetrics.RequestID != "" {
			metrics.RequestID = providerMetrics.RequestID
		}
		if providerMetrics.SegmentID != "" {
			metrics.SegmentID = providerMetrics.SegmentID
		}
		mergeProviderTTSEnrichment(metrics, providerMetrics)
	}
}

func mergeProviderTTSEnrichment(metrics, providerMetrics *telemetry.TTSMetrics) {
	if metrics == nil || providerMetrics == nil {
		return
	}
	if providerMetrics.InputTokens != 0 {
		metrics.InputTokens = providerMetrics.InputTokens
	}
	if providerMetrics.OutputTokens != 0 {
		metrics.OutputTokens = providerMetrics.OutputTokens
	}
	if providerMetrics.TotalTokens != 0 {
		metrics.TotalTokens = providerMetrics.TotalTokens
	}
	if providerMetrics.AcquireTime != 0 {
		metrics.AcquireTime = providerMetrics.AcquireTime
	}
	if providerMetrics.ConnectionReused {
		metrics.ConnectionReused = true
	}
}

func PerformTTSInference(ctx context.Context, t tts.TTS, textCh <-chan string, opts ...TTSInferenceOption) (*TTSGenerationData, error) {
	data := &TTSGenerationData{
		AudioCh:     make(chan *model.AudioFrame, 100),
		TimedTextCh: make(chan tts.TimedString, 100),
	}

	var options TTSInferenceOptions
	for _, opt := range opts {
		opt(&options)
	}
	streamed := t.Capabilities().Streaming
	inferenceCtx, cancelInference := context.WithCancel(ctx)
	var inputStartMu sync.Mutex
	var inputStartedAt time.Time
	markInputStart := func() {
		inputStartMu.Lock()
		if inputStartedAt.IsZero() {
			inputStartedAt = time.Now()
		}
		inputStartMu.Unlock()
	}
	getInputStart := func() time.Time {
		inputStartMu.Lock()
		defer inputStartMu.Unlock()
		return inputStartedAt
	}
	input := tts.NewTextStream(func(ctx context.Context) (string, error) {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case text, ok := <-textCh:
			if !ok {
				return "", io.EOF
			}

			return text, nil
		}
	}, func() error {
		cancelInference()

		return nil
	})
	transforms := options.TextTransforms
	if !options.textTransformsSet {
		transforms = []tts.TextTransform{
			tts.FilterMarkdownTransform(),
			tts.FilterEmojiTransform(),
		}
	}

	transformedInput, err := tts.ApplyTextTransformPipeline(input, transforms)
	if err != nil {
		cancelInference()
		return nil, err
	}
	transformed := transformedInput
	transformedInput = tts.NewTextStream(func(ctx context.Context) (string, error) {
		text, err := transformed.Next(ctx)
		if err == nil && text != "" {
			markInputStart()
		}
		return text, err
	}, transformed.Close)
	ctx, span := telemetry.NewTTSNodeSpan(inferenceCtx, tts.Model(t), tts.Provider(t))
	requestCtx, requestSpan := telemetry.StartSpan(ctx, "tts_request", trace.WithAttributes(
		attribute.String(telemetry.AttrGenAIRequestModel, tts.Model(t)),
		attribute.String(telemetry.AttrGenAIProviderName, normalizeGenAIProvider(tts.Provider(t))),
		attribute.Bool(telemetry.AttrTTSStreaming, streamed),
		attribute.String(telemetry.AttrTTSLabel, t.Label()),
	))
	runCtx, runSpan := telemetry.StartProviderAttempt(requestCtx, "tts_request_run", t, 0)
	ctx = runCtx
	ctx, synthesisTiming := tts.WithSynthesisTiming(ctx)
	metrics := newTTSInferenceMetrics(t, streamed, options.metricsHandler, requestSpan, runSpan, !telemetry.RedactionEnabled(requestCtx))

	if !t.Capabilities().Streaming && !options.PreserveTimedTranscript {
		adapter, release := acquireStreamAdapter(t)
		metrics.releaseAdapter = release
		t = adapter
		metrics.subscribe(t)
	}

	if !t.Capabilities().Streaming {
		go func() {
			defer close(data.AudioCh)
			defer close(data.TimedTextCh)
			defer transformedInput.Close()
			defer cancelInference()
			defer span.End()
			defer requestSpan.End()
			defer runSpan.End()

			var text strings.Builder
			var startTime time.Time
			var startTimeSet bool
			for {
				chunk, inputErr := transformedInput.Next(ctx)
				if inputErr == io.EOF {
					break
				}
				if inputErr != nil {
					data.StreamErr = inputErr
					recordInferenceSpanError(runCtx, runSpan, inputErr)
					recordInferenceSpanError(requestCtx, requestSpan, inputErr)
					metrics.close()
					return
				}
				if !startTimeSet {
					startTime = getInputStart()
					startTimeSet = true
					metrics.startAt(startTime)
				}
				text.WriteString(chunk)
			}
			transformedText := text.String()
			if strings.TrimSpace(transformedText) == "" {
				metrics.close()
				return
			}
			metrics.addText(transformedText)

			startTime = time.Now()
			metrics.mu.Lock()
			metrics.startedAt = startTime
			metrics.mu.Unlock()
			stream, err := t.Synthesize(ctx, transformedText)
			value := reflect.ValueOf(stream)
			if err == nil && (!value.IsValid() || (value.Kind() == reflect.Pointer && value.IsNil())) {
				err = fmt.Errorf("TTS returned nil chunked stream")
			}
			if err != nil {
				data.StreamErr = err
				recordInferenceSpanError(runCtx, runSpan, err)
				recordInferenceSpanError(requestCtx, requestSpan, err)
				metrics.close()
				return
			}
			defer func() {
				metrics.emit(errors.Is(data.StreamErr, context.Canceled) || ctx.Err() != nil)
			}()
			stream = observedTTSChunkedStream{ChunkedStream: stream, observe: func(audio *tts.SynthesizedAudio) {
				if audio.SynthesisStartedAt.IsZero() {
					copy := *audio
					copy.SynthesisStartedAt = synthesisTiming.StartedAt()
					audio = &copy
				}
				metrics.observeAudio(audio)
				if audio.Frame.SampleRate > 0 {
					data.audioReceivedNanos.Add(int64(float64(audio.Frame.SamplesPerChannel) / float64(audio.Frame.SampleRate) * float64(time.Second)))
				}
				if !data.TTFBSet {
					anchor := startTime
					if !audio.SynthesisStartedAt.IsZero() && !audio.SynthesisStartedAt.After(time.Now()) {
						anchor = audio.SynthesisStartedAt
					}
					data.TTFB = time.Since(anchor)
					data.TTFBSet = true
					span.SetAttributes(attribute.Float64(telemetry.AttrResponseTTFB, data.TTFB.Seconds()))
				}
			}}
			var frame *model.AudioFrame
			if options.PreserveTimedTranscript {
				var timedTranscript []tts.TimedString
				frame, timedTranscript, err = tts.CollectWithTimedTranscript(stream)
				if err != nil || frame == nil {
					if err != nil {
						data.StreamErr = err
					} else {
						data.StreamErr = fmt.Errorf("no audio frames were pushed for text: %s", transformedText)
					}

					recordInferenceSpanError(runCtx, runSpan, data.StreamErr)
					recordInferenceSpanError(requestCtx, requestSpan, data.StreamErr)
					return
				}
				for _, timedText := range timedTranscript {
					data.TimedTextCh <- timedText
				}
			} else {
				frame, err = tts.Collect(stream)
				if err != nil || frame == nil {
					if err != nil {
						data.StreamErr = err
					} else {
						data.StreamErr = fmt.Errorf("no audio frames were pushed for text: %s", transformedText)
					}

					recordInferenceSpanError(runCtx, runSpan, data.StreamErr)
					recordInferenceSpanError(requestCtx, requestSpan, data.StreamErr)
					return
				}
			}
			data.AudioCh <- frame
		}()
		return data, nil
	}

	streamCtx, cancelStream := context.WithCancel(ctx)
	stream, err := t.Stream(streamCtx)
	if err != nil {
		_ = transformedInput.Close()
		metrics.close()
		recordInferenceSpanError(runCtx, runSpan, err)
		recordInferenceSpanError(requestCtx, requestSpan, err)
		runSpan.End()
		requestSpan.End()
		span.End()
		cancelStream()
		cancelInference()
		return nil, err
	}
	if options.StreamPacer != nil {
		stream = tts.NewSentenceStreamPacerWithOptions(streamCtx, stream, *options.StreamPacer)
	}

	go func() {
		defer close(data.AudioCh)
		defer close(data.TimedTextCh)
		defer transformedInput.Close()
		defer cancelStream()
		defer cancelInference()
		defer span.End()
		defer requestSpan.End()
		defer runSpan.End()

		var closeStreamOnce sync.Once
		closeStream := func() {
			closeStreamOnce.Do(func() {
				_ = stream.Close()
			})
		}
		done := make(chan struct{})
		defer close(done)
		defer closeStream()
		go func() {
			select {
			case <-streamCtx.Done():
				closeStream()
			case <-done:
			}
		}()

		markStartTime := func() { metrics.startAt(getInputStart()) }
		timeSinceStart := func(synthesisStartedAt time.Time) (time.Duration, bool) {
			anchor := synthesisStartedAt
			if anchor.IsZero() || anchor.After(time.Now()) {
				anchor = getInputStart()
			}
			if anchor.IsZero() {
				return 0, false
			}
			return time.Since(anchor), true
		}
		var streamErrMu sync.Mutex
		setStreamErr := func(err error) {
			if err == nil {
				return
			}
			streamErrMu.Lock()
			if data.StreamErr == nil {
				data.StreamErr = err
				recordInferenceSpanError(runCtx, runSpan, err)
				recordInferenceSpanError(requestCtx, requestSpan, err)
			}
			streamErrMu.Unlock()
			cancelInference()
			cancelStream()
			closeStream()
		}
		var pushedTextMu sync.Mutex
		var pushedText strings.Builder
		recordPushedText := func(text string) {
			if text == "" {
				return
			}
			pushedTextMu.Lock()
			pushedText.WriteString(text)
			pushedTextMu.Unlock()
			metrics.addText(text)
		}
		pushedTextString := func() string {
			pushedTextMu.Lock()
			defer pushedTextMu.Unlock()
			return pushedText.String()
		}
		var audioFramesMu sync.Mutex
		audioFrames := 0
		recordAudioFrame := func() {
			audioFramesMu.Lock()
			audioFrames++
			audioFramesMu.Unlock()
		}
		audioFrameCount := func() int {
			audioFramesMu.Lock()
			defer audioFramesMu.Unlock()
			return audioFrames
		}
		pushChunks := func(chunks []string) bool {
			for _, chunk := range chunks {
				if chunk == "" {
					continue
				}
				if err := stream.PushText(chunk); err != nil {
					setStreamErr(err)
					return false
				}
				recordPushedText(chunk)
			}
			return true
		}

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			for {
				text, inputErr := transformedInput.Next(streamCtx)
				if inputErr == io.EOF {
					break
				}
				if inputErr != nil {
					setStreamErr(inputErr)
					return
				}
				if text == "" {
					continue
				}
				markStartTime()
				if !pushChunks([]string{text}) {
					return
				}
			}
			if streamCtx.Err() != nil {
				return
			}
			if err := tts.EndSynthesizeStreamInput(stream); err != nil {
				setStreamErr(err)
				return
			}
		}()
		go func() {
			defer wg.Done()
			firstAudioObserved := false
			for {
				audio, err := stream.Next()
				if err != nil {
					if err != io.EOF {
						setStreamErr(err)
					}
					return
				}
				if audio == nil {
					continue
				}
				for _, timedText := range audio.TimedTranscript {
					select {
					case data.TimedTextCh <- timedText:
					case <-streamCtx.Done():
						return
					}
				}
				if audio.Frame == nil || len(audio.Frame.Data) == 0 {
					continue
				}
				if audio.SynthesisStartedAt.IsZero() {
					copy := *audio
					copy.SynthesisStartedAt = synthesisTiming.StartedAt()
					audio = &copy
				}
				metrics.observeAudio(audio)
				if audio.Frame.SampleRate > 0 {
					data.audioReceivedNanos.Add(int64(float64(audio.Frame.SamplesPerChannel) / float64(audio.Frame.SampleRate) * float64(time.Second)))
				}
				if !firstAudioObserved {
					firstAudioObserved = true
					if ttfb, ok := timeSinceStart(audio.SynthesisStartedAt); ok {
						data.TTFB = ttfb
						data.TTFBSet = true
						span.SetAttributes(attribute.Float64(telemetry.AttrResponseTTFB, data.TTFB.Seconds()))
					}
				}
				recordAudioFrame()
				select {
				case data.AudioCh <- audio.Frame:
				case <-streamCtx.Done():
					return
				}
			}
		}()
		wg.Wait()
		closeStream()
		streamErrMu.Lock()
		hasStreamErr := data.StreamErr != nil
		streamErrMu.Unlock()
		if options.RequireAudio && !hasStreamErr && strings.TrimSpace(pushedTextString()) != "" && audioFrameCount() == 0 {
			setStreamErr(fmt.Errorf("no audio frames were pushed for text: %s", pushedTextString()))
		}
		streamErrMu.Lock()
		cancelled := errors.Is(data.StreamErr, context.Canceled) || ctx.Err() != nil
		streamErrMu.Unlock()
		metrics.emit(cancelled)
	}()

	return data, nil
}

type ToolExecutionOutput struct {
	FncCall              llm.FunctionCall
	FncCallOut           *llm.FunctionCallOutput
	RawOutput            any
	RawError             error
	RunContextUpdate     bool
	RunContextUpdateDone chan struct{}
}

type activeToolCall struct {
	call         llm.FunctionCall
	cancel       context.CancelFunc
	cancellable  bool
	speechHandle *SpeechHandle
	done         <-chan struct{}
}

type activeToolRegistry struct {
	mu        sync.Mutex
	callsByID map[string]activeToolCall
}

func (r *activeToolRegistry) set(callID string, call activeToolCall) {
	if r == nil || callID == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.callsByID == nil {
		r.callsByID = make(map[string]activeToolCall)
	}
	r.callsByID[callID] = call
}

func (r *activeToolRegistry) get(callID string) (activeToolCall, bool) {
	if r == nil || callID == "" {
		return activeToolCall{}, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	call, ok := r.callsByID[callID]
	return call, ok
}

func (r *activeToolRegistry) delete(callID string) {
	if r == nil || callID == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.callsByID, callID)
}

func (r *activeToolRegistry) snapshot() map[string]activeToolCall {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	calls := make(map[string]activeToolCall, len(r.callsByID))
	for callID, call := range r.callsByID {
		calls[callID] = call
	}
	return calls
}

func (r *activeToolRegistry) drain(ctx context.Context) error {
	if r == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	calls := r.snapshot()
	for _, call := range calls {
		if call.cancellable && call.cancel != nil {
			call.cancel()
		}
	}
	for callID, call := range calls {
		if call.done == nil {
			if call.cancellable {
				r.delete(callID)
			}
			continue
		}
		select {
		case <-call.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

type ToolExecutionOptions struct {
	Session      *AgentSession
	SpeechHandle *SpeechHandle
	ToolChoice   llm.ToolChoice
}

type ToolExecutionOption func(*ToolExecutionOptions)

func WithToolExecutionSession(session *AgentSession) ToolExecutionOption {
	return func(opts *ToolExecutionOptions) {
		opts.Session = session
	}
}

func WithToolExecutionSpeechHandle(speechHandle *SpeechHandle) ToolExecutionOption {
	return func(opts *ToolExecutionOptions) {
		opts.SpeechHandle = speechHandle
	}
}

func WithToolExecutionToolChoice(toolChoice llm.ToolChoice) ToolExecutionOption {
	return func(opts *ToolExecutionOptions) {
		opts.ToolChoice = toolChoice
	}
}

func PerformToolExecutions(
	ctx context.Context,
	functionCh <-chan *llm.FunctionToolCall,
	toolCtx *llm.ToolContext,
	opts ...ToolExecutionOption,
) <-chan ToolExecutionOutput {
	outCh := make(chan ToolExecutionOutput, 10)
	if toolCtx != nil {
		toolCtx = toolCtx.Copy()
	}
	var options ToolExecutionOptions
	for _, opt := range opts {
		opt(&options)
	}

	ctx = toolAgentContext(ctx, options.Session)

	go func() {
		defer close(outCh)
		var wg sync.WaitGroup
		var activeMu sync.Mutex
		activeCallIDs := make(map[string]struct{})
		activeFunctionCalls := make(map[string]map[string]activeToolCall)
		activeCallsByID := make(map[string]activeToolCall)

		for fncCall := range functionCh {
			if options.ToolChoice == "none" {
				continue
			}
			var tool llm.Tool
			if toolCtx != nil {
				tool = toolCtx.GetFunctionTool(fncCall.Name)
			}
			duplicateMode := llm.ToolDuplicateModeFor(tool)
			executionArgs := fncCall.Arguments
			confirmDuplicate := false
			if duplicateMode == llm.ToolDuplicateModeConfirm {
				executionArgs, confirmDuplicate = stripConfirmDuplicateArgument(fncCall.Arguments)
				fncCall = copyFunctionToolCallWithArguments(fncCall, executionArgs)
			}
			if tool != nil {
				canonicalArgs, parseErr := canonicalFunctionCallArguments(executionArgs)
				if parseErr != nil {
					toolErr := llm.NewToolError(fmt.Sprintf("Error parsing arguments for `%s`: %s", fncCall.Name, parseErr.Error()))
					result := llm.MakeToolOutput(makeExecutionFunctionCall(fncCall, executionArgs), nil, toolErr)
					outCh <- ToolExecutionOutput{
						FncCall:    result.FncCall,
						FncCallOut: result.FncCallOut,
						RawOutput:  result.RawOutput,
						RawError:   result.RawError,
					}
					continue
				}
				executionArgs = canonicalArgs
				fncCall = copyFunctionToolCallWithArguments(fncCall, executionArgs)
			}
			functionCall := makeExecutionFunctionCall(fncCall, executionArgs)
			callCtx, callCancel := context.WithCancel(ctx)
			if isToolExecutorSystemTool(fncCall.Name) {
				output, cancel := executeToolExecutorSystemTool(fncCall, functionCall, options.Session, &activeMu, activeCallIDs, activeFunctionCalls, activeCallsByID, callCtx)
				if cancel != nil {
					cancel()
				}
				callCancel()
				outCh <- output
				continue
			}
			var duplicateNameCalls []llm.FunctionCall
			var replaceCancels []context.CancelFunc
			var duplicateCallID bool
			activeMu.Lock()
			if tracksDuplicateFunctionName(duplicateMode) && len(activeFunctionCalls[fncCall.Name]) > 0 {
				duplicateNameCalls = make([]llm.FunctionCall, 0, len(activeFunctionCalls[fncCall.Name]))
				for _, runningCall := range activeFunctionCalls[fncCall.Name] {
					duplicateNameCalls = append(duplicateNameCalls, runningCall.call)
				}
				sort.Slice(duplicateNameCalls, func(i, j int) bool {
					return duplicateNameCalls[i].CallID < duplicateNameCalls[j].CallID
				})
				if duplicateMode == llm.ToolDuplicateModeConfirm && confirmDuplicate {
					duplicateNameCalls = nil
				}
				if duplicateMode == llm.ToolDuplicateModeReplace {
					allCancellable := true
					for _, runningCall := range activeFunctionCalls[fncCall.Name] {
						if !runningCall.cancellable {
							allCancellable = false
							break
						}
					}
					if allCancellable {
						for callID, runningCall := range activeFunctionCalls[fncCall.Name] {
							if runningCall.cancel != nil {
								replaceCancels = append(replaceCancels, runningCall.cancel)
							}
							delete(activeCallIDs, callID)
							delete(activeCallsByID, callID)
							if options.Session != nil {
								options.Session.toolExecutionRegistry.delete(callID)
							}
						}
						delete(activeFunctionCalls, fncCall.Name)
						duplicateNameCalls = nil
					}
				}
			}
			if len(duplicateNameCalls) == 0 && fncCall.CallID != "" {
				_, duplicateCallID = activeCallIDs[fncCall.CallID]
				if !duplicateCallID {
					activeCallIDs[fncCall.CallID] = struct{}{}
				}
			}
			var activeDone chan struct{}
			if len(duplicateNameCalls) == 0 && !duplicateCallID {
				activeDone = make(chan struct{})
				activeCall := activeToolCall{
					call:         functionCall,
					cancel:       callCancel,
					cancellable:  llm.ToolHasFlag(tool, llm.ToolFlagCancellable),
					speechHandle: options.SpeechHandle,
					done:         activeDone,
				}
				if fncCall.CallID != "" {
					activeCallsByID[fncCall.CallID] = activeCall
					if options.Session != nil {
						options.Session.toolExecutionRegistry.set(fncCall.CallID, activeCall)
					}
				}
				if tracksDuplicateFunctionName(duplicateMode) {
					if activeFunctionCalls[fncCall.Name] == nil {
						activeFunctionCalls[fncCall.Name] = make(map[string]activeToolCall)
					}
					activeFunctionCalls[fncCall.Name][fncCall.CallID] = activeCall
				}
			}
			activeMu.Unlock()
			for _, cancel := range replaceCancels {
				cancel()
			}
			if len(duplicateNameCalls) > 0 {
				callCancel()
				err := llm.NewToolError(duplicateToolMessage(fncCall.Name, duplicateNameCalls, duplicateMode))
				result := llm.MakeToolOutput(functionCall, nil, err)
				outCh <- ToolExecutionOutput{
					FncCall:    result.FncCall,
					FncCallOut: result.FncCallOut,
					RawOutput:  result.RawOutput,
					RawError:   result.RawError,
				}
				continue
			}
			if duplicateCallID {
				callCancel()
				err := llm.NewToolError(fmt.Sprintf("Task already running for call_id: %s", fncCall.CallID))
				result := llm.MakeToolOutput(functionCall, nil, err)
				outCh <- ToolExecutionOutput{
					FncCall:    result.FncCall,
					FncCallOut: result.FncCallOut,
					RawOutput:  result.RawOutput,
					RawError:   result.RawError,
				}
				continue
			}
			trackFunctionName := tracksDuplicateFunctionName(duplicateMode)
			wg.Add(1)
			go func(fc *llm.FunctionToolCall, trackFunctionName bool, callCtx context.Context, callCancel context.CancelFunc, session *AgentSession, activeDone chan struct{}) {
				defer wg.Done()
				defer callCancel()
				if activeDone != nil {
					defer close(activeDone)
				}
				if fc.CallID != "" || trackFunctionName {
					defer func() {
						activeMu.Lock()
						delete(activeCallIDs, fc.CallID)
						delete(activeCallsByID, fc.CallID)
						if session != nil {
							session.toolExecutionRegistry.delete(fc.CallID)
						}
						if calls := activeFunctionCalls[fc.Name]; calls != nil {
							delete(calls, fc.CallID)
							if len(calls) == 0 {
								delete(activeFunctionCalls, fc.Name)
							}
						}
						activeMu.Unlock()
					}()
				}
				execCtx := callCtx
				var runCtx *RunContext
				if options.Session != nil {
					args := fc.Arguments
					if args == "" {
						args = "{}"
					}
					if parsedArgs, err := llm.ParseFunctionArguments(args); err == nil {
						if encodedArgs, err := json.Marshal(parsedArgs); err == nil {
							args = string(encodedArgs)
						}
					}
					functionCall := llm.FunctionCall{
						ID:        fc.ID,
						CallID:    fc.CallID,
						Name:      fc.Name,
						Arguments: args,
						Extra:     fc.Extra,
						CreatedAt: time.Now(),
					}
					runCtx = NewRunContext(options.Session, options.SpeechHandle, &functionCall)
					runCtx.attach(outCh)
					execCtx = WithRunContext(execCtx, runCtx)
				}
				executionToolCtx := mockToolContext(execCtx, toolCtx, options.Session, fc.Name)
				var result llm.FunctionCallResult
				if executionToolCtx == nil || executionToolCtx.GetFunctionTool(fc.Name) == nil {
					fncCall := makeExecutionFunctionCall(fc, fc.Arguments)
					result = llm.MakeToolOutput(fncCall, nil, llm.NewToolError(fmt.Sprintf("Unknown function: %s", fc.Name)))
				} else {
					result = llm.ExecuteFunctionCall(execCtx, fc, executionToolCtx)
				}
				if runCtx != nil {
					updates := runCtx.Updates()
					emittedUpdates := runCtx.EmittedUpdateCount()
					if emittedUpdates > len(updates) {
						emittedUpdates = len(updates)
					}
					if len(updates) > 0 {
						for _, update := range updates[emittedUpdates:] {
							outCh <- toolExecutionOutputFromUpdate(update)
						}
						if finalOutput, ok := makeRunContextFinalToolOutput(runCtx, result); ok {
							outCh <- finalOutput
						}
						runCtx.detach()
						return
					}
					runCtx.detach()
				}
				outCh <- ToolExecutionOutput{
					FncCall:    result.FncCall,
					FncCallOut: result.FncCallOut,
					RawOutput:  result.RawOutput,
					RawError:   result.RawError,
				}
			}(fncCall, trackFunctionName, callCtx, callCancel, options.Session, activeDone)
		}

		wg.Wait()
	}()

	return outCh
}

func toolExecutionOutputFromUpdate(update RunContextUpdate) ToolExecutionOutput {
	return toolExecutionOutputFromUpdateWithDone(update, nil)
}

func toolExecutionOutputFromUpdateWithDone(update RunContextUpdate, done chan struct{}) ToolExecutionOutput {
	output := ToolExecutionOutput{}
	if update.FunctionCall != nil {
		output.FncCall = *update.FunctionCall
	}
	output.FncCallOut = update.FunctionCallOutput
	output.RunContextUpdate = true
	output.RunContextUpdateDone = done
	if update.FunctionCallOutput != nil {
		output.RawOutput = update.FunctionCallOutput.Output
	}
	return output
}

func makeRunContextFinalToolOutput(runCtx *RunContext, result llm.FunctionCallResult) (ToolExecutionOutput, bool) {
	if runCtx == nil || runCtx.FunctionCall == nil || result.FncCallOut == nil {
		return ToolExecutionOutput{}, false
	}
	call := copyRunContextUpdateCall(runCtx.FunctionCall, "_final")
	finalResult := llm.MakeToolOutput(*call, result.RawOutput, result.RawError)
	if finalResult.FncCallOut == nil {
		return ToolExecutionOutput{}, false
	}
	return ToolExecutionOutput{
		FncCall:    finalResult.FncCall,
		FncCallOut: finalResult.FncCallOut,
		RawOutput:  finalResult.RawOutput,
		RawError:   finalResult.RawError,
	}, true
}

func copyFunctionToolCallWithArguments(fc *llm.FunctionToolCall, arguments string) *llm.FunctionToolCall {
	copied := *fc
	copied.Arguments = arguments
	return &copied
}

func makeExecutionFunctionCall(fc *llm.FunctionToolCall, arguments string) llm.FunctionCall {
	return llm.FunctionCall{
		ID:        fc.ID,
		CallID:    fc.CallID,
		Name:      fc.Name,
		Arguments: arguments,
		Extra:     fc.Extra,
		CreatedAt: time.Now(),
	}
}

func canonicalFunctionCallArguments(arguments string) (string, error) {
	args := arguments
	if args == "" {
		args = "{}"
	}
	parsed, err := llm.ParseFunctionArguments(args)
	if err != nil {
		return "", err
	}
	encoded, err := json.Marshal(parsed)
	if err != nil {
		return "", err
	}
	if arguments == "" {
		return arguments, nil
	}
	return string(encoded), nil
}

func stripConfirmDuplicateArgument(arguments string) (string, bool) {
	args := arguments
	if args == "" {
		args = "{}"
	}
	parsed, err := llm.ParseFunctionArguments(args)
	if err != nil {
		return arguments, false
	}
	confirmDuplicate, _ := parsed[llm.ConfirmDuplicateParam].(bool)
	delete(parsed, llm.ConfirmDuplicateParam)
	encoded, err := json.Marshal(parsed)
	if err != nil {
		return arguments, confirmDuplicate
	}
	return string(encoded), confirmDuplicate
}

func tracksDuplicateFunctionName(mode llm.ToolDuplicateMode) bool {
	return mode == llm.ToolDuplicateModeReject || mode == llm.ToolDuplicateModeConfirm || mode == llm.ToolDuplicateModeReplace
}

func duplicateToolMessage(functionName string, calls []llm.FunctionCall, mode llm.ToolDuplicateMode) string {
	lines := make([]string, 0, len(calls))
	for _, call := range calls {
		encoded, err := json.Marshal(call)
		if err != nil {
			continue
		}
		lines = append(lines, string(encoded))
	}
	if mode == llm.ToolDuplicateModeConfirm {
		return fmt.Sprintf("Same tool `%s` is already running:\n%s\nRe-call with confirm duplicate True to run a duplicate if needed,\nor if you want to cancel the existing one, call `lk_agents_cancel_task` with call_id.", functionName, strings.Join(lines, "\n"))
	}
	if mode == llm.ToolDuplicateModeReplace {
		return fmt.Sprintf("cannot replace duplicate call of `%s`: running call is not cancellable (allow_cancellation=False)", functionName)
	}
	return fmt.Sprintf("Same tool `%s` is already running:\n%s\nIf you want to cancel the existing one, call `lk_agents_cancel_task` with call_id.", functionName, strings.Join(lines, "\n"))
}

func isToolExecutorSystemTool(name string) bool {
	return name == getRunningTasksToolName || name == cancelTaskToolName
}

func executeToolExecutorSystemTool(
	fc *llm.FunctionToolCall,
	functionCall llm.FunctionCall,
	session *AgentSession,
	activeMu *sync.Mutex,
	activeCallIDs map[string]struct{},
	activeFunctionCalls map[string]map[string]activeToolCall,
	activeCallsByID map[string]activeToolCall,
	contexts ...context.Context,
) (ToolExecutionOutput, context.CancelFunc) {
	ctx := context.Background()
	if session != nil {
		ctx = session.TraceContext()
	}
	if len(contexts) > 0 && contexts[0] != nil {
		ctx = contexts[0]
	}
	_, span := telemetry.StartToolSpan(toolAgentContext(ctx, session), fc.CallID, fc.Name, fc.Arguments, "")
	defer span.End()
	var output any
	var err error
	var cancel context.CancelFunc

	switch fc.Name {
	case getRunningTasksToolName:
		output = runningTasksOutput(activeToolCallsForHelpers(session, activeMu, activeCallsByID))
	case cancelTaskToolName:
		output, cancel, err = cancelRunningTask(fc.Arguments, session, activeMu, activeCallIDs, activeFunctionCalls, activeCallsByID)
	default:
		err = llm.NewToolError(fmt.Sprintf("Unknown function: %s", fc.Name))
	}

	result := llm.MakeToolOutput(functionCall, output, err)
	if result.FncCallOut != nil {
		telemetry.RecordToolResult(span, result.FncCallOut.Output, result.FncCallOut.IsError)
	}
	return ToolExecutionOutput{
		FncCall:    result.FncCall,
		FncCallOut: result.FncCallOut,
		RawOutput:  result.RawOutput,
		RawError:   result.RawError,
	}, cancel
}

func activeToolCallsForHelpers(session *AgentSession, activeMu *sync.Mutex, activeCallsByID map[string]activeToolCall) map[string]activeToolCall {
	if session != nil {
		return session.toolExecutionRegistry.snapshot()
	}
	activeMu.Lock()
	defer activeMu.Unlock()
	calls := make(map[string]activeToolCall, len(activeCallsByID))
	for callID, active := range activeCallsByID {
		calls[callID] = active
	}
	return calls
}

func runningTasksOutput(activeCallsByID map[string]activeToolCall) []map[string]any {
	calls := make([]llm.FunctionCall, 0, len(activeCallsByID))
	for _, active := range activeCallsByID {
		if active.cancellable {
			calls = append(calls, active.call)
		}
	}

	sort.Slice(calls, func(i, j int) bool {
		return calls[i].CallID < calls[j].CallID
	})
	items := make([]map[string]any, 0, len(calls))
	for _, call := range calls {
		item := map[string]any{
			"id":        call.ID,
			"call_id":   call.CallID,
			"name":      call.Name,
			"arguments": call.Arguments,
		}
		if len(call.Extra) > 0 {
			item["extra"] = call.Extra
		} else {
			item["extra"] = map[string]any{}
		}
		item["type"] = "function_call"
		item["created_at"] = float64(call.CreatedAt.UnixNano()) / float64(time.Second)
		if call.GroupID != nil {
			item["group_id"] = *call.GroupID
		} else {
			item["group_id"] = nil
		}
		items = append(items, item)
	}
	return items
}

func cancelRunningTask(
	arguments string,
	session *AgentSession,
	activeMu *sync.Mutex,
	activeCallIDs map[string]struct{},
	activeFunctionCalls map[string]map[string]activeToolCall,
	activeCallsByID map[string]activeToolCall,
) (string, context.CancelFunc, error) {
	args := arguments
	if args == "" {
		args = "{}"
	}
	parsed, err := llm.ParseFunctionArguments(args)
	if err != nil {
		return "", nil, llm.NewToolError(fmt.Sprintf("Error parsing arguments for `%s`: %s", cancelTaskToolName, err.Error()))
	}
	callID, _ := parsed["call_id"].(string)
	if callID == "" {
		return "", nil, llm.NewToolError("Task  not found")
	}

	var active activeToolCall
	var ok bool
	if session != nil {
		active, ok = session.toolExecutionRegistry.get(callID)
	}
	if !ok {
		activeMu.Lock()
		active, ok = activeCallsByID[callID]
		activeMu.Unlock()
	}
	if !ok {
		return "", nil, llm.NewToolError(fmt.Sprintf("Task %s not found", callID))
	}
	if !active.cancellable {
		return "", nil, llm.NewToolError(fmt.Sprintf("Tool call %s is not cancellable", callID))
	}
	if !active.speechHandle.AllowsInterruptions() {
		return "", nil, llm.NewToolError(fmt.Sprintf("Tool call %s is not cancellable because interruptions are disallowed", callID))
	}
	activeMu.Lock()
	delete(activeCallIDs, callID)
	delete(activeCallsByID, callID)
	if calls := activeFunctionCalls[active.call.Name]; calls != nil {
		delete(calls, callID)
		if len(calls) == 0 {
			delete(activeFunctionCalls, active.call.Name)
		}
	}
	activeMu.Unlock()
	if session != nil {
		session.toolExecutionRegistry.delete(callID)
	}
	return fmt.Sprintf("Task %s cancelled successfully.", callID), active.cancel, nil
}

func toolAgentContext(ctx context.Context, session *AgentSession) context.Context {
	if session == nil {
		return ctx
	}
	session.mu.Lock()
	agent := session.Agent
	session.mu.Unlock()
	if agent == nil || agent.GetAgent() == nil {
		return ctx
	}
	return telemetry.ContextWithAgentName(ctx, agent.GetAgent().Label())
}
