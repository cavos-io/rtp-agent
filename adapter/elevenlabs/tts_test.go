package elevenlabs

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cavos-io/rtp-agent/core/audio/model"
	"github.com/cavos-io/rtp-agent/core/llm"
	"github.com/cavos-io/rtp-agent/core/tts"
	"github.com/cavos-io/rtp-agent/library/telemetry"
	"github.com/gorilla/websocket"
)

func TestElevenLabsTTSDefaultsMatchReference(t *testing.T) {
	provider, err := NewElevenLabsTTS("test-key", "", "")
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}

	if provider.voiceID != "hpp4J3VqNfWAUOO0d1Us" {
		t.Fatalf("voiceID = %q, want reference default", provider.voiceID)
	}
	if provider.modelID != "eleven_turbo_v2_5" {
		t.Fatalf("modelID = %q, want eleven_turbo_v2_5", provider.modelID)
	}
	if provider.encoding != "mp3_22050_32" {
		t.Fatalf("encoding = %q, want mp3_22050_32", provider.encoding)
	}
	if provider.SampleRate() != 22050 {
		t.Fatalf("sample rate = %d, want 22050", provider.SampleRate())
	}
	if got := tts.Model(provider); got != "eleven_turbo_v2_5" {
		t.Fatalf("model metadata = %q, want eleven_turbo_v2_5", got)
	}
	if got := tts.Provider(provider); got != "ElevenLabs" {
		t.Fatalf("provider metadata = %q, want ElevenLabs", got)
	}
}

func TestElevenLabsTTSRejectsMalformedEncodingSampleRateLikeReference(t *testing.T) {
	for _, encoding := range []string{"mp3", "pcm_fast"} {
		t.Run(encoding, func(t *testing.T) {
			provider, err := NewElevenLabsTTS("test-key", "", "", WithElevenLabsEncoding(encoding))
			if err == nil {
				t.Fatalf("NewElevenLabsTTS() error = nil, want invalid encoding sample-rate error with provider %#v", provider)
			}
			if !strings.Contains(err.Error(), "invalid ElevenLabs TTS encoding") {
				t.Fatalf("NewElevenLabsTTS() error = %v, want invalid ElevenLabs TTS encoding", err)
			}
		})
	}
}

func TestElevenLabsTTSChunkedUnsupportedEncodingReturnsAPIConnectionErrorLikeReference(t *testing.T) {
	stream := &elevenLabsChunkedStream{
		resp:       &http.Response{Body: io.NopCloser(bytes.NewReader([]byte{0, 1, 2, 3}))},
		encoding:   "ulaw_8000",
		sampleRate: 8000,
	}
	defer stream.Close()

	audio, err := stream.Next()
	if audio != nil {
		t.Fatalf("Next audio = %#v, want nil", audio)
	}
	var connectionErr *llm.APIConnectionError
	if !errors.As(err, &connectionErr) {
		t.Fatalf("Next error = %T %v, want APIConnectionError", err, err)
	}
	if !strings.Contains(err.Error(), "unsupported elevenlabs TTS encoding") {
		t.Fatalf("Next error = %v, want unsupported encoding context", err)
	}
}

func TestNewElevenLabsTTSUsesEnvironmentAPIKey(t *testing.T) {
	t.Setenv("ELEVENLABS_API_KEY", "env-key")
	t.Setenv("ELEVEN_API_KEY", "fallback-env-key")

	provider, err := NewElevenLabsTTS("", "", "")
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}

	if provider.apiKey != "env-key" {
		t.Fatalf("api key = %q, want primary env key", provider.apiKey)
	}

	explicit, err := NewElevenLabsTTS("explicit-key", "", "")
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}
	if explicit.apiKey != "explicit-key" {
		t.Fatalf("api key = %q, want explicit key", explicit.apiKey)
	}
}

func TestNewElevenLabsTTSUsesFallbackEnvironmentAPIKey(t *testing.T) {
	t.Setenv("ELEVENLABS_API_KEY", "")
	t.Setenv("ELEVEN_API_KEY", "fallback-env-key")

	provider, err := NewElevenLabsTTS("", "", "")
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}

	if provider.apiKey != "fallback-env-key" {
		t.Fatalf("api key = %q, want fallback env key", provider.apiKey)
	}
}

func TestElevenLabsTTSRequiresAPIKeyBeforeRequest(t *testing.T) {
	t.Setenv("ELEVENLABS_API_KEY", "")
	t.Setenv("ELEVEN_API_KEY", "")
	provider, err := NewElevenLabsTTS("", "", "", WithElevenLabsBaseURL("://bad-url"))
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}

	_, err = provider.Synthesize(context.Background(), "hello")
	if err == nil {
		t.Fatal("Synthesize returned nil error, want missing API key error")
	}
	if !strings.Contains(err.Error(), "ELEVEN_API_KEY") {
		t.Fatalf("Synthesize error = %q, want ELEVEN_API_KEY guidance", err)
	}

	_, err = provider.Stream(context.Background())
	if err == nil {
		t.Fatal("Stream returned nil error, want missing API key error")
	}
	if !strings.Contains(err.Error(), "ELEVEN_API_KEY") {
		t.Fatalf("Stream error = %q, want ELEVEN_API_KEY guidance", err)
	}
}

func TestElevenLabsSynthesizeRequestUsesReferenceOptions(t *testing.T) {
	provider, err := NewElevenLabsTTS("test-key", "", "",
		WithElevenLabsLanguage("en"),
		WithElevenLabsEnableSSMLParsing(true),
		WithElevenLabsStreamingLatency(3),
		WithElevenLabsApplyLanguageTextNormalization(false),
	)
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}

	requestURL, body := buildElevenLabsSynthesizeRequest(provider, "hello")
	parsed, err := url.Parse(requestURL)
	if err != nil {
		t.Fatalf("parse url: %v", err)
	}

	if parsed.Path != "/v1/text-to-speech/hpp4J3VqNfWAUOO0d1Us/stream" {
		t.Fatalf("path = %q, want default voice stream path", parsed.Path)
	}
	if parsed.Query().Has("model_id") {
		t.Fatalf("model_id = %q, want omitted from chunked request query", parsed.Query().Get("model_id"))
	}
	if parsed.Query().Get("output_format") != "mp3_22050_32" {
		t.Fatalf("output_format = %q, want mp3_22050_32", parsed.Query().Get("output_format"))
	}
	if parsed.Query().Get("enable_logging") != "true" {
		t.Fatalf("enable_logging = %q, want true", parsed.Query().Get("enable_logging"))
	}
	if parsed.Query().Get("optimize_streaming_latency") != "3" {
		t.Fatalf("optimize_streaming_latency = %q, want 3", parsed.Query().Get("optimize_streaming_latency"))
	}

	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("unmarshal body: %v", err)
	}
	if payload["text"] != "hello" {
		t.Fatalf("text = %#v, want hello", payload["text"])
	}
	if payload["model_id"] != "eleven_turbo_v2_5" {
		t.Fatalf("model_id = %#v, want eleven_turbo_v2_5", payload["model_id"])
	}
	if _, ok := payload["voice_settings"]; !ok {
		t.Fatalf("voice_settings missing from payload %#v, want explicit null/object field", payload)
	}
	if payload["apply_text_normalization"] != "auto" {
		t.Fatalf("apply_text_normalization = %#v, want auto", payload["apply_text_normalization"])
	}
	if payload["language_code"] != "en" {
		t.Fatalf("language_code = %#v, want en", payload["language_code"])
	}
	if payload["apply_language_text_normalization"] != false {
		t.Fatalf("apply_language_text_normalization = %#v, want false", payload["apply_language_text_normalization"])
	}
	if _, ok := payload["enable_ssml_parsing"]; ok {
		t.Fatalf("enable_ssml_parsing = %#v, want omitted for reference chunked synthesize request", payload["enable_ssml_parsing"])
	}
	if _, ok := payload["generation_config"]; ok {
		t.Fatalf("generation_config = %#v, want omitted for reference chunked synthesize request", payload["generation_config"])
	}
}

func TestElevenLabsTTSVoiceSettingsMatchReference(t *testing.T) {
	style := 0.35
	speed := 1.05
	boost := true
	provider, err := NewElevenLabsTTS("test-key", "voice-1", "eleven_turbo_v2_5",
		WithElevenLabsVoiceSettings(ElevenLabsVoiceSettings{
			Stability:       0.7,
			SimilarityBoost: 0.8,
			Style:           &style,
			Speed:           &speed,
			UseSpeakerBoost: &boost,
		}),
	)
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}

	_, body := buildElevenLabsSynthesizeRequest(provider, "hello")
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("unmarshal body: %v", err)
	}
	assertElevenLabsTTSVoiceSettings(t, payload["voice_settings"])

	init := elevenLabsInitPayload("ctx_test", elevenLabsVoiceSettingsPayload(provider.voiceSettings), nil, nil)
	assertElevenLabsTTSVoiceSettings(t, init["voice_settings"])
}

func TestElevenLabsSynthesizeRequestUsesConfiguredBaseURL(t *testing.T) {
	provider, err := NewElevenLabsTTS("test-key", "voice-1", "",
		WithElevenLabsBaseURL("https://eleven.example/v1/"),
	)
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}

	requestURL, _ := buildElevenLabsSynthesizeRequest(provider, "hello")
	parsed, err := url.Parse(requestURL)
	if err != nil {
		t.Fatalf("parse url: %v", err)
	}

	if parsed.Scheme != "https" || parsed.Host != "eleven.example" {
		t.Fatalf("url = %q, want configured host", requestURL)
	}
	if parsed.Path != "/v1/text-to-speech/voice-1/stream" {
		t.Fatalf("path = %q, want configured base URL with stream synthesize path", parsed.Path)
	}
}

func TestElevenLabsTTSListVoicesMatchesReference(t *testing.T) {
	originalClient := http.DefaultClient
	t.Cleanup(func() { http.DefaultClient = originalClient })
	http.DefaultClient = &http.Client{Transport: elevenLabsRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet {
			t.Fatalf("method = %q, want GET", r.Method)
		}
		if r.URL.String() != "https://eleven.example/v1/voices" {
			t.Fatalf("url = %q, want voices endpoint", r.URL.String())
		}
		if r.Header.Get("xi-api-key") != "test-key" {
			t.Fatalf("xi-api-key = %q, want API key", r.Header.Get("xi-api-key"))
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"voices":[{"voice_id":"voice-1","name":"Rachel","category":"premade"}]}`)),
			Request:    r,
		}, nil
	})}

	provider, err := NewElevenLabsTTS("test-key", "", "", WithElevenLabsBaseURL("https://eleven.example/v1"))
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}
	voices, err := provider.ListVoices(context.Background())
	if err != nil {
		t.Fatalf("ListVoices() error = %v", err)
	}
	if len(voices) != 1 || voices[0].ID != "voice-1" || voices[0].Name != "Rachel" || voices[0].Category != "premade" {
		t.Fatalf("voices = %#v, want reference voice fields", voices)
	}
}

func TestElevenLabsTTSRejectsNonAudioResponse(t *testing.T) {
	originalClient := http.DefaultClient
	t.Cleanup(func() { http.DefaultClient = originalClient })
	http.DefaultClient = &http.Client{Transport: elevenLabsRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":"not audio"}`)),
			Request:    r,
		}, nil
	})}

	provider, err := NewElevenLabsTTS("test-key", "voice-1", "",
		WithElevenLabsBaseURL("https://eleven.example/v1"),
	)
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}

	stream, err := provider.Synthesize(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Synthesize error = %v", err)
	}
	defer stream.Close()
	_, err = stream.Next()
	if err == nil {
		t.Fatal("Next error = nil, want non-audio response error")
	}
	if !strings.Contains(err.Error(), "non-audio") {
		t.Fatalf("Next error = %q, want non-audio guidance", err)
	}
	var connErr *llm.APIConnectionError
	if !errors.As(err, &connErr) {
		t.Fatalf("Next error = %T %v, want APIConnectionError", err, err)
	}
	var statusErr *llm.APIStatusError
	if errors.As(err, &statusErr) {
		t.Fatalf("Next error = %T %v, want no APIStatusError for malformed provider body", err, err)
	}
}

func TestElevenLabsTTSSynthesizeReturnsAPIStatusError(t *testing.T) {
	originalClient := http.DefaultClient
	t.Cleanup(func() { http.DefaultClient = originalClient })
	http.DefaultClient = &http.Client{Transport: elevenLabsRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusTooManyRequests,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"detail":"rate limited"}`)),
			Request:    r,
		}, nil
	})}

	provider, err := NewElevenLabsTTS("test-key", "voice-1", "",
		WithElevenLabsBaseURL("https://eleven.example/v1"),
	)
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}

	stream, err := provider.Synthesize(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Synthesize error = %v", err)
	}
	defer stream.Close()
	_, err = stream.Next()
	if err == nil {
		t.Fatal("Next error = nil, want APIStatusError")
	}
	var statusErr *llm.APIStatusError
	if !errors.As(err, &statusErr) {
		t.Fatalf("Next error = %T %v, want APIStatusError", err, err)
	}
	if statusErr.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("status code = %d, want 429", statusErr.StatusCode)
	}
	if statusErr.Message != "Too Many Requests" {
		t.Fatalf("message = %q, want reference response reason", statusErr.Message)
	}
	if statusErr.Body != nil {
		t.Fatalf("body = %#v, want nil like reference ClientResponseError mapping", statusErr.Body)
	}
}

func TestElevenLabsTTSSynthesizeReturnsAPITimeoutError(t *testing.T) {
	originalClient := http.DefaultClient
	t.Cleanup(func() { http.DefaultClient = originalClient })
	http.DefaultClient = &http.Client{Transport: elevenLabsRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		return nil, context.DeadlineExceeded
	})}

	provider, err := NewElevenLabsTTS("test-key", "voice-1", "",
		WithElevenLabsBaseURL("https://eleven.example/v1"),
	)
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}

	stream, err := provider.Synthesize(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Synthesize error = %v", err)
	}
	defer stream.Close()
	_, err = stream.Next()
	if err == nil {
		t.Fatal("Next error = nil, want APITimeoutError")
	}
	var timeoutErr *llm.APITimeoutError
	if !errors.As(err, &timeoutErr) {
		t.Fatalf("Next error = %T %v, want APITimeoutError", err, err)
	}
}

func TestElevenLabsTTSSynthesizeReturnsAPIConnectionError(t *testing.T) {
	originalClient := http.DefaultClient
	t.Cleanup(func() { http.DefaultClient = originalClient })
	http.DefaultClient = &http.Client{Transport: elevenLabsRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		return nil, errors.New("dial refused")
	})}

	provider, err := NewElevenLabsTTS("test-key", "voice-1", "",
		WithElevenLabsBaseURL("https://eleven.example/v1"),
	)
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}

	stream, err := provider.Synthesize(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Synthesize error = %v", err)
	}
	defer stream.Close()
	_, err = stream.Next()
	if err == nil {
		t.Fatal("Next error = nil, want APIConnectionError")
	}
	var connectionErr *llm.APIConnectionError
	if !errors.As(err, &connectionErr) {
		t.Fatalf("Next error = %T %v, want APIConnectionError", err, err)
	}
}

func TestElevenLabsTTSSynthesizeDefersReferenceRequestUntilNext(t *testing.T) {
	requests := 0
	originalClient := http.DefaultClient
	t.Cleanup(func() { http.DefaultClient = originalClient })
	http.DefaultClient = &http.Client{Transport: elevenLabsRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		requests++
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"audio/pcm"}},
			Body:       io.NopCloser(strings.NewReader("audio")),
			Request:    r,
		}, nil
	})}

	provider, err := NewElevenLabsTTS("test-key", "voice-1", "",
		WithElevenLabsBaseURL("https://eleven.example/v1"),
		WithElevenLabsEncoding("pcm_16000"),
	)
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}

	stream, err := provider.Synthesize(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Synthesize error = %v", err)
	}
	if requests != 0 {
		t.Fatalf("requests before Next = %d, want 0", requests)
	}
	if audio, err := stream.Next(); err != nil || audio == nil || audio.Frame == nil {
		t.Fatalf("Next = (%#v, %v), want provider audio", audio, err)
	}
	if requests != 1 {
		t.Fatalf("requests after Next = %d, want 1", requests)
	}

	closedStream, err := provider.Synthesize(context.Background(), "cancelled")
	if err != nil {
		t.Fatalf("second Synthesize error = %v", err)
	}
	if err := closedStream.Close(); err != nil {
		t.Fatalf("Close before Next error = %v", err)
	}
	if audio, err := closedStream.Next(); audio != nil || !errors.Is(err, io.EOF) {
		t.Fatalf("Next after close = (%#v, %v), want nil EOF", audio, err)
	}
	if requests != 1 {
		t.Fatalf("requests after close-before-Next = %d, want 1", requests)
	}
}

func TestElevenLabsTTSSynthesizeCallerCancelReturnsContextCanceled(t *testing.T) {
	originalClient := http.DefaultClient
	requests := make(chan *http.Request, 1)
	t.Cleanup(func() { http.DefaultClient = originalClient })
	http.DefaultClient = &http.Client{Transport: elevenLabsRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		requests <- r
		<-r.Context().Done()
		return nil, r.Context().Err()
	})}

	provider, err := NewElevenLabsTTS("test-key", "voice-1", "",
		WithElevenLabsBaseURL("https://eleven.example/v1"),
	)
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	stream, err := provider.Synthesize(ctx, "hello")
	if err != nil {
		t.Fatalf("Synthesize() error = %v", err)
	}
	defer stream.Close()

	errCh := make(chan error, 1)
	go func() {
		_, err := stream.Next()
		errCh <- err
	}()
	select {
	case <-requests:
	case <-time.After(time.Second):
		t.Fatal("Synthesize did not start provider request")
	}
	cancel()
	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Next canceled error = %T %v, want context.Canceled", err, err)
		}
		var connectionErr *llm.APIConnectionError
		if errors.As(err, &connectionErr) {
			t.Fatalf("Next canceled error = %T, want raw context cancellation", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Next remained blocked after caller cancellation")
	}
}

func TestElevenLabsTTSSynthesizeAppliesRequestTimeout(t *testing.T) {
	var hasDeadline bool
	var remaining time.Duration
	originalClient := http.DefaultClient
	t.Cleanup(func() { http.DefaultClient = originalClient })
	http.DefaultClient = &http.Client{Transport: elevenLabsRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		deadline, ok := r.Context().Deadline()
		hasDeadline = ok
		if ok {
			remaining = time.Until(deadline)
		}
		return &http.Response{
			StatusCode: http.StatusTeapot,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":"stop"}`)),
			Request:    r,
		}, nil
	})}

	provider, err := NewElevenLabsTTS("test-key", "voice-1", "",
		WithElevenLabsBaseURL("https://eleven.example/v1"),
	)
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}
	stream, err := provider.Synthesize(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Synthesize() error = %v", err)
	}
	defer stream.Close()
	_, _ = stream.Next()

	if !hasDeadline {
		t.Fatal("request context has no deadline")
	}
	if remaining <= 0 || remaining > 30*time.Second {
		t.Fatalf("request deadline remaining = %v, want bounded by 30s", remaining)
	}
}

func TestElevenLabsTTSSynthesizeProviderCloseCancelsInFlightRequest(t *testing.T) {
	originalClient := http.DefaultClient
	requests := make(chan *http.Request, 1)
	t.Cleanup(func() { http.DefaultClient = originalClient })
	http.DefaultClient = &http.Client{Transport: elevenLabsRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		requests <- r
		<-r.Context().Done()
		return nil, r.Context().Err()
	})}

	provider, err := NewElevenLabsTTS("test-key", "voice-1", "",
		WithElevenLabsBaseURL("https://eleven.example/v1"),
	)
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream, err := provider.Synthesize(ctx, "hello")
	if err != nil {
		t.Fatalf("Synthesize() error = %v", err)
	}

	errCh := make(chan error, 1)
	go func() {
		_, err := stream.Next()
		errCh <- err
	}()
	select {
	case <-requests:
	case <-time.After(time.Second):
		t.Fatal("Synthesize did not start provider request")
	}
	if err := provider.Close(); err != nil {
		t.Fatalf("provider Close() error = %v", err)
	}
	select {
	case err := <-errCh:
		if !errors.Is(err, io.EOF) {
			t.Fatalf("Next after provider Close error = %T %v, want io.EOF", err, err)
		}
	case <-time.After(time.Second):
		t.Fatal("provider Close did not cancel in-flight synthesis")
	}
}

func TestElevenLabsTTSSynthesizeOddPCMChunksPreserveSamples(t *testing.T) {
	originalClient := http.DefaultClient
	t.Cleanup(func() { http.DefaultClient = originalClient })
	http.DefaultClient = &http.Client{Transport: elevenLabsRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"audio/pcm"}},
			Body: &elevenLabsChunkBody{chunks: [][]byte{
				{0x01},
				{0x02, 0x03},
				{0x04},
			}},
			Request: r,
		}, nil
	})}

	provider, err := NewElevenLabsTTS("test-key", "voice-1", "",
		WithElevenLabsBaseURL("https://eleven.example/v1"),
		WithElevenLabsEncoding("pcm_16000"),
	)
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}
	stream, err := provider.Synthesize(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Synthesize() error = %v", err)
	}
	defer stream.Close()

	first, err := stream.Next()
	if err != nil {
		t.Fatalf("first Next() error = %v", err)
	}
	second, err := stream.Next()
	if err != nil {
		t.Fatalf("second Next() error = %v", err)
	}
	if got := first.Frame.Data; !bytes.Equal(got, []byte{0x01, 0x02}) {
		t.Fatalf("first PCM frame = %v, want [1 2]", got)
	}
	if got := second.Frame.Data; !bytes.Equal(got, []byte{0x03, 0x04}) {
		t.Fatalf("second PCM frame = %v, want [3 4]", got)
	}
}

func TestElevenLabsTTSSynthesizeRejectsEmptyAudio(t *testing.T) {
	originalClient := http.DefaultClient
	t.Cleanup(func() { http.DefaultClient = originalClient })
	http.DefaultClient = &http.Client{Transport: elevenLabsRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"audio/pcm"}},
			Body:       io.NopCloser(bytes.NewReader(nil)),
			Request:    r,
		}, nil
	})}

	provider, err := NewElevenLabsTTS("test-key", "voice-1", "",
		WithElevenLabsBaseURL("https://eleven.example/v1"),
		WithElevenLabsEncoding("pcm_16000"),
	)
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}
	stream, err := provider.Synthesize(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Synthesize() error = %v", err)
	}
	defer stream.Close()

	_, err = stream.Next()
	var apiErr *llm.APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("Next() error = %T %v, want APIError", err, err)
	}
}

func TestElevenLabsTTSSynthesizeAcceptsNormalizedAudioContentType(t *testing.T) {
	originalClient := http.DefaultClient
	t.Cleanup(func() { http.DefaultClient = originalClient })
	http.DefaultClient = &http.Client{Transport: elevenLabsRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{" Audio/PCM ; charset=binary "}},
			Body:       io.NopCloser(bytes.NewReader([]byte{0x01, 0x02})),
			Request:    r,
		}, nil
	})}

	provider, err := NewElevenLabsTTS("test-key", "voice-1", "",
		WithElevenLabsBaseURL("https://eleven.example/v1"),
		WithElevenLabsEncoding("pcm_16000"),
	)
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}
	stream, err := provider.Synthesize(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Synthesize() error = %v", err)
	}
	defer stream.Close()

	audio, err := stream.Next()
	if err != nil {
		t.Fatalf("Next() error = %v", err)
	}
	if audio == nil || audio.Frame == nil || !bytes.Equal(audio.Frame.Data, []byte{0x01, 0x02}) {
		t.Fatalf("Next() audio = %#v, want PCM frame", audio)
	}
}

func TestElevenLabsTTSStreamNextReturnsAPITimeoutErrorOnDialFailure(t *testing.T) {
	oldDialer := websocket.DefaultDialer
	websocket.DefaultDialer = &websocket.Dialer{
		NetDialContext: func(context.Context, string, string) (net.Conn, error) {
			return nil, context.DeadlineExceeded
		},
		Proxy: nil,
	}
	t.Cleanup(func() { websocket.DefaultDialer = oldDialer })

	provider, err := NewElevenLabsTTS("test-key", "voice-1", "",
		WithElevenLabsBaseURL("ws://eleven.test/v1"),
	)
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}

	stream, err := provider.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream error = %v, want nil", err)
	}
	defer stream.Close()

	audio, err := stream.Next()
	if audio != nil {
		t.Fatalf("Next audio = %#v, want nil", audio)
	}
	if err == nil {
		t.Fatal("Next error = nil, want APITimeoutError")
	}
	var timeoutErr *llm.APITimeoutError
	if !errors.As(err, &timeoutErr) {
		t.Fatalf("Next error = %T %v, want APITimeoutError", err, err)
	}
}

func TestElevenLabsTTSStreamNextReturnsAPITimeoutErrorOnDeadline(t *testing.T) {
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	stream := &elevenLabsStream{
		audio:  make(chan *tts.SynthesizedAudio, 1),
		errCh:  make(chan error, 1),
		ctx:    ctx,
		cancel: cancel,
	}

	audio, err := stream.Next()
	if audio != nil {
		t.Fatalf("Next audio = %#v, want nil", audio)
	}
	var timeoutErr *llm.APITimeoutError
	if !errors.As(err, &timeoutErr) {
		t.Fatalf("Next error = %T %v, want APITimeoutError", err, err)
	}
}

func TestElevenLabsTTSStreamTimesOutSilentContextLikeReference(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	serverErr := make(chan error, 1)
	go runElevenLabsTTSSilentWebsocketServer(serverConn, serverErr)

	oldDialer := websocket.DefaultDialer
	websocket.DefaultDialer = &websocket.Dialer{
		NetDialContext: func(context.Context, string, string) (net.Conn, error) {
			return clientConn, nil
		},
		Proxy: nil,
	}
	t.Cleanup(func() { websocket.DefaultDialer = oldDialer })

	provider, err := NewElevenLabsTTS(
		"test-key",
		"voice-1",
		"eleven_turbo_v2_5",
		WithElevenLabsBaseURL("http://eleven.test"),
		WithElevenLabsStreamResponseTimeout(20*time.Millisecond),
	)
	if err != nil {
		t.Fatalf("NewElevenLabsTTS error = %v", err)
	}
	stream, err := provider.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream error = %v", err)
	}
	defer stream.Close()

	if err := stream.PushText("hello."); err != nil {
		t.Fatalf("PushText error = %v", err)
	}
	if err := stream.Flush(); err != nil {
		t.Fatalf("Flush error = %v", err)
	}
	audio, err := stream.Next()
	if audio != nil {
		t.Fatalf("Next audio = %#v, want nil", audio)
	}
	var timeoutErr *llm.APITimeoutError
	if !errors.As(err, &timeoutErr) {
		t.Fatalf("Next error = %T %v, want APITimeoutError", err, err)
	}
	if !strings.Contains(err.Error(), "11labs tts timed out after") {
		t.Fatalf("Next error = %v, want reference timeout message", err)
	}
	if err := provider.Close(); err != nil {
		t.Fatalf("provider Close() error = %v", err)
	}
	if err := <-serverErr; err != nil {
		t.Fatalf("server error = %v", err)
	}
}

func TestElevenLabsTTSStreamRearmsTimeoutAfterPartialAudio(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	provider := &TTS{streams: make(map[*elevenLabsStream]struct{})}
	stream := &elevenLabsStream{
		provider:        provider,
		audio:           make(chan *tts.SynthesizedAudio, 1),
		errCh:           make(chan error, 1),
		ctx:             ctx,
		cancel:          cancel,
		encoding:        "pcm_16000",
		sampleRate:      16000,
		responseTimeout: 20 * time.Millisecond,
	}
	provider.streams[stream] = struct{}{}
	stream.mu.Lock()
	stream.armResponseTimeoutLocked()
	stream.mu.Unlock()
	t.Cleanup(func() { _ = stream.Close() })

	finished := stream.handleResponse(elWSResponse{
		Audio: base64.StdEncoding.EncodeToString([]byte{0x01, 0x02}),
	})
	if finished {
		t.Fatal("partial audio finished stream")
	}
	audio, err := stream.Next()
	if err != nil || audio == nil || audio.Frame == nil {
		t.Fatalf("partial audio Next() = (%#v, %v), want PCM frame", audio, err)
	}

	errCh := make(chan error, 1)
	go func() {
		_, err := stream.Next()
		errCh <- err
	}()
	select {
	case err := <-errCh:
		var timeoutErr *llm.APITimeoutError
		if !errors.As(err, &timeoutErr) {
			t.Fatalf("Next() error = %T %v, want APITimeoutError", err, err)
		}
	case <-time.After(time.Second):
		t.Fatal("partial-audio stream did not rearm response timeout")
	}
}

func TestElevenLabsWebSocketResponseAcceptsSnakeCaseFinal(t *testing.T) {
	var resp elWSResponse
	if err := json.Unmarshal([]byte(`{"context_id":"ctx_test","audio":"AQI=","is_final":true,"alignment":{"characters":["a"],"character_start_times_seconds":[0],"character_end_times_seconds":[0.1]}}`), &resp); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	if resp.contextID() != "ctx_test" || resp.Audio != "AQI=" {
		t.Fatalf("decoded response = %#v, want context and audio preserved", resp)
	}
	if !resp.IsFinal {
		t.Fatal("IsFinal = false, want true for ElevenLabs is_final response")
	}
}

func TestElevenLabsTTSStreamNextReturnsAPIConnectionErrorOnDialFailure(t *testing.T) {
	oldDialer := websocket.DefaultDialer
	websocket.DefaultDialer = &websocket.Dialer{
		NetDialContext: func(context.Context, string, string) (net.Conn, error) {
			return nil, errors.New("dial refused")
		},
		Proxy: nil,
	}
	t.Cleanup(func() { websocket.DefaultDialer = oldDialer })

	provider, err := NewElevenLabsTTS("test-key", "voice-1", "",
		WithElevenLabsBaseURL("ws://eleven.test/v1"),
	)
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}

	stream, err := provider.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream error = %v, want nil", err)
	}
	defer stream.Close()

	audio, err := stream.Next()
	if audio != nil {
		t.Fatalf("Next audio = %#v, want nil", audio)
	}
	if err == nil {
		t.Fatal("Next error = nil, want APIConnectionError")
	}
	var connectionErr *llm.APIConnectionError
	if !errors.As(err, &connectionErr) {
		t.Fatalf("Next error = %T %v, want APIConnectionError", err, err)
	}
}

func TestElevenLabsTTSDecodesReferenceMP3Response(t *testing.T) {
	mp3Data, err := os.ReadFile(filepath.Join("..", "..", "testdata", "audio", "long.mp3"))
	if err != nil {
		t.Fatalf("read mp3 fixture: %v", err)
	}

	originalClient := http.DefaultClient
	t.Cleanup(func() { http.DefaultClient = originalClient })
	http.DefaultClient = &http.Client{Transport: elevenLabsRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"audio/mpeg"}},
			Body:       io.NopCloser(bytes.NewReader(mp3Data)),
			Request:    r,
		}, nil
	})}

	provider, err := NewElevenLabsTTS("test-key", "voice-1", "",
		WithElevenLabsBaseURL("https://eleven.example/v1"),
	)
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}

	stream, err := provider.Synthesize(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Synthesize() error = %v", err)
	}
	defer stream.Close()

	audio, err := stream.Next()
	if err != nil {
		t.Fatalf("Next returned error: %v", err)
	}
	if audio.Frame.SampleRate != 22050 {
		t.Fatalf("sample rate = %d, want configured mp3 rate 22050", audio.Frame.SampleRate)
	}
	if audio.Frame.NumChannels != 1 {
		t.Fatalf("channels = %d, want reference mono output", audio.Frame.NumChannels)
	}
	if len(audio.Frame.Data) == 0 {
		t.Fatal("decoded frame is empty")
	}
	if got, want := len(audio.Frame.Data), int(audio.Frame.SamplesPerChannel*audio.Frame.NumChannels*2); got != want {
		t.Fatalf("frame byte length = %d, want %d from samples/channels", got, want)
	}
	if bytes.Equal(audio.Frame.Data, mp3Data[:len(audio.Frame.Data)]) {
		t.Fatal("frame data still contains compressed mp3 bytes")
	}
}

func TestElevenLabsTTSChunkedStreamEmitsReferenceMP3FinalMarker(t *testing.T) {
	mp3Data, err := os.ReadFile(filepath.Join("..", "..", "testdata", "audio", "long.mp3"))
	if err != nil {
		t.Fatalf("read mp3 fixture: %v", err)
	}

	stream := &elevenLabsChunkedStream{
		resp:       &http.Response{Body: io.NopCloser(bytes.NewReader(mp3Data))},
		encoding:   "mp3_22050_32",
		sampleRate: 22050,
	}
	defer stream.Close()

	frames := 0
	for range 5000 {
		audio, err := stream.Next()
		if err != nil {
			t.Fatalf("Next returned error before final marker after %d frames: %v", frames, err)
		}
		if audio == nil {
			t.Fatalf("Next returned nil audio before final marker after %d frames", frames)
		}
		if audio.IsFinal {
			if frames == 0 {
				t.Fatal("final marker arrived before decoded audio")
			}
			if _, err := stream.Next(); err != io.EOF {
				t.Fatalf("Next after final marker err = %v, want EOF", err)
			}
			return
		}
		if len(audio.Frame.Data) == 0 {
			t.Fatalf("frame %d is empty", frames)
		}
		frames++
	}
	t.Fatalf("stream did not emit final marker after %d frames", frames)
}

func TestElevenLabsTTSChunkedStreamEmitsReferenceFinalMarkerAfterEmptyMP3Audio(t *testing.T) {
	stream := &elevenLabsChunkedStream{
		resp:       &http.Response{Body: io.NopCloser(bytes.NewReader(nil))},
		encoding:   "mp3_22050_32",
		sampleRate: 22050,
	}
	defer stream.Close()

	audio, err := stream.Next()
	if err != nil {
		t.Fatalf("first Next error = %v, want final marker", err)
	}
	if audio == nil {
		t.Fatal("first Next audio = nil, want final marker")
	}
	if !audio.IsFinal {
		t.Fatal("first Next IsFinal = false, want boundary-only final marker")
	}
	if audio.Frame != nil {
		t.Fatalf("final marker frame = %#v, want nil marker", audio.Frame)
	}
	if _, err := stream.Next(); err != io.EOF {
		t.Fatalf("second Next error = %v, want EOF", err)
	}
}

func TestElevenLabsTTSChunkedMP3StreamsBeforeProviderEOF(t *testing.T) {
	mp3Data, err := os.ReadFile(filepath.Join("..", "..", "testdata", "audio", "long.mp3"))
	if err != nil {
		t.Fatalf("read mp3 fixture: %v", err)
	}

	body := newElevenLabsBlockingEOFBody(mp3Data)
	stream := &elevenLabsChunkedStream{
		resp:       &http.Response{Body: body},
		encoding:   "mp3_22050_32",
		sampleRate: 22050,
	}
	defer stream.Close()

	type nextResult struct {
		audio *tts.SynthesizedAudio
		err   error
	}
	resultCh := make(chan nextResult, 1)
	go func() {
		audio, err := stream.Next()
		resultCh <- nextResult{audio: audio, err: err}
	}()

	select {
	case result := <-resultCh:
		if result.err != nil {
			t.Fatalf("Next before provider EOF error = %v", result.err)
		}
		if result.audio == nil || result.audio.Frame == nil || len(result.audio.Frame.Data) == 0 {
			t.Fatalf("Next before provider EOF audio = %#v, want decoded frame", result.audio)
		}
		if result.audio.IsFinal {
			t.Fatal("Next before provider EOF IsFinal = true, want streaming audio frame")
		}
	case <-time.After(750 * time.Millisecond):
		body.Close()
		select {
		case result := <-resultCh:
			t.Fatalf("Next waited for provider EOF; after close got (%#v, %v)", result.audio, result.err)
		case <-time.After(2 * time.Second):
			t.Fatal("Next blocked waiting for provider EOF")
		}
	}
}

func TestElevenLabsTTSChunkedStreamEmitsReferencePCMFinalMarker(t *testing.T) {
	stream := &elevenLabsChunkedStream{
		resp:       &http.Response{Body: io.NopCloser(bytes.NewReader([]byte{1, 0, 2, 0}))},
		encoding:   "pcm_8000",
		sampleRate: 8000,
	}
	defer stream.Close()

	audio, err := stream.Next()
	if err != nil {
		t.Fatalf("first Next error = %v", err)
	}
	if audio == nil || audio.Frame == nil {
		t.Fatalf("first Next audio = %#v, want PCM frame", audio)
	}
	if audio.IsFinal {
		t.Fatal("first PCM frame IsFinal = true, want separate final marker after provider EOF")
	}

	final, err := stream.Next()
	if err != nil {
		t.Fatalf("second Next error = %v, want final marker", err)
	}
	if final == nil {
		t.Fatal("second Next audio = nil, want final marker")
	}
	if !final.IsFinal {
		t.Fatal("second Next IsFinal = false, want reference final marker")
	}
	if final.Frame != nil {
		t.Fatalf("final marker frame = %#v, want nil marker", final.Frame)
	}
	if _, err := stream.Next(); err != io.EOF {
		t.Fatalf("third Next error = %v, want EOF", err)
	}
}

func TestElevenLabsTTSChunkedStreamDoesNotDuplicatePCMFinalMarker(t *testing.T) {
	stream := &elevenLabsChunkedStream{
		resp:       &http.Response{Body: &elevenLabsReadOnceEOFBody{data: []byte{1, 0, 2, 0}}},
		encoding:   "pcm_8000",
		sampleRate: 8000,
	}
	defer stream.Close()

	audio, err := stream.Next()
	if err != nil {
		t.Fatalf("first Next error = %v", err)
	}
	if audio == nil || audio.Frame == nil {
		t.Fatalf("first Next audio = %#v, want PCM frame", audio)
	}
	if audio.IsFinal {
		t.Fatal("first Next IsFinal = true, want audio before separate reference final marker")
	}
	if got := audio.Frame.Data; !bytes.Equal(got, []byte{1, 0, 2, 0}) {
		t.Fatalf("first Next frame data = %v, want provider EOF bytes", got)
	}

	final, err := stream.Next()
	if err != nil {
		t.Fatalf("second Next error = %v, want final marker", err)
	}
	if final == nil {
		t.Fatal("second Next audio = nil, want final marker")
	}
	if !final.IsFinal {
		t.Fatal("second Next IsFinal = false, want reference final marker")
	}
	if final.Frame != nil {
		t.Fatalf("second Next frame = %#v, want boundary-only final marker", final.Frame)
	}

	if next, err := stream.Next(); next != nil || err != io.EOF {
		t.Fatalf("third Next = (%#v, %v), want nil EOF", next, err)
	}
}

func TestElevenLabsTTSReadErrorIncludesProviderOperationContext(t *testing.T) {
	originalClient := http.DefaultClient
	t.Cleanup(func() { http.DefaultClient = originalClient })
	http.DefaultClient = &http.Client{Transport: elevenLabsRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"audio/pcm"}},
			Body:       elevenLabsErrReader{err: io.ErrClosedPipe},
			Request:    r,
		}, nil
	})}

	provider, err := NewElevenLabsTTS("test-key", "voice-1", "eleven_multilingual_v2",
		WithElevenLabsBaseURL("https://eleven.example/v1"),
		WithElevenLabsLanguage("id"),
		WithElevenLabsEncoding("pcm_8000"),
	)
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}

	stream, err := provider.Synthesize(context.Background(), "Halo, ada yang bisa saya bantu?")
	if err != nil {
		t.Fatalf("Synthesize() error = %v", err)
	}
	defer stream.Close()

	_, err = stream.Next()
	if err == nil {
		t.Fatal("Next returned nil error, want wrapped closed-pipe read error")
	}
	var connectionErr *llm.APIConnectionError
	if !errors.As(err, &connectionErr) {
		t.Fatalf("Next error = %T %v, want APIConnectionError", err, err)
	}
	for _, want := range []string{"elevenlabs TTS", "chunked pcm response", "before audio bytes"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("Next error = %q, want context %q", err, want)
		}
	}
}

func TestElevenLabsTTSPCMReadDeadlineReturnsAPITimeoutError(t *testing.T) {
	stream := &elevenLabsChunkedStream{
		resp:       &http.Response{Body: elevenLabsErrReader{err: context.DeadlineExceeded}},
		encoding:   "pcm_8000",
		sampleRate: 8000,
	}
	defer stream.Close()

	audio, err := stream.Next()
	if audio != nil {
		t.Fatalf("Next audio = %#v, want nil", audio)
	}
	var timeoutErr *llm.APITimeoutError
	if !errors.As(err, &timeoutErr) {
		t.Fatalf("Next error = %T %v, want APITimeoutError", err, err)
	}
}

func TestElevenLabsTTSPCMReadErrorReturnsAPIConnectionError(t *testing.T) {
	stream := &elevenLabsChunkedStream{
		resp:       &http.Response{Body: elevenLabsErrReader{err: errors.New("provider read failed")}},
		encoding:   "pcm_8000",
		sampleRate: 8000,
	}
	defer stream.Close()

	audio, err := stream.Next()
	if audio != nil {
		t.Fatalf("Next audio = %#v, want nil", audio)
	}
	var connectionErr *llm.APIConnectionError
	if !errors.As(err, &connectionErr) {
		t.Fatalf("Next error = %T %v, want APIConnectionError", err, err)
	}
	if !strings.Contains(err.Error(), "provider read failed") || !strings.Contains(err.Error(), "before audio bytes") {
		t.Fatalf("Next error = %v, want provider read and byte-state context", err)
	}
}

func TestElevenLabsTTSMP3ReadDeadlineReturnsAPITimeoutError(t *testing.T) {
	stream := &elevenLabsChunkedStream{
		resp:       &http.Response{Body: elevenLabsErrReader{err: context.DeadlineExceeded}},
		encoding:   "mp3_22050_32",
		sampleRate: 22050,
	}
	defer stream.Close()

	audio, err := stream.Next()
	if audio != nil {
		t.Fatalf("Next audio = %#v, want nil", audio)
	}
	var timeoutErr *llm.APITimeoutError
	if !errors.As(err, &timeoutErr) {
		t.Fatalf("Next error = %T %v, want APITimeoutError", err, err)
	}
}

func TestElevenLabsTTSMP3ReadErrorReturnsAPIConnectionError(t *testing.T) {
	stream := &elevenLabsChunkedStream{
		resp:       &http.Response{Body: elevenLabsErrReader{err: errors.New("provider mp3 read failed")}},
		encoding:   "mp3_22050_32",
		sampleRate: 22050,
	}
	defer stream.Close()

	audio, err := stream.Next()
	if audio != nil {
		t.Fatalf("Next audio = %#v, want nil", audio)
	}
	var connectionErr *llm.APIConnectionError
	if !errors.As(err, &connectionErr) {
		t.Fatalf("Next error = %T %v, want APIConnectionError", err, err)
	}
	if !strings.Contains(err.Error(), "provider mp3 read failed") || !strings.Contains(err.Error(), "before audio bytes") {
		t.Fatalf("Next error = %v, want provider read and byte-state context", err)
	}
}

func TestElevenLabsTTSChunkedMP3DecodeErrorReturnsAPIConnectionError(t *testing.T) {
	stream := &elevenLabsChunkedStream{
		resp:       &http.Response{Body: io.NopCloser(strings.NewReader("not an mp3 frame"))},
		encoding:   "mp3_22050_32",
		sampleRate: 22050,
	}
	defer stream.Close()

	audio, err := stream.Next()
	if audio != nil {
		t.Fatalf("Next audio = %#v, want nil", audio)
	}
	var connectionErr *llm.APIConnectionError
	if !errors.As(err, &connectionErr) {
		t.Fatalf("Next error = %T %v, want APIConnectionError", err, err)
	}
	if !strings.Contains(err.Error(), "chunked mp3 decode") || !strings.Contains(err.Error(), "before audio bytes") {
		t.Fatalf("Next error = %v, want decode and byte-state context", err)
	}
}

func TestElevenLabsTTSChunkedMP3NormalizeErrorClosesResources(t *testing.T) {
	body := &elevenLabsCloseCountBody{Reader: strings.NewReader("audio")}
	provider := &TTS{chunkedStreams: make(map[*elevenLabsChunkedStream]struct{})}
	stream := &elevenLabsChunkedStream{
		resp:       &http.Response{Body: body},
		encoding:   "mp3_22050_32",
		sampleRate: 22050,
		decoder:    &elevenLabsInvalidFrameDecoder{},
		started:    true,
		provider:   provider,
	}
	provider.chunkedStreams[stream] = struct{}{}

	audio, err := stream.Next()
	if audio != nil {
		t.Fatalf("Next() audio = %#v, want nil", audio)
	}
	var connectionErr *llm.APIConnectionError
	if !errors.As(err, &connectionErr) {
		t.Fatalf("Next() error = %T %v, want APIConnectionError", err, err)
	}
	if body.closeCount != 1 {
		t.Fatalf("response body close count = %d, want 1", body.closeCount)
	}
	if len(provider.chunkedStreams) != 0 {
		t.Fatalf("provider chunked streams = %d, want 0", len(provider.chunkedStreams))
	}
}

func TestElevenLabsTTSChunkedStreamCloseIsIdempotent(t *testing.T) {
	body := &elevenLabsCloseCountBody{Reader: strings.NewReader("audio")}
	stream := &elevenLabsChunkedStream{
		resp: &http.Response{
			Body: body,
		},
	}

	if err := stream.Close(); err != nil {
		t.Fatalf("first Close() error = %v", err)
	}
	if err := stream.Close(); err != nil {
		t.Fatalf("second Close() error = %v, want nil", err)
	}
	if body.closeCount != 1 {
		t.Fatalf("body Close() calls = %d, want 1", body.closeCount)
	}
}

func TestElevenLabsStreamURLUsesReferenceOptions(t *testing.T) {
	provider, err := NewElevenLabsTTS("test-key", "", "",
		WithElevenLabsLanguage("en"),
		WithElevenLabsEnableSSMLParsing(true),
		WithElevenLabsAutoMode(true),
		WithElevenLabsApplyLanguageTextNormalization(true),
	)
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}

	streamURL := buildElevenLabsStreamURL(provider)
	parsed, err := url.Parse(streamURL)
	if err != nil {
		t.Fatalf("parse stream url: %v", err)
	}

	if parsed.Path != "/v1/text-to-speech/hpp4J3VqNfWAUOO0d1Us/multi-stream-input" {
		t.Fatalf("path = %q, want default voice stream path", parsed.Path)
	}
	if parsed.Query().Get("model_id") != "eleven_turbo_v2_5" {
		t.Fatalf("model_id = %q, want eleven_turbo_v2_5", parsed.Query().Get("model_id"))
	}
	if parsed.Query().Get("output_format") != "mp3_22050_32" {
		t.Fatalf("output_format = %q, want mp3_22050_32", parsed.Query().Get("output_format"))
	}
	if parsed.Query().Get("language_code") != "en" {
		t.Fatalf("language_code = %q, want en", parsed.Query().Get("language_code"))
	}
	if parsed.Query().Get("enable_ssml_parsing") != "true" {
		t.Fatalf("enable_ssml_parsing = %q, want true", parsed.Query().Get("enable_ssml_parsing"))
	}
	if parsed.Query().Get("enable_logging") != "true" {
		t.Fatalf("enable_logging = %q, want true", parsed.Query().Get("enable_logging"))
	}
	if defaultElevenLabsInactivityTimeout != 180 {
		t.Fatalf("default inactivity timeout = %d, want reference 180", defaultElevenLabsInactivityTimeout)
	}
	if parsed.Query().Get("inactivity_timeout") != "180" {
		t.Fatalf("inactivity_timeout = %q, want 180", parsed.Query().Get("inactivity_timeout"))
	}
	if parsed.Query().Get("apply_text_normalization") != "auto" {
		t.Fatalf("apply_text_normalization = %q, want auto", parsed.Query().Get("apply_text_normalization"))
	}
	if parsed.Query().Get("sync_alignment") != "true" {
		t.Fatalf("sync_alignment = %q, want true", parsed.Query().Get("sync_alignment"))
	}
	if parsed.Query().Get("auto_mode") != "true" {
		t.Fatalf("auto_mode = %q, want true", parsed.Query().Get("auto_mode"))
	}
	if parsed.Query().Get("apply_language_text_normalization") != "true" {
		t.Fatalf("apply_language_text_normalization = %q, want true", parsed.Query().Get("apply_language_text_normalization"))
	}
}

func TestElevenLabsStreamURLUsesReferenceTextNormalizationOverride(t *testing.T) {
	provider, err := NewElevenLabsTTS("test-key", "", "", WithElevenLabsApplyTextNormalization("off"))
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}

	parsed, err := url.Parse(buildElevenLabsStreamURL(provider))
	if err != nil {
		t.Fatalf("parse stream url: %v", err)
	}
	if parsed.Query().Get("apply_text_normalization") != "off" {
		t.Fatalf("apply_text_normalization = %q, want off", parsed.Query().Get("apply_text_normalization"))
	}
}

func TestElevenLabsStreamURLForwardsReferenceLanguageForConfiguredModel(t *testing.T) {
	provider, err := NewElevenLabsTTS("test-key", "voice-1", "eleven_multilingual_v2",
		WithElevenLabsLanguage("fr"),
	)
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}

	parsed, err := url.Parse(buildElevenLabsStreamURL(provider))
	if err != nil {
		t.Fatalf("parse stream url: %v", err)
	}
	if parsed.Query().Get("language_code") != "fr" {
		t.Fatalf("language_code = %q, want fr", parsed.Query().Get("language_code"))
	}

	regional, err := NewElevenLabsTTS("test-key", "voice-1", "eleven_multilingual_v2",
		WithElevenLabsLanguage("zh-CN"),
	)
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() regional error = %v", err)
	}
	parsedRegional, err := url.Parse(buildElevenLabsStreamURL(regional))
	if err != nil {
		t.Fatalf("parse regional stream url: %v", err)
	}
	if parsedRegional.Query().Get("language_code") != "zh" {
		t.Fatalf("regional language_code = %q, want reference base zh", parsedRegional.Query().Get("language_code"))
	}

	named, err := NewElevenLabsTTS("test-key", "voice-1", "eleven_multilingual_v2",
		WithElevenLabsLanguage("english"),
	)
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() named error = %v", err)
	}
	parsedNamed, err := url.Parse(buildElevenLabsStreamURL(named))
	if err != nil {
		t.Fatalf("parse named stream url: %v", err)
	}
	if parsedNamed.Query().Get("language_code") != "en" {
		t.Fatalf("named language_code = %q, want reference base en", parsedNamed.Query().Get("language_code"))
	}
}

func TestElevenLabsStreamURLUsesReferenceSyncAlignmentOverride(t *testing.T) {
	provider, err := NewElevenLabsTTS("test-key", "", "", WithElevenLabsSyncAlignment(false))
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}

	if provider.Capabilities().AlignedTranscript {
		t.Fatal("aligned transcript capability = true, want false when sync alignment is disabled")
	}
	parsed, err := url.Parse(buildElevenLabsStreamURL(provider))
	if err != nil {
		t.Fatalf("parse stream url: %v", err)
	}
	if parsed.Query().Get("sync_alignment") != "" {
		t.Fatalf("sync_alignment = %q, want omitted when disabled", parsed.Query().Get("sync_alignment"))
	}
}

func TestElevenLabsStreamURLUsesReferenceInactivityTimeoutOverride(t *testing.T) {
	provider, err := NewElevenLabsTTS("test-key", "", "", WithElevenLabsInactivityTimeout(300))
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}

	parsed, err := url.Parse(buildElevenLabsStreamURL(provider))
	if err != nil {
		t.Fatalf("parse stream url: %v", err)
	}
	if parsed.Query().Get("inactivity_timeout") != "300" {
		t.Fatalf("inactivity_timeout = %q, want 300", parsed.Query().Get("inactivity_timeout"))
	}
}

func TestElevenLabsStreamURLUsesReferenceEnableLoggingOverride(t *testing.T) {
	provider, err := NewElevenLabsTTS("test-key", "", "", WithElevenLabsEnableLogging(false))
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}

	parsed, err := url.Parse(buildElevenLabsStreamURL(provider))
	if err != nil {
		t.Fatalf("parse stream url: %v", err)
	}
	if parsed.Query().Get("enable_logging") != "false" {
		t.Fatalf("enable_logging = %q, want false", parsed.Query().Get("enable_logging"))
	}
}

func TestElevenLabsTTSAutoModeDefaultMatchesReference(t *testing.T) {
	provider, err := NewElevenLabsTTS("test-key", "", "")
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}
	defaultURL := buildElevenLabsStreamURL(provider)
	defaultParsed, err := url.Parse(defaultURL)
	if err != nil {
		t.Fatalf("parse default stream url: %v", err)
	}
	if defaultParsed.Query().Get("auto_mode") != "true" {
		t.Fatalf("default auto_mode = %q, want true when chunk schedule is unset", defaultParsed.Query().Get("auto_mode"))
	}

	scheduled, err := NewElevenLabsTTS("test-key", "", "", WithElevenLabsChunkLengthSchedule([]int{120, 160, 250, 290}))
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() with schedule error = %v", err)
	}
	scheduledURL := buildElevenLabsStreamURL(scheduled)
	scheduledParsed, err := url.Parse(scheduledURL)
	if err != nil {
		t.Fatalf("parse scheduled stream url: %v", err)
	}
	if scheduledParsed.Query().Get("auto_mode") != "false" {
		t.Fatalf("scheduled auto_mode = %q, want false when chunk schedule is set", scheduledParsed.Query().Get("auto_mode"))
	}

	explicit, err := NewElevenLabsTTS("test-key", "", "",
		WithElevenLabsChunkLengthSchedule([]int{120, 160}),
		WithElevenLabsAutoMode(true),
	)
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() with explicit auto mode error = %v", err)
	}
	explicitURL := buildElevenLabsStreamURL(explicit)
	explicitParsed, err := url.Parse(explicitURL)
	if err != nil {
		t.Fatalf("parse explicit stream url: %v", err)
	}
	if explicitParsed.Query().Get("auto_mode") != "true" {
		t.Fatalf("explicit auto_mode = %q, want explicit true to win", explicitParsed.Query().Get("auto_mode"))
	}
}

func TestElevenLabsStreamURLUsesConfiguredBaseURL(t *testing.T) {
	provider, err := NewElevenLabsTTS("test-key", "voice-1", "",
		WithElevenLabsBaseURL("https://eleven.example/v1/"),
	)
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}

	streamURL := buildElevenLabsStreamURL(provider)
	parsed, err := url.Parse(streamURL)
	if err != nil {
		t.Fatalf("parse stream url: %v", err)
	}

	if parsed.Scheme != "wss" || parsed.Host != "eleven.example" {
		t.Fatalf("stream url = %q, want configured websocket host", streamURL)
	}
	if parsed.Path != "/v1/text-to-speech/voice-1/multi-stream-input" {
		t.Fatalf("path = %q, want configured base URL with stream path", parsed.Path)
	}
}

func TestElevenLabsTTSUpdateOptionsMatchesReference(t *testing.T) {
	provider, err := NewElevenLabsTTS("test-key", "", "")
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}

	provider.UpdateOptions(
		WithElevenLabsVoiceID("voice-updated"),
		WithElevenLabsModel("eleven_multilingual_v2"),
		WithElevenLabsLanguage("id"),
	)

	requestURL, body := buildElevenLabsSynthesizeRequest(provider, "halo")
	parsedRequest, err := url.Parse(requestURL)
	if err != nil {
		t.Fatalf("parse synthesize url: %v", err)
	}
	if parsedRequest.Path != "/v1/text-to-speech/voice-updated/stream" {
		t.Fatalf("synthesize path = %q, want updated voice", parsedRequest.Path)
	}
	if parsedRequest.Query().Has("model_id") {
		t.Fatalf("synthesize model_id = %q, want omitted from chunked request query", parsedRequest.Query().Get("model_id"))
	}
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("unmarshal body: %v", err)
	}
	if payload["model_id"] != "eleven_multilingual_v2" {
		t.Fatalf("payload = %#v, want updated model", payload)
	}
	if payload["language_code"] != "id" {
		t.Fatalf("payload = %#v, want updated language_code", payload)
	}

	streamURL := buildElevenLabsStreamURL(provider)
	parsedStream, err := url.Parse(streamURL)
	if err != nil {
		t.Fatalf("parse stream url: %v", err)
	}
	if parsedStream.Path != "/v1/text-to-speech/voice-updated/multi-stream-input" {
		t.Fatalf("stream path = %q, want updated voice", parsedStream.Path)
	}
	if parsedStream.Query().Get("model_id") != "eleven_multilingual_v2" {
		t.Fatalf("stream model_id = %q, want eleven_multilingual_v2", parsedStream.Query().Get("model_id"))
	}
	if parsedStream.Query().Get("language_code") != "id" {
		t.Fatalf("stream language_code = %q, want id", parsedStream.Query().Get("language_code"))
	}
	if got := provider.Model(); got != "eleven_multilingual_v2" {
		t.Fatalf("Model() = %q, want eleven_multilingual_v2", got)
	}
}

func TestElevenLabsTTSUpdateOptionsKeepsNormalizedSameLanguageCurrentLikeReference(t *testing.T) {
	provider, err := NewElevenLabsTTS("test-key", "", "", WithElevenLabsLanguage("fr_ca"))
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}
	before := provider.connectionKey()

	provider.UpdateOptions(WithElevenLabsLanguage("fr-CA"))
	after := provider.connectionKey()

	if before != after {
		t.Fatalf("connection key changed from %#v to %#v, want normalized same language stable", before, after)
	}
	if provider.language != "fr-CA" {
		t.Fatalf("language = %q, want normalized fr-CA", provider.language)
	}
	streamURL := buildElevenLabsStreamURL(provider)
	parsed, err := url.Parse(streamURL)
	if err != nil {
		t.Fatalf("parse stream url: %v", err)
	}
	if parsed.Query().Get("language_code") != "fr" {
		t.Fatalf("language_code = %q, want reference base fr", parsed.Query().Get("language_code"))
	}
}

func TestElevenLabsStreamPayloadsUseReferenceContextProtocol(t *testing.T) {
	const contextID = "ctx_test"

	init := elevenLabsInitPayload(contextID, nil, nil, nil)
	if init["text"] != " " || init["context_id"] != contextID {
		t.Fatalf("init payload = %#v, want warmup text with context_id", init)
	}
	if _, ok := init["voice_settings"]; !ok {
		t.Fatalf("init payload = %#v, want explicit voice_settings field", init)
	}
	voiceSettings, ok := init["voice_settings"].(map[string]any)
	if !ok {
		t.Fatalf("init voice_settings = %#v, want reference empty object", init["voice_settings"])
	}
	if len(voiceSettings) != 0 {
		t.Fatalf("init voice_settings = %#v, want reference empty object", init["voice_settings"])
	}
	if _, ok := init["generation_config"]; ok {
		t.Fatalf("init payload = %#v, want no generation_config without configured schedule", init)
	}

	scheduledInit := elevenLabsInitPayload(contextID, nil, []int{80, 120, 200}, nil)
	generationConfig, ok := scheduledInit["generation_config"].(map[string]any)
	if !ok {
		t.Fatalf("scheduled init generation_config = %#v, want object", scheduledInit["generation_config"])
	}
	chunkSchedule, ok := generationConfig["chunk_length_schedule"].([]int)
	if !ok {
		t.Fatalf("scheduled init chunk_length_schedule = %#v, want []int", generationConfig["chunk_length_schedule"])
	}
	if !equalIntSlices(chunkSchedule, []int{80, 120, 200}) {
		t.Fatalf("scheduled init chunk_length_schedule = %#v, want [80 120 200]", chunkSchedule)
	}

	dictionaryInit := elevenLabsInitPayload(contextID, nil, nil, []ElevenLabsPronunciationDictionaryLocator{
		{PronunciationDictionaryID: "dict-1", VersionID: "version-1"},
	})
	locators, ok := dictionaryInit["pronunciation_dictionary_locators"].([]map[string]interface{})
	if !ok {
		t.Fatalf("dictionary init locators = %#v, want locator list", dictionaryInit["pronunciation_dictionary_locators"])
	}
	if len(locators) != 1 || locators[0]["pronunciation_dictionary_id"] != "dict-1" || locators[0]["version_id"] != "version-1" {
		t.Fatalf("dictionary init locators = %#v, want reference locator payload", locators)
	}

	text := elevenLabsTextPayload(contextID, "hello", false)
	if text["text"] != "hello " || text["context_id"] != contextID {
		t.Fatalf("text payload = %#v, want text with trailing space and context_id", text)
	}
	if _, ok := text["try_trigger_generation"]; ok {
		t.Fatalf("text payload = %#v, want no legacy try_trigger_generation flag", text)
	}

	flush := elevenLabsFlushPayload(contextID)
	if flush["text"] != "" {
		t.Fatalf("flush text = %#v, want empty end-of-input signal", flush["text"])
	}
	if flush["context_id"] != contextID || flush["flush"] != true {
		t.Fatalf("flush payload = %#v, want context_id and flush=true", flush)
	}

	closeContext := elevenLabsCloseContextPayload(contextID)
	if closeContext["context_id"] != contextID || closeContext["close_context"] != true {
		t.Fatalf("close payload = %#v, want context_id and close_context=true", closeContext)
	}
}

func TestElevenLabsTextPayloadAppendsReferenceTrailingSpace(t *testing.T) {
	payload := elevenLabsTextPayload("ctx_test", "hello", false)
	if payload["text"] != "hello " {
		t.Fatalf("text payload = %#v, want reference trailing space", payload)
	}
}

func TestElevenLabsTTSStreamStartsContextOnFirstText(t *testing.T) {
	messages := make(chan map[string]any, 4)
	serverErr := make(chan error, 1)
	clientConn, serverConn := net.Pipe()
	go runElevenLabsTTSWebsocketServer(messages, serverConn, serverErr)

	oldDialer := websocket.DefaultDialer
	websocket.DefaultDialer = &websocket.Dialer{
		NetDialContext: func(context.Context, string, string) (net.Conn, error) {
			return clientConn, nil
		},
		Proxy: nil,
	}
	defer func() {
		websocket.DefaultDialer = oldDialer
	}()

	provider, err := NewElevenLabsTTS("test-key", "voice-1", "eleven_turbo_v2_5",
		WithElevenLabsBaseURL("ws://eleven.test/v1"),
		WithElevenLabsChunkLengthSchedule([]int{80, 120, 200}),
		WithElevenLabsPronunciationDictionaries([]ElevenLabsPronunciationDictionaryLocator{
			{PronunciationDictionaryID: "dict-1", VersionID: "version-1"},
		}),
	)
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}
	stream, err := provider.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream() error = %v", err)
	}
	defer stream.Close()

	select {
	case msg := <-messages:
		t.Fatalf("Stream() sent websocket packet before first text: %#v", msg)
	case err := <-serverErr:
		t.Fatalf("test websocket server error: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	if err := stream.PushText("hello world"); err != nil {
		t.Fatalf("PushText() error = %v", err)
	}

	init := readElevenLabsTTSStreamMessage(t, messages)
	if init["text"] != " " {
		t.Fatalf("init text = %#v, want warmup space in %#v", init["text"], init)
	}
	contextID, _ := init["context_id"].(string)
	if contextID == "" {
		t.Fatalf("init context_id = %#v, want non-empty string", init["context_id"])
	}
	if _, ok := init["voice_settings"]; !ok {
		t.Fatalf("init payload = %#v, want explicit voice_settings field", init)
	}
	voiceSettings, ok := init["voice_settings"].(map[string]any)
	if !ok {
		t.Fatalf("init voice_settings = %#v, want reference empty object", init["voice_settings"])
	}
	if len(voiceSettings) != 0 {
		t.Fatalf("init voice_settings = %#v, want reference empty object", init["voice_settings"])
	}
	generationConfig, ok := init["generation_config"].(map[string]any)
	if !ok {
		t.Fatalf("init generation_config = %#v, want object", init["generation_config"])
	}
	chunkSchedule, ok := generationConfig["chunk_length_schedule"].([]any)
	if !ok || len(chunkSchedule) != 3 || chunkSchedule[0] != float64(80) || chunkSchedule[1] != float64(120) || chunkSchedule[2] != float64(200) {
		t.Fatalf("init chunk_length_schedule = %#v, want [80 120 200]", generationConfig["chunk_length_schedule"])
	}
	locators, ok := init["pronunciation_dictionary_locators"].([]any)
	if !ok || len(locators) != 1 {
		t.Fatalf("init pronunciation_dictionary_locators = %#v, want one locator", init["pronunciation_dictionary_locators"])
	}
	locator, ok := locators[0].(map[string]any)
	if !ok || locator["pronunciation_dictionary_id"] != "dict-1" || locator["version_id"] != "version-1" {
		t.Fatalf("init pronunciation_dictionary_locators[0] = %#v, want reference locator", locators[0])
	}

	text := readElevenLabsTTSStreamMessage(t, messages)
	if text["text"] != "hello " || text["context_id"] != contextID {
		t.Fatalf("text packet = %#v, want hello with trailing space and context_id %q", text, contextID)
	}
	if _, ok := text["flush"]; ok {
		t.Fatalf("text packet = %#v, want no flush before Flush()", text)
	}
}

func TestElevenLabsTTSStreamsShareReferenceWebsocketConnection(t *testing.T) {
	serverErr := make(chan error, 1)
	dialCount := make(chan struct{}, 2)
	clientConn, serverConn := net.Pipe()
	go runElevenLabsTTSSharedContextWebsocketServer(serverConn, serverErr)

	oldDialer := websocket.DefaultDialer
	websocket.DefaultDialer = &websocket.Dialer{
		NetDialContext: func(context.Context, string, string) (net.Conn, error) {
			select {
			case dialCount <- struct{}{}:
			default:
			}
			if len(dialCount) > 1 {
				return nil, errors.New("unexpected second websocket dial")
			}
			return clientConn, nil
		},
		Proxy: nil,
	}
	t.Cleanup(func() { websocket.DefaultDialer = oldDialer })

	provider, err := NewElevenLabsTTS("test-key", "voice-1", "eleven_turbo_v2_5",
		WithElevenLabsBaseURL("ws://eleven.test/v1"),
		WithElevenLabsEncoding("pcm_16000"),
	)
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}
	streamA, err := provider.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream A error = %v", err)
	}
	defer streamA.Close()
	streamB, err := provider.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream B error = %v", err)
	}
	defer streamB.Close()
	websocket.DefaultDialer = oldDialer

	if err := streamA.PushText("alpha beta"); err != nil {
		t.Fatalf("PushText A error = %v", err)
	}
	if err := streamA.Flush(); err != nil {
		t.Fatalf("Flush A error = %v", err)
	}
	if err := streamB.PushText("bravo charlie"); err != nil {
		t.Fatalf("PushText B error = %v", err)
	}
	if err := streamB.Flush(); err != nil {
		t.Fatalf("Flush B error = %v", err)
	}

	audioA, err := streamA.Next()
	if err != nil {
		t.Fatalf("Next A error = %v", err)
	}
	if got := audioA.Frame.Data; !bytes.Equal(got, []byte{1, 0, 2, 0}) {
		t.Fatalf("A audio = %v, want first context audio", got)
	}
	finalA, err := streamA.Next()
	if err != nil {
		t.Fatalf("Next A final error = %v", err)
	}
	if finalA == nil || !finalA.IsFinal {
		t.Fatalf("A final = %#v, want final marker", finalA)
	}
	if next, err := streamA.Next(); next != nil || err != io.EOF {
		t.Fatalf("A third Next = (%#v, %v), want EOF", next, err)
	}
	audioB, err := streamB.Next()
	if err != nil {
		t.Fatalf("Next B error = %v", err)
	}
	if got := audioB.Frame.Data; !bytes.Equal(got, []byte{3, 0, 4, 0}) {
		t.Fatalf("B audio = %v, want second context audio", got)
	}
	finalB, err := streamB.Next()
	if err != nil {
		t.Fatalf("Next B final error = %v", err)
	}
	if finalB == nil || !finalB.IsFinal {
		t.Fatalf("B final = %#v, want final marker", finalB)
	}
	if next, err := streamB.Next(); next != nil || err != io.EOF {
		t.Fatalf("B third Next = (%#v, %v), want EOF", next, err)
	}
	if err := streamA.Close(); err != nil {
		t.Fatalf("Close A error = %v", err)
	}
	if err := streamB.Close(); err != nil {
		t.Fatalf("Close B error = %v", err)
	}

	if got := len(dialCount); got != 1 {
		t.Fatalf("websocket dials = %d, want 1", got)
	}
	if err := <-serverErr; err != nil {
		t.Fatalf("server error = %v", err)
	}
}

func TestElevenLabsTTSClosingOneSharedStreamKeepsOtherContextLikeReference(t *testing.T) {
	serverErr := make(chan error, 1)
	dialCount := make(chan struct{}, 2)
	clientConn, serverConn := net.Pipe()
	go runElevenLabsTTSCloseOneContextWebsocketServer(serverConn, serverErr)

	oldDialer := websocket.DefaultDialer
	websocket.DefaultDialer = &websocket.Dialer{
		NetDialContext: func(context.Context, string, string) (net.Conn, error) {
			select {
			case dialCount <- struct{}{}:
			default:
			}
			if len(dialCount) > 1 {
				return nil, errors.New("unexpected second websocket dial")
			}
			return clientConn, nil
		},
		Proxy: nil,
	}
	t.Cleanup(func() { websocket.DefaultDialer = oldDialer })

	provider, err := NewElevenLabsTTS("test-key", "voice-1", "eleven_turbo_v2_5",
		WithElevenLabsBaseURL("ws://eleven.test/v1"),
		WithElevenLabsEncoding("pcm_16000"),
	)
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}
	streamA, err := provider.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream A error = %v", err)
	}
	defer streamA.Close()
	streamB, err := provider.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream B error = %v", err)
	}
	defer streamB.Close()

	if err := streamA.PushText("alpha beta"); err != nil {
		t.Fatalf("PushText A error = %v", err)
	}
	if err := streamA.Flush(); err != nil {
		t.Fatalf("Flush A error = %v", err)
	}
	if err := streamB.PushText("bravo charlie"); err != nil {
		t.Fatalf("PushText B error = %v", err)
	}
	if err := streamB.Flush(); err != nil {
		t.Fatalf("Flush B error = %v", err)
	}
	if err := streamA.Close(); err != nil {
		t.Fatalf("Close A error = %v", err)
	}

	audioB, err := streamB.Next()
	if err != nil {
		t.Fatalf("Next B error = %v, want other shared context to survive canceled stream", err)
	}
	if got := audioB.Frame.Data; !bytes.Equal(got, []byte{3, 0, 4, 0}) {
		t.Fatalf("B audio = %v, want second context audio", got)
	}
	finalB, err := streamB.Next()
	if err != nil {
		t.Fatalf("Next B final error = %v", err)
	}
	if finalB == nil || !finalB.IsFinal {
		t.Fatalf("B final = %#v, want final marker", finalB)
	}
	if got := len(dialCount); got != 1 {
		t.Fatalf("websocket dials = %d, want 1", got)
	}
	if err := streamB.Close(); err != nil {
		t.Fatalf("Close B error = %v", err)
	}
	if err := <-serverErr; err != nil {
		t.Fatalf("server error = %v", err)
	}
	if err := provider.Close(); err != nil {
		t.Fatalf("provider Close() error = %v", err)
	}
}

func TestElevenLabsTTSPendingSharedDialSurvivesFirstStreamCloseLikeReference(t *testing.T) {
	serverErr := make(chan error, 1)
	dialStarted := make(chan struct{})
	releaseDial := make(chan struct{})
	var releaseDialOnce sync.Once
	release := func() { releaseDialOnce.Do(func() { close(releaseDial) }) }
	dialCount := make(chan struct{}, 2)
	clientConn, serverConn := net.Pipe()
	go runElevenLabsTTSOneContextWebsocketServerNoDrain(serverConn, []byte{3, 0, 4, 0}, serverErr)

	oldDialer := websocket.DefaultDialer
	websocket.DefaultDialer = &websocket.Dialer{
		NetDialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			select {
			case dialCount <- struct{}{}:
			default:
			}
			if len(dialCount) > 1 {
				return nil, errors.New("unexpected second websocket dial")
			}
			close(dialStarted)
			select {
			case <-releaseDial:
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				default:
					return clientConn, nil
				}
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
		Proxy: nil,
	}
	t.Cleanup(func() {
		websocket.DefaultDialer = oldDialer
		release()
	})

	provider, err := NewElevenLabsTTS("test-key", "voice-1", "eleven_turbo_v2_5",
		WithElevenLabsBaseURL("ws://eleven.test/v1"),
		WithElevenLabsEncoding("pcm_16000"),
	)
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}
	streamA, err := provider.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream A error = %v", err)
	}
	select {
	case <-dialStarted:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for pending websocket dial")
	}
	streamB, err := provider.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream B error = %v", err)
	}
	defer streamB.Close()

	if err := streamA.Close(); err != nil {
		t.Fatalf("Close A error = %v", err)
	}
	release()
	if err := streamB.PushText("bravo charlie"); err != nil {
		t.Fatalf("PushText B error = %v, want sibling stream to survive first stream close during pending dial", err)
	}
	if err := streamB.Flush(); err != nil {
		t.Fatalf("Flush B error = %v", err)
	}

	audioB, err := streamB.Next()
	if err != nil {
		t.Fatalf("Next B error = %v", err)
	}
	if got := audioB.Frame.Data; !bytes.Equal(got, []byte{3, 0, 4, 0}) {
		t.Fatalf("B audio = %v, want second stream audio", got)
	}
	finalB, err := streamB.Next()
	if err != nil {
		t.Fatalf("Next B final error = %v", err)
	}
	if finalB == nil || !finalB.IsFinal {
		t.Fatalf("B final = %#v, want final marker", finalB)
	}
	if err := provider.Close(); err != nil {
		t.Fatalf("provider Close() error = %v", err)
	}

	if got := len(dialCount); got != 1 {
		t.Fatalf("websocket dials = %d, want 1", got)
	}
	if err := <-serverErr; err != nil {
		t.Fatalf("server error = %v", err)
	}
}

func TestElevenLabsTTSUpdateOptionsInvalidatesReferenceWebsocketConnection(t *testing.T) {
	firstServerErr := make(chan error, 1)
	secondServerErr := make(chan error, 1)
	firstClientConn, firstServerConn := net.Pipe()
	secondClientConn, secondServerConn := net.Pipe()
	go runElevenLabsTTSOneContextWebsocketServer(firstServerConn, []byte{1, 0, 2, 0}, firstServerErr)
	go runElevenLabsTTSOneContextWebsocketServer(secondServerConn, []byte{3, 0, 4, 0}, secondServerErr)

	dials := make(chan string, 2)
	oldDialer := websocket.DefaultDialer
	websocket.DefaultDialer = &websocket.Dialer{
		NetDialContext: func(_ context.Context, _, _ string) (net.Conn, error) {
			switch len(dials) {
			case 0:
				dials <- "first"
				return firstClientConn, nil
			case 1:
				dials <- "second"
				return secondClientConn, nil
			default:
				return nil, errors.New("unexpected extra websocket dial")
			}
		},
		Proxy: nil,
	}
	t.Cleanup(func() { websocket.DefaultDialer = oldDialer })

	provider, err := NewElevenLabsTTS("test-key", "voice-1", "eleven_turbo_v2_5",
		WithElevenLabsBaseURL("ws://eleven.test/v1"),
		WithElevenLabsEncoding("pcm_16000"),
	)
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}
	first, err := provider.Stream(context.Background())
	if err != nil {
		t.Fatalf("first Stream error = %v", err)
	}
	defer first.Close()
	if err := first.PushText("alpha beta"); err != nil {
		t.Fatalf("first PushText error = %v", err)
	}
	if err := first.Flush(); err != nil {
		t.Fatalf("first Flush error = %v", err)
	}
	firstAudio, err := first.Next()
	if err != nil {
		t.Fatalf("first Next error = %v", err)
	}
	if got := firstAudio.Frame.Data; !bytes.Equal(got, []byte{1, 0, 2, 0}) {
		t.Fatalf("first audio = %v, want first connection audio", got)
	}

	provider.UpdateOptions(WithElevenLabsVoiceSettings(ElevenLabsVoiceSettings{
		Stability:       0.7,
		SimilarityBoost: 0.8,
	}))

	second, err := provider.Stream(context.Background())
	if err != nil {
		t.Fatalf("second Stream error = %v", err)
	}
	defer second.Close()
	if err := second.PushText("bravo charlie"); err != nil {
		t.Fatalf("second PushText error = %v", err)
	}
	if err := second.Flush(); err != nil {
		t.Fatalf("second Flush error = %v", err)
	}
	secondAudio, err := second.Next()
	if err != nil {
		t.Fatalf("second Next error = %v", err)
	}
	if got := secondAudio.Frame.Data; !bytes.Equal(got, []byte{3, 0, 4, 0}) {
		t.Fatalf("second audio = %v, want new connection audio", got)
	}

	if got := len(dials); got != 2 {
		t.Fatalf("websocket dials = %d, want 2 after UpdateOptions", got)
	}
	if err := <-firstServerErr; err != nil {
		t.Fatalf("first server error = %v", err)
	}
	if err := <-secondServerErr; err != nil {
		t.Fatalf("second server error = %v", err)
	}
}

func TestElevenLabsTTSUpdateOptionsExplicitSameConfigInvalidatesWebsocketLikeReference(t *testing.T) {
	voiceSettings := ElevenLabsVoiceSettings{Stability: 0.7, SimilarityBoost: 0.8}
	dictionaries := []ElevenLabsPronunciationDictionaryLocator{
		{PronunciationDictionaryID: "dict-1", VersionID: "version-1"},
	}
	provider, err := NewElevenLabsTTS("test-key", "voice-1", "eleven_turbo_v2_5",
		WithElevenLabsVoiceSettings(voiceSettings),
		WithElevenLabsPronunciationDictionaries(dictionaries),
	)
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}

	connCtx, connCancel := context.WithCancel(context.Background())
	defer connCancel()
	currentConn := &elevenLabsTTSConnection{
		provider: provider,
		ctx:      connCtx,
		cancel:   connCancel,
		ready:    make(chan struct{}),
		streams:  make(map[string]*elevenLabsStream),
		current:  true,
	}
	provider.currentStreamConn = currentConn

	provider.UpdateOptions(
		WithElevenLabsVoiceSettings(voiceSettings),
		WithElevenLabsPronunciationDictionaries(dictionaries),
	)

	if provider.currentStreamConn != nil {
		t.Fatal("currentStreamConn still set after explicit same-value config update, want invalidated")
	}
	if currentConn.current {
		t.Fatal("old connection current = true after explicit same-value config update, want non-current")
	}
}

func TestElevenLabsTTSUpdateOptionsClosesDrainedNonCurrentConnectionLikeReference(t *testing.T) {
	firstServerErr := make(chan error, 1)
	secondServerErr := make(chan error, 1)
	firstClientConn, firstServerConn := net.Pipe()
	secondClientConn, secondServerConn := net.Pipe()
	go runElevenLabsTTSOneContextWebsocketServer(firstServerConn, []byte{1, 0, 2, 0}, firstServerErr)
	go runElevenLabsTTSOneContextWebsocketServer(secondServerConn, []byte{3, 0, 4, 0}, secondServerErr)

	dials := make(chan string, 2)
	oldDialer := websocket.DefaultDialer
	websocket.DefaultDialer = &websocket.Dialer{
		NetDialContext: func(context.Context, string, string) (net.Conn, error) {
			switch len(dials) {
			case 0:
				dials <- "first"
				return firstClientConn, nil
			case 1:
				dials <- "second"
				return secondClientConn, nil
			default:
				return nil, errors.New("unexpected extra websocket dial")
			}
		},
		Proxy: nil,
	}
	t.Cleanup(func() { websocket.DefaultDialer = oldDialer })

	provider, err := NewElevenLabsTTS("test-key", "voice-1", "eleven_turbo_v2_5",
		WithElevenLabsBaseURL("ws://eleven.test/v1"),
		WithElevenLabsEncoding("pcm_16000"),
	)
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}
	defer provider.Close()
	first, err := provider.Stream(context.Background())
	if err != nil {
		t.Fatalf("first Stream error = %v", err)
	}
	defer first.Close()
	if err := first.PushText("alpha beta"); err != nil {
		t.Fatalf("first PushText error = %v", err)
	}
	if err := first.Flush(); err != nil {
		t.Fatalf("first Flush error = %v", err)
	}

	provider.UpdateOptions(WithElevenLabsVoiceSettings(ElevenLabsVoiceSettings{
		Stability:       0.7,
		SimilarityBoost: 0.8,
	}))

	second, err := provider.Stream(context.Background())
	if err != nil {
		t.Fatalf("second Stream error = %v", err)
	}
	defer second.Close()
	if err := second.PushText("bravo charlie"); err != nil {
		t.Fatalf("second PushText error = %v", err)
	}
	if err := second.Flush(); err != nil {
		t.Fatalf("second Flush error = %v", err)
	}

	firstAudio, err := first.Next()
	if err != nil {
		t.Fatalf("first Next error = %v", err)
	}
	if got := firstAudio.Frame.Data; !bytes.Equal(got, []byte{1, 0, 2, 0}) {
		t.Fatalf("first audio = %v, want old connection audio", got)
	}
	if final, err := first.Next(); err != nil || final == nil || !final.IsFinal {
		t.Fatalf("first final = (%#v, %v), want final marker", final, err)
	}
	secondAudio, err := second.Next()
	if err != nil {
		t.Fatalf("second Next error = %v", err)
	}
	if got := secondAudio.Frame.Data; !bytes.Equal(got, []byte{3, 0, 4, 0}) {
		t.Fatalf("second audio = %v, want new connection audio", got)
	}

	select {
	case err := <-firstServerErr:
		if err != nil {
			t.Fatalf("first server error = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for non-current websocket to close after drain")
	}
	if err := <-secondServerErr; err != nil {
		t.Fatalf("second server error = %v", err)
	}
}

func TestElevenLabsTTSSequentialStreamsReuseReferenceWebsocketConnection(t *testing.T) {
	serverErr := make(chan error, 1)
	dialCount := make(chan struct{}, 2)
	clientConn, serverConn := net.Pipe()
	go runElevenLabsTTSSequentialContextWebsocketServer(serverConn, serverErr)

	oldDialer := websocket.DefaultDialer
	websocket.DefaultDialer = &websocket.Dialer{
		NetDialContext: func(context.Context, string, string) (net.Conn, error) {
			select {
			case dialCount <- struct{}{}:
			default:
			}
			if len(dialCount) > 1 {
				return nil, errors.New("unexpected second websocket dial")
			}
			return clientConn, nil
		},
		Proxy: nil,
	}
	t.Cleanup(func() { websocket.DefaultDialer = oldDialer })

	provider, err := NewElevenLabsTTS("test-key", "voice-1", "eleven_turbo_v2_5",
		WithElevenLabsBaseURL("ws://eleven.test/v1"),
		WithElevenLabsEncoding("pcm_16000"),
	)
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}

	first, err := provider.Stream(context.Background())
	if err != nil {
		t.Fatalf("first Stream error = %v", err)
	}
	if err := first.PushText("alpha beta"); err != nil {
		t.Fatalf("first PushText error = %v", err)
	}
	if err := first.Flush(); err != nil {
		t.Fatalf("first Flush error = %v", err)
	}
	firstAudio, err := first.Next()
	if err != nil {
		t.Fatalf("first Next error = %v", err)
	}
	if got := firstAudio.Frame.Data; !bytes.Equal(got, []byte{1, 0, 2, 0}) {
		t.Fatalf("first audio = %v, want first context audio", got)
	}
	if _, err := first.Next(); err != nil {
		t.Fatalf("first final Next error = %v", err)
	}
	if next, err := first.Next(); next != nil || err != io.EOF {
		t.Fatalf("first third Next = (%#v, %v), want EOF", next, err)
	}
	if err := first.Close(); err != nil {
		t.Fatalf("first Close error = %v", err)
	}
	time.Sleep(250 * time.Millisecond)

	second, err := provider.Stream(context.Background())
	if err != nil {
		t.Fatalf("second Stream error = %v", err)
	}
	defer second.Close()
	if err := second.PushText("bravo charlie"); err != nil {
		t.Fatalf("second PushText error = %v", err)
	}
	if err := second.Flush(); err != nil {
		t.Fatalf("second Flush error = %v", err)
	}
	secondAudio, err := second.Next()
	if err != nil {
		t.Fatalf("second Next error = %v", err)
	}
	if got := secondAudio.Frame.Data; !bytes.Equal(got, []byte{3, 0, 4, 0}) {
		t.Fatalf("second audio = %v, want second context audio", got)
	}
	if got := len(dialCount); got != 1 {
		t.Fatalf("websocket dials = %d, want one reusable connection", got)
	}
	if err := <-serverErr; err != nil {
		t.Fatalf("server error = %v", err)
	}
}

func TestElevenLabsTTSStreamAutoModeSendsSentencesAndFlushesTailLikeReference(t *testing.T) {
	messages := make(chan map[string]any, 4)
	serverErr := make(chan error, 1)
	clientConn, serverConn := net.Pipe()
	go runElevenLabsTTSWebsocketServer(messages, serverConn, serverErr)

	oldDialer := websocket.DefaultDialer
	websocket.DefaultDialer = &websocket.Dialer{
		NetDialContext: func(context.Context, string, string) (net.Conn, error) {
			return clientConn, nil
		},
		Proxy: nil,
	}
	defer func() {
		websocket.DefaultDialer = oldDialer
	}()

	provider, err := NewElevenLabsTTS("test-key", "voice-1", "eleven_turbo_v2_5", WithElevenLabsBaseURL("ws://eleven.test/v1"))
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}
	stream, err := provider.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream() error = %v", err)
	}
	defer stream.Close()

	if err := stream.PushText(" This first sentence is definitely long enough. Tail"); err != nil {
		t.Fatalf("PushText() error = %v", err)
	}

	init := readElevenLabsTTSStreamMessage(t, messages)
	contextID, _ := init["context_id"].(string)
	if init["text"] != " " || contextID == "" {
		t.Fatalf("init packet = %#v, want warmup packet with context_id", init)
	}
	first := readElevenLabsTTSStreamMessage(t, messages)
	if first["text"] != "This first sentence is definitely long enough. " || first["context_id"] != contextID {
		t.Fatalf("first text packet = %#v, want completed sentence for context %q", first, contextID)
	}
	if first["flush"] != true {
		t.Fatalf("first text packet flush = %#v, want true for auto_mode sentence chunk", first["flush"])
	}

	if err := stream.Flush(); err != nil {
		t.Fatalf("Flush() error = %v", err)
	}
	tail := readElevenLabsTTSStreamMessage(t, messages)
	if tail["text"] != "Tail " || tail["context_id"] != contextID || tail["flush"] != true {
		t.Fatalf("tail text packet = %#v, want flushed tail with flush=true", tail)
	}
	select {
	case extra := <-messages:
		t.Fatalf("unexpected provider end packet after Flush: %#v", extra)
	default:
	}
}

func TestElevenLabsTTSStreamAutoModeBuffersLongSentenceUntilFlush(t *testing.T) {
	messages := make(chan map[string]any, 4)
	serverErr := make(chan error, 1)
	clientConn, serverConn := net.Pipe()
	go runElevenLabsTTSWebsocketServer(messages, serverConn, serverErr)

	oldDialer := websocket.DefaultDialer
	websocket.DefaultDialer = &websocket.Dialer{
		NetDialContext: func(context.Context, string, string) (net.Conn, error) { return clientConn, nil },
		Proxy:          nil,
	}
	defer func() { websocket.DefaultDialer = oldDialer }()

	provider, err := NewElevenLabsTTS("test-key", "voice-1", "eleven_turbo_v2_5", WithElevenLabsBaseURL("ws://eleven.test/v1"))
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}
	stream, err := provider.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream() error = %v", err)
	}
	defer stream.Close()

	if err := stream.PushText(strings.Repeat("longword ", 40) + "tail"); err != nil {
		t.Fatalf("PushText() error = %v", err)
	}
	select {
	case message := <-messages:
		t.Fatalf("incomplete sentence sent before Flush: %#v", message)
	default:
	}
	if err := stream.Flush(); err != nil {
		t.Fatalf("Flush() error = %v", err)
	}
	init := readElevenLabsTTSStreamMessage(t, messages)
	chunk := readElevenLabsTTSStreamMessage(t, messages)
	if chunk["context_id"] != init["context_id"] {
		t.Fatalf("long sentence packet = %#v, want flushed text for active context", chunk)
	}
	if chunk["flush"] != true {
		t.Fatalf("long sentence packet flush = %#v, want true after Flush", chunk["flush"])
	}
	if text, _ := chunk["text"].(string); strings.TrimSpace(text) == "" {
		t.Fatalf("long sentence packet text = %q, want non-empty chunk", text)
	}
}

func TestElevenLabsTTSStreamWordTokenizerHoldsTailUntilFlushLikeReference(t *testing.T) {
	messages := make(chan map[string]any, 4)
	serverErr := make(chan error, 1)
	clientConn, serverConn := net.Pipe()
	go runElevenLabsTTSWebsocketServer(messages, serverConn, serverErr)

	oldDialer := websocket.DefaultDialer
	websocket.DefaultDialer = &websocket.Dialer{
		NetDialContext: func(context.Context, string, string) (net.Conn, error) {
			return clientConn, nil
		},
		Proxy: nil,
	}
	defer func() {
		websocket.DefaultDialer = oldDialer
	}()

	provider, err := NewElevenLabsTTS("test-key", "voice-1", "eleven_turbo_v2_5",
		WithElevenLabsBaseURL("ws://eleven.test/v1"),
		WithElevenLabsChunkLengthSchedule([]int{80, 120, 200}),
	)
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}
	stream, err := provider.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream() error = %v", err)
	}
	defer stream.Close()

	if err := stream.PushText("hello wor"); err != nil {
		t.Fatalf("PushText() error = %v", err)
	}
	init := readElevenLabsTTSStreamMessage(t, messages)
	contextID, _ := init["context_id"].(string)
	if init["text"] != " " || contextID == "" {
		t.Fatalf("init packet = %#v, want warmup packet with context_id", init)
	}
	first := readElevenLabsTTSStreamMessage(t, messages)
	if first["text"] != "hello " || first["context_id"] != contextID {
		t.Fatalf("first text packet = %#v, want complete word only for context %q", first, contextID)
	}
	if _, ok := first["flush"]; ok {
		t.Fatalf("first text packet = %#v, want no flush for word tokenizer", first)
	}
	select {
	case msg := <-messages:
		t.Fatalf("partial tail sent before Flush: %#v", msg)
	default:
	}

	if err := stream.Flush(); err != nil {
		t.Fatalf("Flush() error = %v", err)
	}
	tail := readElevenLabsTTSStreamMessage(t, messages)
	if tail["text"] != "wor " || tail["context_id"] != contextID {
		t.Fatalf("tail text packet = %#v, want flushed incomplete word for context %q", tail, contextID)
	}
	if _, ok := tail["flush"]; ok {
		t.Fatalf("tail text packet = %#v, want no provider flush for word tokenizer", tail)
	}
}

func TestElevenLabsTTSStreamWordTokenizerSendsCompleteWordsIndividuallyLikeReference(t *testing.T) {
	messages := make(chan map[string]any, 5)
	serverErr := make(chan error, 1)
	clientConn, serverConn := net.Pipe()
	go runElevenLabsTTSWebsocketServer(messages, serverConn, serverErr)

	oldDialer := websocket.DefaultDialer
	websocket.DefaultDialer = &websocket.Dialer{
		NetDialContext: func(context.Context, string, string) (net.Conn, error) {
			return clientConn, nil
		},
		Proxy: nil,
	}
	defer func() {
		websocket.DefaultDialer = oldDialer
	}()

	provider, err := NewElevenLabsTTS("test-key", "voice-1", "eleven_turbo_v2_5",
		WithElevenLabsBaseURL("ws://eleven.test/v1"),
		WithElevenLabsChunkLengthSchedule([]int{80, 120, 200}),
	)
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}
	stream, err := provider.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream() error = %v", err)
	}
	defer stream.Close()

	if err := stream.PushText("one two three"); err != nil {
		t.Fatalf("PushText() error = %v", err)
	}
	init := readElevenLabsTTSStreamMessage(t, messages)
	contextID, _ := init["context_id"].(string)
	if init["text"] != " " || contextID == "" {
		t.Fatalf("init packet = %#v, want warmup packet with context_id", init)
	}
	first := readElevenLabsTTSStreamMessage(t, messages)
	if first["text"] != "one " || first["context_id"] != contextID {
		t.Fatalf("first text packet = %#v, want first complete word for context %q", first, contextID)
	}
	second := readElevenLabsTTSStreamMessage(t, messages)
	if second["text"] != "two " || second["context_id"] != contextID {
		t.Fatalf("second text packet = %#v, want second complete word for context %q", second, contextID)
	}
	select {
	case msg := <-messages:
		t.Fatalf("final incomplete word sent before Flush: %#v", msg)
	default:
	}

	if err := stream.Flush(); err != nil {
		t.Fatalf("Flush() error = %v", err)
	}
	tail := readElevenLabsTTSStreamMessage(t, messages)
	if tail["text"] != "three " || tail["context_id"] != contextID {
		t.Fatalf("tail text packet = %#v, want flushed final word for context %q", tail, contextID)
	}
}

func TestElevenLabsTTSStreamSSMLParsingSendsCompleteReferenceTag(t *testing.T) {
	messages := make(chan map[string]any, 20)
	serverErr := make(chan error, 1)
	clientConn, serverConn := net.Pipe()
	go runElevenLabsTTSWebsocketServer(messages, serverConn, serverErr)

	oldDialer := websocket.DefaultDialer
	websocket.DefaultDialer = &websocket.Dialer{
		NetDialContext: func(context.Context, string, string) (net.Conn, error) {
			return clientConn, nil
		},
		Proxy: nil,
	}
	defer func() {
		websocket.DefaultDialer = oldDialer
	}()

	provider, err := NewElevenLabsTTS("test-key", "voice-1", "eleven_turbo_v2_5",
		WithElevenLabsBaseURL("ws://eleven.test/v1"),
		WithElevenLabsAutoMode(false),
		WithElevenLabsEnableSSMLParsing(true),
	)
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}
	stream, err := provider.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream() error = %v", err)
	}
	defer stream.Close()

	if err := stream.PushText(`<phoneme alphabet="ipa" ph="h eh l ow">hello</phoneme> world`); err != nil {
		t.Fatalf("PushText() error = %v", err)
	}
	if err := stream.Flush(); err != nil {
		t.Fatalf("Flush() error = %v", err)
	}
	init := readElevenLabsTTSStreamMessage(t, messages)
	contextID, _ := init["context_id"].(string)
	tag := readElevenLabsTTSStreamMessage(t, messages)
	want := `<phoneme alphabet="ipa" ph="h eh l ow">hello</phoneme> `
	if tag["text"] != want || tag["context_id"] != contextID {
		t.Fatalf("SSML packet = %#v, want complete reference tag %q for context %q", tag, want, contextID)
	}
}

func TestElevenLabsTTSStreamSSMLParsingHoldsIncompleteReferenceTag(t *testing.T) {
	messages := make(chan map[string]any, 20)
	serverErr := make(chan error, 1)
	clientConn, serverConn := net.Pipe()
	go runElevenLabsTTSWebsocketServer(messages, serverConn, serverErr)

	oldDialer := websocket.DefaultDialer
	websocket.DefaultDialer = &websocket.Dialer{
		NetDialContext: func(context.Context, string, string) (net.Conn, error) {
			return clientConn, nil
		},
		Proxy: nil,
	}
	defer func() {
		websocket.DefaultDialer = oldDialer
	}()

	provider, err := NewElevenLabsTTS("test-key", "voice-1", "eleven_turbo_v2_5",
		WithElevenLabsBaseURL("ws://eleven.test/v1"),
		WithElevenLabsAutoMode(false),
		WithElevenLabsEnableSSMLParsing(true),
	)
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}
	stream, err := provider.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream() error = %v", err)
	}
	defer stream.Close()

	if err := stream.PushText(`<phoneme alphabet="ipa" ph="h eh l ow">hello`); err != nil {
		t.Fatalf("PushText() error = %v", err)
	}
	if err := stream.Flush(); err != nil {
		t.Fatalf("Flush() error = %v", err)
	}
	deadline := time.After(50 * time.Millisecond)
	for {
		select {
		case msg := <-messages:
			if msg["text"] == " " {
				continue
			}
			t.Fatalf("incomplete SSML packet sent: %#v", msg)
		case <-deadline:
			goto completeTag
		}
	}
completeTag:
	if err := stream.PushText(`</phoneme> world`); err != nil {
		t.Fatalf("PushText completion error = %v", err)
	}
	contextID := ""
	tag := readElevenLabsTTSStreamMessage(t, messages)
	if tag["text"] == " " {
		contextID, _ = tag["context_id"].(string)
		tag = readElevenLabsTTSStreamMessage(t, messages)
	} else {
		contextID, _ = tag["context_id"].(string)
	}
	want := `<phoneme alphabet="ipa" ph="h eh l ow">hello</phoneme> `
	if tag["text"] != want || tag["context_id"] != contextID {
		t.Fatalf("completed SSML packet = %#v, want complete reference tag %q for context %q", tag, want, contextID)
	}
}

func TestElevenLabsTTSStreamAutoModeSSMLHoldsIncompleteReferenceTag(t *testing.T) {
	messages := make(chan map[string]any, 20)
	serverErr := make(chan error, 1)
	clientConn, serverConn := net.Pipe()
	go runElevenLabsTTSWebsocketServer(messages, serverConn, serverErr)

	oldDialer := websocket.DefaultDialer
	websocket.DefaultDialer = &websocket.Dialer{
		NetDialContext: func(context.Context, string, string) (net.Conn, error) {
			return clientConn, nil
		},
		Proxy: nil,
	}
	defer func() {
		websocket.DefaultDialer = oldDialer
	}()

	provider, err := NewElevenLabsTTS("test-key", "voice-1", "eleven_turbo_v2_5",
		WithElevenLabsBaseURL("ws://eleven.test/v1"),
		WithElevenLabsAutoMode(true),
		WithElevenLabsEnableSSMLParsing(true),
	)
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}
	stream, err := provider.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream() error = %v", err)
	}
	defer stream.Close()

	if err := stream.PushText(`<phoneme alphabet="ipa" ph="h eh l ow">hello`); err != nil {
		t.Fatalf("PushText() error = %v", err)
	}
	if err := stream.Flush(); err != nil {
		t.Fatalf("Flush() error = %v", err)
	}
	select {
	case msg := <-messages:
		if msg["text"] != " " {
			t.Fatalf("incomplete SSML packet sent: %#v", msg)
		}
	default:
	}

	if err := stream.PushText(`</phoneme> world`); err != nil {
		t.Fatalf("PushText completion error = %v", err)
	}
	if err := stream.Flush(); err != nil {
		t.Fatalf("Flush completion error = %v", err)
	}
	contextID := ""
	tag := readElevenLabsTTSStreamMessage(t, messages)
	if tag["text"] == " " {
		contextID, _ = tag["context_id"].(string)
		tag = readElevenLabsTTSStreamMessage(t, messages)
	} else {
		contextID, _ = tag["context_id"].(string)
	}
	want := `<phoneme alphabet="ipa" ph="h eh l ow">hello</phoneme> `
	if tag["text"] != want || tag["context_id"] != contextID || tag["flush"] != true {
		t.Fatalf("completed auto-mode SSML packet = %#v, want flushed complete tag %q for context %q", tag, want, contextID)
	}
}

func TestElevenLabsTTSStreamEndInputClosesContextBeforeProviderFinalLikeReference(t *testing.T) {
	messages := make(chan map[string]any, 4)
	serverErr := make(chan error, 1)
	clientConn, serverConn := net.Pipe()
	go runElevenLabsTTSWebsocketServer(messages, serverConn, serverErr)

	oldDialer := websocket.DefaultDialer
	websocket.DefaultDialer = &websocket.Dialer{
		NetDialContext: func(context.Context, string, string) (net.Conn, error) {
			return clientConn, nil
		},
		Proxy: nil,
	}
	defer func() {
		websocket.DefaultDialer = oldDialer
	}()

	provider, err := NewElevenLabsTTS("test-key", "voice-1", "eleven_turbo_v2_5", WithElevenLabsBaseURL("ws://eleven.test/v1"))
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}
	stream, err := provider.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream() error = %v", err)
	}
	defer stream.Close()

	if err := endElevenLabsTestInput(stream); err != nil {
		t.Fatalf("EndInput() error = %v", err)
	}

	init := readElevenLabsTTSStreamMessage(t, messages)
	contextID, _ := init["context_id"].(string)
	if init["text"] != " " || contextID == "" {
		t.Fatalf("init packet = %#v, want warmup packet with context_id", init)
	}
	end := readElevenLabsTTSStreamMessage(t, messages)
	if end["text"] != "" || end["context_id"] != contextID || end["flush"] != true {
		t.Fatalf("end packet = %#v, want empty flush packet", end)
	}
	closeContext := readElevenLabsTTSStreamMessage(t, messages)
	if closeContext["context_id"] != contextID || closeContext["close_context"] != true {
		t.Fatalf("close_context packet = %#v, want close for context %q", closeContext, contextID)
	}
	concrete := stream.(*elevenLabsStream)
	if !concrete.handleResponse(elWSResponse{ContextID: contextID, IsFinal: true}) {
		t.Fatal("provider final did not finish stream")
	}
	if err := stream.PushText("late"); err != nil {
		t.Fatalf("PushText after EndInput() error = %v, want nil", err)
	}
	if err := stream.Flush(); err != nil {
		t.Fatalf("Flush after EndInput() error = %v, want nil", err)
	}
	if err := endElevenLabsTestInput(stream); err != nil {
		t.Fatalf("second EndInput() error = %v, want nil", err)
	}
	select {
	case msg := <-messages:
		t.Fatalf("input after EndInput() sent websocket packet: %#v", msg)
	case err := <-serverErr:
		t.Fatalf("test websocket server error: %v", err)
	case <-time.After(75 * time.Millisecond):
	}
}

func TestElevenLabsTTSStreamIgnoresReferenceEmptyText(t *testing.T) {
	messages := make(chan map[string]any, 2)
	serverErr := make(chan error, 1)
	clientConn, serverConn := net.Pipe()
	go runElevenLabsTTSWebsocketServer(messages, serverConn, serverErr)

	oldDialer := websocket.DefaultDialer
	websocket.DefaultDialer = &websocket.Dialer{
		NetDialContext: func(context.Context, string, string) (net.Conn, error) {
			return clientConn, nil
		},
		Proxy: nil,
	}
	defer func() {
		websocket.DefaultDialer = oldDialer
	}()

	provider, err := NewElevenLabsTTS("test-key", "voice-1", "eleven_turbo_v2_5", WithElevenLabsBaseURL("ws://eleven.test/v1"))
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}
	stream, err := provider.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream() error = %v", err)
	}
	defer stream.Close()

	if err := stream.PushText(""); err != nil {
		t.Fatalf("PushText(empty) error = %v", err)
	}
	select {
	case msg := <-messages:
		t.Fatalf("PushText(empty) sent websocket packet: %#v", msg)
	case err := <-serverErr:
		t.Fatalf("test websocket server error: %v", err)
	case <-time.After(75 * time.Millisecond):
	}
}

func runElevenLabsTTSWebsocketServer(messages chan<- map[string]any, conn net.Conn, errCh chan<- error) {
	defer conn.Close()
	reader := bufio.NewReader(conn)
	req, err := http.ReadRequest(reader)
	if err != nil {
		errCh <- err
		return
	}
	if _, err := fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", elevenLabsTestAcceptKey(req.Header.Get("Sec-WebSocket-Key"))); err != nil {
		errCh <- err
		return
	}

	if err := conn.SetReadDeadline(time.Now().Add(50 * time.Millisecond)); err != nil {
		errCh <- err
		return
	}
	msg, err := readElevenLabsClientWebsocketJSONFrame(reader)
	if err == nil {
		messages <- msg
	} else if netErr, ok := err.(net.Error); !ok || !netErr.Timeout() {
		errCh <- err
		return
	}
	if err := conn.SetReadDeadline(time.Time{}); err != nil {
		errCh <- err
		return
	}

	for {
		msg, err := readElevenLabsClientWebsocketJSONFrame(reader)
		if err != nil {
			return
		}
		messages <- msg
	}
}

func TestElevenLabsTTSClosedStreamNextIgnoresQueuedAudio(t *testing.T) {
	stream := &elevenLabsStream{
		ctx:    context.Background(),
		audio:  make(chan *tts.SynthesizedAudio, 1),
		errCh:  make(chan error, 1),
		closed: true,
	}
	stream.audio <- &tts.SynthesizedAudio{}

	if audio, err := stream.Next(); audio != nil || !errors.Is(err, io.EOF) {
		t.Fatalf("closed stream Next = (%#v, %v), want nil EOF", audio, err)
	}
}

func TestElevenLabsTTSStreamIgnoresInputAfterCloseLikeReference(t *testing.T) {
	stream := &elevenLabsStream{
		ctx:    context.Background(),
		audio:  make(chan *tts.SynthesizedAudio, 1),
		errCh:  make(chan error, 1),
		closed: true,
	}

	if err := stream.PushText("late"); err != nil {
		t.Fatalf("PushText after Close error = %v, want nil", err)
	}
	if err := stream.Flush(); err != nil {
		t.Fatalf("Flush after Close error = %v, want nil", err)
	}
	if err := stream.EndInput(); err != nil {
		t.Fatalf("EndInput after Close error = %v, want nil", err)
	}
}

func TestElevenLabsTTSNextReturnsQueuedAudioBeforeStreamError(t *testing.T) {
	providerErr := errors.New("provider failed after audio")
	for i := range 200 {
		want := &tts.SynthesizedAudio{RequestID: "req-audio"}
		stream := &elevenLabsStream{
			ctx:   context.Background(),
			audio: make(chan *tts.SynthesizedAudio, 1),
			errCh: make(chan error, 1),
		}
		stream.audio <- want
		stream.errCh <- providerErr

		audio, err := stream.Next()
		if err != nil {
			t.Fatalf("trial %d Next error = %v, want queued audio before stream error", i, err)
		}
		if audio != want {
			t.Fatalf("trial %d Next audio = %#v, want queued audio %#v", i, audio, want)
		}
	}
}

func TestElevenLabsTTSNextReturnsQueuedStreamErrorAfterClose(t *testing.T) {
	providerErr := llm.NewAPIStatusError("connection closed", 1006, "", "")
	stream := &elevenLabsStream{
		ctx:    context.Background(),
		audio:  make(chan *tts.SynthesizedAudio),
		errCh:  make(chan error, 1),
		closed: true,
	}
	stream.errCh <- providerErr
	close(stream.audio)

	audio, err := stream.Next()
	if audio != nil {
		t.Fatalf("Next audio = %#v, want nil", audio)
	}
	if !errors.Is(err, providerErr) {
		t.Fatalf("Next error = %v, want queued provider error", err)
	}
}

func TestElevenLabsTTSStreamClosesAfterTextWriteFailure(t *testing.T) {
	closed := make(chan struct{})
	serverErr := make(chan error, 1)
	clientConn, serverConn := net.Pipe()
	go runElevenLabsClosingWebsocketServerAfterFrame(serverConn, closed, serverErr)

	oldDialer := websocket.DefaultDialer
	websocket.DefaultDialer = &websocket.Dialer{
		NetDialContext: func(context.Context, string, string) (net.Conn, error) {
			return clientConn, nil
		},
		Proxy: nil,
	}
	defer func() {
		websocket.DefaultDialer = oldDialer
	}()

	provider, err := NewElevenLabsTTS("test-key", "voice-1", "eleven_turbo_v2_5", WithElevenLabsBaseURL("ws://eleven.test/v1"))
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}
	stream, err := provider.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream() error = %v", err)
	}
	defer stream.Close()

	writeErr := stream.PushText("hello there dear friend. Tail")
	if writeErr == nil {
		select {
		case <-closed:
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for test websocket close")
		}
		select {
		case err := <-serverErr:
			if err != nil {
				t.Fatalf("test websocket server error: %v", err)
			}
		default:
		}
	}

	for range 3 {
		writeErr = stream.PushText("hello there dear friend. Tail")
		if writeErr != nil {
			break
		}
	}
	if writeErr == nil {
		t.Fatal("PushText error = nil after closed websocket, want write failure")
	}
	providerStream, ok := stream.(*elevenLabsStream)
	if !ok {
		t.Fatalf("stream = %T, want *elevenLabsStream", stream)
	}
	if !providerStream.closed {
		t.Fatal("stream closed = false after write failure, want true")
	}

	err = stream.PushText("again")
	if !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("second PushText error = %v, want io.ErrClosedPipe", err)
	}
}

func TestElevenLabsTTSSharedWriteFailureClosesSiblingContextsLikeReference(t *testing.T) {
	provider := &ElevenLabsTTS{streams: make(map[*elevenLabsStream]struct{})}
	connCtx, connCancel := context.WithCancel(context.Background())
	defer connCancel()
	shared := &elevenLabsTTSConnection{
		provider: provider,
		ctx:      connCtx,
		cancel:   connCancel,
		ready:    make(chan struct{}),
		streams:  make(map[string]*elevenLabsStream),
		current:  true,
	}
	close(shared.ready)

	streamACtx, streamACancel := context.WithCancel(context.Background())
	defer streamACancel()
	streamA := &elevenLabsStream{
		provider:   provider,
		audio:      make(chan *tts.SynthesizedAudio),
		errCh:      make(chan error, 1),
		ctx:        streamACtx,
		cancel:     streamACancel,
		contextID:  "ctx-a",
		inputErr:   io.ErrClosedPipe,
		sharedConn: shared,
		connReady:  make(chan struct{}),
		sampleRate: 16000,
		encoding:   "pcm_16000",
	}
	streamBCtx, streamBCancel := context.WithCancel(context.Background())
	defer streamBCancel()
	streamB := &elevenLabsStream{
		provider:   provider,
		audio:      make(chan *tts.SynthesizedAudio),
		errCh:      make(chan error, 1),
		ctx:        streamBCtx,
		cancel:     streamBCancel,
		contextID:  "ctx-b",
		sharedConn: shared,
		connReady:  make(chan struct{}),
		sampleRate: 16000,
		encoding:   "pcm_16000",
	}
	provider.streams[streamA] = struct{}{}
	provider.streams[streamB] = struct{}{}
	shared.registerStream(streamA)
	shared.registerStream(streamB)

	streamA.mu.Lock()
	streamA.closeAfterWriteFailureLocked()
	streamA.mu.Unlock()

	deadline := time.After(time.Second)
	for {
		streamB.mu.Lock()
		closed := streamB.closed
		streamB.mu.Unlock()
		if closed {
			break
		}
		select {
		case <-deadline:
			t.Fatal("sibling stream closed = false after shared write failure, want connection-wide close")
		case <-time.After(time.Millisecond):
		}
	}
	if _, err := streamB.Next(); err == nil {
		t.Fatal("sibling Next error = nil after shared write failure, want provider error")
	}
}

func TestElevenLabsTTSWriteFailureSurfacesProviderErrorBeforeEOF(t *testing.T) {
	provider := &ElevenLabsTTS{streams: make(map[*elevenLabsStream]struct{})}
	connCtx, connCancel := context.WithCancel(context.Background())
	defer connCancel()
	shared := &elevenLabsTTSConnection{
		provider: provider,
		ctx:      connCtx,
		cancel:   connCancel,
		ready:    make(chan struct{}),
		streams:  make(map[string]*elevenLabsStream),
		current:  true,
	}
	close(shared.ready)

	streamCtx, streamCancel := context.WithCancel(context.Background())
	defer streamCancel()
	stream := &elevenLabsStream{
		provider:   provider,
		audio:      make(chan *tts.SynthesizedAudio),
		errCh:      make(chan error, 1),
		ctx:        streamCtx,
		cancel:     streamCancel,
		contextID:  "ctx-a",
		inputErr:   io.ErrClosedPipe,
		sharedConn: shared,
		connReady:  make(chan struct{}),
		sampleRate: 16000,
		encoding:   "pcm_16000",
	}
	provider.streams[stream] = struct{}{}
	shared.registerStream(stream)

	stream.mu.Lock()
	stream.closeAfterWriteFailureLocked()
	stream.mu.Unlock()

	_, err := stream.Next()
	if err == nil {
		t.Fatal("Next error = nil after write failure, want provider error")
	}
	var connErr *llm.APIConnectionError
	if !errors.As(err, &connErr) {
		t.Fatalf("Next error = %T %v, want APIConnectionError", err, err)
	}
}

func TestElevenLabsTTSProviderCloseClosesActiveStreams(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	handlerDone := make(chan struct{})
	serverErr := make(chan error, 1)
	upgrader := websocket.Upgrader{}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			serverErr <- err
			return
		}
		defer close(handlerDone)
		defer conn.Close()
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	})}
	go server.Serve(&singleElevenLabsConnListener{conn: serverConn})
	defer server.Close()

	oldDialer := websocket.DefaultDialer
	websocket.DefaultDialer = &websocket.Dialer{
		NetDialContext: func(context.Context, string, string) (net.Conn, error) {
			return clientConn, nil
		},
		Proxy: nil,
	}
	defer func() {
		websocket.DefaultDialer = oldDialer
	}()

	provider, err := NewElevenLabsTTS("test-key", "voice-1", "eleven_turbo_v2_5", WithElevenLabsBaseURL("ws://eleven.test/v1"))
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}
	stream, err := provider.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream() error = %v", err)
	}
	if err := stream.PushText("hello"); err != nil {
		t.Fatalf("PushText() error = %v", err)
	}

	if err := provider.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if err := stream.PushText("again"); err != nil {
		t.Fatalf("PushText after provider Close error = %v, want nil", err)
	}

	select {
	case <-handlerDone:
	case err := <-serverErr:
		t.Fatal(err)
	case <-time.After(time.Second):
		t.Fatal("provider Close did not close active websocket stream")
	}
}

func TestElevenLabsTTSRegisterStreamAfterCloseClosesStream(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	handlerDone := make(chan struct{})
	serverErr := make(chan error, 1)
	upgrader := websocket.Upgrader{}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			serverErr <- err
			return
		}
		defer close(handlerDone)
		defer conn.Close()
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	})}
	go server.Serve(&singleElevenLabsConnListener{conn: serverConn})
	defer server.Close()

	oldDialer := websocket.DefaultDialer
	websocket.DefaultDialer = &websocket.Dialer{
		NetDialContext: func(context.Context, string, string) (net.Conn, error) {
			return clientConn, nil
		},
		Proxy: nil,
	}
	defer func() {
		websocket.DefaultDialer = oldDialer
	}()

	conn, _, err := websocket.DefaultDialer.DialContext(context.Background(), "ws://eleven.test/v1/text-to-speech/voice-1/multi-stream-input", nil)
	if err != nil {
		t.Fatalf("DialContext error = %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	provider, err := NewElevenLabsTTS("test-key", "voice-1", "eleven_turbo_v2_5", WithElevenLabsBaseURL("ws://eleven.test/v1"))
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}
	if err := provider.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	stream := &elevenLabsStream{
		provider:   provider,
		conn:       conn,
		audio:      make(chan *tts.SynthesizedAudio, 1),
		errCh:      make(chan error, 1),
		ctx:        ctx,
		cancel:     cancel,
		contextID:  "ctx-test",
		sampleRate: provider.sampleRate,
		encoding:   provider.encoding,
	}

	if provider.registerStream(stream) {
		t.Fatal("registerStream after provider Close = true, want false")
	}
	if err := stream.PushText("again"); err != nil {
		t.Fatalf("PushText after rejected registration error = %v, want nil", err)
	}
	if err := stream.Flush(); err != nil {
		t.Fatalf("Flush after rejected registration error = %v, want nil", err)
	}
	if err := stream.EndInput(); err != nil {
		t.Fatalf("EndInput after rejected registration error = %v, want nil", err)
	}
	if len(provider.streams) != 0 {
		t.Fatalf("provider streams = %d, want 0", len(provider.streams))
	}

	select {
	case <-handlerDone:
	case err := <-serverErr:
		t.Fatal(err)
	case <-time.After(time.Second):
		t.Fatal("registerStream after Close did not close websocket stream")
	}
}

func TestElevenLabsTTSSynthesizeAfterCloseIsRejected(t *testing.T) {
	var httpCalls int
	oldClient := http.DefaultClient
	http.DefaultClient = &http.Client{Transport: elevenLabsRoundTripFunc(func(*http.Request) (*http.Response, error) {
		httpCalls++
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"audio/mpeg"}},
			Body:       io.NopCloser(strings.NewReader("audio")),
		}, nil
	})}
	defer func() { http.DefaultClient = oldClient }()

	provider, err := NewElevenLabsTTS("test-key", "voice-1", "eleven_turbo_v2_5", WithElevenLabsBaseURL("https://eleven.test/v1"))
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}
	if err := provider.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	stream, err := provider.Synthesize(context.Background(), "hello")
	if stream != nil {
		t.Fatalf("Synthesize after Close stream = %#v, want nil", stream)
	}
	if !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("Synthesize after Close error = %v, want io.ErrClosedPipe", err)
	}
	if httpCalls != 0 {
		t.Fatalf("Synthesize after Close HTTP calls = %d, want 0", httpCalls)
	}
}

func TestElevenLabsTTSStreamAfterCloseIsRejected(t *testing.T) {
	oldDialer := websocket.DefaultDialer
	dialCalls := 0
	websocket.DefaultDialer = &websocket.Dialer{
		NetDialContext: func(context.Context, string, string) (net.Conn, error) {
			dialCalls++
			return nil, errors.New("unexpected websocket dial")
		},
		Proxy: nil,
	}
	defer func() { websocket.DefaultDialer = oldDialer }()

	provider, err := NewElevenLabsTTS("test-key", "voice-1", "eleven_turbo_v2_5", WithElevenLabsBaseURL("ws://eleven.test/v1"))
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}
	if err := provider.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	stream, err := provider.Stream(context.Background())
	if stream != nil {
		t.Fatalf("Stream after Close stream = %#v, want nil", stream)
	}
	if !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("Stream after Close error = %v, want io.ErrClosedPipe", err)
	}
	if dialCalls != 0 {
		t.Fatalf("Stream after Close dial calls = %d, want 0", dialCalls)
	}
}

func TestElevenLabsTTSStreamUnexpectedCloseReturnsAPIStatusError(t *testing.T) {
	closed := make(chan struct{})
	serverErr := make(chan error, 1)
	clientConn, serverConn := net.Pipe()
	go runElevenLabsClosingWebsocketServerAfterFrames(serverConn, 2, closed, serverErr)

	oldDialer := websocket.DefaultDialer
	websocket.DefaultDialer = &websocket.Dialer{
		NetDialContext: func(context.Context, string, string) (net.Conn, error) {
			return clientConn, nil
		},
		Proxy: nil,
	}
	defer func() {
		websocket.DefaultDialer = oldDialer
	}()

	provider, err := NewElevenLabsTTS("test-key", "voice-1", "eleven_turbo_v2_5", WithElevenLabsBaseURL("ws://eleven.test/v1"))
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}
	stream, err := provider.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream() error = %v", err)
	}
	defer stream.Close()
	if err := stream.PushText("hello there dear friend. Tail"); err != nil {
		t.Fatalf("PushText error = %v", err)
	}
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for test websocket close")
	}
	select {
	case err := <-serverErr:
		if err != nil {
			t.Fatalf("test websocket server error: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for test websocket server")
	}

	_, err = stream.Next()
	var statusErr *llm.APIStatusError
	if !errors.As(err, &statusErr) {
		t.Fatalf("Next error = %T %v, want APIStatusError", err, err)
	}
	if statusErr.StatusCode != websocket.CloseAbnormalClosure {
		t.Fatalf("StatusCode = %d, want websocket close code", statusErr.StatusCode)
	}
}

func TestElevenLabsTTSStreamUnexpectedNormalCloseReturnsAPIStatusError(t *testing.T) {
	closed := make(chan struct{})
	serverErr := make(chan error, 1)
	clientConn, serverConn := net.Pipe()
	go runElevenLabsNormalCloseWebsocketServerAfterFrames(serverConn, 2, closed, serverErr)

	oldDialer := websocket.DefaultDialer
	websocket.DefaultDialer = &websocket.Dialer{
		NetDialContext: func(context.Context, string, string) (net.Conn, error) {
			return clientConn, nil
		},
		Proxy: nil,
	}
	defer func() {
		websocket.DefaultDialer = oldDialer
	}()

	provider, err := NewElevenLabsTTS("test-key", "voice-1", "eleven_turbo_v2_5", WithElevenLabsBaseURL("ws://eleven.test/v1"))
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}
	stream, err := provider.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream() error = %v", err)
	}
	defer stream.Close()
	if err := stream.PushText("hello there dear friend. Tail"); err != nil {
		t.Fatalf("PushText error = %v", err)
	}
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for normal websocket close")
	}
	select {
	case err := <-serverErr:
		if err != nil {
			t.Fatalf("test websocket server error: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for normal close server")
	}

	_, err = stream.Next()
	var statusErr *llm.APIStatusError
	if !errors.As(err, &statusErr) {
		t.Fatalf("Next error = %T %v, want APIStatusError", err, err)
	}
	if statusErr.StatusCode != websocket.CloseNormalClosure {
		t.Fatalf("StatusCode = %d, want normal close code", statusErr.StatusCode)
	}
}

func TestElevenLabsTTSStreamProviderErrorReturnsAPIStatusError(t *testing.T) {
	serverErr := make(chan error, 1)
	clientConn, serverConn := net.Pipe()
	go runElevenLabsTTSProviderErrorWebsocketServer(serverConn, "quota exceeded", serverErr)

	oldDialer := websocket.DefaultDialer
	websocket.DefaultDialer = &websocket.Dialer{
		NetDialContext: func(context.Context, string, string) (net.Conn, error) {
			return clientConn, nil
		},
		Proxy: nil,
	}
	defer func() {
		websocket.DefaultDialer = oldDialer
	}()

	provider, err := NewElevenLabsTTS(
		"test-key",
		"voice-1",
		"eleven_turbo_v2_5",
		WithElevenLabsBaseURL("ws://eleven.test/v1"),
		WithElevenLabsStreamResponseTimeout(20*time.Millisecond),
	)
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}
	stream, err := provider.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream() error = %v", err)
	}
	defer stream.Close()
	if err := stream.PushText("hello there dear friend. Tail"); err != nil {
		t.Fatalf("PushText error = %v", err)
	}

	_, err = stream.Next()
	var statusErr *llm.APIStatusError
	if !errors.As(err, &statusErr) {
		t.Fatalf("Next error = %T %v, want APIStatusError", err, err)
	}
	if !strings.Contains(statusErr.Error(), "quota exceeded") {
		t.Fatalf("Next error = %v, want provider error detail", statusErr)
	}
	time.Sleep(50 * time.Millisecond)
	if audio, err := stream.Next(); audio != nil || !errors.Is(err, io.EOF) {
		t.Fatalf("Next after provider error = (%#v, %v), want nil EOF without duplicate timeout", audio, err)
	}
	select {
	case err := <-serverErr:
		if err != nil {
			t.Fatalf("test websocket server error: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for test websocket server")
	}
}

func TestElevenLabsTTSWebsocketIgnoresWrongContextErrorLikeReference(t *testing.T) {
	serverErr := make(chan error, 1)
	clientConn, serverConn := net.Pipe()
	go runElevenLabsTTSWrongContextThenAudioWebsocketServer(serverConn, serverErr)

	oldDialer := websocket.DefaultDialer
	websocket.DefaultDialer = &websocket.Dialer{
		NetDialContext: func(context.Context, string, string) (net.Conn, error) {
			return clientConn, nil
		},
		Proxy: nil,
	}
	defer func() {
		websocket.DefaultDialer = oldDialer
	}()

	provider, err := NewElevenLabsTTS("test-key", "voice-1", "eleven_turbo_v2_5",
		WithElevenLabsBaseURL("ws://eleven.test/v1"),
		WithElevenLabsEncoding("pcm_16000"),
	)
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}
	stream, err := provider.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream() error = %v", err)
	}
	defer stream.Close()
	if err := stream.PushText("hello there dear friend. Tail"); err != nil {
		t.Fatalf("PushText error = %v", err)
	}

	audio, err := stream.Next()
	if err != nil {
		t.Fatalf("Next error = %v, want current context audio", err)
	}
	if audio == nil || audio.Frame == nil || !bytes.Equal(audio.Frame.Data, []byte{1, 0, 2, 0}) {
		t.Fatalf("Next audio = %#v, want current context PCM frame", audio)
	}
	if audio.IsFinal {
		t.Fatal("Next IsFinal = true, want audio before final marker")
	}
	final, err := stream.Next()
	if err != nil {
		t.Fatalf("final Next error = %v", err)
	}
	if final == nil || !final.IsFinal {
		t.Fatalf("final Next audio = %#v, want final marker", final)
	}
	if err := provider.Close(); err != nil {
		t.Fatalf("provider Close() error = %v", err)
	}
	select {
	case err := <-serverErr:
		if err != nil {
			t.Fatalf("test websocket server error: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for test websocket server")
	}
}

func TestElevenLabsTTSWebsocketIgnoresContextlessErrorLikeReference(t *testing.T) {
	serverErr := make(chan error, 1)
	clientConn, serverConn := net.Pipe()
	go runElevenLabsTTSContextlessErrorThenAudioWebsocketServer(serverConn, serverErr)

	oldDialer := websocket.DefaultDialer
	websocket.DefaultDialer = &websocket.Dialer{
		NetDialContext: func(context.Context, string, string) (net.Conn, error) {
			return clientConn, nil
		},
		Proxy: nil,
	}
	defer func() {
		websocket.DefaultDialer = oldDialer
	}()

	provider, err := NewElevenLabsTTS("test-key", "voice-1", "eleven_turbo_v2_5",
		WithElevenLabsBaseURL("ws://eleven.test/v1"),
		WithElevenLabsEncoding("pcm_16000"),
	)
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}
	stream, err := provider.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream() error = %v", err)
	}
	defer stream.Close()
	if err := stream.PushText("hello there dear friend. Tail"); err != nil {
		t.Fatalf("PushText error = %v", err)
	}

	audio, err := stream.Next()
	if err != nil {
		t.Fatalf("Next error = %v, want current context audio", err)
	}
	if audio == nil || audio.Frame == nil || !bytes.Equal(audio.Frame.Data, []byte{3, 0, 4, 0}) {
		t.Fatalf("Next audio = %#v, want current context PCM frame", audio)
	}
	if err := provider.Close(); err != nil {
		t.Fatalf("provider Close() error = %v", err)
	}
	select {
	case err := <-serverErr:
		if err != nil {
			t.Fatalf("test websocket server error: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for test websocket server")
	}
}

func TestElevenLabsTTSWebsocketMalformedAudioReturnsAPIStatusError(t *testing.T) {
	serverErr := make(chan error, 1)
	clientConn, serverConn := net.Pipe()
	go runElevenLabsTTSMalformedAudioWebsocketServer(serverConn, serverErr)

	oldDialer := websocket.DefaultDialer
	websocket.DefaultDialer = &websocket.Dialer{
		NetDialContext: func(context.Context, string, string) (net.Conn, error) {
			return clientConn, nil
		},
		Proxy: nil,
	}
	defer func() {
		websocket.DefaultDialer = oldDialer
	}()

	provider, err := NewElevenLabsTTS("test-key", "voice-1", "eleven_turbo_v2_5",
		WithElevenLabsBaseURL("ws://eleven.test/v1"),
		WithElevenLabsEncoding("pcm_8000"),
	)
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}
	stream, err := provider.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream() error = %v", err)
	}
	defer stream.Close()
	if err := stream.PushText("hello there dear friend. Tail"); err != nil {
		t.Fatalf("PushText error = %v", err)
	}

	_, err = stream.Next()
	var statusErr *llm.APIStatusError
	if !errors.As(err, &statusErr) {
		t.Fatalf("Next error = %T %v, want APIStatusError", err, err)
	}
	if !strings.Contains(statusErr.Error(), "Could not synthesize") {
		t.Fatalf("Next error = %v, want reference synthesis failure", statusErr)
	}
	if err := provider.Close(); err != nil {
		t.Fatalf("provider Close() error = %v", err)
	}
	select {
	case err := <-serverErr:
		if err != nil {
			t.Fatalf("test websocket server error: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for test websocket server")
	}
}

func TestElevenLabsTTSWebsocketMalformedMP3ReturnsAPIStatusError(t *testing.T) {
	serverErr := make(chan error, 1)
	clientConn, serverConn := net.Pipe()
	go runElevenLabsTTSInvalidMP3WebsocketServer(serverConn, serverErr)

	oldDialer := websocket.DefaultDialer
	websocket.DefaultDialer = &websocket.Dialer{
		NetDialContext: func(context.Context, string, string) (net.Conn, error) {
			return clientConn, nil
		},
		Proxy: nil,
	}
	defer func() {
		websocket.DefaultDialer = oldDialer
	}()

	provider, err := NewElevenLabsTTS("test-key", "voice-1", "eleven_turbo_v2_5",
		WithElevenLabsBaseURL("ws://eleven.test/v1"),
	)
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}
	stream, err := provider.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream() error = %v", err)
	}
	defer stream.Close()
	if err := stream.PushText("hello there dear friend. Tail"); err != nil {
		t.Fatalf("PushText error = %v", err)
	}

	_, err = stream.Next()
	var statusErr *llm.APIStatusError
	if !errors.As(err, &statusErr) {
		t.Fatalf("Next error = %T %v, want APIStatusError", err, err)
	}
	if !strings.Contains(statusErr.Error(), "Could not synthesize") {
		t.Fatalf("Next error = %v, want reference synthesis failure", statusErr)
	}
	if err := provider.Close(); err != nil {
		t.Fatalf("provider Close() error = %v", err)
	}
	select {
	case err := <-serverErr:
		if err != nil {
			t.Fatalf("test websocket server error: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for test websocket server")
	}
}

func TestElevenLabsTTSWebsocketMalformedJSONReturnsAPIStatusErrorLikeReference(t *testing.T) {
	serverErr := make(chan error, 1)
	clientConn, serverConn := net.Pipe()
	go runElevenLabsTTSMalformedJSONWebsocketServer(serverConn, serverErr)

	oldDialer := websocket.DefaultDialer
	websocket.DefaultDialer = &websocket.Dialer{
		NetDialContext: func(context.Context, string, string) (net.Conn, error) {
			return clientConn, nil
		},
		Proxy: nil,
	}
	defer func() {
		websocket.DefaultDialer = oldDialer
	}()

	provider, err := NewElevenLabsTTS("test-key", "voice-1", "eleven_turbo_v2_5",
		WithElevenLabsBaseURL("ws://eleven.test/v1"),
		WithElevenLabsEncoding("pcm_8000"),
	)
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}
	stream, err := provider.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream() error = %v", err)
	}
	defer stream.Close()
	if err := stream.PushText("hello there dear friend. Tail"); err != nil {
		t.Fatalf("PushText error = %v", err)
	}

	_, err = stream.Next()
	var statusErr *llm.APIStatusError
	if !errors.As(err, &statusErr) {
		t.Fatalf("Next error = %T %v, want APIStatusError", err, err)
	}
	if !strings.Contains(statusErr.Error(), "Could not synthesize") {
		t.Fatalf("Next error = %v, want reference synthesis failure", statusErr)
	}
	if !strings.Contains(statusErr.Error(), "invalid character") {
		t.Fatalf("Next error = %v, want JSON parse detail", statusErr)
	}
	if err := stream.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	select {
	case err := <-serverErr:
		if err != nil {
			t.Fatalf("test websocket server error: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for test websocket server")
	}
}

func TestElevenLabsTTSWebsocketIgnoresBinaryMessageLikeReference(t *testing.T) {
	serverErr := make(chan error, 1)
	clientConn, serverConn := net.Pipe()
	go runElevenLabsTTSBinaryThenAudioWebsocketServer(serverConn, serverErr)

	oldDialer := websocket.DefaultDialer
	websocket.DefaultDialer = &websocket.Dialer{
		NetDialContext: func(context.Context, string, string) (net.Conn, error) {
			return clientConn, nil
		},
		Proxy: nil,
	}
	defer func() {
		websocket.DefaultDialer = oldDialer
	}()

	provider, err := NewElevenLabsTTS("test-key", "voice-1", "eleven_turbo_v2_5",
		WithElevenLabsBaseURL("ws://eleven.test/v1"),
		WithElevenLabsEncoding("pcm_8000"),
	)
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}
	stream, err := provider.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream() error = %v", err)
	}
	defer stream.Close()
	if err := stream.PushText("hello there dear friend. Tail"); err != nil {
		t.Fatalf("PushText error = %v", err)
	}

	audio, err := stream.Next()
	if err != nil {
		t.Fatalf("Next error = %v, want audio after ignored binary frame", err)
	}
	if audio == nil || audio.Frame == nil || !bytes.Equal(audio.Frame.Data, []byte{1, 0, 2, 0}) {
		t.Fatalf("Next audio = %#v, want provider PCM frame after ignored binary message", audio)
	}
	if err := stream.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	select {
	case err := <-serverErr:
		if err != nil {
			t.Fatalf("test websocket server error: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for test websocket server")
	}
}

func TestElevenLabsTTSWebsocketPCMFinalAudioEmitsReferenceFinalMarker(t *testing.T) {
	serverErr := make(chan error, 1)
	clientConn, serverConn := net.Pipe()
	go runElevenLabsTTSFinalPCMWebsocketServer(serverConn, serverErr)

	oldDialer := websocket.DefaultDialer
	websocket.DefaultDialer = &websocket.Dialer{
		NetDialContext: func(context.Context, string, string) (net.Conn, error) {
			return clientConn, nil
		},
		Proxy: nil,
	}
	defer func() {
		websocket.DefaultDialer = oldDialer
	}()

	provider, err := NewElevenLabsTTS("test-key", "voice-1", "eleven_turbo_v2_5",
		WithElevenLabsBaseURL("ws://eleven.test/v1"),
		WithElevenLabsEncoding("pcm_8000"),
	)
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}
	stream, err := provider.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream() error = %v", err)
	}
	defer stream.Close()
	if err := stream.PushText("hello there. Tail"); err != nil {
		t.Fatalf("PushText error = %v", err)
	}
	if err := stream.Flush(); err != nil {
		t.Fatalf("Flush error = %v", err)
	}

	audio, err := stream.Next()
	if err != nil {
		t.Fatalf("first Next error = %v", err)
	}
	if audio == nil || audio.Frame == nil || len(audio.Frame.Data) == 0 {
		t.Fatalf("first Next audio = %#v, want PCM frame", audio)
	}
	if audio.IsFinal {
		t.Fatal("first PCM websocket audio IsFinal = true, want separate final marker")
	}

	final, err := stream.Next()
	if err != nil {
		t.Fatalf("second Next error = %v, want final marker", err)
	}
	if final == nil || !final.IsFinal || final.Frame != nil {
		t.Fatalf("second Next audio = %#v, want boundary-only final marker", final)
	}
	if next, err := stream.Next(); next != nil || err != io.EOF {
		t.Fatalf("third Next = (%#v, %v), want nil EOF", next, err)
	}

	if err := stream.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	select {
	case err := <-serverErr:
		if err != nil {
			t.Fatalf("test websocket server error: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for final PCM websocket server")
	}
	if err := provider.Close(); err != nil {
		t.Fatalf("provider Close() error = %v", err)
	}
}

func TestElevenLabsTTSWebsocketMP3FinalAlignmentWithoutAudioEmitsFinalMarker(t *testing.T) {
	serverErr := make(chan error, 1)
	clientConn, serverConn := net.Pipe()
	go runElevenLabsTTSFinalAlignmentWebsocketServer(serverConn, serverErr)

	oldDialer := websocket.DefaultDialer
	websocket.DefaultDialer = &websocket.Dialer{
		NetDialContext: func(context.Context, string, string) (net.Conn, error) {
			return clientConn, nil
		},
		Proxy: nil,
	}
	defer func() {
		websocket.DefaultDialer = oldDialer
	}()

	provider, err := NewElevenLabsTTS("test-key", "voice-1", "eleven_turbo_v2_5",
		WithElevenLabsBaseURL("ws://eleven.test/v1"),
	)
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}
	stream, err := provider.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream() error = %v", err)
	}
	defer stream.Close()
	if err := stream.PushText("hello"); err != nil {
		t.Fatalf("PushText error = %v", err)
	}
	if err := stream.Flush(); err != nil {
		t.Fatalf("Flush error = %v", err)
	}

	final, err := stream.Next()
	if err != nil {
		t.Fatalf("Next error = %v, want final marker with alignment", err)
	}
	if final == nil || !final.IsFinal || final.Frame != nil {
		t.Fatalf("final audio = %#v, want boundary-only final marker", final)
	}
	if final.DeltaText != "hello" {
		t.Fatalf("final DeltaText = %q, want hello", final.DeltaText)
	}
	if len(final.TimedTranscript) != 1 {
		t.Fatalf("final TimedTranscript = %#v, want one timed word", final.TimedTranscript)
	}
	if got := final.TimedTranscript[0]; got.Text != "hello" || got.StartTime != 0 || got.EndTime != 0.05 {
		t.Fatalf("final TimedTranscript[0] = %#v, want hello timing", got)
	}

	if err := stream.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	select {
	case err := <-serverErr:
		if err != nil {
			t.Fatalf("test websocket server error: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for final alignment websocket server")
	}
	if err := provider.Close(); err != nil {
		t.Fatalf("provider Close() error = %v", err)
	}
}

func TestElevenLabsTTSWebsocketMP3DecodesSplitProviderAudio(t *testing.T) {
	mp3Data, err := os.ReadFile(filepath.Join("..", "..", "testdata", "audio", "long.mp3"))
	if err != nil {
		t.Fatalf("read mp3 fixture: %v", err)
	}
	if len(mp3Data) < 32 {
		t.Fatalf("mp3 fixture length = %d, want enough bytes to split", len(mp3Data))
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream := &elevenLabsStream{
		audio:      make(chan *tts.SynthesizedAudio, 100),
		errCh:      make(chan error, 1),
		ctx:        ctx,
		cancel:     cancel,
		encoding:   "mp3_22050_32",
		sampleRate: 22050,
	}
	if err := stream.pushMP3Audio(base64.StdEncoding.EncodeToString(mp3Data[:8]), "", nil); err != nil {
		t.Fatalf("push first split MP3 chunk: %v", err)
	}
	if err := stream.pushMP3Audio(base64.StdEncoding.EncodeToString(mp3Data[8:]), "", nil); err != nil {
		t.Fatalf("push second split MP3 chunk: %v", err)
	}
	done := make(chan struct{})
	go func() {
		stream.closeMP3Decoder(true)
		close(stream.audio)
		close(done)
	}()

	decodedFrames := 0
	for range 5000 {
		var audio *tts.SynthesizedAudio
		select {
		case err := <-stream.errCh:
			t.Fatalf("split MP3 decode error = %v", err)
		case audio = <-stream.audio:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for split MP3 decoded audio")
		}
		if audio.IsFinal {
			if decodedFrames == 0 {
				t.Fatal("final marker arrived before decoded split MP3 audio")
			}
			break
		}
		if audio.Frame == nil || len(audio.Frame.Data) == 0 {
			t.Fatalf("decoded audio = %#v, want PCM frame", audio)
		}
		if audio.Frame.SampleRate != 22050 || audio.Frame.NumChannels != 1 {
			t.Fatalf("decoded frame format = %d Hz/%d ch, want 22050 Hz mono", audio.Frame.SampleRate, audio.Frame.NumChannels)
		}
		decodedFrames++
	}
	if decodedFrames == 0 {
		t.Fatal("decoded split MP3 frames = 0")
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for split MP3 decoder shutdown")
	}
}

func TestElevenLabsTTSWebsocketOpusDecodesSplitProviderAudio(t *testing.T) {
	opusData, err := base64.StdEncoding.DecodeString(elevenLabsOpusFixtureBase64)
	if err != nil {
		t.Fatalf("DecodeString fixture error = %v", err)
	}
	splitAt := len(opusData) / 2

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream := &elevenLabsStream{
		audio:      make(chan *tts.SynthesizedAudio, 100),
		errCh:      make(chan error, 1),
		ctx:        ctx,
		cancel:     cancel,
		encoding:   "opus_48000_64",
		sampleRate: 48000,
	}
	if err := stream.pushCompressedAudio(base64.StdEncoding.EncodeToString(opusData[:splitAt]), "", nil); err != nil {
		t.Fatalf("push first split Opus chunk: %v", err)
	}
	if err := stream.pushCompressedAudio(base64.StdEncoding.EncodeToString(opusData[splitAt:]), "", nil); err != nil {
		t.Fatalf("push second split Opus chunk: %v", err)
	}
	done := make(chan struct{})
	go func() {
		stream.closeMP3Decoder(true)
		close(stream.audio)
		close(done)
	}()

	decodedFrames := 0
	for range 5000 {
		var audio *tts.SynthesizedAudio
		select {
		case err := <-stream.errCh:
			t.Fatalf("split Opus decode error = %v", err)
		case audio = <-stream.audio:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for split Opus decoded audio")
		}
		if audio.IsFinal {
			if decodedFrames == 0 {
				t.Fatal("final marker arrived before decoded split Opus audio")
			}
			break
		}
		if audio.Frame == nil || len(audio.Frame.Data) == 0 {
			t.Fatalf("decoded audio = %#v, want PCM frame", audio)
		}
		if audio.Frame.SampleRate != 48000 || audio.Frame.NumChannels != 1 {
			t.Fatalf("decoded frame format = %d Hz/%d ch, want 48000 Hz mono", audio.Frame.SampleRate, audio.Frame.NumChannels)
		}
		decodedFrames++
	}
	if decodedFrames == 0 {
		t.Fatal("decoded split Opus frames = 0")
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for Opus decoder close")
	}
}

func TestElevenLabsTTSWebsocketMP3CarriesReferenceAlignmentMetadata(t *testing.T) {
	mp3Data, err := os.ReadFile(filepath.Join("..", "..", "testdata", "audio", "long.mp3"))
	if err != nil {
		t.Fatalf("read mp3 fixture: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream := &elevenLabsStream{
		audio:      make(chan *tts.SynthesizedAudio, 100),
		errCh:      make(chan error, 1),
		ctx:        ctx,
		cancel:     cancel,
		encoding:   "mp3_22050_32",
		sampleRate: 22050,
	}
	timed := []tts.TimedString{
		{Text: "hello ", StartTime: 0, EndTime: 0.06},
		{Text: "world", StartTime: 0.06, EndTime: 0.11},
	}
	if err := stream.pushMP3Audio(base64.StdEncoding.EncodeToString(mp3Data), "hello world", timed); err != nil {
		t.Fatalf("push MP3 with alignment: %v", err)
	}
	done := make(chan struct{})
	go func() {
		stream.closeMP3Decoder(true)
		close(stream.audio)
		close(done)
	}()

	seenMetadata := false
	for range 5000 {
		var audio *tts.SynthesizedAudio
		select {
		case err := <-stream.errCh:
			t.Fatalf("MP3 decode error = %v", err)
		case audio = <-stream.audio:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for MP3 decoded audio")
		}
		if audio == nil {
			t.Fatal("audio = nil, want decoded frame")
		}
		if audio.IsFinal {
			if !seenMetadata {
				t.Fatal("final marker arrived before alignment metadata")
			}
			break
		}
		if audio.DeltaText == "" && len(audio.TimedTranscript) == 0 {
			continue
		}
		if audio.DeltaText != "hello world" {
			t.Fatalf("DeltaText = %q, want hello world", audio.DeltaText)
		}
		if len(audio.TimedTranscript) != 2 {
			t.Fatalf("TimedTranscript = %#v, want two timed words", audio.TimedTranscript)
		}
		seenMetadata = true
	}
	if !seenMetadata {
		t.Fatal("stream did not emit MP3 alignment metadata")
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for MP3 decoder shutdown")
	}
}

func TestElevenLabsTTSWebsocketCompressedFinalMarkerCarriesBufferedAlignment(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	decoder := newElevenLabsOneFrameDecoder()
	stream := &elevenLabsStream{
		audio:         make(chan *tts.SynthesizedAudio, 4),
		errCh:         make(chan error, 1),
		ctx:           ctx,
		cancel:        cancel,
		encoding:      "mp3_22050_32",
		sampleRate:    22050,
		mp3Decoder:    decoder,
		mp3Input:      make(chan []byte, 1),
		mp3DecodeDone: make(chan struct{}),
	}
	go stream.mp3DecodeLoop(decoder, stream.mp3Input, stream.mp3DecodeDone)

	stream.bufferMP3Metadata("hello ", []tts.TimedString{{Text: "hello ", StartTime: 0, EndTime: 0.06}})
	stream.mp3Input <- []byte{0x01}

	audio := readElevenLabsTTSTestAudio(t, stream.audio, stream.errCh)
	if audio.Frame == nil || audio.DeltaText != "hello " || len(audio.TimedTranscript) != 1 {
		t.Fatalf("decoded audio = %#v, want first metadata on audio frame", audio)
	}

	stream.bufferMP3Metadata("tail", []tts.TimedString{{Text: "tail", StartTime: 0.06, EndTime: 0.1}})
	done := make(chan struct{})
	go func() {
		stream.closeMP3Decoder(true)
		close(done)
	}()

	final := readElevenLabsTTSTestAudio(t, stream.audio, stream.errCh)
	if final == nil || !final.IsFinal || final.Frame != nil {
		t.Fatalf("final audio = %#v, want boundary-only final marker", final)
	}
	if final.DeltaText != "tail" {
		t.Fatalf("final DeltaText = %q, want buffered tail alignment", final.DeltaText)
	}
	if len(final.TimedTranscript) != 1 || final.TimedTranscript[0].Text != "tail" {
		t.Fatalf("final TimedTranscript = %#v, want buffered tail timing", final.TimedTranscript)
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for compressed decoder close")
	}
}

func TestElevenLabsTTSWebsocketMP3BuffersAlignmentUntilAudioLikeReference(t *testing.T) {
	mp3Data, err := os.ReadFile(filepath.Join("..", "..", "testdata", "audio", "long.mp3"))
	if err != nil {
		t.Fatalf("read mp3 fixture: %v", err)
	}

	serverErr := make(chan error, 1)
	clientConn, serverConn := net.Pipe()
	go runElevenLabsTTSAlignmentThenMP3AudioWebsocketServer(serverConn, mp3Data, serverErr)

	oldDialer := websocket.DefaultDialer
	websocket.DefaultDialer = &websocket.Dialer{
		NetDialContext: func(context.Context, string, string) (net.Conn, error) {
			return clientConn, nil
		},
		Proxy: nil,
	}
	defer func() {
		websocket.DefaultDialer = oldDialer
	}()

	provider, err := NewElevenLabsTTS("test-key", "voice-1", "eleven_turbo_v2_5",
		WithElevenLabsBaseURL("ws://eleven.test/v1"),
	)
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}
	stream, err := provider.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream() error = %v", err)
	}
	defer stream.Close()
	if err := stream.PushText("hello world. Tail"); err != nil {
		t.Fatalf("PushText error = %v", err)
	}
	if err := stream.Flush(); err != nil {
		t.Fatalf("Flush error = %v", err)
	}

	seenMetadata := false
	for range 5000 {
		audio, err := stream.Next()
		if err != nil {
			t.Fatalf("Next error = %v", err)
		}
		if audio == nil {
			t.Fatal("Next audio = nil")
		}
		if audio.Frame == nil && (audio.DeltaText != "" || len(audio.TimedTranscript) > 0) {
			t.Fatalf("metadata-only event = %#v, want transcript buffered until MP3 audio", audio)
		}
		if audio.Frame != nil && (audio.DeltaText != "" || len(audio.TimedTranscript) > 0) {
			if audio.DeltaText != "hello world" {
				t.Fatalf("DeltaText = %q, want hello world", audio.DeltaText)
			}
			if len(audio.TimedTranscript) != 2 {
				t.Fatalf("TimedTranscript = %#v, want two timed words", audio.TimedTranscript)
			}
			seenMetadata = true
		}
		if audio.IsFinal {
			break
		}
	}
	if !seenMetadata {
		t.Fatal("decoded MP3 audio did not carry buffered alignment metadata")
	}
	if err := provider.Close(); err != nil {
		t.Fatalf("provider Close() error = %v", err)
	}
	select {
	case err := <-serverErr:
		if err != nil {
			t.Fatalf("test websocket server error: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for test websocket server")
	}
}

func TestElevenLabsTTSWebsocketPCMBuffersAlignmentUntilAudioLikeReference(t *testing.T) {
	serverErr := make(chan error, 1)
	clientConn, serverConn := net.Pipe()
	go runElevenLabsTTSAlignmentThenPCMAudioWebsocketServer(serverConn, serverErr)

	oldDialer := websocket.DefaultDialer
	websocket.DefaultDialer = &websocket.Dialer{
		NetDialContext: func(context.Context, string, string) (net.Conn, error) {
			return clientConn, nil
		},
		Proxy: nil,
	}
	defer func() {
		websocket.DefaultDialer = oldDialer
	}()

	provider, err := NewElevenLabsTTS("test-key", "voice-1", "eleven_turbo_v2_5",
		WithElevenLabsBaseURL("ws://eleven.test/v1"),
		WithElevenLabsEncoding("pcm_16000"),
	)
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}
	stream, err := provider.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream() error = %v", err)
	}
	defer stream.Close()
	if err := stream.PushText("hello world. Tail"); err != nil {
		t.Fatalf("PushText error = %v", err)
	}
	if err := stream.Flush(); err != nil {
		t.Fatalf("Flush error = %v", err)
	}

	audio, err := stream.Next()
	if err != nil {
		t.Fatalf("Next error = %v", err)
	}
	if audio == nil {
		t.Fatal("Next audio = nil")
	}
	if audio.Frame == nil {
		t.Fatalf("metadata-only event = %#v, want transcript buffered until PCM audio", audio)
	}
	if audio.DeltaText != "hello world" {
		t.Fatalf("DeltaText = %q, want hello world", audio.DeltaText)
	}
	if len(audio.TimedTranscript) != 2 {
		t.Fatalf("TimedTranscript = %#v, want two timed words", audio.TimedTranscript)
	}
	if !bytes.Equal(audio.Frame.Data, []byte{7, 0, 8, 0}) {
		t.Fatalf("PCM frame = %#v, want provider audio", audio.Frame.Data)
	}
	if err := provider.Close(); err != nil {
		t.Fatalf("provider Close() error = %v", err)
	}
	select {
	case err := <-serverErr:
		if err != nil {
			t.Fatalf("test websocket server error: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for test websocket server")
	}
}

func readElevenLabsTTSStreamMessage(t *testing.T, messages <-chan map[string]any) map[string]any {
	t.Helper()
	select {
	case msg := <-messages:
		return msg
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for ElevenLabs TTS websocket message")
	}
	return nil
}

func endElevenLabsTestInput(stream tts.SynthesizeStream) error {
	ending, ok := stream.(interface{ EndInput() error })
	if !ok {
		return errors.New("elevenlabs stream does not implement EndInput")
	}
	return ending.EndInput()
}

func equalIntSlices(a []int, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func assertElevenLabsTTSVoiceSettings(t *testing.T, raw any) {
	t.Helper()
	settings, ok := raw.(map[string]any)
	if !ok {
		t.Fatalf("voice_settings = %#v, want object", raw)
	}
	want := map[string]any{
		"stability":         0.7,
		"similarity_boost":  0.8,
		"style":             0.35,
		"speed":             1.05,
		"use_speaker_boost": true,
	}
	for key, wantValue := range want {
		if settings[key] != wantValue {
			t.Fatalf("voice_settings[%s] = %#v, want %#v in %#v", key, settings[key], wantValue, settings)
		}
	}
}

func runElevenLabsTTSSharedContextWebsocketServer(conn net.Conn, errCh chan<- error) {
	defer conn.Close()
	reader := bufio.NewReader(conn)
	req, err := http.ReadRequest(reader)
	if err != nil {
		errCh <- err
		return
	}
	if _, err := fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", elevenLabsTestAcceptKey(req.Header.Get("Sec-WebSocket-Key"))); err != nil {
		errCh <- err
		return
	}

	contexts := make([]string, 0, 2)
	seenText := make(map[string]struct{})
	seenFlush := make(map[string]struct{})
	for len(contexts) < 2 || len(seenText) < 2 || len(seenFlush) < 2 {
		msg, err := readElevenLabsClientWebsocketJSONFrame(reader)
		if err != nil {
			errCh <- err
			return
		}
		contextID, _ := msg["context_id"].(string)
		if msg["text"] == " " && contextID != "" {
			contexts = append(contexts, contextID)
			continue
		}
		if contextID != "" && msg["text"] != "" {
			seenText[contextID] = struct{}{}
		}
		if contextID != "" && msg["flush"] == true {
			seenFlush[contextID] = struct{}{}
		}
	}
	firstContext, secondContext := contexts[0], contexts[1]
	if err := writeElevenLabsServerWebsocketJSONFrame(conn, map[string]any{
		"context_id": firstContext,
		"audio":      base64.StdEncoding.EncodeToString([]byte{1, 0, 2, 0}),
		"isFinal":    true,
	}); err != nil {
		errCh <- err
		return
	}
	if err := writeElevenLabsServerWebsocketJSONFrame(conn, map[string]any{
		"context_id": secondContext,
		"audio":      base64.StdEncoding.EncodeToString([]byte{3, 0, 4, 0}),
		"isFinal":    true,
	}); err != nil {
		errCh <- err
		return
	}
	errCh <- nil
}

func runElevenLabsTTSCloseOneContextWebsocketServer(conn net.Conn, errCh chan<- error) {
	defer conn.Close()
	reader := bufio.NewReader(conn)
	req, err := http.ReadRequest(reader)
	if err != nil {
		errCh <- err
		return
	}
	if _, err := fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", elevenLabsTestAcceptKey(req.Header.Get("Sec-WebSocket-Key"))); err != nil {
		errCh <- err
		return
	}

	contexts := make([]string, 0, 2)
	seenText := make(map[string]struct{})
	for len(contexts) < 2 || len(seenText) < 2 {
		msg, err := readElevenLabsClientWebsocketJSONFrame(reader)
		if err != nil {
			errCh <- err
			return
		}
		contextID, _ := msg["context_id"].(string)
		if msg["text"] == " " && contextID != "" {
			contexts = append(contexts, contextID)
			continue
		}
		if contextID != "" && msg["text"] != "" {
			seenText[contextID] = struct{}{}
		}
	}
	firstContext, secondContext := contexts[0], contexts[1]
	for {
		msg, err := readElevenLabsClientWebsocketJSONFrame(reader)
		if err != nil {
			errCh <- err
			return
		}
		if msg["context_id"] == firstContext && msg["close_context"] == true {
			break
		}
	}
	if err := writeElevenLabsServerWebsocketJSONFrame(conn, map[string]any{
		"context_id": secondContext,
		"audio":      base64.StdEncoding.EncodeToString([]byte{3, 0, 4, 0}),
		"isFinal":    true,
	}); err != nil {
		errCh <- err
		return
	}
	errCh <- nil
}

func runElevenLabsTTSOneContextWebsocketServer(conn net.Conn, audio []byte, errCh chan<- error) {
	defer conn.Close()
	reader := bufio.NewReader(conn)
	req, err := http.ReadRequest(reader)
	if err != nil {
		errCh <- err
		return
	}
	if _, err := fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", elevenLabsTestAcceptKey(req.Header.Get("Sec-WebSocket-Key"))); err != nil {
		errCh <- err
		return
	}
	init, err := readElevenLabsClientWebsocketJSONFrame(reader)
	if err != nil {
		errCh <- err
		return
	}
	text, err := readElevenLabsClientWebsocketJSONFrame(reader)
	if err != nil {
		errCh <- err
		return
	}
	contextID, _ := init["context_id"].(string)
	if textContextID, _ := text["context_id"].(string); textContextID != "" {
		contextID = textContextID
	}
	if contextID == "" {
		errCh <- errors.New("missing context_id in client packets")
		return
	}
	if err := writeElevenLabsServerWebsocketJSONFrame(conn, map[string]any{
		"context_id": contextID,
		"audio":      base64.StdEncoding.EncodeToString(audio),
		"isFinal":    true,
	}); err != nil {
		if errors.Is(err, io.ErrClosedPipe) {
			errCh <- nil
			return
		}
		errCh <- err
		return
	}
	if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		if strings.Contains(err.Error(), "closed pipe") {
			errCh <- nil
			return
		}
		errCh <- err
		return
	}
	_ = readElevenLabsClientWebsocketFrame(reader)
	errCh <- nil
}

func runElevenLabsTTSOneContextWebsocketServerNoDrain(conn net.Conn, audio []byte, errCh chan<- error) {
	defer conn.Close()
	reader := bufio.NewReader(conn)
	req, err := http.ReadRequest(reader)
	if err != nil {
		errCh <- err
		return
	}
	if _, err := fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", elevenLabsTestAcceptKey(req.Header.Get("Sec-WebSocket-Key"))); err != nil {
		errCh <- err
		return
	}
	init, err := readElevenLabsClientWebsocketJSONFrame(reader)
	if err != nil {
		errCh <- err
		return
	}
	text, err := readElevenLabsClientWebsocketJSONFrame(reader)
	if err != nil {
		errCh <- err
		return
	}
	contextID, _ := init["context_id"].(string)
	if textContextID, _ := text["context_id"].(string); textContextID != "" {
		contextID = textContextID
	}
	if contextID == "" {
		errCh <- errors.New("missing context_id in client packets")
		return
	}
	if err := writeElevenLabsServerWebsocketJSONFrame(conn, map[string]any{
		"context_id": contextID,
		"audio":      base64.StdEncoding.EncodeToString(audio),
		"isFinal":    true,
	}); err != nil {
		if errors.Is(err, io.ErrClosedPipe) {
			errCh <- nil
			return
		}
		errCh <- err
		return
	}
	errCh <- nil
}

func runElevenLabsTTSSequentialContextWebsocketServer(conn net.Conn, errCh chan<- error) {
	defer conn.Close()
	reader := bufio.NewReader(conn)
	req, err := http.ReadRequest(reader)
	if err != nil {
		errCh <- err
		return
	}
	if _, err := fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", elevenLabsTestAcceptKey(req.Header.Get("Sec-WebSocket-Key"))); err != nil {
		errCh <- err
		return
	}
	if err := runElevenLabsTTSOneContextOnReader(conn, reader, []byte{1, 0, 2, 0}); err != nil {
		errCh <- err
		return
	}
	if err := runElevenLabsTTSOneContextOnReader(conn, reader, []byte{3, 0, 4, 0}); err != nil {
		errCh <- err
		return
	}
	errCh <- nil
}

func runElevenLabsTTSOneContextOnReader(conn net.Conn, reader *bufio.Reader, audio []byte) error {
	var init map[string]any
	for {
		msg, err := readElevenLabsClientWebsocketJSONFrame(reader)
		if err != nil {
			return err
		}
		if msg["close_context"] == true {
			continue
		}
		init = msg
		break
	}
	text, err := readElevenLabsClientWebsocketJSONFrame(reader)
	if err != nil {
		return err
	}
	contextID, _ := init["context_id"].(string)
	if textContextID, _ := text["context_id"].(string); textContextID != "" {
		contextID = textContextID
	}
	if contextID == "" {
		return errors.New("missing context_id in client packets")
	}
	if err := writeElevenLabsServerWebsocketJSONFrame(conn, map[string]any{
		"context_id": contextID,
		"audio":      base64.StdEncoding.EncodeToString(audio),
		"isFinal":    true,
	}); err != nil {
		return err
	}
	return nil
}

func runElevenLabsClosingWebsocketServerAfterFrame(conn net.Conn, closed chan<- struct{}, errCh chan<- error) {
	runElevenLabsClosingWebsocketServerAfterFrames(conn, 1, closed, errCh)
}

func runElevenLabsClosingWebsocketServerAfterFrames(conn net.Conn, frames int, closed chan<- struct{}, errCh chan<- error) {
	defer conn.Close()
	reader := bufio.NewReader(conn)
	req, err := http.ReadRequest(reader)
	if err != nil {
		errCh <- err
		return
	}
	if _, err := fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", elevenLabsTestAcceptKey(req.Header.Get("Sec-WebSocket-Key"))); err != nil {
		errCh <- err
		return
	}
	for range frames {
		if err := readElevenLabsClientWebsocketFrame(reader); err != nil {
			errCh <- err
			return
		}
	}
	close(closed)
	errCh <- nil
}

func runElevenLabsNormalCloseWebsocketServerAfterFrames(conn net.Conn, frames int, closed chan<- struct{}, errCh chan<- error) {
	defer conn.Close()
	reader := bufio.NewReader(conn)
	req, err := http.ReadRequest(reader)
	if err != nil {
		errCh <- err
		return
	}
	if _, err := fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", elevenLabsTestAcceptKey(req.Header.Get("Sec-WebSocket-Key"))); err != nil {
		errCh <- err
		return
	}
	for range frames {
		if err := readElevenLabsClientWebsocketFrame(reader); err != nil {
			errCh <- err
			return
		}
	}
	_, err = conn.Write([]byte{0x88, 0x02, 0x03, 0xe8})
	close(closed)
	errCh <- err
}

func runElevenLabsTTSProviderErrorWebsocketServer(conn net.Conn, providerError string, errCh chan<- error) {
	defer conn.Close()
	reader := bufio.NewReader(conn)
	req, err := http.ReadRequest(reader)
	if err != nil {
		errCh <- err
		return
	}
	if _, err := fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", elevenLabsTestAcceptKey(req.Header.Get("Sec-WebSocket-Key"))); err != nil {
		errCh <- err
		return
	}
	init, err := readElevenLabsClientWebsocketJSONFrame(reader)
	if err != nil {
		errCh <- err
		return
	}
	text, err := readElevenLabsClientWebsocketJSONFrame(reader)
	if err != nil {
		errCh <- err
		return
	}
	contextID, _ := init["context_id"].(string)
	if textContextID, _ := text["context_id"].(string); textContextID != "" {
		contextID = textContextID
	}
	if contextID == "" {
		errCh <- errors.New("missing context_id in client packets")
		return
	}
	if err := writeElevenLabsServerWebsocketJSONFrame(conn, map[string]any{
		"context_id": contextID,
		"error":      providerError,
	}); err != nil {
		errCh <- err
		return
	}
	errCh <- nil
}

func runElevenLabsTTSWrongContextThenAudioWebsocketServer(conn net.Conn, errCh chan<- error) {
	defer conn.Close()
	reader := bufio.NewReader(conn)
	req, err := http.ReadRequest(reader)
	if err != nil {
		errCh <- err
		return
	}
	if _, err := fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", elevenLabsTestAcceptKey(req.Header.Get("Sec-WebSocket-Key"))); err != nil {
		errCh <- err
		return
	}
	init, err := readElevenLabsClientWebsocketJSONFrame(reader)
	if err != nil {
		errCh <- err
		return
	}
	text, err := readElevenLabsClientWebsocketJSONFrame(reader)
	if err != nil {
		errCh <- err
		return
	}
	contextID, _ := init["context_id"].(string)
	if textContextID, _ := text["context_id"].(string); textContextID != "" {
		contextID = textContextID
	}
	if contextID == "" {
		errCh <- errors.New("missing context_id in client packets")
		return
	}
	if err := writeElevenLabsServerWebsocketJSONFrame(conn, map[string]any{
		"context_id": "stale_context",
		"error":      "stale error",
	}); err != nil {
		errCh <- err
		return
	}
	if err := writeElevenLabsServerWebsocketJSONFrame(conn, map[string]any{
		"context_id": contextID,
		"audio":      base64.StdEncoding.EncodeToString([]byte{1, 0, 2, 0}),
		"isFinal":    true,
	}); err != nil {
		errCh <- err
		return
	}
	for {
		if err := readElevenLabsClientWebsocketFrame(reader); err != nil {
			break
		}
	}
	errCh <- nil
}

func runElevenLabsTTSContextlessErrorThenAudioWebsocketServer(conn net.Conn, errCh chan<- error) {
	defer conn.Close()
	reader := bufio.NewReader(conn)
	req, err := http.ReadRequest(reader)
	if err != nil {
		errCh <- err
		return
	}
	if _, err := fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", elevenLabsTestAcceptKey(req.Header.Get("Sec-WebSocket-Key"))); err != nil {
		errCh <- err
		return
	}
	init, err := readElevenLabsClientWebsocketJSONFrame(reader)
	if err != nil {
		errCh <- err
		return
	}
	text, err := readElevenLabsClientWebsocketJSONFrame(reader)
	if err != nil {
		errCh <- err
		return
	}
	contextID, _ := init["context_id"].(string)
	if textContextID, _ := text["context_id"].(string); textContextID != "" {
		contextID = textContextID
	}
	if contextID == "" {
		errCh <- errors.New("missing context_id in client packets")
		return
	}
	if err := writeElevenLabsServerWebsocketJSONFrame(conn, map[string]any{
		"error": "broadcast stale error",
	}); err != nil {
		errCh <- err
		return
	}
	if err := writeElevenLabsServerWebsocketJSONFrame(conn, map[string]any{
		"context_id": contextID,
		"audio":      base64.StdEncoding.EncodeToString([]byte{3, 0, 4, 0}),
		"isFinal":    true,
	}); err != nil {
		errCh <- err
		return
	}
	for {
		if err := readElevenLabsClientWebsocketFrame(reader); err != nil {
			break
		}
	}
	errCh <- nil
}

func runElevenLabsTTSAlignmentThenMP3AudioWebsocketServer(conn net.Conn, mp3Data []byte, errCh chan<- error) {
	defer conn.Close()
	reader := bufio.NewReader(conn)
	req, err := http.ReadRequest(reader)
	if err != nil {
		errCh <- err
		return
	}
	if _, err := fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", elevenLabsTestAcceptKey(req.Header.Get("Sec-WebSocket-Key"))); err != nil {
		errCh <- err
		return
	}
	init, err := readElevenLabsClientWebsocketJSONFrame(reader)
	if err != nil {
		errCh <- err
		return
	}
	text, err := readElevenLabsClientWebsocketJSONFrame(reader)
	if err != nil {
		errCh <- err
		return
	}
	contextID, _ := init["context_id"].(string)
	if textContextID, _ := text["context_id"].(string); textContextID != "" {
		contextID = textContextID
	}
	if contextID == "" {
		errCh <- errors.New("missing context_id in client packets")
		return
	}
	if err := writeElevenLabsServerWebsocketJSONFrame(conn, map[string]any{
		"context_id": contextID,
		"normalizedAlignment": map[string]any{
			"chars":             []string{"h", "e", "l", "l", "o", " ", "w", "o", "r", "l", "d"},
			"charsStartTimesMs": []int{0, 10, 20, 30, 40, 50, 60, 70, 80, 90, 100},
			"charsDurationsMs":  []int{10, 10, 10, 10, 10, 10, 10, 10, 10, 10, 10},
			"charStartTimesMs":  []int{0, 10, 20, 30, 40, 50, 60, 70, 80, 90, 100},
			"charDurationsMs":   []int{10, 10, 10, 10, 10, 10, 10, 10, 10, 10, 10},
		},
	}); err != nil {
		errCh <- err
		return
	}
	if err := writeElevenLabsServerWebsocketJSONFrame(conn, map[string]any{
		"context_id": contextID,
		"audio":      base64.StdEncoding.EncodeToString(mp3Data),
		"isFinal":    true,
	}); err != nil {
		errCh <- err
		return
	}
	for {
		if err := readElevenLabsClientWebsocketFrame(reader); err != nil {
			break
		}
	}
	errCh <- nil
}

func runElevenLabsTTSAlignmentThenPCMAudioWebsocketServer(conn net.Conn, errCh chan<- error) {
	defer conn.Close()
	reader := bufio.NewReader(conn)
	req, err := http.ReadRequest(reader)
	if err != nil {
		errCh <- err
		return
	}
	if _, err := fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", elevenLabsTestAcceptKey(req.Header.Get("Sec-WebSocket-Key"))); err != nil {
		errCh <- err
		return
	}
	init, err := readElevenLabsClientWebsocketJSONFrame(reader)
	if err != nil {
		errCh <- err
		return
	}
	text, err := readElevenLabsClientWebsocketJSONFrame(reader)
	if err != nil {
		errCh <- err
		return
	}
	contextID, _ := init["context_id"].(string)
	if textContextID, _ := text["context_id"].(string); textContextID != "" {
		contextID = textContextID
	}
	if contextID == "" {
		errCh <- errors.New("missing context_id in client packets")
		return
	}
	if err := writeElevenLabsServerWebsocketJSONFrame(conn, map[string]any{
		"context_id": contextID,
		"normalizedAlignment": map[string]any{
			"chars":             []string{"h", "e", "l", "l", "o", " ", "w", "o", "r", "l", "d"},
			"charsStartTimesMs": []int{0, 10, 20, 30, 40, 50, 60, 70, 80, 90, 100},
			"charsDurationsMs":  []int{10, 10, 10, 10, 10, 10, 10, 10, 10, 10, 10},
			"charStartTimesMs":  []int{0, 10, 20, 30, 40, 50, 60, 70, 80, 90, 100},
			"charDurationsMs":   []int{10, 10, 10, 10, 10, 10, 10, 10, 10, 10, 10},
		},
	}); err != nil {
		errCh <- err
		return
	}
	if err := writeElevenLabsServerWebsocketJSONFrame(conn, map[string]any{
		"context_id": contextID,
		"audio":      base64.StdEncoding.EncodeToString([]byte{7, 0, 8, 0}),
		"isFinal":    true,
	}); err != nil {
		errCh <- err
		return
	}
	for {
		if err := readElevenLabsClientWebsocketFrame(reader); err != nil {
			break
		}
	}
	errCh <- nil
}

func runElevenLabsTTSMalformedAudioWebsocketServer(conn net.Conn, errCh chan<- error) {
	runElevenLabsTTSAudioPayloadWebsocketServer(conn, "not base64 !!!", false, errCh)
}

func runElevenLabsTTSInvalidMP3WebsocketServer(conn net.Conn, errCh chan<- error) {
	runElevenLabsTTSAudioPayloadWebsocketServer(conn, base64.StdEncoding.EncodeToString([]byte("not an mp3 frame")), true, errCh)
}

func runElevenLabsTTSMalformedJSONWebsocketServer(conn net.Conn, errCh chan<- error) {
	defer conn.Close()
	reader := bufio.NewReader(conn)
	req, err := http.ReadRequest(reader)
	if err != nil {
		errCh <- err
		return
	}
	if _, err := fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", elevenLabsTestAcceptKey(req.Header.Get("Sec-WebSocket-Key"))); err != nil {
		errCh <- err
		return
	}
	if _, err := readElevenLabsClientWebsocketJSONFrame(reader); err != nil {
		errCh <- err
		return
	}
	if _, err := readElevenLabsClientWebsocketJSONFrame(reader); err != nil {
		errCh <- err
		return
	}
	if err := writeElevenLabsServerWebsocketTextFrame(conn, []byte("{not-json")); err != nil {
		errCh <- err
		return
	}
	if err := conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond)); err != nil {
		errCh <- err
		return
	}
	_ = readElevenLabsClientWebsocketFrame(reader)
	errCh <- nil
}

func runElevenLabsTTSBinaryThenAudioWebsocketServer(conn net.Conn, errCh chan<- error) {
	defer conn.Close()
	reader := bufio.NewReader(conn)
	req, err := http.ReadRequest(reader)
	if err != nil {
		errCh <- err
		return
	}
	if _, err := fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", elevenLabsTestAcceptKey(req.Header.Get("Sec-WebSocket-Key"))); err != nil {
		errCh <- err
		return
	}
	init, err := readElevenLabsClientWebsocketJSONFrame(reader)
	if err != nil {
		errCh <- err
		return
	}
	text, err := readElevenLabsClientWebsocketJSONFrame(reader)
	if err != nil {
		errCh <- err
		return
	}
	contextID, _ := init["context_id"].(string)
	if textContextID, _ := text["context_id"].(string); textContextID != "" {
		contextID = textContextID
	}
	if contextID == "" {
		errCh <- errors.New("missing context_id in client packets")
		return
	}
	if err := conn.SetWriteDeadline(time.Now().Add(2 * time.Second)); err != nil {
		errCh <- err
		return
	}
	if err := writeElevenLabsServerWebsocketBinaryFrame(conn, []byte{0xff, 0x00, 0x7f}); err != nil {
		errCh <- err
		return
	}
	if err := writeElevenLabsServerWebsocketJSONFrame(conn, map[string]any{
		"context_id": contextID,
		"audio":      base64.StdEncoding.EncodeToString([]byte{1, 0, 2, 0}),
		"isFinal":    true,
	}); err != nil {
		errCh <- err
		return
	}
	if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		errCh <- err
		return
	}
	_ = readElevenLabsClientWebsocketFrame(reader)
	errCh <- nil
}

func runElevenLabsTTSAudioPayloadWebsocketServer(conn net.Conn, audio string, waitForClientClose bool, errCh chan<- error) {
	defer conn.Close()
	reader := bufio.NewReader(conn)
	req, err := http.ReadRequest(reader)
	if err != nil {
		errCh <- err
		return
	}
	if _, err := fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", elevenLabsTestAcceptKey(req.Header.Get("Sec-WebSocket-Key"))); err != nil {
		errCh <- err
		return
	}
	init, err := readElevenLabsClientWebsocketJSONFrame(reader)
	if err != nil {
		errCh <- err
		return
	}
	text, err := readElevenLabsClientWebsocketJSONFrame(reader)
	if err != nil {
		errCh <- err
		return
	}
	contextID, _ := init["context_id"].(string)
	if textContextID, _ := text["context_id"].(string); textContextID != "" {
		contextID = textContextID
	}
	if contextID == "" {
		errCh <- errors.New("missing context_id in client packets")
		return
	}
	if err := writeElevenLabsServerWebsocketJSONFrame(conn, map[string]any{
		"context_id": contextID,
		"audio":      audio,
		"isFinal":    true,
	}); err != nil {
		errCh <- err
		return
	}
	if waitForClientClose {
		for {
			if err := readElevenLabsClientWebsocketFrame(reader); err != nil {
				break
			}
		}
	}
	errCh <- nil
}

func runElevenLabsTTSSilentWebsocketServer(conn net.Conn, errCh chan<- error) {
	defer conn.Close()
	reader := bufio.NewReader(conn)
	req, err := http.ReadRequest(reader)
	if err != nil {
		errCh <- err
		return
	}
	if _, err := fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", elevenLabsTestAcceptKey(req.Header.Get("Sec-WebSocket-Key"))); err != nil {
		errCh <- err
		return
	}
	if _, err := readElevenLabsClientWebsocketJSONFrame(reader); err != nil {
		errCh <- err
		return
	}
	if _, err := readElevenLabsClientWebsocketJSONFrame(reader); err != nil {
		errCh <- err
		return
	}
	for {
		if err := readElevenLabsClientWebsocketFrame(reader); err != nil {
			errCh <- nil
			return
		}
	}
}

func runElevenLabsTTSFinalPCMWebsocketServer(conn net.Conn, errCh chan<- error) {
	defer conn.Close()
	reader := bufio.NewReader(conn)
	req, err := http.ReadRequest(reader)
	if err != nil {
		errCh <- err
		return
	}
	if _, err := fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", elevenLabsTestAcceptKey(req.Header.Get("Sec-WebSocket-Key"))); err != nil {
		errCh <- err
		return
	}
	init, err := readElevenLabsClientWebsocketJSONFrame(reader)
	if err != nil {
		errCh <- err
		return
	}
	text, err := readElevenLabsClientWebsocketJSONFrame(reader)
	if err != nil {
		errCh <- err
		return
	}
	contextID, _ := init["context_id"].(string)
	if textContextID, _ := text["context_id"].(string); textContextID != "" {
		contextID = textContextID
	}
	if contextID == "" {
		errCh <- errors.New("missing context_id in client packets")
		return
	}
	if err := writeElevenLabsServerWebsocketJSONFrame(conn, map[string]any{
		"context_id": contextID,
		"audio":      base64.StdEncoding.EncodeToString([]byte{1, 0, 2, 0}),
		"isFinal":    true,
	}); err != nil {
		errCh <- err
		return
	}
	if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		errCh <- err
		return
	}
	_ = readElevenLabsClientWebsocketFrame(reader)
	errCh <- nil
}

func runElevenLabsTTSFinalAlignmentWebsocketServer(conn net.Conn, errCh chan<- error) {
	defer conn.Close()
	reader := bufio.NewReader(conn)
	req, err := http.ReadRequest(reader)
	if err != nil {
		errCh <- err
		return
	}
	if _, err := fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", elevenLabsTestAcceptKey(req.Header.Get("Sec-WebSocket-Key"))); err != nil {
		errCh <- err
		return
	}
	init, err := readElevenLabsClientWebsocketJSONFrame(reader)
	if err != nil {
		errCh <- err
		return
	}
	text, err := readElevenLabsClientWebsocketJSONFrame(reader)
	if err != nil {
		errCh <- err
		return
	}
	contextID, _ := init["context_id"].(string)
	if textContextID, _ := text["context_id"].(string); textContextID != "" {
		contextID = textContextID
	}
	if contextID == "" {
		errCh <- errors.New("missing context_id in client packets")
		return
	}
	if err := writeElevenLabsServerWebsocketJSONFrame(conn, map[string]any{
		"context_id": contextID,
		"isFinal":    true,
		"normalizedAlignment": map[string]any{
			"chars":             []string{"h", "e", "l", "l", "o"},
			"charsStartTimesMs": []int{0, 10, 20, 30, 40},
			"charsDurationsMs":  []int{10, 10, 10, 10, 10},
			"charStartTimesMs":  []int{0, 10, 20, 30, 40},
			"charDurationsMs":   []int{10, 10, 10, 10, 10},
		},
	}); err != nil {
		errCh <- err
		return
	}
	if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		errCh <- err
		return
	}
	_ = readElevenLabsClientWebsocketFrame(reader)
	errCh <- nil
}

func writeElevenLabsServerWebsocketJSONFrame(w io.Writer, msg map[string]any) error {
	payload, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	return writeElevenLabsServerWebsocketTextFrame(w, payload)
}

func writeElevenLabsServerWebsocketTextFrame(w io.Writer, payload []byte) error {
	return writeElevenLabsServerWebsocketFrame(w, 0x1, payload)
}

func writeElevenLabsServerWebsocketBinaryFrame(w io.Writer, payload []byte) error {
	return writeElevenLabsServerWebsocketFrame(w, 0x2, payload)
}

func writeElevenLabsServerWebsocketFrame(w io.Writer, opcode byte, payload []byte) error {
	if opcode == 0 {
		return errors.New("missing websocket opcode")
	}
	header := []byte{0x81}
	header[0] = 0x80 | opcode
	switch length := len(payload); {
	case length < 126:
		header = append(header, byte(length))
	case length <= 65535:
		header = append(header, 126, byte(length>>8), byte(length))
	default:
		header = append(header, 127, byte(length>>56), byte(length>>48), byte(length>>40), byte(length>>32), byte(length>>24), byte(length>>16), byte(length>>8), byte(length))
	}
	if _, err := w.Write(header); err != nil {
		return err
	}
	_, err := w.Write(payload)
	return err
}

func readElevenLabsClientWebsocketFrame(reader *bufio.Reader) error {
	_, err := readElevenLabsClientWebsocketFramePayload(reader)
	return err
}

func readElevenLabsClientWebsocketJSONFrame(reader *bufio.Reader) (map[string]any, error) {
	payload, err := readElevenLabsClientWebsocketFramePayload(reader)
	if err != nil {
		return nil, err
	}
	var msg map[string]any
	if err := json.Unmarshal(payload, &msg); err != nil {
		return nil, err
	}
	return msg, nil
}

func readElevenLabsClientWebsocketFramePayload(reader *bufio.Reader) ([]byte, error) {
	if _, err := reader.ReadByte(); err != nil {
		return nil, err
	}
	lengthByte, err := reader.ReadByte()
	if err != nil {
		return nil, err
	}
	masked := lengthByte&0x80 != 0
	length := uint64(lengthByte & 0x7f)
	switch length {
	case 126:
		var buf [2]byte
		if _, err := io.ReadFull(reader, buf[:]); err != nil {
			return nil, err
		}
		length = uint64(binary.BigEndian.Uint16(buf[:]))
	case 127:
		var buf [8]byte
		if _, err := io.ReadFull(reader, buf[:]); err != nil {
			return nil, err
		}
		length = binary.BigEndian.Uint64(buf[:])
	}
	var mask [4]byte
	if masked {
		if _, err := io.ReadFull(reader, mask[:]); err != nil {
			return nil, err
		}
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(reader, payload); err != nil {
		return nil, err
	}
	if masked {
		for i := range payload {
			payload[i] ^= mask[i%4]
		}
	}
	return payload, nil
}

func TestElevenLabsSynthesizedAudioUsesConfiguredSampleRate(t *testing.T) {
	resp := elWSResponse{
		Audio: base64.StdEncoding.EncodeToString([]byte{0x01, 0x02}),
	}

	audio, err := elevenLabsSynthesizedAudio(resp, 22050, "pcm_22050")
	if err != nil {
		t.Fatalf("elevenLabsSynthesizedAudio() error = %v", err)
	}
	if audio.Frame.SampleRate != 22050 {
		t.Fatalf("sample rate = %d, want 22050", audio.Frame.SampleRate)
	}
}

func TestElevenLabsSynthesizedAudioDecodesReferenceNoisyBase64(t *testing.T) {
	resp := elWSResponse{
		Audio: "AQIDBA==!!!!",
	}

	audio, err := elevenLabsSynthesizedAudio(resp, 22050, "pcm_22050")
	if err != nil {
		t.Fatalf("elevenLabsSynthesizedAudio() error = %v", err)
	}
	if audio == nil || audio.Frame == nil || !bytes.Equal(audio.Frame.Data, []byte{1, 2, 3, 4}) {
		t.Fatalf("audio = %+v, want decoded PCM frame", audio)
	}
}

func TestElevenLabsTTSAlignmentMapsTimedTranscript(t *testing.T) {
	resp := elWSResponse{
		Audio:   base64.StdEncoding.EncodeToString([]byte{0x01, 0x02}),
		IsFinal: true,
		NormalizedAlignment: &elevenLabsAlignment{
			Chars:            []string{"h", "e", "l", "l", "o", " ", "w", "o", "r", "l", "d"},
			CharStartTimesMs: []int{0, 10, 20, 30, 40, 50, 60, 70, 80, 90, 100},
			CharDurationsMs:  []int{10, 10, 10, 10, 10, 10, 10, 10, 10, 10, 10},
		},
	}

	audio, err := elevenLabsSynthesizedAudio(resp, 22050, "pcm_22050")
	if err != nil {
		t.Fatalf("elevenLabsSynthesizedAudio() error = %v", err)
	}
	if audio.DeltaText != "hello world" {
		t.Fatalf("DeltaText = %q, want hello world", audio.DeltaText)
	}
	if len(audio.TimedTranscript) != 2 {
		t.Fatalf("TimedTranscript = %#v, want two timed words", audio.TimedTranscript)
	}
	if got := audio.TimedTranscript[0]; got.Text != "hello " || got.StartTime != 0 || got.EndTime != 0.06 {
		t.Fatalf("TimedTranscript[0] = %#v, want hello from 0 to 0.06", got)
	}
	if got := audio.TimedTranscript[1]; got.Text != "world" || got.StartTime != 0.06 || got.EndTime != 0.11 {
		t.Fatalf("TimedTranscript[1] = %#v, want world from 0.06 to 0.11", got)
	}
}

func TestElevenLabsTTSAlignmentSplitsCJKTimedTranscriptLikeReference(t *testing.T) {
	resp := elWSResponse{
		Audio:   base64.StdEncoding.EncodeToString([]byte{0x01, 0x02}),
		IsFinal: true,
		Alignment: &elevenLabsAlignment{
			Chars:            []string{"你", "好"},
			CharStartTimesMs: []int{0, 80},
			CharDurationsMs:  []int{80, 90},
		},
	}

	stream := &elevenLabsStream{preferredAlignment: "original"}
	timed := stream.timedTranscriptFromAlignment(resp)
	if len(timed) != 2 {
		t.Fatalf("TimedTranscript = %#v, want one timed entry per CJK character", timed)
	}
	if got := timed[0]; got.Text != "你" || got.StartTime != 0 || got.EndTime != 0.08 {
		t.Fatalf("TimedTranscript[0] = %#v, want first CJK character timing", got)
	}
	if got := timed[1]; got.Text != "好" || got.StartTime != 0.08 || got.EndTime != 0.17 {
		t.Fatalf("TimedTranscript[1] = %#v, want second CJK character timing", got)
	}
}

func TestElevenLabsTTSIgnoresMalformedAlignmentTextLikeReference(t *testing.T) {
	resp := elWSResponse{
		Audio: base64.StdEncoding.EncodeToString([]byte{0x01, 0x02}),
		NormalizedAlignment: &elevenLabsAlignment{
			Chars:            []string{"h", "i"},
			CharStartTimesMs: []int{0},
			CharDurationsMs:  []int{10, 10},
		},
	}

	audio, err := elevenLabsSynthesizedAudio(resp, 22050, "pcm_22050")
	if err != nil {
		t.Fatalf("elevenLabsSynthesizedAudio() error = %v", err)
	}
	if audio.DeltaText != "" {
		t.Fatalf("DeltaText = %q, want empty for malformed alignment", audio.DeltaText)
	}
	if len(audio.TimedTranscript) != 0 {
		t.Fatalf("TimedTranscript = %#v, want none for malformed alignment", audio.TimedTranscript)
	}
}

func TestElevenLabsTTSUsesOriginalAlignmentForCJKReferenceDefault(t *testing.T) {
	if got := elevenLabsDefaultPreferredAlignment("ja"); got != "original" {
		t.Fatalf("default preferred alignment = %q, want original for ja", got)
	}
	if got := elevenLabsDefaultPreferredAlignment("zh-CN"); got != "original" {
		t.Fatalf("default preferred alignment = %q, want original for zh-CN base language", got)
	}
	if got := elevenLabsDefaultPreferredAlignment("cmn-Hans-CN"); got != "original" {
		t.Fatalf("default preferred alignment = %q, want original for cmn-Hans-CN base language", got)
	}
	if got := elevenLabsDefaultPreferredAlignment("en"); got != "normalized" {
		t.Fatalf("default preferred alignment = %q, want normalized for en", got)
	}

	resp := elWSResponse{
		Audio:   base64.StdEncoding.EncodeToString([]byte{0x01, 0x02}),
		IsFinal: true,
		NormalizedAlignment: &elevenLabsAlignment{
			Chars:            []string{"1"},
			CharStartTimesMs: []int{0},
			CharDurationsMs:  []int{10},
		},
		Alignment: &elevenLabsAlignment{
			Chars:            []string{"あ"},
			CharStartTimesMs: []int{20},
			CharDurationsMs:  []int{30},
		},
	}

	stream := &elevenLabsStream{preferredAlignment: "original"}
	timed := stream.timedTranscriptFromAlignment(resp)
	if len(timed) != 1 || timed[0].Text != "あ" || timed[0].StartTime != 0.02 || timed[0].EndTime != 0.05 {
		t.Fatalf("timed transcript = %#v, want original alignment for CJK", timed)
	}
	if got := stream.deltaText(resp); got != "あ" {
		t.Fatalf("delta text = %q, want original alignment text", got)
	}
}

func TestElevenLabsTTSPreferredAlignmentOverrideMatchesReference(t *testing.T) {
	provider, err := NewElevenLabsTTS("test-key", "voice-1", "eleven_turbo_v2_5",
		WithElevenLabsLanguage("en"),
		WithElevenLabsPreferredAlignment("original"),
	)
	if err != nil {
		t.Fatalf("NewElevenLabsTTS() error = %v", err)
	}
	if got := elevenLabsPreferredAlignment(provider.language, provider.preferredAlignment); got != "original" {
		t.Fatalf("preferred alignment = %q, want explicit original", got)
	}

	resp := elWSResponse{
		Audio:   base64.StdEncoding.EncodeToString([]byte{0x01, 0x02}),
		IsFinal: true,
		NormalizedAlignment: &elevenLabsAlignment{
			Chars:            []string{"1"},
			CharStartTimesMs: []int{0},
			CharDurationsMs:  []int{10},
		},
		Alignment: &elevenLabsAlignment{
			Chars:            []string{"a"},
			CharStartTimesMs: []int{20},
			CharDurationsMs:  []int{30},
		},
	}
	stream := &elevenLabsStream{preferredAlignment: elevenLabsPreferredAlignment(provider.language, provider.preferredAlignment)}
	if got := stream.deltaText(resp); got != "a" {
		t.Fatalf("delta text = %q, want original alignment text", got)
	}
}

func TestElevenLabsSynthesizedAudioDecodesReferenceMP3WebsocketAudio(t *testing.T) {
	mp3Data, err := os.ReadFile(filepath.Join("..", "..", "testdata", "audio", "long.mp3"))
	if err != nil {
		t.Fatalf("read mp3 fixture: %v", err)
	}
	resp := elWSResponse{
		Audio: base64.StdEncoding.EncodeToString(mp3Data),
	}

	audio, err := elevenLabsSynthesizedAudio(resp, 22050, "mp3_22050_32")
	if err != nil {
		t.Fatalf("elevenLabsSynthesizedAudio() error = %v", err)
	}
	if audio.Frame.SampleRate != 22050 {
		t.Fatalf("sample rate = %d, want configured mp3 rate 22050", audio.Frame.SampleRate)
	}
	if audio.Frame.NumChannels != 1 {
		t.Fatalf("channels = %d, want reference mono output", audio.Frame.NumChannels)
	}
	if len(audio.Frame.Data) == 0 {
		t.Fatal("decoded frame is empty")
	}
	if got, want := len(audio.Frame.Data), int(audio.Frame.SamplesPerChannel*audio.Frame.NumChannels*2); got != want {
		t.Fatalf("frame byte length = %d, want %d from samples/channels", got, want)
	}
	if bytes.Equal(audio.Frame.Data, mp3Data[:len(audio.Frame.Data)]) {
		t.Fatal("frame data still contains compressed mp3 bytes")
	}
}

func TestElevenLabsSynthesizedAudioDecodesReferenceOpusEncoding(t *testing.T) {
	resp := elWSResponse{
		Audio: elevenLabsOpusFixtureBase64,
	}

	audio, err := elevenLabsSynthesizedAudio(resp, 48000, "opus_48000_64")
	if err != nil {
		t.Fatalf("elevenLabsSynthesizedAudio() error = %v", err)
	}
	if audio == nil || audio.Frame == nil {
		t.Fatalf("elevenLabsSynthesizedAudio() audio = %#v, want decoded Opus PCM frame", audio)
	}
	if audio.Frame.SampleRate != 48000 {
		t.Fatalf("SampleRate = %d, want 48000", audio.Frame.SampleRate)
	}
	if audio.Frame.NumChannels != 1 {
		t.Fatalf("NumChannels = %d, want mono", audio.Frame.NumChannels)
	}
	if len(audio.Frame.Data) == 0 {
		t.Fatal("decoded Opus frame data is empty")
	}
	if got, want := len(audio.Frame.Data), int(audio.Frame.SamplesPerChannel*audio.Frame.NumChannels*2); got != want {
		t.Fatalf("frame byte length = %d, want %d from samples/channels", got, want)
	}
}

func TestElevenLabsChunkedStreamDecodesReferenceOpusResponse(t *testing.T) {
	opusData, err := base64.StdEncoding.DecodeString(elevenLabsOpusFixtureBase64)
	if err != nil {
		t.Fatalf("DecodeString fixture error = %v", err)
	}
	stream := &elevenLabsChunkedStream{
		resp: &http.Response{
			Body: io.NopCloser(bytes.NewReader(opusData)),
		},
		encoding:   "opus_48000_64",
		sampleRate: 48000,
	}
	defer stream.Close()

	var decodedFrames int
	for {
		audio, err := stream.Next()
		if err != nil {
			t.Fatalf("Next() error = %v", err)
		}
		if audio == nil {
			t.Fatal("Next() audio = nil")
		}
		if audio.IsFinal {
			if audio.Frame != nil {
				t.Fatalf("final Next() audio = %#v, want boundary-only final marker", audio)
			}
			break
		}
		if audio.Frame == nil || len(audio.Frame.Data) == 0 {
			t.Fatalf("Next() audio = %#v, want decoded Opus PCM frame", audio)
		}
		if audio.Frame.SampleRate != 48000 || audio.Frame.NumChannels != 1 {
			t.Fatalf("decoded frame format = %d Hz/%d channels, want 48000 Hz mono", audio.Frame.SampleRate, audio.Frame.NumChannels)
		}
		decodedFrames++
	}
	if decodedFrames == 0 {
		t.Fatal("decoded frame count = 0, want Opus audio before final marker")
	}
}

const elevenLabsOpusFixtureBase64 = "T2dnUwACAAAAAAAAAACXynBsAAAAAMy/Wi4BE09wdXNIZWFkAQE4AYC7AAAAAABPZ2dTAAAAAAAAAAAAAJfKcGwBAAAAYQP1NwE+T3B1c1RhZ3MNAAAATGF2ZjU5LjI3LjEwMAEAAAAdAAAAZW5jb2Rlcj1MYXZjNTkuMzcuMTAwIGxpYm9wdXNPZ2dTAAT4BAAAAAAAAJfKcGwCAAAAdYmr1AIDA/j//vj//g=="

func readElevenLabsTTSTestAudio(t *testing.T, audioCh <-chan *tts.SynthesizedAudio, errCh <-chan error) *tts.SynthesizedAudio {
	t.Helper()
	select {
	case err := <-errCh:
		t.Fatalf("stream error = %v", err)
	case audio := <-audioCh:
		return audio
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for synthesized audio")
	}
	return nil
}

type elevenLabsOneFrameDecoder struct {
	frameSent bool
	ended     chan struct{}
	once      sync.Once
}

type elevenLabsInvalidFrameDecoder struct{}

func (d *elevenLabsInvalidFrameDecoder) Push([]byte) {}
func (d *elevenLabsInvalidFrameDecoder) EndInput()   {}
func (d *elevenLabsInvalidFrameDecoder) Close() error {
	return nil
}
func (d *elevenLabsInvalidFrameDecoder) Next() (*model.AudioFrame, error) {
	return &model.AudioFrame{
		Data:              []byte{0x01, 0x00},
		SampleRate:        0,
		NumChannels:       1,
		SamplesPerChannel: 1,
	}, nil
}

func newElevenLabsOneFrameDecoder() *elevenLabsOneFrameDecoder {
	return &elevenLabsOneFrameDecoder{ended: make(chan struct{})}
}

func (d *elevenLabsOneFrameDecoder) Push([]byte) {}

func (d *elevenLabsOneFrameDecoder) EndInput() {
	d.once.Do(func() { close(d.ended) })
}

func (d *elevenLabsOneFrameDecoder) Next() (*model.AudioFrame, error) {
	if !d.frameSent {
		d.frameSent = true
		return &model.AudioFrame{
			Data:              []byte{0x01, 0x00},
			SampleRate:        22050,
			NumChannels:       1,
			SamplesPerChannel: 1,
		}, nil
	}
	<-d.ended
	return nil, errors.New("decoder closed")
}

func (d *elevenLabsOneFrameDecoder) Close() error {
	d.EndInput()
	return nil
}

type elevenLabsRoundTripFunc func(*http.Request) (*http.Response, error)

func (f elevenLabsRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type elevenLabsErrReader struct {
	err error
}

func (r elevenLabsErrReader) Read([]byte) (int, error) {
	return 0, r.err
}

func (r elevenLabsErrReader) Close() error {
	return nil
}

type elevenLabsReadOnceEOFBody struct {
	data []byte
	read bool
}

type elevenLabsChunkBody struct {
	chunks [][]byte
}

func (b *elevenLabsChunkBody) Read(p []byte) (int, error) {
	if len(b.chunks) == 0 {
		return 0, io.EOF
	}
	chunk := b.chunks[0]
	b.chunks = b.chunks[1:]
	return copy(p, chunk), nil
}

func (b *elevenLabsChunkBody) Close() error {
	return nil
}

func (b *elevenLabsReadOnceEOFBody) Read(p []byte) (int, error) {
	if b.read {
		return 0, io.EOF
	}
	b.read = true
	return copy(p, b.data), io.EOF
}

func (b *elevenLabsReadOnceEOFBody) Close() error {
	return nil
}

type elevenLabsBlockingEOFBody struct {
	data    []byte
	read    bool
	closeCh chan struct{}
	once    sync.Once
}

func newElevenLabsBlockingEOFBody(data []byte) *elevenLabsBlockingEOFBody {
	return &elevenLabsBlockingEOFBody{
		data:    data,
		closeCh: make(chan struct{}),
	}
}

func (b *elevenLabsBlockingEOFBody) Read(p []byte) (int, error) {
	if !b.read {
		b.read = true
		return copy(p, b.data), nil
	}
	<-b.closeCh
	return 0, io.EOF
}

func (b *elevenLabsBlockingEOFBody) Close() error {
	b.once.Do(func() { close(b.closeCh) })
	return nil
}

type elevenLabsCloseCountBody struct {
	*strings.Reader
	closeCount int
}

func (b *elevenLabsCloseCountBody) Close() error {
	b.closeCount++
	if b.closeCount > 1 {
		return errors.New("closed twice")
	}
	return nil
}

func TestElevenLabsTTSStreamDoesNotEmitProviderBaselineMetricsOnFinalMarker(t *testing.T) {
	serverErr := make(chan error, 1)
	clientConn, serverConn := net.Pipe()
	go runElevenLabsTTSFinalPCMWebsocketServer(serverConn, serverErr)

	oldDialer := websocket.DefaultDialer
	websocket.DefaultDialer = &websocket.Dialer{
		NetDialContext: func(context.Context, string, string) (net.Conn, error) {
			return clientConn, nil
		},
		Proxy: nil,
	}
	t.Cleanup(func() { websocket.DefaultDialer = oldDialer })

	provider, err := NewTTS("test-key", "voice-1", "eleven_turbo_v2_5",
		WithElevenLabsBaseURL("ws://eleven.test/v1"),
		WithElevenLabsEncoding("pcm_8000"),
	)
	if err != nil {
		t.Fatalf("NewTTS() error = %v", err)
	}

	var mu sync.Mutex
	var collected []*telemetry.TTSMetrics
	unsubscribe := provider.OnMetricsCollected(func(m *telemetry.TTSMetrics) {
		mu.Lock()
		defer mu.Unlock()
		collected = append(collected, m)
	})
	defer unsubscribe()

	stream, err := provider.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream() error = %v", err)
	}
	defer stream.Close()
	const pushed = "hello there. Tail"
	if err := stream.PushText(pushed); err != nil {
		t.Fatalf("PushText error = %v", err)
	}
	if err := stream.Flush(); err != nil {
		t.Fatalf("Flush error = %v", err)
	}
	audioFrames := 0
	sawFinal := false
	for {
		audio, err := stream.Next()
		if err != nil {
			if !errors.Is(err, io.EOF) {
				t.Fatalf("Next() error = %v", err)
			}
			break
		}
		if audio == nil {
			continue
		}
		if audio.Frame != nil {
			audioFrames++
			if audio.Frame.SampleRate != 8000 || audio.Frame.NumChannels != 1 {
				t.Fatalf("audio format = %d Hz/%d channels, want 8000 Hz/1 channel", audio.Frame.SampleRate, audio.Frame.NumChannels)
			}
			if len(audio.Frame.Data) == 0 {
				t.Fatal("audio frame data is empty")
			}
		}
		if audio.IsFinal {
			sawFinal = true
			break
		}
	}
	if audioFrames == 0 {
		t.Fatal("stream produced no audio frames")
	}
	if !sawFinal {
		t.Fatal("stream produced no final marker")
	}
	if err := stream.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(collected) != 0 {
		t.Fatalf("provider emitted baseline TTS metrics %#v", collected)
	}
	if err := provider.Close(); err != nil {
		t.Fatalf("provider Close() error = %v", err)
	}
	if err := <-serverErr; err != nil {
		t.Fatalf("test websocket server error: %v", err)
	}
}

func TestElevenLabsTTSStreamDoesNotEmitProviderBaselineMetricsOnEarlyClose(t *testing.T) {
	serverErr := make(chan error, 1)
	clientConn, serverConn := net.Pipe()
	go runElevenLabsTTSSilentWebsocketServer(serverConn, serverErr)

	oldDialer := websocket.DefaultDialer
	websocket.DefaultDialer = &websocket.Dialer{
		NetDialContext: func(context.Context, string, string) (net.Conn, error) {
			return clientConn, nil
		},
		Proxy: nil,
	}
	t.Cleanup(func() { websocket.DefaultDialer = oldDialer })

	provider, err := NewTTS("test-key", "voice-1", "eleven_turbo_v2_5",
		WithElevenLabsBaseURL("ws://eleven.test/v1"),
		WithElevenLabsEncoding("pcm_8000"),
	)
	if err != nil {
		t.Fatalf("NewTTS() error = %v", err)
	}

	var mu sync.Mutex
	var collected []*telemetry.TTSMetrics
	unsubscribe := provider.OnMetricsCollected(func(m *telemetry.TTSMetrics) {
		mu.Lock()
		defer mu.Unlock()
		collected = append(collected, m)
	})
	defer unsubscribe()

	// A stream that never receives text must not report at all.
	idle, err := provider.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream() error = %v", err)
	}
	if err := idle.Close(); err != nil {
		t.Fatalf("idle Close() error = %v", err)
	}
	mu.Lock()
	idleCount := len(collected)
	mu.Unlock()
	if idleCount != 0 {
		t.Fatalf("collected %d TTSMetrics for an idle stream, want 0", idleCount)
	}

	stream, err := provider.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream() error = %v", err)
	}
	if err := stream.PushText("interrupted mid sentence"); err != nil {
		t.Fatalf("PushText error = %v", err)
	}
	if err := stream.Flush(); err != nil {
		t.Fatalf("Flush error = %v", err)
	}
	// Barge-in: the agent closes before ElevenLabs ever sends isFinal.
	if err := stream.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	audio, err := stream.Next()
	if audio != nil || !errors.Is(err, io.EOF) {
		t.Fatalf("Next() after early close = (%#v, %v), want nil io.EOF", audio, err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(collected) != 0 {
		t.Fatalf("provider emitted baseline TTS metrics %#v", collected)
	}
	if err := provider.Close(); err != nil {
		t.Fatalf("provider Close() error = %v", err)
	}
	if err := <-serverErr; err != nil {
		t.Fatalf("test websocket server error: %v", err)
	}
}

type elevenLabsDialogueTestServer struct {
	server   *httptest.Server
	urls     chan *url.URL
	conns    chan *websocket.Conn
	messages chan map[string]any
}

func newElevenLabsDialogueTestServer(t *testing.T) *elevenLabsDialogueTestServer {
	t.Helper()
	s := &elevenLabsDialogueTestServer{
		urls:     make(chan *url.URL, 16),
		conns:    make(chan *websocket.Conn, 16),
		messages: make(chan map[string]any, 256),
	}
	upgrader := websocket.Upgrader{}
	s.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		s.urls <- r.URL
		s.conns <- conn
		for {
			var msg map[string]any
			if err := conn.ReadJSON(&msg); err != nil {
				return
			}
			s.messages <- msg
		}
	}))
	t.Cleanup(s.server.Close)
	return s
}

func (s *elevenLabsDialogueTestServer) baseURL() string {
	return s.server.URL + "/v1"
}

func waitElevenLabsDialogueMessage(t *testing.T, messages <-chan map[string]any, match func(map[string]any) bool) map[string]any {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		select {
		case msg := <-messages:
			if match(msg) {
				return msg
			}
		case <-deadline:
			t.Fatal("timed out waiting for ElevenLabs dialogue websocket message")
			return nil
		}
	}
}

func assertElevenLabsJSONEqual(t *testing.T, got any, want string) {
	t.Helper()
	gotJSON, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal got: %v", err)
	}
	var wantValue any
	if err := json.Unmarshal([]byte(want), &wantValue); err != nil {
		t.Fatalf("unmarshal want: %v", err)
	}
	wantJSON, _ := json.Marshal(wantValue)
	if string(gotJSON) != string(wantJSON) {
		t.Fatalf("payload = %s, want %s", gotJSON, wantJSON)
	}
}

func setElevenLabsDialogueKeepAliveInterval(t *testing.T, interval time.Duration) {
	t.Helper()
	old := elevenLabsDialogueKeepAliveInterval
	elevenLabsDialogueKeepAliveInterval = interval
	t.Cleanup(func() { elevenLabsDialogueKeepAliveInterval = old })
}

func setElevenLabsPrewarmRetryDelays(t *testing.T, initial time.Duration, max time.Duration) {
	t.Helper()
	oldInitial, oldMax := elevenLabsPrewarmRetryDelay, elevenLabsPrewarmMaxRetryDelay
	elevenLabsPrewarmRetryDelay, elevenLabsPrewarmMaxRetryDelay = initial, max
	t.Cleanup(func() {
		elevenLabsPrewarmRetryDelay, elevenLabsPrewarmMaxRetryDelay = oldInitial, oldMax
	})
}

func elevenLabsDialogueAlignment(t *testing.T, raw string) *elevenLabsAlignment {
	t.Helper()
	var alignment elevenLabsAlignment
	if err := json.Unmarshal([]byte(raw), &alignment); err != nil {
		t.Fatalf("unmarshal alignment: %v", err)
	}
	return &alignment
}

func TestElevenLabsIsDialogueModelMatchesReference(t *testing.T) {
	cases := map[string]bool{
		"eleven_v3":                true,
		"eleven_v3_conversational": true,
		"eleven_v4":                true,
		"eleven_v4_turbo":          true,
		"eleven_turbo_v2_5":        false,
		"eleven_flash_v2_5":        false,
	}
	for model, want := range cases {
		if got := isElevenLabsDialogueModel(model); got != want {
			t.Errorf("isElevenLabsDialogueModel(%q) = %v, want %v", model, got, want)
		}
	}
}

func TestElevenLabsDialogueStreamURLOmitsRegularTTSOnlyParamsLikeReference(t *testing.T) {
	provider, err := NewTTS("test-key", "voice-1", "eleven_v3_conversational",
		WithElevenLabsEnableSSMLParsing(true),
		WithElevenLabsChunkLengthSchedule([]int{80, 120}),
		WithElevenLabsApplyLanguageTextNormalization(true),
		WithElevenLabsLanguage("id-ID"),
	)
	if err != nil {
		t.Fatalf("NewTTS() error = %v", err)
	}

	streamURL := buildElevenLabsStreamURL(provider)
	parsed, err := url.Parse(streamURL)
	if err != nil {
		t.Fatalf("parse stream url: %v", err)
	}
	if parsed.Scheme != "wss" || parsed.Path != "/v1/text-to-dialogue/multi-stream-input" {
		t.Fatalf("stream url = %q, want wss text-to-dialogue multi-stream-input", streamURL)
	}
	if strings.Contains(streamURL, "voice-1") {
		t.Fatalf("stream url = %q, want voice only in the context registration", streamURL)
	}
	query := parsed.Query()
	want := map[string]string{
		"model_id":                 "eleven_v3_conversational",
		"output_format":            "mp3_22050_32",
		"language_code":            "id",
		"enable_logging":           "true",
		"apply_text_normalization": "auto",
		"sync_alignment":           "true",
	}
	for key, value := range want {
		if query.Get(key) != value {
			t.Errorf("%s = %q, want %q", key, query.Get(key), value)
		}
	}
	for _, key := range []string{"enable_ssml_parsing", "inactivity_timeout", "auto_mode", "apply_language_text_normalization"} {
		if query.Has(key) {
			t.Errorf("stream url has %s, want regular-TTS-only param omitted", key)
		}
	}
}

func TestElevenLabsDialogueSynthesizeRequestMatchesReference(t *testing.T) {
	provider, err := NewTTS("test-key", "voice-1", "eleven_v3_conversational",
		WithElevenLabsStreamingLatency(3),
		WithElevenLabsLanguage("id-ID"),
		WithElevenLabsPronunciationDictionaries([]ElevenLabsPronunciationDictionaryLocator{
			{PronunciationDictionaryID: "dict-1", VersionID: "v1"},
		}),
	)
	if err != nil {
		t.Fatalf("NewTTS() error = %v", err)
	}

	apiURL, body := buildElevenLabsSynthesizeRequest(provider, "hello there")
	if !strings.HasPrefix(apiURL, defaultElevenLabsBaseURL+"/text-to-dialogue/stream?") {
		t.Fatalf("synthesize url = %q, want text-to-dialogue stream endpoint", apiURL)
	}
	if strings.Contains(apiURL, "voice-1") || strings.Contains(apiURL, "optimize_streaming_latency") {
		t.Fatalf("synthesize url = %q, want no voice id or streaming latency", apiURL)
	}
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("unmarshal body: %v", err)
	}
	assertElevenLabsJSONEqual(t, payload, `{
		"inputs": [{"text": "hello there", "voice_id": "voice-1"}],
		"model_id": "eleven_v3_conversational",
		"apply_text_normalization": "auto",
		"language_code": "id",
		"pronunciation_dictionary_locators": [{"pronunciation_dictionary_id": "dict-1", "version_id": "v1"}]
	}`)
}

func TestElevenLabsDialogueSynthesizeRequestKeepsOnlyStabilityLikeReference(t *testing.T) {
	provider, err := NewTTS("test-key", "voice-1", "eleven_v3_conversational",
		WithElevenLabsVoiceSettings(ElevenLabsVoiceSettings{Stability: 0.5, SimilarityBoost: 0.75}),
	)
	if err != nil {
		t.Fatalf("NewTTS() error = %v", err)
	}

	_, body := buildElevenLabsSynthesizeRequest(provider, "hello there")
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("unmarshal body: %v", err)
	}
	assertElevenLabsJSONEqual(t, payload["settings"], `{"stability": 0.5}`)
	if _, ok := payload["voice_settings"]; ok {
		t.Fatalf("body = %s, want settings instead of voice_settings", body)
	}
}

func TestElevenLabsDialogueIgnoredOptionsMatchReference(t *testing.T) {
	provider, err := NewTTS("test-key", "voice-1", "eleven_v3_conversational",
		WithElevenLabsVoiceSettings(ElevenLabsVoiceSettings{Stability: 0.5, SimilarityBoost: 0.75}),
		WithElevenLabsChunkLengthSchedule([]int{80}),
		WithElevenLabsStreamingLatency(2),
		WithElevenLabsEnableSSMLParsing(true),
		WithElevenLabsApplyLanguageTextNormalization(true),
	)
	if err != nil {
		t.Fatalf("NewTTS() error = %v", err)
	}
	got := strings.Join(elevenLabsDialogueIgnoredOptions(provider), ",")
	want := "chunk_length_schedule,streaming_latency,enable_ssml_parsing,apply_language_text_normalization,voice_settings.similarity_boost"
	if got != want {
		t.Fatalf("ignored options = %q, want %q", got, want)
	}

	regular, err := NewTTS("test-key", "voice-1", "eleven_flash_v2_5", WithElevenLabsChunkLengthSchedule([]int{80}))
	if err != nil {
		t.Fatalf("NewTTS() error = %v", err)
	}
	if ignored := elevenLabsDialogueIgnoredOptions(regular); len(ignored) != 0 {
		t.Fatalf("regular model ignored options = %v, want none", ignored)
	}
}

func TestElevenLabsDialogueStreamSendsReferenceContextProtocol(t *testing.T) {
	srv := newElevenLabsDialogueTestServer(t)
	provider, err := NewTTS("test-key", "voice-1", "eleven_v4_turbo",
		WithElevenLabsBaseURL(srv.baseURL()),
		WithElevenLabsAutoMode(true),
		WithElevenLabsChunkLengthSchedule([]int{80, 120}),
		WithElevenLabsVoiceSettings(ElevenLabsVoiceSettings{Stability: 0.5, SimilarityBoost: 0.75}),
		WithElevenLabsPronunciationDictionaries([]ElevenLabsPronunciationDictionaryLocator{
			{PronunciationDictionaryID: "dict-1", VersionID: "v1"},
		}),
	)
	if err != nil {
		t.Fatalf("NewTTS() error = %v", err)
	}
	defer provider.Close()

	stream, err := provider.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream() error = %v", err)
	}
	defer stream.Close()
	if err := stream.PushText("Hello there."); err != nil {
		t.Fatalf("PushText() error = %v", err)
	}
	if err := endElevenLabsTestInput(stream); err != nil {
		t.Fatalf("EndInput() error = %v", err)
	}

	handshake := receiveElevenLabsTestValue(t, srv.urls)
	if handshake.Path != "/v1/text-to-dialogue/multi-stream-input" || handshake.Query().Get("model_id") != "eleven_v4_turbo" {
		t.Fatalf("handshake url = %q, want dialogue multi-stream-input for eleven_v4_turbo", handshake.String())
	}

	init := readElevenLabsTTSStreamMessage(t, srv.messages)
	contextID, _ := init["context_id"].(string)
	if contextID == "" {
		t.Fatalf("init = %#v, want context_id", init)
	}
	assertElevenLabsJSONEqual(t, init, `{
		"context_id": "`+contextID+`",
		"voices": ["voice-1"],
		"voice_settings": {"stability": 0.5},
		"pronunciation_dictionary_locators": [{"pronunciation_dictionary_id": "dict-1", "version_id": "v1"}]
	}`)
	assertElevenLabsJSONEqual(t, readElevenLabsTTSStreamMessage(t, srv.messages), `{
		"context_id": "`+contextID+`",
		"inputs": [{"text": "Hello there. ", "voice_id": "voice-1"}],
		"flush": true
	}`)
	assertElevenLabsJSONEqual(t, readElevenLabsTTSStreamMessage(t, srv.messages), `{
		"context_id": "`+contextID+`",
		"inputs": [{"text": "", "voice_id": "voice-1"}],
		"flush": true
	}`)
	assertElevenLabsJSONEqual(t, readElevenLabsTTSStreamMessage(t, srv.messages), `{
		"context_id": "`+contextID+`",
		"close_context": true
	}`)
}

func TestElevenLabsDialogueStreamSendsKeepAliveForIdleContextLikeReference(t *testing.T) {
	setElevenLabsDialogueKeepAliveInterval(t, 50*time.Millisecond)
	srv := newElevenLabsDialogueTestServer(t)
	provider, err := NewTTS("test-key", "voice-1", "eleven_v4_turbo", WithElevenLabsBaseURL(srv.baseURL()))
	if err != nil {
		t.Fatalf("NewTTS() error = %v", err)
	}
	defer provider.Close()

	stream, err := provider.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream() error = %v", err)
	}
	defer stream.Close()
	if err := stream.PushText("Hello there, how are you today? Still thinking"); err != nil {
		t.Fatalf("PushText() error = %v", err)
	}

	init := readElevenLabsTTSStreamMessage(t, srv.messages)
	contextID := init["context_id"]
	waitElevenLabsDialogueMessage(t, srv.messages, func(msg map[string]any) bool {
		return msg["context_id"] == contextID && msg["keep_alive"] == true
	})
}

func TestElevenLabsDialogueStreamKeepsIdleContextAliveDuringOtherTrafficLikeReference(t *testing.T) {
	setElevenLabsDialogueKeepAliveInterval(t, 50*time.Millisecond)
	srv := newElevenLabsDialogueTestServer(t)
	provider, err := NewTTS("test-key", "voice-1", "eleven_v4_turbo", WithElevenLabsBaseURL(srv.baseURL()))
	if err != nil {
		t.Fatalf("NewTTS() error = %v", err)
	}
	defer provider.Close()

	idle, err := provider.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream() error = %v", err)
	}
	defer idle.Close()
	if err := idle.PushText("Hello there, how are you today? Still"); err != nil {
		t.Fatalf("idle PushText() error = %v", err)
	}
	idleContextID := readElevenLabsTTSStreamMessage(t, srv.messages)["context_id"]

	busy, err := provider.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream() error = %v", err)
	}
	defer busy.Close()
	for i := 0; i < 20; i++ {
		if err := busy.PushText("This busy sentence is long enough to send. "); err != nil {
			t.Fatalf("busy PushText() error = %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}

	waitElevenLabsDialogueMessage(t, srv.messages, func(msg map[string]any) bool {
		return msg["context_id"] == idleContextID && msg["keep_alive"] == true
	})
}

func TestElevenLabsDialogueStreamStopsKeepAliveOnceContextClosesLikeReference(t *testing.T) {
	setElevenLabsDialogueKeepAliveInterval(t, 50*time.Millisecond)
	srv := newElevenLabsDialogueTestServer(t)
	provider, err := NewTTS("test-key", "voice-1", "eleven_v4_turbo", WithElevenLabsBaseURL(srv.baseURL()))
	if err != nil {
		t.Fatalf("NewTTS() error = %v", err)
	}
	defer provider.Close()

	stream, err := provider.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream() error = %v", err)
	}
	defer stream.Close()
	if err := stream.PushText("Hello there."); err != nil {
		t.Fatalf("PushText() error = %v", err)
	}
	if err := endElevenLabsTestInput(stream); err != nil {
		t.Fatalf("EndInput() error = %v", err)
	}
	contextID := readElevenLabsTTSStreamMessage(t, srv.messages)["context_id"]
	waitElevenLabsDialogueMessage(t, srv.messages, func(msg map[string]any) bool {
		return msg["context_id"] == contextID && msg["close_context"] == true
	})

	deadline := time.After(200 * time.Millisecond)
	for {
		select {
		case msg := <-srv.messages:
			if msg["keep_alive"] == true {
				t.Fatalf("keep_alive sent after close_context: %#v", msg)
			}
		case <-deadline:
			return
		}
	}
}

func TestElevenLabsDialogueStreamOffsetsChunkRelativeAlignmentLikeReference(t *testing.T) {
	srv := newElevenLabsDialogueTestServer(t)
	provider, err := NewTTS("test-key", "voice-1", "eleven_v4_turbo",
		WithElevenLabsBaseURL(srv.baseURL()),
		WithElevenLabsEncoding("pcm_24000"),
	)
	if err != nil {
		t.Fatalf("NewTTS() error = %v", err)
	}
	defer provider.Close()

	stream, err := provider.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream() error = %v", err)
	}
	defer stream.Close()
	if err := stream.PushText("hi there you."); err != nil {
		t.Fatalf("PushText() error = %v", err)
	}
	if err := endElevenLabsTestInput(stream); err != nil {
		t.Fatalf("EndInput() error = %v", err)
	}
	contextID := readElevenLabsTTSStreamMessage(t, srv.messages)["context_id"]
	conn := receiveElevenLabsTestValue(t, srv.conns)

	pcm := func(ms int) string {
		return base64.StdEncoding.EncodeToString(make([]byte, 2*24000*ms/1000))
	}
	chunk := func(text string, audioMs int) map[string]any {
		starts := make([]int, len(text))
		durations := make([]int, len(text))
		chars := make([]string, len(text))
		for i := range text {
			starts[i] = i * 100
			durations[i] = 100
			chars[i] = string(text[i])
		}
		return map[string]any{
			"context_id": contextID,
			"audio":      pcm(audioMs),
			"alignment": map[string]any{
				"chars":               chars,
				"char_start_times_ms": starts,
				"char_durations_ms":   durations,
			},
		}
	}
	for _, msg := range []map[string]any{
		{"context_id": contextID, "audio": pcm(500)},
		chunk("hi there ", 900),
		chunk("you ", 400),
		{"context_id": contextID, "is_final": true},
	} {
		if err := conn.WriteJSON(msg); err != nil {
			t.Fatalf("server WriteJSON() error = %v", err)
		}
	}

	var words []tts.TimedString
	for {
		audio, err := stream.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Next() error = %v", err)
		}
		words = append(words, audio.TimedTranscript...)
		if audio.IsFinal {
			break
		}
	}
	want := []tts.TimedString{
		{Text: "hi ", StartTime: 0.5, EndTime: 0.8},
		{Text: "there ", StartTime: 0.8, EndTime: 1.4},
		{Text: "you ", StartTime: 1.4, EndTime: 1.8},
	}
	if len(words) != len(want) {
		t.Fatalf("timed words = %#v, want %#v", words, want)
	}
	for i := range want {
		if words[i].Text != want[i].Text || math.Abs(words[i].StartTime-want[i].StartTime) > 1e-9 || math.Abs(words[i].EndTime-want[i].EndTime) > 1e-9 {
			t.Fatalf("timed word %d = %#v, want %#v", i, words[i], want[i])
		}
	}
}

func elevenLabsTestOggPage(granule int64, payload []byte) []byte {
	segments := make([]byte, 0, len(payload)/255+1)
	for i := 0; i < len(payload)/255; i++ {
		segments = append(segments, 255)
	}
	segments = append(segments, byte(len(payload)%255))
	page := []byte("OggS\x00\x00")
	page = binary.LittleEndian.AppendUint64(page, uint64(granule))
	page = append(page, make([]byte, 12)...)
	page = append(page, byte(len(segments)))
	page = append(page, segments...)
	return append(page, payload...)
}

func TestElevenLabsDialogueClockAdvancesLikeReference(t *testing.T) {
	var clock elevenLabsDialogueClock
	clock.advance("pcm_24000", 24000, make([]byte, 2*24000/2), nil)
	if clock.offsetMs != 500 {
		t.Fatalf("pcm offset = %v, want 500", clock.offsetMs)
	}
	clock.advance("pcm_24000", 24000, nil, nil)
	if clock.offsetMs != 500 {
		t.Fatalf("offset after empty audio = %v, want unchanged 500", clock.offsetMs)
	}

	clock = elevenLabsDialogueClock{}
	clock.advance("mp3_22050_32", 22050, make([]byte, 4000), nil)
	if clock.offsetMs != 1000 {
		t.Fatalf("constant bitrate mp3 offset = %v, want 1000", clock.offsetMs)
	}

	clock = elevenLabsDialogueClock{}
	clock.advance("ulaw_8000", 8000, []byte{1}, elevenLabsDialogueAlignment(t, `{"chars":["a","b"],"char_start_times_ms":[0,100],"char_durations_ms":[100,150]}`))
	if clock.offsetMs != 250 {
		t.Fatalf("alignment span offset = %v, want 250", clock.offsetMs)
	}

	header := append(elevenLabsTestOggPage(0, append([]byte("OpusHead"), make([]byte, 11)...)), elevenLabsTestOggPage(0, append([]byte("OpusTags"), make([]byte, 8)...))...)
	first := append(header, elevenLabsTestOggPage(24000, make([]byte, 300))...)
	second := elevenLabsTestOggPage(24000+43200, make([]byte, 900))
	hiThere := elevenLabsDialogueAlignment(t, `{"chars":["h","i"," ","t","h","e","r","e"," "],"char_start_times_ms":[0,100,200,300,400,500,600,700,800],"char_durations_ms":[100,100,100,100,100,100,100,100,100]}`)

	clock = elevenLabsDialogueClock{}
	steps := []struct {
		audio     []byte
		alignment *elevenLabsAlignment
		want      float64
	}{
		{first, nil, 500},
		{second[:400], hiThere, 1400},
		{second[400:], nil, 1400},
		{elevenLabsTestOggPage(67200+19200, make([]byte, 400)), elevenLabsDialogueAlignment(t, `{"chars":["y","o","u"," "],"char_start_times_ms":[0,100,200,300],"char_durations_ms":[100,100,100,100]}`), 1800},
	}
	for i, step := range steps {
		clock.advance("opus_48000_32", 48000, step.audio, step.alignment)
		if clock.offsetMs != step.want {
			t.Fatalf("opus step %d offset = %v, want %v", i, clock.offsetMs, step.want)
		}
	}
}

func TestElevenLabsTTSPrewarmOpensConnectionLikeReference(t *testing.T) {
	srv := newElevenLabsDialogueTestServer(t)
	provider, err := NewTTS("test-key", "voice-1", "eleven_flash_v2_5", WithElevenLabsBaseURL(srv.baseURL()))
	if err != nil {
		t.Fatalf("NewTTS() error = %v", err)
	}
	defer provider.Close()

	provider.Prewarm()
	select {
	case handshake := <-srv.urls:
		if handshake.Path != "/v1/text-to-speech/voice-1/multi-stream-input" {
			t.Fatalf("prewarm handshake path = %q, want regular multi-stream-input", handshake.Path)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Prewarm() did not open the websocket connection")
	}

	stream, err := provider.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream() error = %v", err)
	}
	defer stream.Close()
	if err := stream.PushText("Hello there."); err != nil {
		t.Fatalf("PushText() error = %v", err)
	}
	if err := endElevenLabsTestInput(stream); err != nil {
		t.Fatalf("EndInput() error = %v", err)
	}
	readElevenLabsTTSStreamMessage(t, srv.messages)
	select {
	case handshake := <-srv.urls:
		t.Fatalf("Stream() opened a second connection %q, want prewarmed connection reused", handshake.String())
	case <-time.After(100 * time.Millisecond):
	}
}

func TestElevenLabsDialoguePrewarmReconnectsWhenIdleSocketClosesLikeReference(t *testing.T) {
	setElevenLabsPrewarmRetryDelays(t, 20*time.Millisecond, 100*time.Millisecond)
	srv := newElevenLabsDialogueTestServer(t)
	provider, err := NewTTS("test-key", "voice-1", "eleven_v4", WithElevenLabsBaseURL(srv.baseURL()))
	if err != nil {
		t.Fatalf("NewTTS() error = %v", err)
	}
	defer provider.Close()

	provider.Prewarm()
	receiveElevenLabsTestValue(t, srv.urls)
	first := receiveElevenLabsTestValue(t, srv.conns)
	time.Sleep(50 * time.Millisecond)
	_ = first.Close()

	select {
	case handshake := <-srv.urls:
		if handshake.Path != "/v1/text-to-dialogue/multi-stream-input" {
			t.Fatalf("reconnect handshake path = %q, want dialogue multi-stream-input", handshake.Path)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Prewarm() did not reconnect after the idle dialogue socket closed")
	}
}

func TestElevenLabsTTSPrewarmStopsOnNonRetryableHandshakeErrorLikeReference(t *testing.T) {
	setElevenLabsPrewarmRetryDelays(t, 10*time.Millisecond, 40*time.Millisecond)
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	}))
	defer server.Close()

	provider, err := NewTTS("test-key", "voice-1", "eleven_v4", WithElevenLabsBaseURL(server.URL+"/v1"))
	if err != nil {
		t.Fatalf("NewTTS() error = %v", err)
	}
	defer provider.Close()

	provider.Prewarm()
	deadline := time.Now().Add(2 * time.Second)
	for attempts.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(150 * time.Millisecond)
	if got := attempts.Load(); got != 1 {
		t.Fatalf("prewarm attempts = %d, want 1 after non-retryable 401", got)
	}
}

func TestElevenLabsTTSPrewarmRetriesWithExponentialBackoffLikeReference(t *testing.T) {
	setElevenLabsPrewarmRetryDelays(t, 20*time.Millisecond, time.Second)
	var mu sync.Mutex
	var attemptTimes []time.Time
	upgrader := websocket.Upgrader{}
	upgraded := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		attemptTimes = append(attemptTimes, time.Now())
		attempt := len(attemptTimes)
		mu.Unlock()
		if attempt <= 3 {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		upgraded <- struct{}{}
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer server.Close()

	provider, err := NewTTS("test-key", "voice-1", "eleven_flash_v2_5", WithElevenLabsBaseURL(server.URL+"/v1"))
	if err != nil {
		t.Fatalf("NewTTS() error = %v", err)
	}
	defer provider.Close()

	provider.Prewarm()
	select {
	case <-upgraded:
	case <-time.After(3 * time.Second):
		t.Fatal("Prewarm() did not connect after retryable failures")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(attemptTimes) != 4 {
		t.Fatalf("prewarm attempts = %d, want 4", len(attemptTimes))
	}
	for i, minGap := range []time.Duration{20 * time.Millisecond, 40 * time.Millisecond, 80 * time.Millisecond} {
		if gap := attemptTimes[i+1].Sub(attemptTimes[i]); gap < minGap {
			t.Fatalf("retry gap %d = %v, want at least %v", i, gap, minGap)
		}
	}
}

func TestElevenLabsTTSStreamReturnsAPIStatusErrorOnHandshakeRejectionLikeReference(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	}))
	defer server.Close()

	provider, err := NewTTS("test-key", "voice-1", "eleven_v4_turbo", WithElevenLabsBaseURL(server.URL+"/v1"))
	if err != nil {
		t.Fatalf("NewTTS() error = %v", err)
	}
	defer provider.Close()

	stream, err := provider.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream() error = %v", err)
	}
	defer stream.Close()
	pushErr := stream.PushText("Hello there. Next")

	var statusErr *llm.APIStatusError
	if !errors.As(pushErr, &statusErr) {
		_, nextErr := stream.Next()
		if !errors.As(nextErr, &statusErr) {
			t.Fatalf("PushText error = %v, Next error = %v, want APIStatusError", pushErr, nextErr)
		}
	}
	if statusErr.StatusCode != http.StatusUnauthorized || statusErr.Retryable {
		t.Fatalf("status error = %#v, want non-retryable 401", statusErr)
	}
}

func receiveElevenLabsTestValue[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for ElevenLabs test server")
		var zero T
		return zero
	}
}

func TestElevenLabsDialoguePrewarmBacksOffWhenSocketClosesImmediately(t *testing.T) {
	setElevenLabsPrewarmRetryDelays(t, 50*time.Millisecond, 200*time.Millisecond)
	var handshakes atomic.Int32
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		handshakes.Add(1)
		_ = conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.ClosePolicyViolation, "Invalid API key"))
		_ = conn.Close()
	}))
	defer server.Close()

	provider, err := NewTTS("test-key", "voice-1", "eleven_v4_turbo", WithElevenLabsBaseURL(server.URL+"/v1"))
	if err != nil {
		t.Fatalf("NewTTS() error = %v", err)
	}
	defer provider.Close()

	provider.Prewarm()
	time.Sleep(400 * time.Millisecond)
	if got := handshakes.Load(); got > 6 {
		t.Fatalf("prewarm handshakes in 400ms = %d, want backoff instead of an immediate reconnect loop", got)
	}
}

func TestElevenLabsVoiceParametersReachEveryRequest(t *testing.T) {
	settings := WithElevenLabsVoiceSettings(ElevenLabsVoiceSettings{Stability: 0.5, SimilarityBoost: 0.75})
	parameters := WithElevenLabsVoiceParameters(map[string]any{"stability": 0.2, "future_key": map[string]any{"level": 3}})
	for _, tc := range []struct {
		name    string
		model   string
		restKey string
		opts    []TTSOption
		want    string
	}{
		{"regular", "eleven_turbo_v2_5", "voice_settings", []TTSOption{parameters, settings}, `{"stability": 0.2, "similarity_boost": 0.75, "future_key": {"level": 3}}`},
		{"regular without voice settings", "eleven_turbo_v2_5", "voice_settings", []TTSOption{parameters}, `{"stability": 0.2, "future_key": {"level": 3}}`},
		{"dialogue", "eleven_v4_turbo", "settings", []TTSOption{settings, parameters}, `{"stability": 0.2, "future_key": {"level": 3}}`},
		{"dialogue without voice settings", "eleven_v4_turbo", "settings", []TTSOption{WithElevenLabsVoiceParameters(map[string]any{"clone_strength": 0.7})}, `{"clone_strength": 0.7}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newElevenLabsDialogueTestServer(t)
			provider, err := NewTTS("test-key", "voice-1", tc.model, append([]TTSOption{WithElevenLabsBaseURL(srv.baseURL())}, tc.opts...)...)
			if err != nil {
				t.Fatalf("NewTTS() error = %v", err)
			}
			defer provider.Close()

			_, body := buildElevenLabsSynthesizeRequest(provider, "hello")
			var payload map[string]any
			if err := json.Unmarshal(body, &payload); err != nil {
				t.Fatalf("decode body: %v", err)
			}
			rest, _ := payload[tc.restKey].(map[string]any)
			assertElevenLabsJSONEqual(t, rest, tc.want)

			stream, err := provider.Stream(context.Background())
			if err != nil {
				t.Fatalf("Stream() error = %v", err)
			}
			defer stream.Close()
			if err := stream.PushText("Hello there. "); err != nil {
				t.Fatalf("PushText() error = %v", err)
			}
			if err := stream.Flush(); err != nil {
				t.Fatalf("Flush() error = %v", err)
			}
			init, _ := readElevenLabsTTSStreamMessage(t, srv.messages)["voice_settings"].(map[string]any)
			assertElevenLabsJSONEqual(t, init, tc.want)
		})
	}
}

func TestElevenLabsVoiceParametersChangeConnectionKey(t *testing.T) {
	provider, err := NewTTS("test-key", "voice-1", "eleven_v4_turbo", WithElevenLabsVoiceParameters(map[string]any{"clone_strength": 0.7}))
	if err != nil {
		t.Fatalf("NewTTS() error = %v", err)
	}
	before := provider.connectionKey()
	provider.UpdateOptions(WithElevenLabsVoiceParameters(map[string]any{"clone_strength": 0.3}))
	if provider.connectionKey() == before {
		t.Fatal("connection key unchanged after voice parameters update")
	}
}

func TestElevenLabsTTSPushDuringRefusedHandshakeReturnsStatusError(t *testing.T) {
	pushing := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-pushing
		time.Sleep(100 * time.Millisecond)
		http.Error(w, "invalid api key", http.StatusUnauthorized)
	}))
	defer server.Close()

	provider, err := NewTTS("test-key", "voice", "eleven_turbo_v2_5", WithElevenLabsBaseURL(server.URL))
	if err != nil {
		t.Fatalf("NewTTS() error = %v", err)
	}
	defer provider.Close()
	stream, err := provider.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream() error = %v", err)
	}
	defer func() { go stream.Close() }()

	result := make(chan error, 1)
	go func() {
		close(pushing)
		_ = stream.PushText("Hello there. How are you today? ")
		_ = stream.Flush()
		_, err := stream.Next()
		result <- err
	}()

	select {
	case err := <-result:
		var statusErr *llm.APIStatusError
		if !errors.As(err, &statusErr) || statusErr.StatusCode != http.StatusUnauthorized {
			t.Fatalf("Next() error = %T %v, want APIStatusError 401", err, err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("push during a refused handshake never returned")
	}
}
