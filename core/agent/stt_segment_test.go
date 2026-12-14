package agent

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cavos-io/rtp-agent/core/audio/model"
	"github.com/cavos-io/rtp-agent/core/llm"
	"github.com/cavos-io/rtp-agent/core/stt"
	"github.com/cavos-io/rtp-agent/core/vad"
)

type delayedBatchSTT struct {
	nonStreamingPipelineSTT
	requests chan chan batchSTTResult
}

type batchSTTResult struct {
	text string
	err  error
}

func (s *delayedBatchSTT) Recognize(ctx context.Context, _ []*model.AudioFrame, _ string) (*stt.SpeechEvent, error) {
	result := make(chan batchSTTResult, 1)
	s.requests <- result
	select {
	case final := <-result:
		if final.err != nil {
			return nil, final.err
		}
		return &stt.SpeechEvent{Type: stt.SpeechEventFinalTranscript, Alternatives: []stt.SpeechData{{Text: final.text, Language: "id", Confidence: 1}}}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type batchReplyAgent struct {
	turnCompletedAgent
}

func (a *batchReplyAgent) OnUserTurnCompleted(ctx context.Context, _ *llm.ChatContext, msg *llm.ChatMessage) error {
	a.turns <- msg
	_, err := a.GetActivity().Session.Say(ctx, "Halo, ada yang bisa saya bantu hari ini?")
	return err
}

func TestTurnWaitsForBothWhisperSegmentsAfterHalo(t *testing.T) {
	secondClause := "Ada yang bisa saya bantu hari ini?"
	for _, tc := range []struct {
		name                string
		second              batchSTTResult
		firstBeforeBoundary bool
		wantError           error
	}{
		{name: "late finals", second: batchSTTResult{text: secondClause}},
		{name: "prefix already received", second: batchSTTResult{text: secondClause}, firstBeforeBoundary: true},
		{name: "empty second final"},
		{name: "second request failed", second: batchSTTResult{err: errors.New("batch recognition failed")}},
		{name: "second request timed out", wantError: context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				detector := &fakeStreamDetector{}
				provider := &delayedBatchSTT{requests: make(chan chan batchSTTResult, 2)}
				voice := vad.NewSimpleVADWith(vad.WithMinSpeechDuration(.05), vad.WithMinSilenceDuration(.3), vad.WithPrefixPaddingDuration(0))
				adapter := stt.NewStreamAdapter(provider, voice)
				base := &batchReplyAgent{turnCompletedAgent{Agent: NewAgent("test"), turns: make(chan *llm.ChatMessage, 2)}}
				base.VAD, base.STT, base.TurnDetector = voice, adapter, detector
				s := NewAgentSession(base, nil, AgentSessionOptions{MinEndpointingDelay: .25, MaxEndpointingDelay: 2.5})
				replies, sttErrors := s.SpeechCreatedEvents(), s.ErrorEvents()
				pipeline := NewPipelineAgent(voice, adapter, nil, nil, nil)
				s.Assistant = pipeline
				a := NewAgentActivity(base, s)
				s.activity = a
				if err := s.turnStream.configure(a.ctx, detector); err != nil {
					t.Fatal(err)
				}
				s.turnStream.activate(a)
				turnStream := detector.streams[0]
				turnStream.timeout = time.Second
				ctx, cancel := context.WithCancel(t.Context())
				if err := pipeline.Start(ctx, s); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { cancel(); a.Stop(); _ = s.turnStream.close(); synctest.Wait() })
				synctest.Wait()

				feed := func(speech bool) {
					t.Helper()
					data := make([]byte, 3200)
					if speech {
						for i := 1; i < len(data); i += 2 {
							data[i] = 64
						}
					}
					pipeline.OnAudioFrame(ctx, &model.AudioFrame{Data: data, SampleRate: 16000, NumChannels: 1, SamplesPerChannel: 1600})
					<-turnStream.pushed
					synctest.Wait()
					time.Sleep(100 * time.Millisecond)
				}
				pause := func(probability float64) {
					t.Helper()
					for range 3 {
						feed(false)
					}
					call := nextTurnCall(t, turnStream)
					call.reply <- AudioTurnResult{Probability: probability, IsComplete: probability >= .5}
					synctest.Wait()
				}
				start := timeToUnixSeconds(time.Now())
				feed(true)
				pause(.1)
				first := <-provider.requests
				if tc.firstBeforeBoundary {
					first <- batchSTTResult{text: "Halo?"}
					synctest.Wait()
				}
				feed(false)
				feed(true)
				feed(true)
				pause(.98)
				time.Sleep(500 * time.Millisecond)
				if !tc.firstBeforeBoundary {
					first <- batchSTTResult{text: "Halo?"}
				}
				synctest.Wait()
				second := <-provider.requests
				select {
				case msg := <-base.turns:
					t.Fatalf("committed %q while the second Whisper request was still pending", msg.TextContent())
				default:
				}
				if len(replies) != 0 {
					t.Fatal("scheduled speech before the second segment completed")
				}
				wantErr := tc.wantError
				if tc.second.err != nil {
					wantErr = tc.second.err
				}
				if errors.Is(wantErr, context.DeadlineExceeded) {
					time.Sleep(sttTurnDrainTimeout)
				} else {
					second <- tc.second
				}
				synctest.Wait()
				if wantErr != nil {
					select {
					case got := <-sttErrors:
						if !errors.Is(got.Error, wantErr) {
							t.Fatalf("STT error = %v, want %v", got.Error, wantErr)
						}
					default:
						t.Fatal("missing incomplete STT turn error")
					}
					if len(base.turns) != 0 || len(replies) != 0 {
						t.Fatal("replied to an incomplete turn")
					}
					return
				}
				wantText := "Halo?"
				if tc.second.text != "" {
					wantText += " " + tc.second.text
				}
				select {
				case msg := <-base.turns:
					if got := msg.TextContent(); got != wantText {
						t.Fatalf("committed %q, want %q", got, wantText)
					}
				default:
					t.Fatal("no turn committed after both finals arrived")
				}
				if len(base.turns) != 0 {
					t.Fatal("committed more than one turn")
				}
				if len(replies) != 1 {
					t.Fatalf("scheduled %d replies, want one", len(replies))
				}

				data, err := NewSessionReport(s).MarshalJSON()
				if err != nil {
					t.Fatal(err)
				}
				var report struct {
					ChatHistory struct {
						Items []struct {
							Role    string  `json:"role"`
							Created float64 `json:"created_at"`
							Metrics struct {
								Start float64 `json:"started_speaking_at"`
								End   float64 `json:"stopped_speaking_at"`
							} `json:"metrics"`
						} `json:"items"`
					} `json:"chat_history"`
					Events []struct {
						Type       string  `json:"type"`
						Transcript string  `json:"transcript"`
						Start      float64 `json:"speech_start_time"`
						End        float64 `json:"speech_end_time"`
						Created    float64 `json:"created_at"`
					} `json:"events"`
				}
				if err := json.Unmarshal(data, &report); err != nil {
					t.Fatal(err)
				}
				want := [][2]float64{{0, .1}, {.5, .7}}
				wantSegments := []string{"Halo?", tc.second.text}
				if tc.second.text == "" {
					want, wantSegments = want[:1], wantSegments[:1]
				}
				var count int
				for _, event := range report.Events {
					if event.Type != "user_input_transcribed" {
						continue
					}
					if count == len(want) || event.Transcript != wantSegments[count] || math.Abs(event.Start-start-want[count][0]) > .001 || math.Abs(event.End-start-want[count][1]) > .001 || event.Created <= event.End {
						t.Fatalf("segment %d timing = %+v, origin %v", count, event, start)
					}
					count++
				}
				if count != len(want) {
					t.Fatalf("got %d segment events, want %d", count, len(want))
				}
				if len(report.ChatHistory.Items) != 1 {
					t.Fatalf("chat history has %d items, want one user message", len(report.ChatHistory.Items))
				}
				item := report.ChatHistory.Items[0]
				if item.Role != "user" || math.Abs(item.Created-start) > .001 || math.Abs(item.Metrics.Start-start) > .001 || math.Abs(item.Metrics.End-start-want[len(want)-1][1]) > .001 {
					t.Fatalf("committed turn timing = %+v, origin %v", item, start)
				}
			})
		})
	}
}
