package agent

import (
	"context"
	"math"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/cavos-io/rtp-agent/core/audio/model"
	"github.com/cavos-io/rtp-agent/core/tts"
)

type timedTextSource int

const (
	timedTextUndecided timedTextSource = iota
	timedTextWords
	timedTextPaced
)

// TranscriptSynchronizer drip-feeds text to match the playout speed of audio.
type TranscriptSynchronizer struct {
	ctx    context.Context
	cancel context.CancelFunc

	textCh  chan string
	audioCh chan *model.AudioFrame
	eventCh chan string

	mu             sync.Mutex
	textBuffer     string
	playedAudioDur time.Duration
	audioStartedAt time.Time
	playedFor      func() time.Duration // when set, the transport's clock: from first write, pauses excluded
	yieldedTextDur time.Duration
	speakingRate   float64 // syllables per second

	expectTimed bool
	timedSource timedTextSource
	timedWords  []tts.TimedString
	lastStart   float64
	maxEnd      float64
	timeOffset  float64
	shadow      string
	fallback    string

	closed      bool
	interrupted bool
	discarded   bool
}

// NewTranscriptSynchronizer initializes the synchronizer. Default speaking rate is usually ~3.83 syllables/sec.
func NewTranscriptSynchronizer(speakingRate float64) *TranscriptSynchronizer {
	if speakingRate <= 0 {
		speakingRate = 3.83
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &TranscriptSynchronizer{
		ctx:          ctx,
		cancel:       cancel,
		textCh:       make(chan string, 100),
		audioCh:      make(chan *model.AudioFrame, 100),
		eventCh:      make(chan string, 100),
		speakingRate: speakingRate,
	}

	go s.run()
	return s
}

func (s *TranscriptSynchronizer) done() <-chan struct{} {
	if s.ctx == nil {
		return nil
	}
	return s.ctx.Done()
}

func (s *TranscriptSynchronizer) PushText(text string) {
	s.mu.Lock()
	if s.closed || s.interrupted {
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()
	select {
	case s.textCh <- text:
	case <-s.done():
	}
}

func (s *TranscriptSynchronizer) PushAudio(frame *model.AudioFrame) {
	s.mu.Lock()
	if s.closed || s.interrupted {
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()
	select {
	case s.audioCh <- frame:
	case <-s.done():
	}
}

// SetPlayoutClock paces captions by how long audio has really played: from the transport's
// first written frame, with output pauses left out. Audio parked behind a pause, before or
// during playout, is then not counted as heard. playedFor returns zero until playout begins.
func (s *TranscriptSynchronizer) SetPlayoutClock(playedFor func() time.Duration) {
	s.mu.Lock()
	s.playedFor = playedFor
	s.mu.Unlock()
}

func (s *TranscriptSynchronizer) EventCh() <-chan string {
	return s.eventCh
}

func (s *TranscriptSynchronizer) ExpectTimedText() {
	s.mu.Lock()
	s.expectTimed = true
	s.mu.Unlock()
}

func (s *TranscriptSynchronizer) PushTimedText(ts tts.TimedString) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.expectTimed || s.interrupted || ts.Text == "" {
		return
	}
	timed := ts.EndTime > ts.StartTime
	switch s.timedSource {
	case timedTextUndecided:
		if !timed {
			s.paceTTSTextLocked(ts.Text, "untimed_tts_text")
			return
		}
		s.timedSource = timedTextWords
		s.textBuffer, s.shadow = "", ""
		s.lastStart, s.maxEnd = ts.StartTime, ts.EndTime
		s.timedWords = append(s.timedWords, ts)
	case timedTextWords:
		if !timed {
			ts.StartTime = max(ts.StartTime+s.timeOffset, s.lastStart)
			s.timedWords = append(s.timedWords, ts)
			return
		}
		if ts.StartTime+s.timeOffset < s.lastStart {
			s.timeOffset = s.maxEnd
			s.fallback = "timing_backwards"
		}
		ts.StartTime += s.timeOffset
		ts.EndTime += s.timeOffset
		s.lastStart, s.maxEnd = ts.StartTime, max(s.maxEnd, ts.EndTime)
		s.timedWords = append(s.timedWords, ts)
	case timedTextPaced:
		s.textBuffer += ts.Text
	}
}

func (s *TranscriptSynchronizer) paceTTSTextLocked(text, reason string) {
	s.timedSource = timedTextPaced
	s.fallback = reason
	s.textBuffer, s.shadow = text, ""
	s.yieldedTextDur = 0
}

func (s *TranscriptSynchronizer) TimedTextFallback() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fallback
}

func joinTimedText(words []tts.TimedString) string {
	var b strings.Builder
	for _, w := range words {
		b.WriteString(w.Text)
	}
	return b.String()
}

// Interrupt immediately flushes the remaining text buffer to the event channel and stops syncing.
// After Discard the buffer is dropped instead, so a killed sentence is never published.
func (s *TranscriptSynchronizer) Interrupt() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.interrupted = true
	for {
		select {
		case text := <-s.textCh:
			if s.timedSource == timedTextUndecided {
				s.textBuffer += text
			}
		default:
			if rest := s.remainingLocked(); rest != "" {
				select {
				case s.eventCh <- rest:
				default:
					select {
					case s.eventCh <- rest:
					case <-s.done():
					}
				}
			}
			s.textBuffer, s.shadow, s.timedWords = "", "", nil
			return
		}
	}
}

func (s *TranscriptSynchronizer) remainingLocked() string {
	switch {
	case s.timedSource == timedTextWords:
		if s.discarded {
			return ""
		}
		return joinTimedText(s.timedWords)
	case s.expectTimed && s.timedSource == timedTextUndecided:
		if s.fallback == "" {
			s.fallback = "no_tts_text"
		}
		if s.discarded {
			return s.shadow
		}
		return s.shadow + s.textBuffer
	case s.discarded:
		return ""
	default:
		return s.textBuffer
	}
}

func (s *TranscriptSynchronizer) Discard() {
	s.mu.Lock()
	s.discarded = true
	s.mu.Unlock()

	s.Close()
}

func (s *TranscriptSynchronizer) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	s.mu.Unlock()

	s.cancel()
}

func countSyllables(text string) int {
	// A fast heuristic syllable counter using vowel groups
	text = strings.ToLower(text)
	text = regexp.MustCompile(`[^a-z]`).ReplaceAllString(text, "")

	if len(text) == 0 {
		return 0
	}
	if len(text) <= 3 {
		return 1
	}

	text = strings.TrimSuffix(text, "es")
	text = strings.TrimSuffix(text, "ed")
	text = strings.TrimSuffix(text, "e")

	vowels := regexp.MustCompile(`[aeiouy]+`)
	matches := vowels.FindAllStringIndex(text, -1)

	count := len(matches)
	if count == 0 {
		return 1
	}
	return count
}

func (s *TranscriptSynchronizer) run() {
	defer close(s.eventCh)

	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-s.done():
			s.Interrupt()
			return

		case text, ok := <-s.textCh:
			if !ok {
				return
			}
			s.mu.Lock()
			if s.interrupted || s.timedSource != timedTextUndecided {
				s.mu.Unlock()
				continue
			}
			s.textBuffer += text
			s.mu.Unlock()

		case frame, ok := <-s.audioCh:
			if !ok {
				return
			}
			if frame != nil && frame.SampleRate > 0 {
				dur := time.Duration(float64(frame.SamplesPerChannel)/float64(frame.SampleRate)*1000.0) * time.Millisecond
				s.mu.Lock()
				if !s.interrupted {
					if s.audioStartedAt.IsZero() {
						s.audioStartedAt = time.Now()
					}
					s.playedAudioDur += dur
				}
				s.mu.Unlock()
			}

		case <-ticker.C:
			if toEmit := s.nextCaption(); toEmit != "" {
				select {
				case s.eventCh <- toEmit:
				case <-s.done():
				}
			}
		}
	}
}

func (s *TranscriptSynchronizer) heardLocked() time.Duration {
	var played time.Duration
	if s.playedFor != nil {
		played = s.playedFor()
	} else if !s.audioStartedAt.IsZero() {
		played = time.Since(s.audioStartedAt)
	}
	return min(s.playedAudioDur, played)
}

func (s *TranscriptSynchronizer) nextCaption() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.interrupted {
		return ""
	}
	heard := s.heardLocked()
	if s.timedSource == timedTextWords {
		n := 0
		for heard > 0 && n < len(s.timedWords) && s.timedWords[n].StartTime <= heard.Seconds() {
			n++
		}
		released := joinTimedText(s.timedWords[:n])
		s.timedWords = s.timedWords[n:]
		return released
	}
	toEmit := s.pacedLocked(heard)
	if s.expectTimed && s.timedSource == timedTextUndecided {
		s.shadow += toEmit
		return ""
	}
	return toEmit
}

func (s *TranscriptSynchronizer) pacedLocked(heard time.Duration) string {
	if s.textBuffer == "" {
		return ""
	}
	// How much audio time has passed that hasn't been covered by text yet?
	timeDebt := heard - s.yieldedTextDur
	if timeDebt <= 0 {
		return ""
	}

	// Calculate how many syllables we should emit for this time debt
	syllablesToEmit := int(math.Max(1.0, timeDebt.Seconds()*s.speakingRate))

	words := strings.Fields(s.textBuffer)
	var toEmit string
	var remaining string
	var emittedSyllables int

	for i, word := range words {
		syl := countSyllables(word)
		if emittedSyllables+syl > syllablesToEmit && toEmit != "" {
			remaining = strings.Join(words[i:], " ")
			// Preserve trailing spaces if the original had them
			if strings.HasSuffix(s.textBuffer, " ") {
				remaining += " "
			}
			break
		}
		toEmit += word + " "
		emittedSyllables += syl
	}

	if toEmit == "" {
		// Even the first word is too long, but we must emit something eventually
		// If debt is very high (e.g. 1 sec), force emit
		if timeDebt > time.Second && len(words) > 0 {
			toEmit = words[0] + " "
			remaining = strings.Join(words[1:], " ")
			emittedSyllables = countSyllables(words[0])
		}
	}

	if toEmit != "" {
		// Calculate estimated duration of what we just emitted
		estDur := time.Duration(float64(emittedSyllables)/s.speakingRate*1000.0) * time.Millisecond
		s.yieldedTextDur += estDur
		s.textBuffer = remaining
	}
	return toEmit
}
