package google

import (
	"sort"
	"time"

	speechv2pb "cloud.google.com/go/speech/apiv2/speechpb"

	"github.com/cavos-io/rtp-agent/core/audio/model"
)

// Google offsets count PCM sent to one RPC. Keep recent frame arrival times
// so gaps between pushes and time spent reconnecting do not shift old audio.
type googleSTTResultClock struct {
	sent    time.Duration
	frames  []googleSTTResultClockFrame
	invalid bool
}

type googleSTTResultClockFrame struct {
	start, end time.Duration
	receivedAt time.Time
}

func (c *googleSTTResultClock) append(frame *model.AudioFrame, receivedAt time.Time) {
	if c.invalid {
		return
	}
	// V2 sends mono LINEAR16. Count the PCM bytes on the wire.
	if frame.SampleRate == 0 || len(frame.Data)%2 != 0 {
		c.frames = nil
		c.invalid = true
		return
	}
	duration := time.Duration(len(frame.Data)/2) * time.Second / time.Duration(frame.SampleRate)
	if duration <= 0 {
		return
	}
	start := c.sent
	c.sent += duration
	c.frames = append(c.frames, googleSTTResultClockFrame{start: start, end: c.sent, receivedAt: receivedAt})
	for len(c.frames) > 0 && c.frames[0].end <= c.sent-googleSTTReplayBufferDuration {
		c.frames = c.frames[1:]
	}
}

func (c *googleSTTResultClock) audioEnd(offset time.Duration) *float64 {
	if offset <= 0 {
		return nil
	}
	i := sort.Search(len(c.frames), func(i int) bool { return c.frames[i].end >= offset })
	if i == len(c.frames) || offset <= c.frames[i].start || c.frames[i].receivedAt.IsZero() {
		return nil
	}
	frame := c.frames[i]
	end := frame.receivedAt.Add(offset - frame.end)
	value := float64(end.UnixNano()) / float64(time.Second)
	return &value
}

func (s *googleSTTStream) finalAudioEndV2(rpc speechv2pb.Speech_StreamingRecognizeClient, offset time.Duration) *float64 {
	if offset <= 0 || s.owner.Model() != "chirp_3" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if rpc != s.streamV2 {
		return nil
	}
	return s.resultClock.audioEnd(offset)
}
