package telemetry

import (
	"context"
	"os"
	"strings"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

var Tracer = otel.Tracer("livekit-agents")

// Trace attribute and event names follow the LiveKit Agent Insights telemetry contract.
const (
	AttrSpeechID           = "lk.speech_id"
	AttrAgentLabel         = "lk.agent_label"
	AttrStartTime          = "lk.start_time"
	AttrEndTime            = "lk.end_time"
	AttrRetryCount         = "lk.retry_count"
	AttrProviderRequestIDs = "lk.provider_request_ids"
	AttrLLMMetrics         = "lk.llm_metrics"
	AttrTTSMetrics         = "lk.tts_metrics"
	AttrRedactionEnabled   = "lk.redaction.enabled"

	AttrParticipantID       = "lk.participant_id"
	AttrParticipantIdentity = "lk.pii.participant_identity"
	AttrParticipantKind     = "lk.participant_kind"

	AttrJobID          = "lk.job_id"
	AttrAgentName      = "lk.agent_name"
	AttrRoomName       = "lk.pii.room_name"
	AttrSessionOptions = "lk.session_options"

	AttrAgentTurnID                    = "lk.generation_id"
	AttrAgentParentTurnID              = "lk.parent_generation_id"
	AttrUserInput                      = "lk.pii.user_input"
	AttrInstructions                   = "lk.pii.instructions"
	AttrSpeechInterrupted              = "lk.interrupted"
	AttrIsInterruption                 = "lk.is_interruption"
	AttrInterruptionTotalDuration      = "lk.interruption.total_duration"
	AttrInterruptionPredictionDuration = "lk.interruption.prediction_duration"
	AttrInterruptionDetectionDelay     = "lk.interruption.detection_delay"
	AttrInterruptionProbability        = "lk.interruption.probability"

	AttrChatCtx               = "lk.pii.chat_ctx"
	AttrFunctionTools         = "lk.function_tools"
	AttrProviderTools         = "lk.provider_tools"
	AttrToolSets              = "lk.tool_sets"
	AttrResponseText          = "lk.pii.response.text"
	AttrResponseFunctionCalls = "lk.pii.response.function_calls"
	AttrResponseTTFT          = "lk.response.ttft"
	AttrResponseTTFB          = "lk.response.ttfb"

	AttrFunctionToolID      = "lk.function_tool.id"
	AttrFunctionToolName    = "lk.function_tool.name"
	AttrFunctionToolArgs    = "lk.pii.function_tool.arguments"
	AttrFunctionToolIsError = "lk.function_tool.is_error"
	AttrFunctionToolOutput  = "lk.pii.function_tool.output"

	AttrTTSInputText = "lk.pii.input_text"
	AttrTTSStreaming = "lk.tts.streaming"
	AttrTTSLabel     = "lk.tts.label"

	AttrEOUSource            = "lk.eou.source"
	AttrEOUOutcome           = "lk.eou.outcome"
	AttrEOUWaitDuration      = "lk.eou.wait_duration"
	AttrEOURearmCount        = "lk.eou.rearm_count"
	AttrEOUNotCommittedCount = "lk.eou.not_committed_count"
	AttrEOUResumeCount       = "lk.eou.resume_count"
	AttrEOUFromCache         = "lk.eou.from_cache"
	AttrEOUFallback          = "lk.eou.fallback"
	AttrEOUDetectionDelay    = "lk.eou.detection_delay"
	AttrEOUInferenceDuration = "lk.eou.inference_duration"
	AttrEOUProbability       = "lk.eou.probability"
	AttrEOUUnlikelyThreshold = "lk.eou.unlikely_threshold"
	AttrEOUDelay             = "lk.eou.endpointing_delay"
	AttrEOULanguage          = "lk.eou.language"
	AttrSTTEvents            = "lk.stt.events"
	AttrUserTranscript       = "lk.pii.user_transcript"
	AttrTranscriptConfidence = "lk.transcript_confidence"
	AttrTranscriptionDelay   = "lk.transcription_delay"
	AttrEndOfTurnDelay       = "lk.end_of_turn_delay"
	AttrE2ELatency           = "lk.e2e_latency"

	AttrGenAIOperationName      = "gen_ai.operation.name"
	AttrGenAIProviderName       = "gen_ai.provider.name"
	AttrGenAIRequestModel       = "gen_ai.request.model"
	AttrGenAIRequestStream      = "gen_ai.request.stream"
	AttrGenAIResponseID         = "gen_ai.response.id"
	AttrGenAIResponseModel      = "gen_ai.response.model"
	AttrGenAIResponseReasons    = "gen_ai.response.finish_reasons"
	AttrGenAIResponseTTFC       = "gen_ai.response.time_to_first_chunk"
	AttrGenAIUsageInputTokens   = "gen_ai.usage.input_tokens"
	AttrGenAIUsageOutputTokens  = "gen_ai.usage.output_tokens"
	AttrGenAIUsageCacheRead     = "gen_ai.usage.cache_read.input_tokens"
	AttrGenAIUsageCacheWrite    = "gen_ai.usage.cache_write.input_tokens"
	AttrGenAIInputCachedTokens  = "gen_ai.usage.input_cached_tokens"
	AttrGenAISystemInstructions = "gen_ai.system_instructions"
	AttrGenAIInputMessages      = "gen_ai.input.messages"
	AttrGenAIOutputMessages     = "gen_ai.output.messages"
	AttrGenAIToolDefinitions    = "gen_ai.tool.definitions"
	AttrGenAIOutputType         = "gen_ai.output.type"
	AttrErrorType               = "error.type"

	EventGenAISystemMessage    = "gen_ai.system.message"
	EventGenAIUserMessage      = "gen_ai.user.message"
	EventGenAIAssistantMessage = "gen_ai.assistant.message"
	EventGenAIToolMessage      = "gen_ai.tool.message"
	EventGenAIChoice           = "gen_ai.choice"
)

// RedactionEnabled reports whether observability content must be redacted for the current job.
func RedactionEnabled(ctx context.Context) bool {
	observability := JobObservabilityFromContext(ctx)

	return observability != nil && observability.redactionEnabled
}

// CaptureGenAIContent reports whether GenAI request and response content may be added to traces.
func CaptureGenAIContent(ctx context.Context) bool {
	if RedactionEnabled(ctx) {
		return false
	}

	switch strings.ToLower(strings.TrimSpace(os.Getenv("OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT"))) {
	case "0", "false", "no", "off":
		return false
	default:
		return true
	}
}

func StartSpan(ctx context.Context, name string, opts ...trace.SpanStartOption) (context.Context, trace.Span) {
	if ctx == nil {
		ctx = context.Background()
	}
	if observability := JobObservabilityFromContext(ctx); observability != nil && name == "agent_session" {
		opts = append(opts, trace.WithAttributes(observability.sessionAttrs...))
	}
	return TracerFromContext(ctx).Start(ctx, name, opts...)
}

func TracerFromContext(ctx context.Context) trace.Tracer {
	if observability := JobObservabilityFromContext(ctx); observability != nil {
		return observability.Tracer()
	}
	return policyTracer{Tracer: Tracer}
}

type SpanContext struct {
	SpeechID string
	Span     trace.Span
}

func NewTTSNodeSpan(ctx context.Context, model, provider string) (context.Context, trace.Span) {
	return StartSpan(ctx, "tts_node", trace.WithAttributes(
		attribute.String(AttrGenAIRequestModel, model),
		attribute.String(AttrGenAIProviderName, provider),
	))
}
