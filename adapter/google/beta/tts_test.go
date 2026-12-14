package beta

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/cavos-io/rtp-agent/core/inference"
	"github.com/cavos-io/rtp-agent/core/tts"
	"github.com/cavos-io/rtp-agent/library/telemetry"
)

type geminiTTSTestServer struct {
	*httptest.Server
	mu     sync.Mutex
	paths  []string
	bodies []map[string]any
}

func (s *geminiTTSTestServer) body(i int) map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bodies[i]
}

func newGeminiTTSTestServer(t *testing.T, statuses []int, chunks ...[]byte) *geminiTTSTestServer {
	t.Helper()
	s := &geminiTTSTestServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		s.mu.Lock()
		s.paths = append(s.paths, r.URL.Path)
		s.bodies = append(s.bodies, body)
		attempt := len(s.bodies) - 1
		s.mu.Unlock()
		if attempt < len(statuses) && statuses[attempt] != http.StatusOK {
			w.WriteHeader(statuses[attempt])
			_, _ = fmt.Fprintf(w, `{"error": {"code": %d, "message": "bad parameter", "status": "INVALID_ARGUMENT"}}`, statuses[attempt])
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, chunk := range chunks {
			response := map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"parts": []any{
				map[string]any{"inlineData": map[string]any{"mimeType": "audio/L16;codec=pcm;rate=24000", "data": chunk}},
			}}}}}
			data, _ := json.Marshal(response)
			_, _ = fmt.Fprintf(w, "data: %s\n\n", data)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func readGeminiTTS(t *testing.T, provider *TTS, text string) ([]byte, error) {
	t.Helper()
	stream, err := provider.Synthesize(context.Background(), text)
	if err != nil {
		t.Fatalf("Synthesize error = %v", err)
	}
	defer stream.Close()
	var audio []byte
	for {
		chunk, err := stream.Next()
		if errors.Is(err, io.EOF) {
			return audio, nil
		}
		if err != nil {
			return audio, err
		}
		if chunk.IsFinal {
			continue
		}
		if chunk.Frame.SampleRate != 24000 || chunk.Frame.NumChannels != 1 || int(chunk.Frame.SamplesPerChannel)*2 != len(chunk.Frame.Data) {
			t.Fatalf("frame = %+v, want 24 kHz mono 16-bit", chunk.Frame)
		}
		audio = append(audio, chunk.Frame.Data...)
	}
}

func geminiTTSPart(body map[string]any) map[string]any {
	return body["contents"].([]any)[0].(map[string]any)["parts"].([]any)[0].(map[string]any)
}

func geminiTTSVoiceConfig(body map[string]any) map[string]any {
	return body["generationConfig"].(map[string]any)["speechConfig"].(map[string]any)["voiceConfig"].(map[string]any)
}

func TestNewTTSDefaults(t *testing.T) {
	provider, err := NewTTS("test-key")
	if err != nil {
		t.Fatalf("NewTTS error = %v", err)
	}
	if provider.Capabilities().Streaming || provider.SampleRate() != 24000 || provider.NumChannels() != 1 {
		t.Fatalf("capabilities = %+v, rate %d", provider.Capabilities(), provider.SampleRate())
	}
	if tts.Provider(provider) != "Gemini" || tts.Model(provider) != "gemini-3.8-flash-lite-tts" {
		t.Fatalf("metadata = %q %q", tts.Provider(provider), tts.Model(provider))
	}
	if _, err := NewTTS(""); err == nil {
		t.Fatal("NewTTS without API key succeeded, want error")
	}
}

func TestGeminiTTSSendsTextVoiceAndStyle(t *testing.T) {
	for _, tc := range []struct {
		name      string
		opts      []TTSOption
		wantModel string
		wantVoice map[string]any
		wantStyle any
	}{
		{"defaults", nil, "gemini-3.8-flash-lite-tts", map[string]any{"prebuiltVoiceConfig": map[string]any{"voiceName": "Kore"}}, nil},
		{"built-in voice and style", []TTSOption{WithTTSVoice("Puck"), WithTTSStyle("speaking slowly")}, "gemini-3.8-flash-lite-tts", map[string]any{"prebuiltVoiceConfig": map[string]any{"voiceName": "Puck"}}, "speaking slowly"},
		{"library voice and model", []TTSOption{WithTTSModel("gemini-3.8-flash-tts"), WithTTSVoice("id-id-podcaster-1")}, "gemini-3.8-flash-tts", map[string]any{"voice": "id-id-podcaster-1"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := newGeminiTTSTestServer(t, nil, []byte{1, 2, 3}, []byte{4, 5, 6})
			provider, err := NewTTS("test-key", append([]TTSOption{WithTTSBaseURL(server.URL)}, tc.opts...)...)
			if err != nil {
				t.Fatalf("NewTTS error = %v", err)
			}
			audio, err := readGeminiTTS(t, provider, "halo")
			if err != nil {
				t.Fatalf("read error = %v", err)
			}
			if string(audio) != string([]byte{1, 2, 3, 4, 5, 6}) {
				t.Fatalf("audio = %v, want chunks joined on sample boundaries", audio)
			}
			if !strings.HasSuffix(server.paths[0], "/models/"+tc.wantModel+":streamGenerateContent") {
				t.Fatalf("path = %q", server.paths[0])
			}
			body := server.body(0)
			part := geminiTTSPart(body)
			if part["text"] != "halo" {
				t.Fatalf("text = %q, want the text alone", part["text"])
			}
			var style any
			if metadata, ok := part["speechMetadata"].(map[string]any); ok {
				style = metadata["style"]
			}
			if style != tc.wantStyle {
				t.Fatalf("style = %v, want %v", style, tc.wantStyle)
			}
			if got := geminiTTSVoiceConfig(body); fmt.Sprint(got) != fmt.Sprint(tc.wantVoice) {
				t.Fatalf("voiceConfig = %v, want %v", got, tc.wantVoice)
			}
			if modalities := body["generationConfig"].(map[string]any)["responseModalities"]; fmt.Sprint(modalities) != "[AUDIO]" {
				t.Fatalf("responseModalities = %v", modalities)
			}
		})
	}
}

func TestGeminiTTSMergesParametersButKeepsOwnedFields(t *testing.T) {
	server := newGeminiTTSTestServer(t, nil, []byte{1, 2})
	provider, err := NewTTS("test-key", WithTTSBaseURL(server.URL), WithTTSVoice("Puck"), WithTTSParameters(map[string]any{
		"generationConfig": map[string]any{
			"maxOutputTokens":    1500,
			"responseModalities": []any{"TEXT"},
			"responseFormat":     map[string]any{"audio": map[string]any{"mimeType": "AUDIO_OGG_OPUS"}},
			"speechConfig": map[string]any{
				"languageCode": "id-ID",
				"voiceConfig":  map[string]any{"voice": "id-id-podcaster-1"},
			},
		},
		"serviceTier": "flex",
		"contents":    []any{"replaced"},
	}))
	if err != nil {
		t.Fatalf("NewTTS error = %v", err)
	}
	if _, err := readGeminiTTS(t, provider, "halo"); err != nil {
		t.Fatalf("read error = %v", err)
	}
	body := server.body(0)
	config := body["generationConfig"].(map[string]any)
	if config["maxOutputTokens"] != float64(1500) || body["serviceTier"] != "flex" || config["speechConfig"].(map[string]any)["languageCode"] != "id-ID" {
		t.Fatalf("body = %v, want parameters merged", body)
	}
	if fmt.Sprint(config["responseModalities"]) != "[AUDIO]" || config["responseFormat"] != nil || geminiTTSPart(body)["text"] != "halo" {
		t.Fatalf("body = %v, want owned fields kept", body)
	}
	if got := geminiTTSVoiceConfig(body); fmt.Sprint(got) != "map[prebuiltVoiceConfig:map[voiceName:Puck]]" {
		t.Fatalf("voiceConfig = %v, want configured voice only", got)
	}
}

func TestGeminiTTSRetriesOnceWithoutParametersWhenRejected(t *testing.T) {
	server := newGeminiTTSTestServer(t, []int{http.StatusBadRequest}, []byte{1, 2})
	provider, err := NewTTS("test-key", WithTTSBaseURL(server.URL), WithTTSParameters(map[string]any{"generationConfig": map[string]any{"candidateCount": 2}}))
	if err != nil {
		t.Fatalf("NewTTS error = %v", err)
	}
	audio, err := readGeminiTTS(t, provider, "halo")
	if err != nil || len(audio) != 2 {
		t.Fatalf("audio = %v, err = %v, want audio from the retry", audio, err)
	}
	if len(server.bodies) != 2 {
		t.Fatalf("requests = %d, want 2", len(server.bodies))
	}
	if _, ok := server.body(1)["generationConfig"].(map[string]any)["candidateCount"]; ok {
		t.Fatal("retry still sent parameters")
	}
}

func TestGeminiTTSMapsStatusErrors(t *testing.T) {
	for _, tc := range []struct {
		status    int
		retryable bool
	}{{http.StatusBadRequest, false}, {http.StatusTooManyRequests, true}, {http.StatusInternalServerError, true}} {
		server := newGeminiTTSTestServer(t, []int{tc.status})
		provider, err := NewTTS("test-key", WithTTSBaseURL(server.URL))
		if err != nil {
			t.Fatalf("NewTTS error = %v", err)
		}
		_, err = readGeminiTTS(t, provider, "halo")
		var statusErr *inference.APIStatusError
		if !errors.As(err, &statusErr) || statusErr.StatusCode != tc.status || statusErr.Retryable != tc.retryable {
			t.Fatalf("status %d: error = %#v, want status error retryable=%v", tc.status, err, tc.retryable)
		}
		if len(server.bodies) != 1 {
			t.Fatalf("status %d: requests = %d, want no retry without parameters", tc.status, len(server.bodies))
		}
	}
}

func TestGeminiTTSRejectsSynthesizeAfterClose(t *testing.T) {
	provider, err := NewTTS("test-key")
	if err != nil {
		t.Fatalf("NewTTS error = %v", err)
	}
	if err := provider.Close(); err != nil {
		t.Fatalf("Close error = %v", err)
	}
	if _, err := provider.Synthesize(context.Background(), "halo"); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("Synthesize after Close error = %v, want io.ErrClosedPipe", err)
	}
}

func TestGeminiTTSEmitsTokenUsage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		audio := map[string]any{"content": map[string]any{"parts": []any{
			map[string]any{"inlineData": map[string]any{"mimeType": "audio/L16;codec=pcm;rate=24000", "data": []byte{1, 2}}},
		}}}
		_, _ = fmt.Fprintf(w, "data: %s\n\n", mustJSON(t, map[string]any{"candidates": []any{audio}}))
		_, _ = fmt.Fprintf(w, "data: %s\n\n", mustJSON(t, map[string]any{
			"candidates":    []any{audio},
			"usageMetadata": map[string]any{"promptTokenCount": 7, "candidatesTokenCount": 250, "totalTokenCount": 260},
		}))
	}))
	t.Cleanup(server.Close)
	provider, err := NewTTS("test-key", WithTTSBaseURL(server.URL))
	if err != nil {
		t.Fatalf("NewTTS error = %v", err)
	}
	var mu sync.Mutex
	var got []*telemetry.TTSMetrics
	provider.OnMetricsCollected(func(m *telemetry.TTSMetrics) {
		mu.Lock()
		got = append(got, m)
		mu.Unlock()
	})

	if _, err := readGeminiTTS(t, provider, "halo"); err != nil {
		t.Fatalf("read error = %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 || got[0].InputTokens != 7 || got[0].OutputTokens != 250 || got[0].TotalTokens != 260 || got[0].RequestID == "" {
		t.Fatalf("metrics = %+v, want one with 7 input, 250 output and 260 total tokens and a request id", got)
	}
}

func mustJSON(t *testing.T, value any) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestGeminiTTSKeepsFullUsageWhenLaterChunkIsPartial(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		audio := map[string]any{"content": map[string]any{"parts": []any{
			map[string]any{"inlineData": map[string]any{"mimeType": "audio/L16;codec=pcm;rate=24000", "data": []byte{1, 2}}},
		}}}
		for _, usage := range []map[string]any{
			{"promptTokenCount": 7, "candidatesTokenCount": 250, "totalTokenCount": 260},
			{"promptTokenCount": 7},
		} {
			_, _ = fmt.Fprintf(w, "data: %s\n\n", mustJSON(t, map[string]any{"candidates": []any{audio}, "usageMetadata": usage}))
		}
	}))
	t.Cleanup(server.Close)
	provider, err := NewTTS("test-key", WithTTSBaseURL(server.URL))
	if err != nil {
		t.Fatalf("NewTTS error = %v", err)
	}
	var mu sync.Mutex
	var got []*telemetry.TTSMetrics
	provider.OnMetricsCollected(func(m *telemetry.TTSMetrics) {
		mu.Lock()
		got = append(got, m)
		mu.Unlock()
	})

	if _, err := readGeminiTTS(t, provider, "halo"); err != nil {
		t.Fatalf("read error = %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 || got[0].InputTokens != 7 || got[0].OutputTokens != 250 || got[0].TotalTokens != 260 {
		t.Fatalf("metrics = %+v, want the full 7/250/260 record kept", got)
	}
}
