package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"sync"
	"time"

	"github.com/cavos-io/rtp-agent/core/audio"
	"github.com/cavos-io/rtp-agent/core/audio/model"
	"github.com/cavos-io/rtp-agent/core/llm"
	"github.com/cavos-io/rtp-agent/core/tts"
	"github.com/cavos-io/rtp-agent/library/telemetry"
	"github.com/cavos-io/rtp-agent/library/utils/images"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// A run owns exactly one provider session, including concurrent close callers.
type multimodalRun struct {
	session   llm.RealtimeSession
	ctx       context.Context
	cancel    context.CancelFunc
	done      chan struct{}
	closeOnce sync.Once
	closeErr  error
}

func (r *multimodalRun) close() error {
	r.closeOnce.Do(func() { r.closeErr = r.session.Close() })
	return r.closeErr
}

type MultimodalAgent struct {
	lifecycle sync.Mutex // serialize start, replacement and completed shutdown
	runState  *multimodalRun

	model   llm.RealtimeModel
	session *AgentSession
	chatCtx *llm.ChatContext

	rtSession llm.RealtimeSession
	audioInCh chan *model.AudioFrame

	mu         sync.Mutex
	closeEpoch uint64 // prevents an in-flight startup from publishing after Close
	ctx        context.Context
	cancel     context.CancelFunc

	realtimeSpans             map[string]trace.Span
	traceClosed               bool
	realtimeSpanIDs           []string
	pendingAutoToolReply      *SpeechHandle
	pendingAutoToolReplyTimer *time.Timer
	lastUserSpeechStoppedAt   time.Time

	PublishAudio func(ctx context.Context, frame *model.AudioFrame) error
}

func NewMultimodalAgent(
	m llm.RealtimeModel,
	chatCtx *llm.ChatContext,
) *MultimodalAgent {
	if chatCtx == nil {
		chatCtx = llm.NewChatContext()
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &MultimodalAgent{
		model:     m,
		chatCtx:   chatCtx,
		audioInCh: make(chan *model.AudioFrame, 100),
		ctx:       ctx,
		cancel:    cancel,
	}
}

func (ma *MultimodalAgent) Start(ctx context.Context, s *AgentSession) error {
	ma.lifecycle.Lock()
	defer ma.lifecycle.Unlock()
	if err := ma.closeRun(); err != nil {
		return err
	}

	ma.mu.Lock()
	ma.session = s
	ma.traceClosed = false
	ma.ctx = ctx
	epoch := ma.closeEpoch
	ma.mu.Unlock()

	rtSession, err := ma.model.Session()
	if err != nil {
		return err
	}
	if err := ma.initializeRealtimeSession(rtSession); err != nil {
		ma.session.Logger().Errorw("failed to initialize realtime session", err)
		_ = rtSession.Close()
		return err
	}

	return ma.startRun(ctx, rtSession, epoch)
}

// Close stops the provider without joining the receive loop. It is safe from
// synchronous event listeners. Lifecycle owners use CloseAndWait to join.
func (ma *MultimodalAgent) Close() error {
	_, err := ma.stopRun(true)
	return err
}

// CloseAndWait stops and joins the receive loop. Like Python's awaited aclose,
// it belongs to the owning lifecycle, not a synchronous receive-loop callback.
func (ma *MultimodalAgent) CloseAndWait() error {
	ma.lifecycle.Lock()
	defer ma.lifecycle.Unlock()
	return ma.closeRun()
}

// Caller holds lifecycle, never mu while waiting on provider or receive loop.
func (ma *MultimodalAgent) closeRun() error {
	run, err := ma.stopRun(false)
	if run != nil {
		<-run.done
		ma.mu.Lock()
		if ma.runState == run {
			ma.runState = nil
		}
		ma.mu.Unlock()
	}
	return err
}

func (ma *MultimodalAgent) stopRun(requested bool) (*multimodalRun, error) {
	ma.mu.Lock()
	if requested {
		ma.closeEpoch++
	}
	run := ma.runState
	rtSession := ma.rtSession
	ma.rtSession = nil
	ma.realtimeSpans = nil
	ma.traceClosed = true
	ma.realtimeSpanIDs = nil
	ma.mu.Unlock()
	if run != nil {
		run.cancel()
		return run, run.close()
	}
	if rtSession != nil {
		return nil, rtSession.Close()
	}
	return nil, nil
}

func (ma *MultimodalAgent) startRun(ctx context.Context, rtSession llm.RealtimeSession, epoch uint64) error {
	runCtx, cancel := context.WithCancel(ctx)
	run := &multimodalRun{session: rtSession, ctx: runCtx, cancel: cancel, done: make(chan struct{})}
	ma.mu.Lock()
	if ma.closeEpoch != epoch {
		ma.mu.Unlock()
		cancel()
		return errors.Join(context.Canceled, rtSession.Close())
	}
	ma.runState = run
	ma.rtSession = rtSession
	ma.traceClosed = false
	ma.mu.Unlock()
	go func() {
		defer close(run.done)
		ma.run(runCtx, rtSession)
		if runCtx.Err() != nil {
			_ = run.close()
		}
	}()
	return nil
}

// callbackContext ties listener delivery to the receive loop's lifetime.
func (ma *MultimodalAgent) callbackContext() context.Context {
	ma.mu.Lock()
	defer ma.mu.Unlock()
	if ma.runState != nil {
		return ma.runState.ctx
	}
	return nil
}

func (ma *MultimodalAgent) SetPublishAudio(publish func(ctx context.Context, frame *model.AudioFrame) error) {
	ma.mu.Lock()
	defer ma.mu.Unlock()
	ma.PublishAudio = publish
}

func (ma *MultimodalAgent) UpdateInstructions(ctx context.Context, instructions string) error {
	ma.mu.Lock()
	rtSession := ma.rtSession
	ma.mu.Unlock()
	if rtSession == nil {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	return rtSession.UpdateInstructions(instructions)
}

func (ma *MultimodalAgent) UpdateTools(ctx context.Context) error {
	ma.mu.Lock()
	rtSession := ma.rtSession
	ma.mu.Unlock()
	if rtSession == nil {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	tools, err := ma.realtimeTools()
	if err != nil {
		return err
	}
	return rtSession.UpdateTools(tools)
}

func (ma *MultimodalAgent) UpdateChatContext(ctx context.Context, chatCtx *llm.ChatContext) error {
	if chatCtx == nil {
		chatCtx = llm.NewChatContext()
	}
	ma.mu.Lock()
	rtSession := ma.rtSession
	ma.chatCtx = chatCtx
	ma.mu.Unlock()
	if rtSession == nil {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	return rtSession.UpdateChatContext(chatCtx)
}

func (ma *MultimodalAgent) UpdateOptions(ctx context.Context, options llm.RealtimeSessionOptions) error {
	ma.mu.Lock()
	rtSession := ma.rtSession
	ma.mu.Unlock()
	if rtSession == nil {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	return rtSession.UpdateOptions(options)
}

func (ma *MultimodalAgent) CommitAudio() error {
	ma.mu.Lock()
	rtSession := ma.rtSession
	ma.mu.Unlock()
	if rtSession == nil {
		return nil
	}
	return rtSession.CommitAudio()
}

func (ma *MultimodalAgent) ClearAudio() error {
	ma.mu.Lock()
	rtSession := ma.rtSession
	ma.mu.Unlock()
	if rtSession == nil {
		return nil
	}
	return rtSession.ClearAudio()
}

func (ma *MultimodalAgent) Interrupt() error {
	ma.mu.Lock()
	rtSession := ma.rtSession
	ma.mu.Unlock()
	if rtSession == nil {
		return nil
	}
	return rtSession.Interrupt()
}

func (ma *MultimodalAgent) UpdateRealtimeModel(ctx context.Context, model llm.RealtimeModel) error {
	ma.lifecycle.Lock()
	defer ma.lifecycle.Unlock()

	if model == nil {
		return nil
	}

	ma.mu.Lock()
	epoch := ma.closeEpoch
	if ma.model == model {
		rtSession := ma.rtSession
		ma.mu.Unlock()
		if rtSession == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		if err := rtSession.Interrupt(); err != nil {
			return err
		}
		if err := rtSession.ClearAudio(); err != nil {
			return err
		}
		return ma.configureRealtimeSession(rtSession, model.Capabilities())
	}
	oldSession := ma.rtSession
	runCtx := ma.ctx
	ma.mu.Unlock()

	if runCtx == nil {
		runCtx = ctx
	}
	if oldSession == nil {
		ma.mu.Lock()
		ma.model = model
		ma.mu.Unlock()
		return nil
	}

	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}

	rtSession, err := model.Session()
	if err != nil {
		return err
	}
	if err := ma.initializeRealtimeSession(rtSession); err != nil {
		_ = rtSession.Close()
		return err
	}

	if err := ma.closeRun(); err != nil {
		_ = rtSession.Close()
		return err
	}
	ma.mu.Lock()
	ma.model = model
	ma.mu.Unlock()

	return ma.startRun(runCtx, rtSession, epoch)
}

func (ma *MultimodalAgent) initializeRealtimeSession(rtSession llm.RealtimeSession) error {
	return ma.configureRealtimeSession(rtSession, llm.RealtimeCapabilities{
		MutableChatContext:  true,
		MutableInstructions: true,
		MutableTools:        true,
	})
}

func (ma *MultimodalAgent) configureRealtimeSession(rtSession llm.RealtimeSession, capabilities llm.RealtimeCapabilities) error {
	ma.mu.Lock()
	session := ma.session
	chatCtx := ma.chatCtx
	ma.mu.Unlock()

	if capabilities.MutableInstructions && session != nil && session.Agent != nil {
		instructions := agentInstructionsText(session.Agent.GetAgent())
		if instructions != "" {
			if err := rtSession.UpdateInstructions(instructions); err != nil {
				return err
			}
		}
	}
	if capabilities.MutableChatContext && chatCtx != nil {
		if err := rtSession.UpdateChatContext(chatCtx); err != nil {
			return err
		}
	}
	if !capabilities.MutableTools {
		return nil
	}
	tools, err := ma.realtimeTools()
	if err != nil {
		return err
	}
	return rtSession.UpdateTools(tools)
}

func (ma *MultimodalAgent) SupportsNativeSay() bool {
	return ma.model != nil && ma.model.Capabilities().SupportsSay
}

func (ma *MultimodalAgent) RealtimeCapabilities() llm.RealtimeCapabilities {
	if ma.model == nil {
		return llm.RealtimeCapabilities{}
	}
	return ma.model.Capabilities()
}

func (ma *MultimodalAgent) OnSpeechScheduled(ctx context.Context, speech *SpeechHandle) {
	if speech == nil {
		return
	}
	defer speech.MarkDone()
	ma.mu.Lock()
	traceSession := ma.session
	ma.mu.Unlock()
	ctx = ensureSpeechAgentTurn(ctx, speech, traceSession)
	speech.AuthorizeGeneration()
	if speech.IsInterrupted() {
		return
	}

	if speech.Generation.RealtimeGeneration != nil {
		ma.consumeRealtimeGeneration(ctx, speech, speech.Generation.RealtimeGeneration)
		return
	}

	ma.mu.Lock()
	rtSession := ma.rtSession
	session := ma.session
	ma.mu.Unlock()
	if rtSession == nil {
		return
	}

	if speech.Generation.Text != "" && session != nil && session.TTS != nil {
		timing, unsubscribe := observePlaybackTiming(session)
		defer unsubscribe()
		metrics := make(map[string]any)
		publishedAudio, errSource, err := ma.publishTTSFallbackForRealtimeText(ctx, speech, speech.Generation.Text, timing, metrics)
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return
			}

			ma.session.Logger().Errorw("failed to synthesize realtime say text", err)
			if publishedAudio {
				session.UpdateAgentState(AgentStateListening)
			}
			if errSource == nil {
				errSource = session.TTS
			}
			session.EmitError(ErrorEvent{Error: err, Source: errSource})
			return
		}
		if publishedAudio {
			playoutOK := true
			if playback := session.AudioPlaybackController(); playback != nil && !speech.IsInterrupted() {
				if _, err := playback.WaitForPlayout(ctx); err != nil {
					ma.session.Logger().Warnw("failed to wait for realtime say playback", err)
					playoutOK = false
				}
			}
			session.UpdateAgentState(AgentStateListening)
			if !playoutOK {
				return
			}
		}
		if !speech.IsInterrupted() && speech.Generation.AssistantMessage != nil {
			if at := timing.published(); publishedAudio && !at.IsZero() {
				metrics = addAssistantSpeechMetrics(ctx, session, metrics, &TTSGenerationData{ForwardedAudio: true, StartedSpeakingAt: timeToUnixSeconds(at), StoppedSpeakingAt: timeToUnixSeconds(time.Now())}, speech.Generation.UserMessage, speech.IsInterrupted())
				speech.Generation.AssistantMessage.CreatedAt = at
			}
			if speech.Generation.AssistantMessage.Metrics == nil {
				speech.Generation.AssistantMessage.Metrics = make(map[string]any)
			}
			for key, value := range metrics {
				speech.Generation.AssistantMessage.Metrics[key] = value
			}
			session.EmitConversationItemAdded(speech.Generation.AssistantMessage)
			addSpeechChatItemIfMissing(speech, speech.Generation.AssistantMessage)
		}
		return
	}

	if speech.Generation.Text != "" && ma.model.Capabilities().SupportsSay {
		if err := rtSession.Say(speech.Generation.Text); err != nil {
			if errors.Is(err, context.Canceled) {
				return
			}

			ma.session.Logger().Errorw("failed to say text with realtime session", err)
			if session != nil {
				session.EmitError(ErrorEvent{
					Error:  llm.NewRealtimeModelError(llm.RealtimeLabel(ma.model), err, true),
					Source: ma.model,
				})
			}
			return
		}
		if session != nil && speech.Generation.AssistantMessage != nil {
			session.EmitConversationItemAdded(speech.Generation.AssistantMessage)
			addSpeechChatItemIfMissing(speech, speech.Generation.AssistantMessage)
		}
		return
	}

	registeredTools, err := sessionRegisteredTools(ctx, session)
	if err != nil {
		ma.session.Logger().Errorw("failed to register realtime reply tools", err)
		if session != nil {
			session.EmitError(ErrorEvent{Error: err, Source: ma})
		}
		return
	}
	selectedTools, err := resolveToolsByID(registeredTools, speech.Generation.Tools)
	if err != nil {
		ma.session.Logger().Errorw("failed to resolve realtime reply tools", err)
		if session != nil {
			session.EmitError(ErrorEvent{Error: err, Source: ma})
		}
		return
	}
	if speech.Generation.IgnoreOnEnterTools {
		selectedTools = filterOnEnterIgnoredTools(selectedTools)
	}
	if speech.Generation.UserMessage != nil && ma.chatCtx != nil {
		if err := ma.chatCtx.UpsertItem(speech.Generation.UserMessage, llm.ChatContextUpsertOptions{AllowTypeMismatch: true}); err != nil {
			ma.session.Logger().Errorw("failed to update realtime chat context", err)
			if session != nil {
				session.EmitError(ErrorEvent{Error: err, Source: ma})
			}
			return
		}
		if err := rtSession.UpdateChatContext(ma.chatCtx); err != nil {
			if errors.Is(err, context.Canceled) {
				return
			}

			ma.session.Logger().Errorw("failed to update realtime session chat context", err)
			if session != nil {
				session.EmitError(ErrorEvent{
					Error:  llm.NewRealtimeModelError(llm.RealtimeLabel(ma.model), err, false),
					Source: ma.model,
				})
			}
			return
		}
	}

	emitRealtimeError := func(message string, err error) {
		if errors.Is(err, context.Canceled) {
			return
		}

		ma.session.Logger().Errorw(message, err)
		if session != nil {
			session.EmitError(ErrorEvent{
				Error:  llm.NewRealtimeModelError(llm.RealtimeLabel(ma.model), err, false),
				Source: ma.model,
			})
		}
	}

	options := llm.RealtimeGenerateReplyOptions{}
	if ma.model.Capabilities().PerResponseToolChoice {
		options.ToolChoice = speech.Generation.ToolChoice
		options.Tools = selectedTools
	} else {
		var storedToolChoice llm.ToolChoice
		resetToolChoice := false
		var storedTools []llm.Tool
		resetTools := false
		defer func() {
			if resetToolChoice {
				if err := rtSession.UpdateOptions(llm.RealtimeSessionOptions{
					ToolChoice:    storedToolChoice,
					ToolChoiceSet: true,
				}); err != nil {
					emitRealtimeError("failed to reset realtime tool choice", err)
				}
			}
			if resetTools {
				if err := rtSession.UpdateTools(storedTools); err != nil {
					emitRealtimeError("failed to reset realtime tools", err)
				}
			}
		}()
		if session != nil {
			storedToolChoice = session.Options.ToolChoice
		}
		if speech.Generation.ToolChoice != nil && !reflect.DeepEqual(speech.Generation.ToolChoice, storedToolChoice) {
			if err := rtSession.UpdateOptions(llm.RealtimeSessionOptions{
				ToolChoice:    speech.Generation.ToolChoice,
				ToolChoiceSet: true,
			}); err != nil {
				emitRealtimeError("failed to update realtime tool choice", err)
				return
			}
			resetToolChoice = true
		}
		if len(speech.Generation.Tools) > 0 {
			var err error
			storedTools, err = resolveToolsByID(registeredTools, nil)
			if err != nil {
				emitRealtimeError("failed to resolve realtime tools for reset", err)
				return
			}
			if err := rtSession.UpdateTools(selectedTools); err != nil {
				emitRealtimeError("failed to update realtime tools", err)
				return
			}
			resetTools = true
		}
	}
	if speech.Generation.Instructions != nil {
		options.Instructions = speech.Generation.Instructions.AsModality(speech.InputDetails.Modality).String()
		options.InstructionsSet = true
	}
	if err := rtSession.GenerateReply(options); err != nil {
		if errors.Is(err, context.Canceled) {
			return
		}

		ma.session.Logger().Errorw("failed to generate realtime reply", err)
		if session != nil {
			session.EmitError(ErrorEvent{
				Error:  llm.NewRealtimeModelError(llm.RealtimeLabel(ma.model), err, true),
				Source: ma.model,
			})
		}
	}
}

func (ma *MultimodalAgent) run(ctx context.Context, rtSession llm.RealtimeSession) {
	ma.session.Logger().Infow("MultimodalAgent started")

	eventCh := rtSession.EventCh()

	for {
		if ctx.Err() != nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case frame := <-ma.audioInCh:
			ma.mu.Lock()
			session := ma.session
			ma.mu.Unlock()
			if rtSession != nil {
				rtFrame := frame
				if session != nil && session.shouldSilenceInputAudio() {
					rtFrame = audio.SilenceFrameLike(frame)
				}
				if err := rtSession.PushAudio(rtFrame); err != nil {
					if errors.Is(err, context.Canceled) {
						continue
					}

					ma.session.Logger().Errorw("failed to push audio to multimodal session", err)
					ma.mu.Lock()
					session := ma.session
					ma.mu.Unlock()
					if session != nil {
						session.EmitError(ErrorEvent{
							Error:  llm.NewRealtimeError("failed to push audio to realtime session", err),
							Source: rtSession,
						})
					}
				}
			}
		case ev, ok := <-eventCh:
			if !ok {
				return
			}
			if ev.Type == llm.RealtimeEventTypeError && ev.Error != nil && !errors.Is(ev.Error, io.EOF) {
				// Fatal error delivery can synchronously stop the AgentSession. Let it
				// join this receive loop from a separate goroutine, never join itself.
				ma.mu.Lock()
				session, realtimeModel := ma.session, ma.model
				ma.mu.Unlock()
				go emitMultimodalError(session, realtimeModel, ev.Error)
				return
			}
			ma.handleRealtimeEvent(ev)
		}
	}
}

func (ma *MultimodalAgent) handleRealtimeEvent(ev llm.RealtimeEvent) {
	ma.mu.Lock()
	session, realtimeModel, publish := ma.session, ma.model, ma.PublishAudio
	ma.mu.Unlock()
	var activity *AgentActivity
	if session != nil {
		session.mu.Lock()
		activity = session.activity
		session.mu.Unlock()
	}

	switch ev.Type {
	case llm.RealtimeEventTypeSpeechStarted:
		ma.mu.Lock()
		ma.lastUserSpeechStoppedAt = time.Time{}
		ma.mu.Unlock()
		session.Logger().Infow("User started speaking (multimodal)")
		if session != nil && activity != nil {
			activity.onInputSpeechStartedAt(ev.SpeechStartTime)
		} else if session != nil {
			session.UpdateUserState(UserStateSpeaking)
		}

	case llm.RealtimeEventTypeSpeechStopped:
		stoppedAt := ma.recordRealtimeSpeechStopped(ev.SpeechStopped)
		session.Logger().Infow("User stopped speaking (multimodal)")
		if session != nil && activity != nil {
			speechStopped := llm.InputSpeechStoppedEvent{}
			if ev.SpeechStopped != nil {
				speechStopped = *ev.SpeechStopped
			}
			activity.onInputSpeechStoppedAt(speechStopped, stoppedAt)
		} else if session != nil {
			session.UpdateUserState(UserStateListening)
		}

	case llm.RealtimeEventTypeAudio:
		if publish != nil {
			// Decode and publish
			frame := &model.AudioFrame{
				Data:              ev.Data,
				SampleRate:        24000, // Typically 24k for OpenAI realtime
				NumChannels:       1,
				SamplesPerChannel: uint32(len(ev.Data) / 2),
			}
			if err := publish(context.Background(), frame); err != nil {
				if errors.Is(err, context.Canceled) {
					return
				}
				if session != nil {
					session.EmitError(ErrorEvent{
						Error:  llm.NewRealtimeError("failed to publish realtime audio", err),
						Source: ma,
					})
				}
			} else if session != nil {
				session.UpdateAgentState(AgentStateSpeaking)
				session.notifyAgentSpeakingProgress()
			}
		}

	case llm.RealtimeEventTypeText:
		// Text delta received, we could pipe this to transcript synchronizer
		_ = ev.Text

	case llm.RealtimeEventTypeGenerationCreated:
		if ev.Generation != nil && ev.Generation.UserSpeechStoppedAt == nil {
			ma.mu.Lock()
			value := 0.0
			if !ma.lastUserSpeechStoppedAt.IsZero() {
				value = timeToUnixSeconds(ma.lastUserSpeechStoppedAt)
			}
			ma.mu.Unlock()
			ev.Generation.UserSpeechStoppedAt = &value
		}
		if ev.Generation == nil || ev.Generation.UserInitiated || session == nil {
			return
		}
		if activity != nil {
			if _, err := activity.OnGenerationCreated(*ev.Generation, ma.attachPendingRealtimeAutoToolReply); err != nil {
				session.Logger().Warnw("failed to schedule realtime generation", err, "response_id", ev.Generation.ResponseID)
			}
			return
		}

		handle := newSpeechHandleWithLogger(session.Options.AllowInterruptions, DefaultInputDetails(), session.Logger())
		handle.Generation.RealtimeGeneration = ev.Generation
		session.EmitSpeechCreated(SpeechCreatedEvent{
			UserInitiated: false,
			Source:        "generate_reply",
			SpeechHandle:  handle,
		})
		ma.attachPendingRealtimeAutoToolReply(handle)
		if activity != nil {
			if err := activity.ScheduleSpeech(handle, SpeechPriorityNormal, false); err != nil {
				session.Logger().Warnw("failed to schedule realtime generation", err, "response_id", ev.Generation.ResponseID)
			}
		}

	case llm.RealtimeEventTypeInputAudioTranscriptionCompleted:
		if ev.InputTranscription == nil || session == nil {
			return
		}
		if activity != nil {
			activity.OnInputAudioTranscriptionCompleted(*ev.InputTranscription)
			return
		}
		session.EmitUserInputTranscribed(UserInputTranscribedEvent{
			Transcript: ev.InputTranscription.Transcript,
			IsFinal:    ev.InputTranscription.IsFinal,
		})
		if ev.InputTranscription.IsFinal {
			msg := &llm.ChatMessage{
				ID:   ev.InputTranscription.ItemID,
				Role: llm.ChatRoleUser,
				Content: []llm.ChatContent{
					{Text: ev.InputTranscription.Transcript},
				},
				CreatedAt: time.Now(),
			}
			if ma.chatCtx != nil {
				_ = ma.chatCtx.UpsertItem(msg, llm.ChatContextUpsertOptions{AllowTypeMismatch: true})
			}
			session.EmitConversationItemAdded(msg)
		}

	case llm.RealtimeEventTypeRemoteItemAdded:
		if ev.RemoteItem == nil || ev.RemoteItem.Item == nil {
			return
		}
		if session != nil && activity != nil {
			activity.OnRemoteItemAdded(*ev.RemoteItem)
			return
		}
		if ma.chatCtx == nil {
			return
		}
		item := ev.RemoteItem.Item
		if item.GetID() != "" && ma.chatCtx.GetByID(item.GetID()) != nil {
			return
		}
		lastItemID := ""
		if len(ma.chatCtx.Items) > 0 {
			lastItemID = ma.chatCtx.Items[len(ma.chatCtx.Items)-1].GetID()
		}
		if !ev.RemoteItem.PreviousItemIDSet || ev.RemoteItem.PreviousItemID == lastItemID {
			ma.chatCtx.Items = append(ma.chatCtx.Items, item)
		}

	case llm.RealtimeEventTypeMetricsCollected:
		if session == nil || ev.Metrics == nil {
			return
		}
		ma.recordRealtimeMetrics(ev.Metrics)
		if activity != nil {
			activity.OnMetricsCollected(ev.Metrics)
		} else {
			session.EmitMetricsCollected(ev.Metrics)
		}

	case llm.RealtimeEventTypeFunctionCall:
		if ev.Function == nil {
			return
		}
		ma.executeRealtimeFunctionCall(&llm.FunctionCall{
			CallID:    ev.Function.CallID,
			Name:      ev.Function.Name,
			Arguments: ev.Function.Arguments,
			Extra:     ev.Function.Extra,
			CreatedAt: time.Now(),
		})

	case llm.RealtimeEventTypeError:
		emitMultimodalError(session, realtimeModel, ev.Error)
	}
}

func emitMultimodalError(session *AgentSession, realtimeModel llm.RealtimeModel, cause error) {
	if session == nil || cause == nil || errors.Is(cause, io.EOF) {
		return
	}
	err := llm.NewRealtimeModelError(llm.RealtimeLabel(realtimeModel), cause, false)
	session.mu.Lock()
	activity := session.activity
	session.mu.Unlock()
	if activity != nil {
		activity.OnError(err, realtimeModel)
		return
	}
	message, provider, stage := providerErrorLogDetails(realtimeModel)
	logAgentProviderError(session, message, err, realtimeModel, provider, stage)
	session.EmitError(ErrorEvent{Error: err, Source: realtimeModel})
}

func (ma *MultimodalAgent) consumeRealtimeGeneration(ctx context.Context, speech *SpeechHandle, generation *llm.GenerationCreatedEvent) {
	if generation == nil || (generation.MessageCh == nil && generation.FunctionCh == nil) {
		return
	}
	turnCtx := ctx
	outputType := "text"
	if ma.model != nil && ma.model.Capabilities().AudioOutput {
		outputType = "speech"
	}
	ctx, inferenceSpan := telemetry.StartSpan(ctx, "realtime_inference", trace.WithAttributes(attribute.String(telemetry.AttrGenAIOperationName, "generate_content"), attribute.String(telemetry.AttrGenAIProviderName, normalizeGenAIProvider(llm.RealtimeProvider(ma.model))), attribute.String(telemetry.AttrGenAIRequestModel, llm.RealtimeModelName(ma.model)), attribute.Bool(telemetry.AttrGenAIRequestStream, true), attribute.String(telemetry.AttrGenAIOutputType, outputType)))
	defer ma.endRealtimeSpan(inferenceSpan)
	inferenceSpan.SetAttributes(attribute.String(telemetry.AttrGenAIResponseID, generation.ResponseID))
	ma.rememberRealtimeSpan(generation.ResponseID, inferenceSpan)
	messageCh := generation.MessageCh
	functionCh := generation.FunctionCh
	for messageCh != nil || functionCh != nil {
		if speech != nil && speech.IsInterrupted() {
			if realtimeMessagePending(messageCh) {
				ma.syncRealtimeChatContextAfterSkippedMessages()
			}
			return
		}
		select {
		case <-ctx.Done():
			return
		case message, ok := <-messageCh:
			if !ok {
				messageCh = nil
				continue
			}
			if speech != nil && speech.IsInterrupted() {
				ma.syncRealtimeChatContextAfterSkippedMessages()
				return
			}
			skipped := ma.consumeRealtimeMessage(ctx, speech, message)
			if speech != nil && speech.IsInterrupted() {
				if skipped {
					ma.syncRealtimeChatContextAfterSkippedMessages()
				}
				return
			}
		case call, ok := <-functionCh:
			if !ok {
				functionCh = nil
				continue
			}
			if speech != nil && speech.IsInterrupted() {
				if realtimeMessagePending(messageCh) {
					ma.syncRealtimeChatContextAfterSkippedMessages()
				}
				return
			}
			ma.executeRealtimeFunctionCallWithContext(turnCtx, call)
		}
	}
}

func (ma *MultimodalAgent) consumeRealtimeMessage(ctx context.Context, speech *SpeechHandle, message llm.MessageGeneration) bool {
	var text string
	var modalities []string
	startedSpeaking := false
	playbackTiming, unsubscribePlayback := observePlaybackTiming(ma.session)
	defer unsubscribePlayback()
	var startedSpeakingAt time.Time
	responseMetrics := make(map[string]any)
	publishedAudio := false
	modalitiesCh := message.ModalitiesCh
	timedTextCh := message.TimedTextCh
	for message.TextCh != nil || timedTextCh != nil || message.AudioCh != nil || modalitiesCh != nil {
		select {
		case <-ctx.Done():
			return false
		case values, ok := <-modalitiesCh:
			if !ok {
				modalitiesCh = nil
				continue
			}
			modalities = append([]string(nil), values...)
		case delta, ok := <-message.TextCh:
			if !ok {
				message.TextCh = nil
				continue
			}
			text += delta
		case _, ok := <-timedTextCh:
			if !ok {
				timedTextCh = nil
				continue
			}
		case frame, ok := <-message.AudioCh:
			if !ok {
				message.AudioCh = nil
				continue
			}
			ma.mu.Lock()
			publish := ma.PublishAudio
			session := ma.session
			ma.mu.Unlock()
			if publish != nil {
				playbackTiming.arm()
				if err := publish(ctx, frame); err != nil {
					if errors.Is(err, context.Canceled) {
						return false
					}
					if session != nil {
						session.EmitError(ErrorEvent{
							Error:  llm.NewRealtimeError("failed to publish realtime audio", err),
							Source: ma,
						})
					}
					return false
				}
				if !startedSpeaking && session != nil {
					if at := playbackTiming.published(); !at.IsZero() {
						startedSpeakingAt = at
					}
					session.UpdateAgentState(AgentStateSpeaking)
					startedSpeaking = true
				}
				if session != nil {
					session.notifyAgentSpeakingProgress()
				}
				publishedAudio = true
			}
		}
	}
	interrupted := speech != nil && speech.IsInterrupted()
	if !interrupted && text != "" && !realtimeModalitiesContain(modalities, "audio") {
		playbackTiming.arm()
		fallbackPublishedAudio, errSource, err := ma.publishTTSFallbackForRealtimeText(ctx, speech, text, playbackTiming, responseMetrics)
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return false
			}

			ma.session.Logger().Errorw("failed to synthesize text-only realtime response", err)
			if fallbackPublishedAudio && ma.session != nil {
				ma.session.UpdateAgentState(AgentStateListening)
			}
			if ma.session != nil {
				if errSource == nil {
					errSource = ma
				}
				ma.session.EmitError(ErrorEvent{
					Error:  err,
					Source: errSource,
				})
			}
			return false
		}
		interrupted = speech != nil && speech.IsInterrupted()
		if interrupted && !fallbackPublishedAudio {
			return true
		}
		publishedAudio = publishedAudio || fallbackPublishedAudio
	}
	playoutOK := true
	if publishedAudio && !interrupted && ma.session != nil {
		if playback := ma.session.AudioPlaybackController(); playback != nil {
			if _, err := playback.WaitForPlayout(ctx); err != nil {
				ma.session.Logger().Warnw("failed to wait for realtime message playback", err)
				playoutOK = false
			}
		}
		interrupted = speech != nil && speech.IsInterrupted()
	}
	if publishedAudio && ma.session != nil {
		ma.session.UpdateAgentState(AgentStateListening)
	}
	if !interrupted && !playoutOK {
		return false
	}
	if interrupted {
		var playback AudioPlaybackResult
		text, playback = ma.forwardedRealtimeTextAfterInterruption(ctx, text)
		skipped := text == "" && playback.PlaybackPosition <= 0
		if text != "" || playback.PlaybackPosition > 0 {
			ma.truncateInterruptedRealtimeMessage(message.MessageID, modalities, text, playback)
		}
		if skipped {
			if ma.session != nil {
				ma.session.measureAssistantE2E(ctx, nil, &TTSGenerationData{
					ForwardedAudio:    publishedAudio,
					StartedSpeakingAt: timeToUnixSeconds(startedSpeakingAt),
				}, ma.e2eUserMessage(speech), true)
			}
			return true
		}
	}
	if text == "" {
		return false
	}
	if publishedAudio && startedSpeakingAt.IsZero() {
		startedSpeakingAt = playbackTiming.published()
	}
	msg := &llm.ChatMessage{
		ID:          message.MessageID,
		Role:        llm.ChatRoleAssistant,
		Content:     []llm.ChatContent{{Text: text}},
		Interrupted: interrupted,
		CreatedAt:   time.Now(),
		Metrics:     responseMetrics,
	}
	if ma.session != nil {
		msg.Metrics = ma.session.measureAssistantE2E(ctx, msg.Metrics, &TTSGenerationData{
			ForwardedAudio:    publishedAudio,
			StartedSpeakingAt: timeToUnixSeconds(startedSpeakingAt),
		}, ma.e2eUserMessage(speech), interrupted)
	}
	if !startedSpeakingAt.IsZero() {
		msg.CreatedAt = startedSpeakingAt
		msg.Metrics["started_speaking_at"] = timeToUnixSeconds(startedSpeakingAt)
		msg.Metrics["stopped_speaking_at"] = timeToUnixSeconds(time.Now())
	}
	if ma.chatCtx != nil {
		if err := ma.chatCtx.UpsertItem(msg, llm.ChatContextUpsertOptions{AllowTypeMismatch: true}); err != nil {
			ma.session.Logger().Errorw("failed to update realtime chat context with generated message", err)
		}
	}
	if ma.session != nil {
		ma.session.EmitConversationItemAdded(msg)
	}
	speech.AddChatItems(msg)
	return false
}

func (ma *MultimodalAgent) e2eUserMessage(speech *SpeechHandle) *llm.ChatMessage {
	ma.mu.Lock()
	stoppedAt := ma.lastUserSpeechStoppedAt
	ma.mu.Unlock()
	if speech != nil && speech.Generation.RealtimeGeneration != nil && speech.Generation.RealtimeGeneration.UserSpeechStoppedAt != nil {
		value := *speech.Generation.RealtimeGeneration.UserSpeechStoppedAt
		stoppedAt = time.Time{}
		if value > 0 {
			stoppedAt = unixSecondsToTime(value)
		}
	}
	if speech != nil && speech.Generation.UserMessage != nil {
		if stopped, ok := speech.Generation.UserMessage.Metrics["stopped_speaking_at"].(float64); ok {
			stoppedAt = unixSecondsToTime(stopped)
		}
	}
	if stoppedAt.IsZero() {
		return nil
	}
	return &llm.ChatMessage{Metrics: map[string]any{"stopped_speaking_at": timeToUnixSeconds(stoppedAt)}}
}

func realtimeMessagePending(messageCh <-chan llm.MessageGeneration) bool {
	if messageCh == nil {
		return false
	}
	select {
	case _, ok := <-messageCh:
		return ok
	default:
		return false
	}
}

func (ma *MultimodalAgent) publishTTSFallbackForRealtimeText(ctx context.Context, speech *SpeechHandle, text string, timing *playbackTiming, metrics map[string]any) (bool, any, error) {
	ma.mu.Lock()
	session := ma.session
	publish := ma.PublishAudio
	ma.mu.Unlock()
	if session == nil || session.TTS == nil || publish == nil {
		return false, nil, nil
	}
	textCh := make(chan string, 1)
	textCh <- text
	close(textCh)
	ttsGen, err := PerformTTSInference(ctx, session.TTS, textCh, multimodalTTSInferenceOptions(session)...)
	if err != nil {
		return false, session.TTS, err
	}
	defer func() {
		if metrics != nil && (ttsGen.TTFBSet || ttsGen.TTFB > 0) {
			metrics["tts_node_ttfb"] = ttsGen.TTFB.Seconds()
			metrics["tts_metadata"] = map[string]any{modelNameMetricKey: tts.Model(session.TTS), modelProviderMetricKey: tts.Provider(session.TTS)}
		}
	}()
	startedSpeaking := false
	publishedAudio := false
	for frame := range ttsGen.AudioCh {
		select {
		case <-ctx.Done():
			return publishedAudio, nil, ctx.Err()
		default:
			if speech != nil && speech.IsInterrupted() {
				return publishedAudio, nil, nil
			}
			if timing != nil {
				timing.arm()
			}
			if err := publish(ctx, frame); err != nil {
				return publishedAudio, ma, err
			}
			if timing != nil {
				timing.published()
			}
			publishedAudio = true
			if !startedSpeaking {
				session.UpdateAgentState(AgentStateSpeaking)
				startedSpeaking = true
			}
			session.notifyAgentSpeakingProgress()
		}
	}
	if ttsGen.StreamErr != nil {
		return publishedAudio, session.TTS, ttsGen.StreamErr
	}
	return publishedAudio, nil, nil
}

func multimodalTTSInferenceOptions(session *AgentSession) []TTSInferenceOption {
	if session == nil {
		return nil
	}
	var opts []TTSInferenceOption
	if session.Options.TTSStreamPacer != nil {
		opts = append(opts, WithTTSStreamPacer(*session.Options.TTSStreamPacer))
	}
	opts = append(opts, WithTTSTextTransforms(session.Options.TTSTextTransforms))
	if session.AudioOutputController() != nil {
		opts = append(opts, WithTTSRequireAudio())
	}
	return opts
}

func realtimeModalitiesContain(modalities []string, target string) bool {
	for _, modality := range modalities {
		if modality == target {
			return true
		}
	}
	return false
}

func (ma *MultimodalAgent) forwardedRealtimeTextAfterInterruption(ctx context.Context, generatedText string) (string, AudioPlaybackResult) {
	ma.mu.Lock()
	session := ma.session
	ma.mu.Unlock()
	if session == nil {
		return generatedText, AudioPlaybackResult{}
	}
	playback := session.AudioPlaybackController()
	if playback == nil {
		return generatedText, AudioPlaybackResult{}
	}
	playback.ClearBuffer()
	playoutCtx := context.WithoutCancel(ctx)
	ev, err := playback.WaitForPlayout(playoutCtx)
	if err != nil {
		ma.session.Logger().Warnw("failed to wait for interrupted realtime playback", err)
		return "", AudioPlaybackResult{}
	}
	if ev.PlaybackPosition <= 0 {
		if activity := session.currentActivity(); activity != nil {
			activity.holdUserTranscriptsUntil(time.Now())
		}
		return "", ev
	}
	if activity := session.currentActivity(); activity != nil {
		activity.holdUserTranscriptsUntil(time.Now())
	}
	if ev.HasSynchronizedTranscript || ev.SynchronizedTranscript != "" {
		return ev.SynchronizedTranscript, ev
	}
	return generatedText, ev
}

func (ma *MultimodalAgent) truncateInterruptedRealtimeMessage(messageID string, modalities []string, transcript string, playback AudioPlaybackResult) {
	if messageID == "" || !ma.realtimeCapabilities().MessageTruncation {
		return
	}
	ma.mu.Lock()
	rtSession := ma.rtSession
	ma.mu.Unlock()
	if rtSession == nil {
		return
	}
	audioTranscript := transcript
	if err := rtSession.Truncate(llm.RealtimeTruncateOptions{
		MessageID:       messageID,
		Modalities:      append([]string(nil), modalities...),
		AudioEndMillis:  int(playback.PlaybackPosition / time.Millisecond),
		AudioTranscript: &audioTranscript,
	}); err != nil {
		ma.session.Logger().Warnw("failed to truncate interrupted realtime message", err, "message_id", messageID)
	}
}

func (ma *MultimodalAgent) syncRealtimeChatContextAfterSkippedMessages() {
	if !ma.realtimeCapabilities().MutableChatContext {
		return
	}
	ma.mu.Lock()
	rtSession := ma.rtSession
	chatCtx := ma.chatCtx
	ma.mu.Unlock()
	if rtSession == nil || chatCtx == nil {
		return
	}
	if err := rtSession.UpdateChatContext(chatCtx); err != nil {
		ma.session.Logger().Warnw("failed to sync realtime chat context after skipped messages", err)
	}
}

func (ma *MultimodalAgent) realtimeTools() ([]llm.Tool, error) {
	tools, err := sessionRegisteredTools(context.Background(), ma.session)
	if err != nil {
		return nil, err
	}
	toolCtx := llm.EmptyToolContext()
	if err := toolCtx.UpdateTools(agentToolsAsInterfaces(tools)); err != nil {
		return nil, err
	}
	return tools, nil
}

func (ma *MultimodalAgent) executeRealtimeFunctionCall(functionCall *llm.FunctionCall) {
	ma.executeRealtimeFunctionCallWithContext(ma.ctx, functionCall)
}

func (ma *MultimodalAgent) executeRealtimeFunctionCallWithContext(callCtx context.Context, functionCall *llm.FunctionCall) {
	if functionCall == nil {
		return
	}
	if functionCall.CreatedAt.IsZero() {
		functionCall.CreatedAt = time.Now()
	}

	ma.session.Logger().Infow("Executing tool (multimodal)", "name", functionCall.Name)

	tools, err := ma.realtimeTools()
	if err != nil {
		ma.session.Logger().Errorw("failed to register realtime tools", err)
		if ma.session != nil {
			ma.session.EmitError(ErrorEvent{Error: err, Source: ma})
		}
		return
	}
	var foundTool llm.Tool
	for _, tool := range tools {
		if tool.Name() == functionCall.Name {
			foundTool = tool
			break
		}
	}

	if foundTool == nil {
		ma.appendRealtimeToolResult(functionCall, &llm.FunctionCallOutput{
			CallID:    functionCall.CallID,
			Name:      functionCall.Name,
			Output:    fmt.Sprintf("Unknown function: %s", functionCall.Name),
			IsError:   true,
			CreatedAt: time.Now(),
		})
		return
	}
	if isToolExecutorSystemTool(functionCall.Name) {
		args, parseErr := canonicalFunctionCallArguments(functionCall.Arguments)
		if parseErr != nil {
			toolErr := llm.NewToolError(fmt.Sprintf("Error parsing arguments for `%s`: %s", functionCall.Name, parseErr.Error()))
			result := llm.MakeToolOutput(*functionCall, nil, toolErr)
			ma.appendRealtimeToolResult(&result.FncCall, result.FncCallOut)
			return
		}
		functionCall.Arguments = args
		var activeMu sync.Mutex
		activeCallIDs := make(map[string]struct{})
		activeFunctionCalls := make(map[string]map[string]activeToolCall)
		activeCallsByID := make(map[string]activeToolCall)
		output, cancel := executeToolExecutorSystemTool(&llm.FunctionToolCall{
			ID:        functionCall.ID,
			CallID:    functionCall.CallID,
			Name:      functionCall.Name,
			Arguments: functionCall.Arguments,
			Extra:     functionCall.Extra,
		}, *functionCall, ma.session, &activeMu, activeCallIDs, activeFunctionCalls, activeCallsByID, callCtx)
		if cancel != nil {
			cancel()
		}
		ma.appendRealtimeToolResult(&output.FncCall, output.FncCallOut)
		return
	}

	if callCtx == nil {
		callCtx = context.Background()
	}
	callCtx = contextWithSessionMockTools(toolAgentContext(callCtx, ma.session), ma.session)
	runCtx := NewRunContext(ma.session, nil, functionCall)
	runCtx.attach()
	callCtx = WithRunContext(callCtx, runCtx)
	toolCtx := llm.NewToolContext([]interface{}{foundTool})
	executionToolCtx := mockToolContext(callCtx, toolCtx, ma.session, functionCall.Name)
	result := llm.ExecuteFunctionCall(callCtx, &llm.FunctionToolCall{
		ID:        functionCall.ID,
		CallID:    functionCall.CallID,
		Name:      functionCall.Name,
		Arguments: functionCall.Arguments,
		Extra:     functionCall.Extra,
	}, executionToolCtx)
	functionCall.Arguments = result.FncCall.Arguments
	resultCall := functionCall
	updates := runCtx.Updates()
	runCtx.detach()
	if len(updates) > 0 {
		var calls []*llm.FunctionCall
		var outputs []*llm.FunctionCallOutput
		for _, update := range updates {
			calls = append(calls, update.FunctionCall)
			outputs = append(outputs, update.FunctionCallOutput)
		}
		if finalOutput, ok := makeRunContextFinalToolOutput(runCtx, result); ok {
			finalCall := finalOutput.FncCall
			calls = append(calls, &finalCall)
			outputs = append(outputs, finalOutput.FncCallOut)
		}
		ma.appendRealtimeToolResults(calls, outputs)
		return
	}
	if result.FncCallOut == nil {
		ma.appendRealtimeToolResult(resultCall, nil)
		return
	}

	ma.appendRealtimeToolResult(resultCall, result.FncCallOut)
}

func (ma *MultimodalAgent) appendRealtimeToolResult(call *llm.FunctionCall, output *llm.FunctionCallOutput) {
	ma.appendRealtimeToolResults([]*llm.FunctionCall{call}, []*llm.FunctionCallOutput{output})
}

func (ma *MultimodalAgent) appendRealtimeToolResults(calls []*llm.FunctionCall, outputs []*llm.FunctionCallOutput) {
	if len(calls) != len(outputs) {
		ma.session.Logger().Errorw("failed to append realtime tool results", ErrFunctionToolEventLengthMismatch)
		return
	}
	type realtimeToolResult struct {
		call   *llm.FunctionCall
		output *llm.FunctionCallOutput
	}
	var results []realtimeToolResult
	var eventCalls []*llm.FunctionCall
	var eventOutputs []*llm.FunctionCallOutput
	for i, output := range outputs {
		call := calls[i]
		if call != nil {
			eventCalls = append(eventCalls, call)
			eventOutputs = append(eventOutputs, output)
		}
		if output == nil {
			continue
		}
		results = append(results, realtimeToolResult{call: call, output: output})
	}
	if len(results) == 0 && len(eventCalls) == 0 {
		return
	}
	if ma.chatCtx != nil {
		for _, result := range results {
			if result.call != nil {
				ma.chatCtx.Append(result.call)
			}
			ma.chatCtx.Append(result.output)
		}
	}
	var ev *FunctionToolsExecutedEvent
	if ma.session != nil && len(eventOutputs) > 0 {
		var err error
		ev, err = NewFunctionToolsExecutedEvent(eventCalls, eventOutputs)
		if err != nil {
			ma.session.Logger().Errorw("failed to create realtime function tools executed event", err)
			return
		}
		for _, result := range results {
			if !result.output.SuppressReply {
				ev.ReplyRequired = true
				break
			}
		}
		emitted := ma.session.EmitFunctionToolsExecuted(*ev)
		ev = &emitted
	}
	syncFailed := false
	if len(results) > 0 && ma.rtSession != nil && ma.chatCtx != nil {
		if err := ma.rtSession.UpdateChatContext(ma.chatCtx); err != nil {
			if errors.Is(err, context.Canceled) {
				return
			}
			syncFailed = true

			ma.session.Logger().Errorw("failed to update realtime session chat context with tool result", err)
			if ma.session != nil {
				ma.session.EmitError(ErrorEvent{
					Error:  llm.NewRealtimeModelError(llm.RealtimeLabel(ma.model), err, false),
					Source: ma.model,
				})
			}
		}
	}
	if ev == nil {
		return
	}
	if !ev.HasToolReply() {
		return
	}
	if ma.realtimeCapabilities().AutoToolReplyGeneration {
		if syncFailed {
			return
		}
		ma.installPendingRealtimeAutoToolReply()
		return
	}
	ma.generateRealtimeToolReply()
}

func (ma *MultimodalAgent) realtimeCapabilities() llm.RealtimeCapabilities {
	if ma.model == nil {
		return llm.RealtimeCapabilities{}
	}
	return ma.model.Capabilities()
}

func (ma *MultimodalAgent) generateRealtimeToolReply() {
	ma.mu.Lock()
	rtSession := ma.rtSession
	ma.mu.Unlock()
	if rtSession == nil {
		return
	}
	if err := rtSession.Interrupt(); err != nil {
		ma.session.Logger().Warnw("failed to interrupt realtime session before tool reply", err)
	}
	if err := rtSession.GenerateReply(llm.RealtimeGenerateReplyOptions{ToolChoice: "auto"}); err != nil {
		if errors.Is(err, context.Canceled) {
			return
		}

		ma.session.Logger().Errorw("failed to generate realtime tool reply", err)
		if ma.session != nil {
			ma.session.EmitError(ErrorEvent{
				Error:  llm.NewRealtimeModelError(llm.RealtimeLabel(ma.model), err, true),
				Source: ma.model,
			})
		}
	}
}

func (ma *MultimodalAgent) installPendingRealtimeAutoToolReply() {
	ma.mu.Lock()
	if ma.pendingAutoToolReply != nil {
		ma.mu.Unlock()
		return
	}
	session := ma.session
	if session == nil {
		ma.mu.Unlock()
		return
	}

	pending := newSpeechHandleWithLogger(false, DefaultInputDetails(), ma.session.Logger())
	ma.pendingAutoToolReply = pending
	ma.mu.Unlock()

	if !session.watchActiveRunSpeechHandle(pending) {
		ma.releasePendingRealtimeAutoToolReply(pending)
		return
	}

	timer := time.AfterFunc(5*time.Second, func() {
		ma.session.Logger().Warnw("timed out waiting for realtime auto tool reply", nil)
		ma.releasePendingRealtimeAutoToolReply(pending)
	})
	ma.mu.Lock()
	if ma.pendingAutoToolReply == pending {
		ma.pendingAutoToolReplyTimer = timer
		ma.mu.Unlock()
		return
	}
	ma.mu.Unlock()
	timer.Stop()
}

func (ma *MultimodalAgent) attachPendingRealtimeAutoToolReply(handle *SpeechHandle) {
	ma.mu.Lock()
	pending := ma.pendingAutoToolReply
	timer := ma.pendingAutoToolReplyTimer
	if pending != nil {
		ma.pendingAutoToolReply = nil
		ma.pendingAutoToolReplyTimer = nil
	}
	session := ma.session
	ma.mu.Unlock()

	if pending == nil {
		return
	}
	if timer != nil {
		timer.Stop()
	}
	if session != nil {
		session.watchActiveRunSpeechHandle(handle)
	}
	pending.MarkDone()
}

func (ma *MultimodalAgent) releasePendingRealtimeAutoToolReply(pending *SpeechHandle) {
	ma.mu.Lock()
	if ma.pendingAutoToolReply != pending {
		ma.mu.Unlock()
		return
	}
	timer := ma.pendingAutoToolReplyTimer
	ma.pendingAutoToolReply = nil
	ma.pendingAutoToolReplyTimer = nil
	ma.mu.Unlock()

	if timer != nil {
		timer.Stop()
	}
	pending.MarkDone()
}

func (ma *MultimodalAgent) OnAudioFrame(ctx context.Context, frame *model.AudioFrame) {
	select {
	case ma.audioInCh <- frame:
	default:
	}
}

func (ma *MultimodalAgent) OnVideoFrame(ctx context.Context, frame *images.VideoFrame) {
	ma.mu.Lock()
	rtSession := ma.rtSession
	session := ma.session
	ma.mu.Unlock()
	if rtSession == nil {
		return
	}
	if err := rtSession.PushVideo(frame); err != nil {
		if errors.Is(err, context.Canceled) {
			return
		}

		ma.session.Logger().Errorw("failed to push video to multimodal session", err)
		if session != nil {
			session.EmitError(ErrorEvent{
				Error:  llm.NewRealtimeError("failed to push video to realtime session", err),
				Source: rtSession,
			})
		}
	}
}
