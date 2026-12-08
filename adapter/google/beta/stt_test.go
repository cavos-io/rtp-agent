package beta

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cavos-io/rtp-agent/core/audio/model"
	"github.com/cavos-io/rtp-agent/core/llm"
	"github.com/cavos-io/rtp-agent/core/stt"
	"github.com/gorilla/websocket"
	"google.golang.org/genai"
)

func TestGeminiParsesWireVoiceActivity(t *testing.T) {
	msg, err := parseServerMessage([]byte(`{"voiceActivity":{"type":"ACTIVITY_START","audioOffset":"7.120s"}}`))
	if err != nil || msg.VoiceActivity == nil || msg.VoiceActivity.VoiceActivityType != genai.VoiceActivityTypeActivityStart || msg.VoiceActivity.AudioOffset != 7120*time.Millisecond {
		t.Fatalf("voice activity = %+v, err %v", msg.VoiceActivity, err)
	}
	msg, err = parseServerMessage([]byte(`{"serverContent":{"interimInputTranscription":{"text":"halo"}}}`))
	if err != nil || msg.VoiceActivity != nil || msg.ServerContent.InterimInputTranscription.Text != "halo" {
		t.Fatalf("message = %+v, err %v", msg, err)
	}
	if _, err = parseServerMessage([]byte(`{"error":{"code":403}}`)); err == nil {
		t.Fatal("error message must fail")
	}
}

// Reference: refs/agents/livekit-plugins/livekit-plugins-google/livekit/plugins/google/beta/gemini_stt.py
// and refs/agents/livekit-agents/livekit/agents/stt/stt.py at 31c6026df14eebb71975c16ca6a422ce68644b71.
func TestGeminiReferenceLifecycle(t *testing.T) {
	received := make(chan map[string]any, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-goog-api-key") != "test-key" {
			t.Error("missing API key")
		}
		c, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		var setup map[string]any
		if c.ReadJSON(&setup) != nil {
			return
		}
		received <- setup
		_ = c.WriteJSON(map[string]any{"setupComplete": map[string]any{}})
		for {
			var msg map[string]any
			if c.ReadJSON(&msg) != nil {
				return
			}
			received <- msg
			input := msg["realtimeInput"].(map[string]any)
			if input["audioStreamEnd"] == true {
				_ = c.WriteJSON(map[string]any{"serverContent": map[string]any{"inputTranscription": map[string]any{"text": " final tail ", "languageCode": "id-ID"}, "turnComplete": true}})
				return
			}
			_ = c.WriteJSON(map[string]any{"serverContent": map[string]any{
				"interimInputTranscription": map[string]any{"text": "partial", "languageCode": "id-ID"},
				"inputTranscription":        map[string]any{"text": "first final"},
			}})
		}
	}))
	defer server.Close()
	p, err := NewSTT("test-key", WithSTTLanguage("id-ID"), WithSTTCustomVocabulary([]string{"Cavos"}))
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	p.endpoint = "ws" + strings.TrimPrefix(server.URL, "http")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	s, err := p.Stream(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	setup := <-received
	raw, _ := json.Marshal(setup)
	if !strings.Contains(string(raw), `"customVocabulary":["Cavos"]`) || !strings.Contains(string(raw), `"languageCodes":["id-ID"]`) || !strings.Contains(string(raw), `"responseModalities":["TEXT"]`) {
		t.Fatalf("setup: %s", raw)
	}
	if err := s.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := s.PushFrame(&model.AudioFrame{Data: []byte{0, 0}, SampleRate: 16000, NumChannels: 1, SamplesPerChannel: 1}); err != nil {
		t.Fatal(err)
	}
	msg := <-received
	if msg["realtimeInput"].(map[string]any)["audio"] == nil {
		t.Fatalf("Flush sent a wire message: %v", msg)
	}
	for i, want := range []string{"partial", "first final"} {
		ev, err := s.Next()
		if err != nil {
			t.Fatal(err)
		}
		if ev.Alternatives[0].Text != want || ev.Alternatives[0].Language != "id-ID" {
			t.Fatalf("event %d: %+v", i, ev)
		}
		if i == 0 && ev.Type != stt.SpeechEventInterimTranscript {
			t.Fatal(ev.Type)
		}
	}
	expectEndOfSpeech(t, s)
	if err := s.(stt.InputEnding).EndInput(); err != nil {
		t.Fatal(err)
	}
	ev, err := s.Next()
	if err != nil || ev.Alternatives[0].Text != "final tail" {
		t.Fatalf("tail: %+v %v", ev, err)
	}
	expectEndOfSpeech(t, s)
	if _, err = s.Next(); err != io.EOF {
		t.Fatalf("end: %v", err)
	}
	if err = s.Flush(); err == nil {
		t.Fatal("flush after end accepted")
	}
}

func TestGeminiDefaultsAndUnsupportedRecognize(t *testing.T) {
	p, err := NewSTT("key")
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if p.Model() != "gemini-3.5-transcribe-live" || p.InputSampleRate() != 16000 || p.Provider() != "google" {
		t.Fatal("defaults")
	}
	if c := p.Capabilities(); !c.Streaming || !c.InterimResults || c.OfflineRecognize || c.Diarization || c.AlignedTranscript != "" {
		t.Fatalf("%+v", c)
	}
	if _, err = p.Recognize(context.Background(), nil, ""); err == nil {
		t.Fatal("offline accepted")
	}
}

func TestGeminiSetupCancellation(t *testing.T) {
	connected := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, e := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if e != nil {
			return
		}
		defer c.Close()
		close(connected)
		for {
			if _, _, e = c.ReadMessage(); e != nil {
				return
			}
		}
	}))
	defer server.Close()
	p, e := NewSTT("key", WithSTTConnectOptions(llm.APIConnectOptions{Timeout: time.Second}))
	if e != nil {
		t.Fatal(e)
	}
	defer p.Close()
	p.endpoint = "ws" + strings.TrimPrefix(server.URL, "http")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s, e := p.Stream(ctx, "")
	if e != nil {
		t.Fatal(e)
	}
	<-connected
	cancel()
	done := make(chan struct{})
	go func() { _ = s.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("setup cancellation blocked")
	}
}

func fakeLive(t *testing.T, handler func(*websocket.Conn), opts ...STTOption) *STT {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, e := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if e != nil {
			return
		}
		defer c.Close()
		var setup map[string]any
		if c.ReadJSON(&setup) != nil {
			return
		}
		if c.WriteJSON(map[string]any{"setupComplete": map[string]any{}}) != nil {
			return
		}
		handler(c)
	}))
	t.Cleanup(server.Close)
	opts = append([]STTOption{WithSTTConnectOptions(llm.APIConnectOptions{MaxRetry: 1, Timeout: time.Second, RetryInterval: time.Millisecond})}, opts...)
	p, e := NewSTT("key", opts...)
	if e != nil {
		t.Fatal(e)
	}
	p.endpoint = "ws" + strings.TrimPrefix(server.URL, "http")
	t.Cleanup(func() { _ = p.Close() })
	return p
}
func streamForTest(t *testing.T, p *STT) stt.RecognizeStream {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	t.Cleanup(cancel)
	s, e := p.Stream(ctx, "")
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestGeminiInterimOnlyAndMultipleTurns(t *testing.T) {
	p := fakeLive(t, func(c *websocket.Conn) {
		for _, sc := range []map[string]any{
			{"interimInputTranscription": map[string]any{"text": "hel"}},
			{"interimInputTranscription": map[string]any{"text": "hello", "languageCode": "id-ID"}},
			{"turnComplete": true},
			{"inputTranscription": map[string]any{"text": "next"}, "turnComplete": true},
		} {
			_ = c.WriteJSON(map[string]any{"serverContent": sc})
		}
		_ = c.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(1000, ""))
	})
	s := streamForTest(t, p)
	want := []struct {
		kind stt.SpeechEventType
		text string
	}{
		{stt.SpeechEventInterimTranscript, "hel"},
		{stt.SpeechEventInterimTranscript, "hello"},
		{stt.SpeechEventFinalTranscript, "hello"},
		{stt.SpeechEventEndOfSpeech, ""},
		{stt.SpeechEventFinalTranscript, "next"},
		{stt.SpeechEventEndOfSpeech, ""},
	}
	for i, w := range want {
		ev, e := s.Next()
		if e != nil {
			t.Fatal(e)
		}
		if ev.Type != w.kind {
			t.Fatalf("%d: type %s, want %s", i, ev.Type, w.kind)
		}
		if w.kind == stt.SpeechEventEndOfSpeech {
			continue
		}
		if ev.Alternatives[0].Text != w.text {
			t.Fatalf("%d: %+v", i, ev)
		}
		if i == 4 && ev.Alternatives[0].Language != "en-US" {
			t.Fatal("language did not reset")
		}
	}
	if _, e := s.Next(); e != io.EOF {
		t.Fatal(e)
	}
}

func TestGeminiVoiceActivityEvents(t *testing.T) {
	script := func(c *websocket.Conn) {
		for _, m := range []map[string]any{
			{"voiceActivity": map[string]any{"type": "ACTIVITY_START", "audioOffset": "0s"}},
			{"serverContent": map[string]any{"interimInputTranscription": map[string]any{"text": "halo"}}},
			{"voiceActivity": map[string]any{"type": "ACTIVITY_END", "audioOffset": "1s"}},
			{"serverContent": map[string]any{"inputTranscription": map[string]any{"text": "halo"}}},
			{"voiceActivity": map[string]any{"type": "ACTIVITY_START", "audioOffset": "2s"}},
			{"voiceActivity": map[string]any{"type": "ACTIVITY_END", "audioOffset": "3s"}},
		} {
			_ = c.WriteJSON(m)
		}
		_ = c.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(1000, ""))
	}
	for name, tc := range map[string]struct {
		enabled bool
		want    []stt.SpeechEventType
	}{
		"enabled": {true, []stt.SpeechEventType{
			stt.SpeechEventStartOfSpeech, stt.SpeechEventInterimTranscript, stt.SpeechEventFinalTranscript, stt.SpeechEventEndOfSpeech,
			stt.SpeechEventStartOfSpeech, stt.SpeechEventEndOfSpeech,
		}},
		"disabled": {false, []stt.SpeechEventType{
			stt.SpeechEventInterimTranscript, stt.SpeechEventFinalTranscript, stt.SpeechEventEndOfSpeech,
		}},
	} {
		t.Run(name, func(t *testing.T) {
			p := fakeLive(t, script)
			WithSTTVoiceActivity(tc.enabled)(p)
			if !p.Capabilities().ManualFlush {
				t.Fatal("manual flush must be available independently of voice activity reporting")
			}
			s := streamForTest(t, p)
			for i, kind := range tc.want {
				ev, err := s.Next()
				if err != nil {
					t.Fatalf("%d: %v", i, err)
				}
				if ev.Type != kind {
					t.Fatalf("%d: type %s, want %s", i, ev.Type, kind)
				}
				if kind == stt.SpeechEventStartOfSpeech && (ev.SpeechStartTime == nil || *ev.SpeechStartTime <= 0) {
					t.Fatalf("%d: start of speech without a start time: %+v", i, ev)
				}
			}
			if _, err := s.Next(); err != io.EOF {
				t.Fatalf("extra event or error: %v", err)
			}
		})
	}
}

func TestGeminiDeclaresManualFlush(t *testing.T) {
	p, err := NewSTT("key")
	if err != nil {
		t.Fatal(err)
	}
	if !p.Capabilities().ManualFlush {
		t.Fatal("Gemini must advertise manual flush by default")
	}
}

func TestGeminiFinalizesPendingInterimWhenServerCloses(t *testing.T) {
	p := fakeLive(t, func(c *websocket.Conn) {
		_ = c.WriteJSON(map[string]any{"serverContent": map[string]any{"interimInputTranscription": map[string]any{"text": "jadi gini mbak"}}})
		_ = c.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(1000, ""))
	})
	expectPendingFinalized(t, streamForTest(t, p), "jadi gini mbak")
}

func TestGeminiFinalizesPendingInterimWhenInputEnds(t *testing.T) {
	p := fakeLive(t, func(c *websocket.Conn) {
		_ = c.WriteJSON(map[string]any{"serverContent": map[string]any{"interimInputTranscription": map[string]any{"text": "orang tua saya sakit"}}})
		for {
			var msg map[string]any
			if c.ReadJSON(&msg) != nil {
				return
			}
			if msg["realtimeInput"].(map[string]any)["audioStreamEnd"] == true {
				_ = c.WriteJSON(map[string]any{"serverContent": map[string]any{"inputTranscription": map[string]any{"finished": true}}})
				return
			}
		}
	})
	s := streamForTest(t, p)
	if ev, e := s.Next(); e != nil || ev.Type != stt.SpeechEventInterimTranscript {
		t.Fatalf("%+v %v", ev, e)
	}
	if e := s.(stt.InputEnding).EndInput(); e != nil {
		t.Fatal(e)
	}
	expectPendingFinalized(t, s, "orang tua saya sakit")
}

func expectEndOfSpeech(t *testing.T, s stt.RecognizeStream) {
	t.Helper()
	if ev, err := s.Next(); err != nil || ev.Type != stt.SpeechEventEndOfSpeech {
		t.Fatalf("want end of speech after final: %+v %v", ev, err)
	}
}

func expectPendingFinalized(t *testing.T, s stt.RecognizeStream, text string) {
	t.Helper()
	var got []stt.SpeechEventType
	for {
		ev, e := s.Next()
		if e == io.EOF {
			break
		}
		if e != nil {
			t.Fatal(e)
		}
		got = append(got, ev.Type)
		if ev.Type == stt.SpeechEventFinalTranscript && ev.Alternatives[0].Text != text {
			t.Fatalf("final %q, want %q", ev.Alternatives[0].Text, text)
		}
	}
	n := len(got)
	if n < 2 || got[n-2] != stt.SpeechEventFinalTranscript || got[n-1] != stt.SpeechEventEndOfSpeech {
		t.Fatalf("events %v, want pending interim finalized then end of speech", got)
	}
}

func TestGeminiFinalizationTimeout(t *testing.T) {
	p := fakeLive(t, func(c *websocket.Conn) {
		for {
			if _, _, e := c.ReadMessage(); e != nil {
				return
			}
		}
	})
	p.finalizeTimeout = 20 * time.Millisecond
	s := streamForTest(t, p)
	if e := s.(stt.InputEnding).EndInput(); e != nil {
		t.Fatal(e)
	}
	if _, e := s.Next(); e != io.EOF {
		t.Fatalf("silent end: %v", e)
	}
}

func TestGeminiFinalizationWithBlockedConsumer(t *testing.T) {
	p := fakeLive(t, func(c *websocket.Conn) {
		for {
			var msg map[string]any
			if c.ReadJSON(&msg) != nil {
				return
			}
			if msg["realtimeInput"].(map[string]any)["audioStreamEnd"] == true {
				for i := 0; i < 100; i++ {
					if c.WriteJSON(map[string]any{"serverContent": map[string]any{"inputTranscription": map[string]any{"text": "final"}}}) != nil {
						return
					}
				}
			}
		}
	})
	p.finalizeTimeout = 20 * time.Millisecond
	s := streamForTest(t, p).(*recognizeStream)
	if e := s.EndInput(); e != nil {
		t.Fatal(e)
	}
	select {
	case <-s.done:
	case <-time.After(time.Second):
		t.Fatal("finalization blocked on consumer")
	}
}

func TestGeminiRetryAndSanitizedErrors(t *testing.T) {
	var attempts atomic.Int32
	p := fakeLive(t, func(c *websocket.Conn) {
		if attempts.Add(1) == 1 {
			_ = c.WriteJSON(map[string]any{"goAway": map[string]any{"timeLeft": "0s"}})
			_ = c.WriteJSON(map[string]any{"serverContent": map[string]any{"inputTranscription": map[string]any{"text": "before close"}}})
			_ = c.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(1008, "session duration private transcript"))
			return
		}
		_ = c.WriteJSON(map[string]any{"serverContent": map[string]any{"inputTranscription": map[string]any{"text": "after reconnect"}}})
		_ = c.WriteJSON(map[string]any{"error": map[string]any{"code": 401, "message": "secret audio private transcript"}})
	})
	s := streamForTest(t, p)
	for _, want := range []string{"before close", "after reconnect"} {
		ev, e := s.Next()
		if e != nil || ev.Alternatives[0].Text != want {
			t.Fatalf("%+v %v", ev, e)
		}
		expectEndOfSpeech(t, s)
	}
	_, e := s.Next()
	var status *llm.APIStatusError
	if !errors.As(e, &status) || status.StatusCode != 401 || status.Retryable || strings.Contains(e.Error(), "private") || status.Body != nil {
		t.Fatalf("unsafe/wrong error: %v", e)
	}
	if attempts.Load() != 2 {
		t.Fatal(attempts.Load())
	}
}

func TestGeminiRetryExhaustion(t *testing.T) {
	var attempts atomic.Int32
	p := fakeLive(t, func(c *websocket.Conn) {
		attempts.Add(1)
		_ = c.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(1011, "private"))
	})
	s := streamForTest(t, p)
	if _, e := s.Next(); e == nil || strings.Contains(e.Error(), "private") {
		t.Fatal(e)
	}
	if attempts.Load() != 2 {
		t.Fatalf("attempts=%d", attempts.Load())
	}
}

func TestGeminiResamplerFlushAndInputValidation(t *testing.T) {
	inputs := make(chan map[string]any, 8)
	p := fakeLive(t, func(c *websocket.Conn) {
		for {
			var msg map[string]any
			if c.ReadJSON(&msg) != nil {
				return
			}
			inputs <- msg
		}
	})
	s := streamForTest(t, p)
	f := &model.AudioFrame{Data: []byte{1, 0}, SampleRate: 8000, NumChannels: 1, SamplesPerChannel: 1}
	if e := s.PushFrame(f); e != nil {
		t.Fatal(e)
	}
	if e := s.Flush(); e != nil {
		t.Fatal(e)
	}
	if e := s.(stt.InputEnding).EndInput(); e != nil {
		t.Fatal(e)
	}
	var pcm []byte
	for {
		select {
		case msg := <-inputs:
			in := msg["realtimeInput"].(map[string]any)
			if in["audioStreamEnd"] == true {
				if len(pcm) != 4 {
					t.Fatalf("resampler tail lost: %d", len(pcm))
				}
				if e := s.PushFrame(f); e == nil {
					t.Fatal("input after end")
				}
				return
			}
			a := in["audio"].(map[string]any)
			if a["mimeType"] != "audio/pcm;rate=16000" {
				t.Fatal(a)
			}
			b, e := base64.StdEncoding.DecodeString(a["data"].(string))
			if e != nil {
				t.Fatal(e)
			}
			pcm = append(pcm, b...)
		case <-time.After(time.Second):
			t.Fatal("audio not sent")
		}
	}
}

func TestGeminiOptionsAndAuthentication(t *testing.T) {
	t.Setenv("GOOGLE_API_KEY", "google")
	t.Setenv("GEMINI_API_KEY", "gemini")
	p, e := NewSTT("", WithSTTLanguageCodes([]string{}))
	if e != nil {
		t.Fatal(e)
	}
	if p.apiKey != "google" {
		t.Fatal("key precedence")
	}
	s := &recognizeStream{owner: p, language: "id-ID"}
	if len(s.setup().Setup.InputAudioTranscription.LanguageCodes) != 0 {
		t.Fatal("empty codes must enable detection")
	}
	p, e = NewSTT("explicit", WithSTTLanguageCodes([]string{"en-US", "id-ID"}))
	if e != nil {
		t.Fatal(e)
	}
	if p.apiKey != "explicit" {
		t.Fatal("explicit key ignored")
	}
	if _, e = NewSTT("key", WithSTTCustomVocabulary(make([]string, 1001))); e == nil {
		t.Fatal("vocabulary limit")
	}
	if _, e = NewSTT("key", WithSTTSampleRate(0)); e == nil {
		t.Fatal("zero rate")
	}
}

func TestGeminiSetupTimeoutExhaustsRetryBudget(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, e := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if e != nil {
			return
		}
		defer c.Close()
		attempts.Add(1)
		for {
			if _, _, e = c.ReadMessage(); e != nil {
				return
			}
		}
	}))
	defer server.Close()
	p, e := NewSTT("key", WithSTTConnectOptions(llm.APIConnectOptions{MaxRetry: 1, Timeout: 20 * time.Millisecond}))
	if e != nil {
		t.Fatal(e)
	}
	defer p.Close()
	p.endpoint = "ws" + strings.TrimPrefix(server.URL, "http")
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	s, e := p.Stream(ctx, "")
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	_, e = s.Next()
	if e == nil || e == io.EOF || attempts.Load() != 2 {
		t.Fatalf("setup retry budget not honored: error=%v attempts=%d", e, attempts.Load())
	}
}

func TestGeminiCancellationUnblocksInputBackpressure(t *testing.T) {
	p, err := NewSTT("key")
	if err != nil {
		t.Fatal(err)
	}
	// A stream with no consumer deterministically fills the bounded input queue.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &recognizeStream{owner: p, ctx: ctx, cancel: cancel, input: make(chan inputMessage, 1), events: make(chan *stt.SpeechEvent), done: make(chan struct{})}
	f := &model.AudioFrame{Data: []byte{0, 0}, SampleRate: 16000, NumChannels: 1, SamplesPerChannel: 1}
	if err = s.PushFrame(f); err != nil {
		t.Fatal(err)
	}
	blocked := make(chan error, 1)
	go func() { blocked <- s.PushFrame(f) }()
	cancel()
	select {
	case err = <-blocked:
		if err == nil {
			t.Fatal("push after cancellation succeeded")
		}
	case <-time.After(time.Second):
		t.Fatal("blocked push did not cancel")
	}
}

func TestGeminiFrameValidation(t *testing.T) {
	p := fakeLive(t, func(c *websocket.Conn) {
		for {
			if _, _, e := c.ReadMessage(); e != nil {
				return
			}
		}
	})
	s := streamForTest(t, p)
	for _, f := range []*model.AudioFrame{
		{Data: []byte{0}, SampleRate: 16000, NumChannels: 1, SamplesPerChannel: 1},
		{Data: []byte{0, 0, 0, 0}, SampleRate: 16000, NumChannels: 2, SamplesPerChannel: 1},
		{Data: []byte{0, 0}, SampleRate: 0, NumChannels: 1, SamplesPerChannel: 1},
	} {
		if e := s.PushFrame(f); e == nil {
			t.Fatalf("accepted malformed frame: %+v", f)
		}
	}
	f := &model.AudioFrame{Data: []byte{0, 0}, SampleRate: 16000, NumChannels: 1, SamplesPerChannel: 1}
	if e := s.PushFrame(f); e != nil {
		t.Fatal(e)
	}
	f.SampleRate = 8000
	if e := s.PushFrame(f); e == nil {
		t.Fatal("rate change accepted")
	}
	if e := p.Close(); e != nil {
		t.Fatal(e)
	}
	if _, e := p.Stream(context.Background(), ""); e == nil {
		t.Fatal("closed provider accepted stream")
	}
}

func TestGeminiModelRateAndOptionCopies(t *testing.T) {
	codes := []string{"id-ID"}
	vocab := []string{"Cavos"}
	p, e := NewSTT("key", WithSTTModel("models/gemini-3.5-transcribe-live"), WithSTTSampleRate(8000), WithSTTLanguageCodes(codes), WithSTTCustomVocabulary(vocab))
	if e != nil {
		t.Fatal(e)
	}
	defer p.Close()
	codes[0] = "en-US"
	vocab[0] = "changed"
	s := &recognizeStream{owner: p, language: "en-US"}
	setup := s.setup().Setup
	if setup.Model != "models/gemini-3.5-transcribe-live" || p.InputSampleRate() != 8000 || setup.InputAudioTranscription.LanguageCodes[0] != "id-ID" || setup.InputAudioTranscription.CustomVocabulary[0] != "Cavos" {
		t.Fatalf("options: %+v", setup)
	}
}

func speechFrame(amplitude int16) *model.AudioFrame {
	data := make([]byte, 640)
	for i := 0; i < len(data); i += 2 {
		data[i], data[i+1] = byte(amplitude), byte(amplitude>>8)
	}
	return &model.AudioFrame{Data: data, SampleRate: 16000, NumChannels: 1, SamplesPerChannel: 320}
}

func streamEndRecorder(t *testing.T, connections *atomic.Int32, wire chan<- string) func(*websocket.Conn) {
	t.Helper()
	return func(c *websocket.Conn) {
		connections.Add(1)
		for {
			var msg map[string]any
			if c.ReadJSON(&msg) != nil {
				return
			}
			input := msg["realtimeInput"].(map[string]any)
			if input["audioStreamEnd"] == true {
				wire <- "end"
				_ = c.WriteJSON(map[string]any{"serverContent": map[string]any{"inputTranscription": map[string]any{"text": "selesai"}}})
				continue
			}
			wire <- "audio"
		}
	}
}

func nextWire(t *testing.T, wire <-chan string, want string) {
	t.Helper()
	select {
	case got := <-wire:
		if got != want {
			t.Fatalf("wire = %q, want %q", got, want)
		}
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for %s", want)
	}
}
func TestGeminiFlushSendsStreamEndOnSameSession(t *testing.T) {
	var connections atomic.Int32
	wire := make(chan string, 64)
	p := fakeLive(t, streamEndRecorder(t, &connections, wire))
	s := streamForTest(t, p)
	for turn := 1; turn <= 2; turn++ {
		// No audio before the first flush or since the previous boundary.
		if err := stt.FlushTurnBoundary(p, s); err != nil {
			t.Fatal(err)
		}
		if err := s.PushFrame(speechFrame(8000)); err != nil {
			t.Fatal(err)
		}
		if err := stt.FlushTurnBoundary(p, s); err != nil {
			t.Fatal(err)
		}
		nextWire(t, wire, "audio")
		nextWire(t, wire, "end")
		if ev, err := s.Next(); err != nil || ev.Type != stt.SpeechEventFinalTranscript || ev.Alternatives[0].Text != "selesai" {
			t.Fatalf("turn %d final = %+v, err = %v", turn, ev, err)
		}
		expectEndOfSpeech(t, s)
	}
	if n := connections.Load(); n != 1 {
		t.Fatalf("connections = %d, want one session for both turns", n)
	}
	if err := s.(stt.InputEnding).EndInput(); err != nil {
		t.Fatal(err)
	}
	nextWire(t, wire, "end")
	if err := s.Flush(); err == nil {
		t.Fatal("accepted flush after end")
	}
}

func TestGeminiLegacyDelayFlushesBeforeNextAudio(t *testing.T) {
	var connections atomic.Int32
	wire := make(chan string, 8)
	p := fakeLive(t, streamEndRecorder(t, &connections, wire), WithSTTStreamEndOnFlush(time.Hour))
	s := streamForTest(t, p)
	if err := s.PushFrame(speechFrame(8000)); err != nil {
		t.Fatal(err)
	}
	if err := s.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := s.PushFrame(speechFrame(8000)); err != nil {
		t.Fatal(err)
	}
	nextWire(t, wire, "audio")
	nextWire(t, wire, "end")
	nextWire(t, wire, "audio")
}

func TestGeminiTerminalDrainAfterHybridBoundary(t *testing.T) {
	// The server uses the same wire marker for a turn boundary and end of input.
	// Only the latter may finish the reader on a turnComplete response.
	p := fakeLive(t, func(c *websocket.Conn) {
		for _, text := range []string{"first turn", "terminal tail"} {
			var audio, boundary map[string]any
			if err := c.ReadJSON(&audio); err != nil {
				return
			}
			if audio["realtimeInput"].(map[string]any)["audio"] == nil {
				t.Errorf("expected audio before boundary: %v", audio)
				return
			}
			if err := c.ReadJSON(&boundary); err != nil {
				return
			}
			if boundary["realtimeInput"].(map[string]any)["audioStreamEnd"] != true {
				t.Errorf("expected end marker: %v", boundary)
				return
			}
			if err := c.WriteJSON(map[string]any{"serverContent": map[string]any{
				"inputTranscription": map[string]any{"text": text}, "turnComplete": true,
			}}); err != nil {
				return
			}
		}
	})
	stream := streamForTest(t, p)
	for i, text := range []string{"first turn", "terminal tail"} {
		if err := stream.PushFrame(speechFrame(8000)); err != nil {
			t.Fatal(err)
		}
		var err error
		if i == 0 {
			err = stt.FlushTurnBoundary(p, stream)
		} else {
			err = stream.(stt.InputEnding).EndInput()
		}
		if err != nil {
			t.Fatal(err)
		}
		ev, err := stream.Next()
		if err != nil || ev.Type != stt.SpeechEventFinalTranscript || ev.Alternatives[0].Text != text {
			t.Fatalf("final for %q = %+v, err %v", text, ev, err)
		}
		expectEndOfSpeech(t, stream)
	}
	if ev, err := stream.Next(); err != io.EOF {
		t.Fatalf("terminal Next = %+v, %v", ev, err)
	}
}

func TestGeminiSilentFlushCompletion(t *testing.T) {
	for _, afterText := range []bool{false, true} {
		name := "empty turnComplete"
		if afterText {
			name = "previous text turn completes after next flush"
		}
		t.Run(name, func(t *testing.T) {
			readFlush := func(c *websocket.Conn) bool {
				var audio, boundary map[string]any
				if c.ReadJSON(&audio) != nil || c.ReadJSON(&boundary) != nil {
					return false
				}
				if boundary["realtimeInput"].(map[string]any)["audioStreamEnd"] != true {
					t.Errorf("expected audioStreamEnd, got %v", boundary)
					return false
				}
				return true
			}
			p := fakeLive(t, func(c *websocket.Conn) {
				if !readFlush(c) {
					return
				}
				if afterText {
					_ = c.WriteJSON(map[string]any{"serverContent": map[string]any{"inputTranscription": map[string]any{"text": "first"}}})
					if !readFlush(c) {
						return
					}
					_ = c.WriteJSON(map[string]any{"serverContent": map[string]any{"turnComplete": true}})
					// Observable marker between the two turnComplete messages.
					_ = c.WriteJSON(map[string]any{"voiceActivity": map[string]any{"type": "ACTIVITY_START"}})
				}
				_ = c.WriteJSON(map[string]any{"serverContent": map[string]any{"turnComplete": true}})
				_ = c.WriteJSON(map[string]any{"serverContent": map[string]any{"inputTranscription": map[string]any{"text": "later"}}})
				_ = c.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(1000, ""))
			}, WithSTTVoiceActivity(true))
			s := streamForTest(t, p)
			flush := func() {
				t.Helper()
				if err := s.PushFrame(speechFrame(8000)); err != nil {
					t.Fatal(err)
				}
				if err := stt.FlushTurnBoundary(p, s); err != nil {
					t.Fatal(err)
				}
			}
			expect := func(kind stt.SpeechEventType, text string) {
				t.Helper()
				ev, err := s.Next()
				if err != nil || ev.Type != kind {
					t.Fatalf("expected %v, got %+v, %v", kind, ev, err)
				}
				got := ""
				if len(ev.Alternatives) > 0 {
					got = ev.Alternatives[0].Text
				}
				if got != text {
					t.Fatalf("expected %q, got %q", text, got)
				}
			}
			flush()
			if afterText {
				expect(stt.SpeechEventFinalTranscript, "first")
				expectEndOfSpeech(t, s)
				flush()
				expect(stt.SpeechEventStartOfSpeech, "")
			}
			expect(stt.SpeechEventFinalTranscript, "")
			expect(stt.SpeechEventFinalTranscript, "later")
			expectEndOfSpeech(t, s)
		})
	}
}
