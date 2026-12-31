package telemetry

import (
	"context"
	"encoding/json"
	"math"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func TestUsageSummaryLLMTokenAliasesMatchPromptAndCompletion(t *testing.T) {
	summary := UsageSummary{LLMPromptTokens: 3, LLMCompletionTokens: 5}

	if got := summary.LLMInputTokens(); got != 3 {
		t.Fatalf("LLMInputTokens() = %d, want prompt tokens 3", got)
	}
	if got := summary.LLMOutputTokens(); got != 5 {
		t.Fatalf("LLMOutputTokens() = %d, want completion tokens 5", got)
	}

	summary.SetLLMInputTokens(7)
	summary.SetLLMOutputTokens(11)
	if summary.LLMPromptTokens != 7 {
		t.Fatalf("LLMPromptTokens = %d, want setter value 7", summary.LLMPromptTokens)
	}
	if summary.LLMCompletionTokens != 11 {
		t.Fatalf("LLMCompletionTokens = %d, want setter value 11", summary.LLMCompletionTokens)
	}
}

func TestUsageSummaryNilSettersAreNoops(t *testing.T) {
	var summary *UsageSummary
	summary.SetLLMInputTokens(7)
	summary.SetLLMOutputTokens(11)
}

func TestRealtimeModelMetricsMarshalJSONMatchesReferenceTokenDetails(t *testing.T) {
	metrics := &RealtimeModelMetrics{
		Label:           "agent.Realtime",
		RequestID:       "resp_123",
		Timestamp:       time.Unix(30, 125_000_000),
		Duration:        1.5,
		SessionDuration: 2.5,
		TTFT:            0.25,
		InputTokens:     9,
		OutputTokens:    11,
		TotalTokens:     20,
		InputTokenDetails: InputTokenDetails{
			AudioTokens:  3,
			TextTokens:   4,
			ImageTokens:  2,
			CachedTokens: 5,
			CachedTokensDetails: &CachedTokenDetails{
				AudioTokens: 1,
				TextTokens:  2,
				ImageTokens: 3,
			},
		},
		OutputTokenDetails: OutputTokenDetails{
			AudioTokens: 7,
			TextTokens:  8,
			ImageTokens: 9,
		},
	}

	data, err := json.Marshal(metrics)
	if err != nil {
		t.Fatalf("Marshal RealtimeModelMetrics returned error: %v", err)
	}

	var payload map[string]any
	if err := json.Unmarshal(data, &payload); err != nil {
		t.Fatalf("Unmarshal marshaled RealtimeModelMetrics returned error: %v", err)
	}
	if payload["type"] != "realtime_model_metrics" || payload["timestamp"] != 30.125 {
		t.Fatalf("payload identity/timestamp = %#v, want reference realtime metrics fields", payload)
	}
	inputDetails, ok := payload["input_token_details"].(map[string]any)
	if !ok {
		t.Fatalf("input_token_details = %T %#v, want object", payload["input_token_details"], payload["input_token_details"])
	}
	if inputDetails["audio_tokens"] != float64(3) || inputDetails["text_tokens"] != float64(4) || inputDetails["image_tokens"] != float64(2) || inputDetails["cached_tokens"] != float64(5) {
		t.Fatalf("input_token_details = %#v, want reference token detail fields", inputDetails)
	}
	cachedDetails, ok := inputDetails["cached_tokens_details"].(map[string]any)
	if !ok {
		t.Fatalf("cached_tokens_details = %T %#v, want object", inputDetails["cached_tokens_details"], inputDetails["cached_tokens_details"])
	}
	if cachedDetails["audio_tokens"] != float64(1) || cachedDetails["text_tokens"] != float64(2) || cachedDetails["image_tokens"] != float64(3) {
		t.Fatalf("cached_tokens_details = %#v, want reference cached token fields", cachedDetails)
	}
	outputDetails, ok := payload["output_token_details"].(map[string]any)
	if !ok {
		t.Fatalf("output_token_details = %T %#v, want object", payload["output_token_details"], payload["output_token_details"])
	}
	if outputDetails["audio_tokens"] != float64(7) || outputDetails["text_tokens"] != float64(8) || outputDetails["image_tokens"] != float64(9) {
		t.Fatalf("output_token_details = %#v, want reference token detail fields", outputDetails)
	}
	if _, ok := inputDetails["AudioTokens"]; ok {
		t.Fatalf("input token details used Go field names: %#v", inputDetails)
	}
}

func TestModelUsageCollectorAggregatesByProviderAndModel(t *testing.T) {
	collector := NewModelUsageCollector()
	collector.Collect(&LLMMetrics{
		PromptTokens:       3,
		PromptCachedTokens: 1,
		CompletionTokens:   5,
		Metadata:           &Metadata{ModelProvider: "openai", ModelName: "gpt"},
	})
	collector.Collect(&RealtimeModelMetrics{
		InputTokens:      7,
		OutputTokens:     11,
		Duration:         1.25,
		SessionDuration:  2.5,
		AcquireTime:      0.75,
		ConnectionReused: true,
		InputTokenDetails: InputTokenDetails{
			TextTokens:   4,
			AudioTokens:  2,
			ImageTokens:  1,
			CachedTokens: 3,
			CachedTokensDetails: &CachedTokenDetails{
				TextTokens:  1,
				AudioTokens: 1,
				ImageTokens: 1,
			},
		},
		OutputTokenDetails: OutputTokenDetails{TextTokens: 9, AudioTokens: 2},
		Metadata:           &Metadata{ModelProvider: "openai", ModelName: "gpt"},
	})
	collector.Collect(&TTSMetrics{
		InputTokens:     13,
		OutputTokens:    17,
		CharactersCount: 19,
		AudioDuration:   1.5,
		Metadata:        &Metadata{ModelProvider: "cartesia", ModelName: "sonic"},
	})
	collector.Collect(&STTMetrics{
		InputTokens:   23,
		OutputTokens:  29,
		AudioDuration: 3.5,
		Metadata:      &Metadata{ModelProvider: "deepgram", ModelName: "nova"},
	})
	collector.Collect(&InterruptionMetrics{
		NumRequests: 5,
		Metadata:    &Metadata{ModelProvider: "livekit", ModelName: "adaptive"},
	})

	usage := collector.Usage().ModelUsage
	if len(usage) != 4 {
		t.Fatalf("ModelUsage length = %d, want 4", len(usage))
	}

	llmUsage := findModelUsage[*LLMModelUsage](usage, "openai", "gpt")
	if llmUsage == nil {
		t.Fatal("missing LLMModelUsage for openai/gpt")
	}
	if llmUsage.InputTokens != 10 || llmUsage.InputCachedTokens != 4 || llmUsage.OutputTokens != 16 {
		t.Fatalf("LLM usage tokens = %#v, want input=10 cached=4 output=16", llmUsage)
	}
	if llmUsage.InputTextTokens != 4 || llmUsage.InputCachedTextTokens != 1 || llmUsage.InputAudioTokens != 2 || llmUsage.InputCachedAudioTokens != 1 || llmUsage.InputImageTokens != 1 || llmUsage.InputCachedImageTokens != 1 {
		t.Fatalf("LLM multimodal usage = %#v, want detailed input token counts", llmUsage)
	}
	if llmUsage.OutputTextTokens != 9 || llmUsage.OutputAudioTokens != 2 || llmUsage.SessionDuration != 2.5 {
		t.Fatalf("LLM output/session usage = %#v, want text=9 audio=2 duration=2.5", llmUsage)
	}

	ttsUsage := findModelUsage[*TTSModelUsage](usage, "cartesia", "sonic")
	if ttsUsage == nil || ttsUsage.InputTokens != 13 || ttsUsage.OutputTokens != 17 || ttsUsage.CharactersCount != 19 || ttsUsage.AudioDuration != 1.5 {
		t.Fatalf("TTS usage = %#v, want token/character/audio counts", ttsUsage)
	}

	sttUsage := findModelUsage[*STTModelUsage](usage, "deepgram", "nova")
	if sttUsage == nil || sttUsage.InputTokens != 23 || sttUsage.OutputTokens != 29 || sttUsage.AudioDuration != 3.5 {
		t.Fatalf("STT usage = %#v, want token/audio counts", sttUsage)
	}

	interruptionUsage := findModelUsage[*InterruptionModelUsage](usage, "livekit", "adaptive")
	if interruptionUsage == nil || interruptionUsage.TotalRequests != 5 {
		t.Fatalf("Interruption usage = %#v, want request count", interruptionUsage)
	}
}

func TestCollectOTelUsageRecordsReferenceLLMCounters(t *testing.T) {
	reader := metric.NewManualReader()
	provider := metric.NewMeterProvider(metric.WithReader(reader))
	previous := otel.GetMeterProvider()
	otel.SetMeterProvider(provider)
	t.Cleanup(func() {
		otel.SetMeterProvider(previous)
	})

	CollectOTelUsage(&LLMMetrics{
		PromptTokens:       7,
		PromptCachedTokens: 3,
		CompletionTokens:   11,
		Metadata:           &Metadata{ModelProvider: "openai", ModelName: "gpt-4o"},
	})

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("Collect() error = %v", err)
	}

	attrs := attribute.NewSet(
		attribute.String("model_provider", "openai"),
		attribute.String("model_name", "gpt-4o"),
	)
	assertIntCounterPoint(t, rm, "lk.agents.usage.llm_input_tokens", attrs, 7)
	assertIntCounterPoint(t, rm, "lk.agents.usage.llm_input_cached_tokens", attrs, 3)
	assertIntCounterPoint(t, rm, "lk.agents.usage.llm_output_tokens", attrs, 11)
}

func TestCollectOTelUsageAddsContextMetricAttributes(t *testing.T) {
	reader := metric.NewManualReader()
	provider := metric.NewMeterProvider(metric.WithReader(reader))
	previous := otel.GetMeterProvider()
	otel.SetMeterProvider(provider)
	t.Cleanup(func() {
		otel.SetMeterProvider(previous)
	})

	for tenant, tokens := range map[string]int{"tenant-a": 7, "tenant-b": 5} {
		ctx := ContextWithMetricAttributes(context.Background(), attribute.String("organization_id", tenant))
		CollectOTelUsageWithContext(ctx, &LLMMetrics{
			PromptTokens: tokens,
			Metadata:     &Metadata{ModelProvider: "openai", ModelName: "gpt-4o"},
		})
	}

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("Collect() error = %v", err)
	}
	for tenant, tokens := range map[string]int64{"tenant-a": 7, "tenant-b": 5} {
		assertIntCounterPoint(t, rm, "lk.agents.usage.llm_input_tokens", attribute.NewSet(
			attribute.String("model_provider", "openai"),
			attribute.String("model_name", "gpt-4o"),
			attribute.String("organization_id", tenant),
		), tokens)
	}
}

func TestCollectOTelUsageRecordsTTSTokenCounters(t *testing.T) {
	reader := metric.NewManualReader()
	provider := metric.NewMeterProvider(metric.WithReader(reader))
	previous := otel.GetMeterProvider()
	otel.SetMeterProvider(provider)
	t.Cleanup(func() {
		otel.SetMeterProvider(previous)
	})

	CollectOTelUsage(&TTSMetrics{
		CharactersCount: 42,
		InputTokens:     13,
		OutputTokens:    250,
		TotalTokens:     263,
		Metadata:        &Metadata{ModelProvider: "gemini", ModelName: "gemini-tts"},
	})

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("Collect() error = %v", err)
	}

	attrs := attribute.NewSet(
		attribute.String("model_provider", "gemini"),
		attribute.String("model_name", "gemini-tts"),
	)
	assertIntCounterPoint(t, rm, "lk.agents.usage.tts_characters", attrs, 42)
	assertIntCounterPoint(t, rm, "lk.agents.usage.tts_input_tokens", attrs, 13)
	assertIntCounterPoint(t, rm, "lk.agents.usage.tts_output_tokens", attrs, 250)
	assertIntCounterPoint(t, rm, "lk.agents.usage.tts_total_tokens", attrs, 263)
}

func TestRecordOTelTurnMetricsRecordsReferenceLatencyHistograms(t *testing.T) {
	reader := metric.NewManualReader()
	provider := metric.NewMeterProvider(metric.WithReader(reader))
	previous := otel.GetMeterProvider()
	otel.SetMeterProvider(provider)
	t.Cleanup(func() {
		otel.SetMeterProvider(previous)
	})

	RecordOTelTurnMetrics(map[string]any{
		"llm_node_ttft":       0.25,
		"tts_node_ttfb":       0.40,
		"e2e_latency":         0.75,
		"transcription_delay": 0.35,
		"llm_metadata": map[string]any{
			"model_provider": "openai",
			"model_name":     "gpt-4o",
		},
		"tts_metadata": map[string]any{
			"model_provider": "cartesia",
			"model_name":     "sonic",
		},
		"stt_metadata": map[string]any{
			"model_provider": "Google Cloud Platform",
			"model_name":     "chirp_3",
		},
		"turn_metadata": TurnMetricDimensions{
			RuntimeMode:       "pipeline",
			TurnDetectionMode: "smart_turn",
			Interrupted:       true,
		},
	})

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("Collect() error = %v", err)
	}

	assertFloatHistogramPoint(t, rm, "lk.agents.turn.llm_ttft", attribute.NewSet(
		attribute.String("model_provider", "openai"),
		attribute.String("model_name", "gpt-4o"),
	), 0.25)
	assertFloatHistogramPoint(t, rm, "lk.agents.turn.tts_ttfb", attribute.NewSet(
		attribute.String("model_provider", "cartesia"),
		attribute.String("model_name", "sonic"),
	), 0.40)
	assertFloatHistogramPoint(t, rm, "lk.agents.turn.e2e_latency", attribute.NewSet(
		attribute.String("model_provider", "openai"),
		attribute.String("model_name", "gpt-4o"),
		attribute.String("stt_model_provider", "Google Cloud Platform"),
		attribute.String("stt_model_name", "chirp_3"),
		attribute.String("tts_model_provider", "cartesia"),
		attribute.String("tts_model_name", "sonic"),
		attribute.String("runtime_mode", "pipeline"),
		attribute.String("turn_detection_mode", "smart_turn"),
		attribute.Bool("interrupted", true),
	), 0.75)
	assertFloatHistogramPoint(t, rm, "lk.agents.turn.transcription_delay", attribute.NewSet(
		attribute.String("model_provider", "Google Cloud Platform"),
		attribute.String("model_name", "chirp_3"),
	), 0.35)
}

func TestRecordE2EOutcomeRecordsAllowedOutcomesWithTypedDimensions(t *testing.T) {
	reader := metric.NewManualReader()
	provider := metric.NewMeterProvider(metric.WithReader(reader))
	previous := otel.GetMeterProvider()
	otel.SetMeterProvider(provider)
	t.Cleanup(func() {
		otel.SetMeterProvider(previous)
	})

	dims := TurnMetricDimensions{
		RuntimeMode:       "pipeline",
		TurnDetectionMode: "smart_turn",
		Interrupted:       true,
	}
	outcomes := []E2EOutcome{
		E2EOutcomeEligible,
		E2EOutcomeEmitted,
		E2EOutcomeMissingUserSpeechStop,
		E2EOutcomeMissingAudioStart,
		E2EOutcomeNoAudioPublished,
		E2EOutcomeDuplicateUserTurn,
		E2EOutcomeInvalidDuration,
	}
	for _, outcome := range outcomes {
		RecordE2EOutcome(context.Background(), outcome, dims)
	}
	RecordE2EOutcome(context.Background(), E2EOutcome("arbitrary"), dims)

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("Collect() error = %v", err)
	}
	for _, outcome := range outcomes {
		assertIntCounterPoint(t, rm, "lk.agents.turn.e2e_measurements", attribute.NewSet(
			attribute.String("runtime_mode", "pipeline"),
			attribute.String("turn_detection_mode", "smart_turn"),
			attribute.Bool("interrupted", true),
			attribute.String("outcome", string(outcome)),
		), 1)
	}
	assertNoIntCounterPoint(t, rm, "lk.agents.turn.e2e_measurements", attribute.NewSet(
		attribute.String("runtime_mode", "pipeline"),
		attribute.String("turn_detection_mode", "smart_turn"),
		attribute.Bool("interrupted", true),
		attribute.String("outcome", "arbitrary"),
	))
}

func TestRecordOTelTurnMetricsRejectsInvalidE2ELatency(t *testing.T) {
	reader := metric.NewManualReader()
	provider := metric.NewMeterProvider(metric.WithReader(reader))
	previous := otel.GetMeterProvider()
	otel.SetMeterProvider(provider)
	t.Cleanup(func() {
		otel.SetMeterProvider(previous)
	})

	for _, value := range []float64{math.NaN(), math.Inf(1), math.Inf(-1), -1} {
		RecordOTelTurnMetrics(map[string]any{"e2e_latency": value})
	}
	RecordOTelTurnMetrics(map[string]any{"e2e_latency": 0.5})

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("Collect() error = %v", err)
	}
	assertFloatHistogramPoint(t, rm, "lk.agents.turn.e2e_latency", attribute.NewSet(), 0.5)
}

func TestCollectOTelUsageRecordsReferenceSTTConnectionAcquireTime(t *testing.T) {
	reader := metric.NewManualReader()
	provider := metric.NewMeterProvider(metric.WithReader(reader))
	previous := otel.GetMeterProvider()
	otel.SetMeterProvider(provider)
	t.Cleanup(func() {
		otel.SetMeterProvider(previous)
	})

	CollectOTelUsage(&STTMetrics{
		AudioDuration:    1.2,
		AcquireTime:      0.33,
		ConnectionReused: true,
		Metadata:         &Metadata{ModelProvider: "deepgram", ModelName: "nova-3"},
	})

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("Collect() error = %v", err)
	}

	assertFloatHistogramPoint(t, rm, "lk.agents.connection.acquire_time", attribute.NewSet(
		attribute.String("model_provider", "deepgram"),
		attribute.String("model_name", "nova-3"),
		attribute.String("connection_reused", "true"),
	), 0.33)
}

func TestModelUsageCollectorFlattenReturnsCopies(t *testing.T) {
	collector := NewModelUsageCollector()
	collector.Collect(&LLMMetrics{
		PromptTokens: 3,
		Metadata:     &Metadata{ModelProvider: "openai", ModelName: "gpt"},
	})

	usage := collector.Flatten()
	llmUsage := findModelUsage[*LLMModelUsage](usage, "openai", "gpt")
	if llmUsage == nil {
		t.Fatal("missing LLMModelUsage")
	}
	llmUsage.InputTokens = 999

	fresh := findModelUsage[*LLMModelUsage](collector.Flatten(), "openai", "gpt")
	if fresh == nil || fresh.InputTokens != 3 {
		t.Fatalf("collector internal usage changed through flattened copy: %#v", fresh)
	}
}

func findModelUsage[T ModelUsage](usage []ModelUsage, provider string, model string) T {
	var zero T
	for _, item := range usage {
		candidate, ok := item.(T)
		if !ok {
			continue
		}
		switch typed := any(candidate).(type) {
		case *LLMModelUsage:
			if typed.Provider == provider && typed.Model == model {
				return candidate
			}
		case *TTSModelUsage:
			if typed.Provider == provider && typed.Model == model {
				return candidate
			}
		case *STTModelUsage:
			if typed.Provider == provider && typed.Model == model {
				return candidate
			}
		case *InterruptionModelUsage:
			if typed.Provider == provider && typed.Model == model {
				return candidate
			}
		}
	}
	return zero
}

func assertIntCounterPoint(t *testing.T, rm metricdata.ResourceMetrics, name string, attrs attribute.Set, want int64) {
	t.Helper()

	for _, scope := range rm.ScopeMetrics {
		for _, metric := range scope.Metrics {
			if metric.Name != name {
				continue
			}
			sum, ok := metric.Data.(metricdata.Sum[int64])
			if !ok {
				t.Fatalf("%s data = %T, want int64 sum", name, metric.Data)
			}
			for _, point := range sum.DataPoints {
				if point.Attributes.Equals(&attrs) {
					if point.Value != want {
						t.Fatalf("%s value = %d, want %d", name, point.Value, want)
					}
					return
				}
			}
			t.Fatalf("%s did not include attributes %v", name, attrs)
		}
	}
	t.Fatalf("missing metric %s", name)
}

func assertNoIntCounterPoint(t *testing.T, rm metricdata.ResourceMetrics, name string, attrs attribute.Set) {
	t.Helper()

	for _, scope := range rm.ScopeMetrics {
		for _, metric := range scope.Metrics {
			if metric.Name != name {
				continue
			}
			sum, ok := metric.Data.(metricdata.Sum[int64])
			if !ok {
				t.Fatalf("%s data = %T, want int64 sum", name, metric.Data)
			}
			for _, point := range sum.DataPoints {
				if point.Attributes.Equals(&attrs) {
					t.Fatalf("%s unexpectedly included attributes %v", name, attrs)
				}
			}
		}
	}
}

func assertFloatHistogramPoint(t *testing.T, rm metricdata.ResourceMetrics, name string, attrs attribute.Set, want float64) {
	t.Helper()

	for _, scope := range rm.ScopeMetrics {
		for _, metric := range scope.Metrics {
			if metric.Name != name {
				continue
			}
			histogram, ok := metric.Data.(metricdata.Histogram[float64])
			if !ok {
				t.Fatalf("%s data = %T, want float64 histogram", name, metric.Data)
			}
			for _, point := range histogram.DataPoints {
				if point.Attributes.Equals(&attrs) {
					if point.Count != 1 || point.Sum != want {
						t.Fatalf("%s point = count %d sum %v, want count 1 sum %v", name, point.Count, point.Sum, want)
					}
					return
				}
			}
			t.Fatalf("%s did not include attributes %v", name, attrs)
		}
	}
	t.Fatalf("missing metric %s", name)
}

func TestTTSMetricsCarriesTokenAndConnectionMetadata(t *testing.T) {
	metrics := &TTSMetrics{
		InputTokens:      3,
		OutputTokens:     5,
		AcquireTime:      0.25,
		ConnectionReused: true,
	}

	if metrics.InputTokens != 3 {
		t.Fatalf("InputTokens = %d, want 3", metrics.InputTokens)
	}
	if metrics.OutputTokens != 5 {
		t.Fatalf("OutputTokens = %d, want 5", metrics.OutputTokens)
	}
	if metrics.AcquireTime != 0.25 {
		t.Fatalf("AcquireTime = %v, want 0.25", metrics.AcquireTime)
	}
	if !metrics.ConnectionReused {
		t.Fatal("ConnectionReused = false, want true")
	}
}

func TestEOTInferenceMetricsJSON(t *testing.T) {
	metric := &EOTInferenceMetrics{Timestamp: time.Unix(2, 500000000), TotalDuration: .5, DetectionDelay: .25, PredictionDuration: .125}
	for _, count := range []*int{nil, new(0), new(3)} {
		metric.NumRequests = count
		data, err := json.Marshal(metric)
		if err != nil {
			t.Fatal(err)
		}
		want := 1
		if count != nil {
			want = *count
		}
		var fields map[string]any
		if err := json.Unmarshal(data, &fields); err != nil {
			t.Fatal(err)
		}
		meta, hasMeta := fields["metadata"]
		if len(fields) != 7 || !hasMeta || meta != nil || fields["type"] != "eot_inference_metrics" ||
			fields["timestamp"] != 2.5 || fields["total_duration"] != .5 || fields["detection_delay"] != .25 ||
			fields["prediction_duration"] != .125 || fields["num_requests"] != float64(want) {
			t.Fatalf("unexpected metric JSON: %s", data)
		}
	}
}
