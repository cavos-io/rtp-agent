package livekit

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cavos-io/rtp-agent/core/agent"
	"github.com/cavos-io/rtp-agent/core/audio/model"
)

type failingRecordingWriter struct {
	writeErr error
	closeErr error
}

func (w *failingRecordingWriter) WritePCM([]int16) (int, error) { return 0, w.writeErr }
func (w *failingRecordingWriter) Close() error                  { return w.closeErr }

func TestRecorderIOFlushRejectsInvalidSampleRate(t *testing.T) {
	for _, rate := range []int{-1, 0, 1 << 32} {
		recorder := NewRecorderIO(nil)
		recorder.flush(rate, time.Now(), true)
		if !errors.Is(recorder.recordingError(), errInvalidRecordingSampleRate) {
			t.Fatalf("flush(%d) error = %v", rate, recorder.recordingError())
		}
	}
}

func TestRecorderIORecordingStartedAtReturnsNilBeforeAudio(t *testing.T) {
	recorder := NewRecorderIO(&agent.AgentSession{})

	if got := recorder.RecordingStartedAt(); got != nil {
		t.Fatalf("RecordingStartedAt() = %v, want nil before recorded audio", got)
	}
}

func TestRecorderIORecordingStartedAtReturnsEarliestAudioTime(t *testing.T) {
	recorder := NewRecorderIO(&agent.AgentSession{})
	inputStart := time.Unix(100, 0)
	outputStart := time.Unix(90, 0)
	recorder.InputStartTime = &inputStart
	recorder.OutputStartTime = &outputStart

	got := recorder.RecordingStartedAt()
	if got == nil {
		t.Fatal("RecordingStartedAt() = nil, want earliest timestamp")
	}
	if !got.Equal(outputStart) {
		t.Fatalf("RecordingStartedAt() = %v, want output start %v", got, outputStart)
	}
}

func TestRecorderIORecordingStartedAtHandlesSingleSideAudio(t *testing.T) {
	recorder := NewRecorderIO(&agent.AgentSession{})
	inputStart := time.Unix(100, 0)
	recorder.InputStartTime = &inputStart

	got := recorder.RecordingStartedAt()
	if got == nil {
		t.Fatal("RecordingStartedAt() = nil, want input timestamp")
	}
	if !got.Equal(inputStart) {
		t.Fatalf("RecordingStartedAt() = %v, want input start %v", got, inputStart)
	}
}

func TestRecorderIOPopulateSessionReportSetsRecorderOwnedMetadata(t *testing.T) {
	recorder := NewRecorderIO(&agent.AgentSession{})
	inputStart := time.Unix(100, 250000000)
	recorder.InputStartTime = &inputStart
	recorder.outPath = ".tmp/session.ogg"
	report := agent.NewSessionReport()
	report.Timestamp = 145.75

	recorder.PopulateSessionReport(report)

	if report.AudioRecordingPath == nil {
		t.Fatal("AudioRecordingPath = nil, want recorder output path")
	}
	if *report.AudioRecordingPath != ".tmp/session.ogg" {
		t.Fatalf("AudioRecordingPath = %q, want %q", *report.AudioRecordingPath, ".tmp/session.ogg")
	}
	if strings.HasPrefix(*report.AudioRecordingPath, "/") {
		t.Fatalf("AudioRecordingPath = %q, want workspace-local relative path", *report.AudioRecordingPath)
	}
	if report.AudioRecordingStartedAt == nil {
		t.Fatal("AudioRecordingStartedAt = nil, want recorder start time")
	}
	wantStartedAt := 100.25
	if *report.AudioRecordingStartedAt != wantStartedAt {
		t.Fatalf("AudioRecordingStartedAt = %v, want %v", *report.AudioRecordingStartedAt, wantStartedAt)
	}
	if report.Duration != nil {
		t.Fatalf("Duration = %v, want nil until JobContext.MakeSessionReport", *report.Duration)
	}
}

func TestRecorderIOLifecycleAccessorsReturnRecordingStateAndOutputPath(t *testing.T) {
	recorder := NewRecorderIO(&agent.AgentSession{})

	if recorder.Recording() {
		t.Fatal("Recording() before start = true, want false")
	}
	if got := recorder.OutputPath(); got != "" {
		t.Fatalf("OutputPath() before start = %q, want empty", got)
	}

	recorder.started = true
	recorder.outPath = ".tmp/session.ogg"

	if !recorder.Recording() {
		t.Fatal("Recording() = false, want true")
	}
	if got := recorder.OutputPath(); got != ".tmp/session.ogg" {
		t.Fatalf("OutputPath() = %q, want .tmp/session.ogg", got)
	}
}

func TestRecorderIOStopMarksRecorderStopped(t *testing.T) {
	recorder := NewRecorderIO(&agent.AgentSession{})
	recorder.started = true

	if err := recorder.Stop(); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}

	if recorder.started {
		t.Fatal("started = true after Stop(), want false")
	}
}

func TestRecorderIOStopFlushesAndClosesOutput(t *testing.T) {
	recorder := NewRecorderIO(&agent.AgentSession{})
	outputPath := filepath.Join(t.TempDir(), "session.ogg")
	const sampleRate = 48000
	if err := recorder.Start(outputPath, sampleRate); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	frame := &model.AudioFrame{
		Data:              make([]byte, 960*2),
		SampleRate:        sampleRate,
		NumChannels:       1,
		SamplesPerChannel: 960,
	}
	for i := 0; i < len(frame.Data); i += 2 {
		frame.Data[i] = byte(i)
		frame.Data[i+1] = byte(i >> 8)
	}
	recorder.RecordInput(frame)

	if err := recorder.Stop(); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
	info, err := os.Stat(outputPath)
	if err != nil {
		t.Fatalf("Stat recording after Stop(): %v", err)
	}
	if info.Size() == 0 {
		t.Fatal("recording size after Stop() = 0, want flushed and closed output")
	}
}

func TestRecorderIOFinalizedAudioUploadsThroughSessionReport(t *testing.T) {
	uploadedAudio := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reader, err := r.MultipartReader()
		if err != nil {
			t.Errorf("MultipartReader: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		for {
			part, err := reader.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Errorf("NextPart: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if part.FormName() != "audio" {
				continue
			}
			data, err := io.ReadAll(part)
			if err != nil {
				t.Errorf("ReadAll(audio): %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			uploadedAudio <- data
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	t.Setenv("LIVEKIT_OBSERVABILITY_URL", server.URL)

	recorder := NewRecorderIO(&agent.AgentSession{})
	roomIO := &RoomIO{Recorder: recorder}
	outputPath := filepath.Join(t.TempDir(), "session.ogg")
	const sampleRate = 48000
	if err := recorder.Start(outputPath, sampleRate); err != nil {
		t.Fatal(err)
	}
	recorder.RecordInput(&model.AudioFrame{
		Data:              make([]byte, 960*2),
		SampleRate:        sampleRate,
		NumChannels:       1,
		SamplesPerChannel: 960,
	})
	if err := roomIO.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile(outputPath)
	if err != nil {
		t.Fatal(err)
	}
	report := agent.NewSessionReport()
	report.RecordingOptions = agent.RecordingOptions{Audio: true}
	roomIO.PopulateSessionReport(report)
	if err := agent.UploadSessionRecording("wss://tenant.livekit.cloud", "key", "secret", report); err != nil {
		t.Fatal(err)
	}

	select {
	case got := <-uploadedAudio:
		if !bytes.Equal(got, want) {
			t.Fatalf("uploaded audio bytes differ: got %d bytes, want %d", len(got), len(want))
		}
	case <-time.After(time.Second):
		t.Fatal("recording upload contained no audio part")
	}
}

func TestRecorderIORotatesToNewFileOnStopThenStart(t *testing.T) {
	recorder := NewRecorderIO(&agent.AgentSession{})
	dir := t.TempDir()
	const sampleRate = 48000

	frame := func() *model.AudioFrame {
		f := &model.AudioFrame{
			Data:              make([]byte, 960*2),
			SampleRate:        sampleRate,
			NumChannels:       1,
			SamplesPerChannel: 960,
		}
		for i := 0; i < len(f.Data); i += 2 {
			f.Data[i] = byte(i)
			f.Data[i+1] = byte(i >> 8)
		}
		return f
	}

	firstPath := filepath.Join(dir, "audio.ogg")
	if err := recorder.Start(firstPath, sampleRate); err != nil {
		t.Fatalf("Start(first) error = %v", err)
	}
	recorder.RecordInput(frame())
	if !recorder.Recording() {
		t.Fatal("Recording() = false during first segment, want true")
	}
	if err := recorder.Stop(); err != nil {
		t.Fatalf("Stop(first) error = %v", err)
	}
	if recorder.Recording() {
		t.Fatal("Recording() = true after Stop(first), want false")
	}

	secondPath := filepath.Join(dir, "room-transfer-topic.ogg")
	if err := recorder.Start(secondPath, sampleRate); err != nil {
		t.Fatalf("Start(second) error = %v", err)
	}
	if got := recorder.OutputPath(); got != secondPath {
		t.Fatalf("OutputPath() = %q after rotation, want %q", got, secondPath)
	}
	recorder.RecordInput(frame())
	if err := recorder.Stop(); err != nil {
		t.Fatalf("Stop(second) error = %v", err)
	}

	for _, path := range []string{firstPath, secondPath} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("Stat(%q) after rotation: %v", path, err)
		}
		if info.Size() == 0 {
			t.Fatalf("segment %q size = 0, want flushed and closed output", path)
		}
	}
}

func TestRecorderIOStopReturnsWriteFailure(t *testing.T) {
	wantErr := errors.New("disk full")
	recorder := NewRecorderIO(&agent.AgentSession{})
	recorder.writer = &failingRecordingWriter{writeErr: wantErr}
	recorder.started = true
	recorder.closeComplete = make(chan struct{})
	recorder.timelineStart = timePointer(time.Unix(100, 0))
	recorder.now = func() time.Time { return time.Unix(101, 0) }
	recorder.inFrames = []recordedAudioFrame{{
		frame:      &model.AudioFrame{Data: make([]byte, 2), SampleRate: 1, NumChannels: 1, SamplesPerChannel: 1},
		receivedAt: time.Unix(100, 0),
	}}
	go recorder.recordLoop(1, recorder.done, recorder.closeComplete)

	if err := recorder.Stop(); !errors.Is(err, wantErr) {
		t.Fatalf("Stop() error = %v, want %v", err, wantErr)
	}
}

func TestRecorderIOStopReturnsCloseFailure(t *testing.T) {
	wantErr := errors.New("mux close failed")
	recorder := NewRecorderIO(&agent.AgentSession{})
	recorder.writer = &failingRecordingWriter{closeErr: wantErr}
	recorder.started = true
	recorder.closeComplete = make(chan struct{})
	go recorder.recordLoop(1, recorder.done, recorder.closeComplete)

	if err := recorder.Stop(); !errors.Is(err, wantErr) {
		t.Fatalf("Stop() error = %v, want %v", err, wantErr)
	}
}

func timePointer(value time.Time) *time.Time { return &value }

func TestRecorderIOResamplesFramesToRecordingRate(t *testing.T) {
	recorder := NewRecorderIO(&agent.AgentSession{})
	now := time.Unix(100, 0)
	recorder.now = func() time.Time { return now }
	if err := recorder.Start(filepath.Join(t.TempDir(), "session.ogg"), 48000); err != nil {
		t.Fatalf("Start() error = %v", err)
	}

	recorder.RecordInput(&model.AudioFrame{
		Data:              make([]byte, 24000*2),
		SampleRate:        24000,
		NumChannels:       1,
		SamplesPerChannel: 24000,
	})
	now = now.Add(time.Second)
	if err := recorder.Stop(); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}

	if recorder.timestamp != 48000 {
		t.Fatalf("encoded timestamp = %d, want 48000 samples for one second", recorder.timestamp)
	}
}

func TestRecorderIOResamplingInterpolatesPCM(t *testing.T) {
	frame := &model.AudioFrame{
		Data:              []byte{0, 0, 0xe8, 0x03},
		SampleRate:        2,
		NumChannels:       1,
		SamplesPerChannel: 2,
	}

	resampled, err := resampleRecordedAudioFrame(frame, 4)
	if err != nil {
		t.Fatalf("resampleRecordedAudioFrame() error = %v", err)
	}
	want := []byte{0, 0, 0xf4, 0x01, 0xe8, 0x03, 0xe8, 0x03}
	if string(resampled.Data) != string(want) {
		t.Fatalf("resampled PCM = %v, want linearly interpolated %v", resampled.Data, want)
	}
}

func TestRecorderIOPlacesConsecutiveFramesOnMediaTimeline(t *testing.T) {
	recorder := NewRecorderIO(&agent.AgentSession{})
	now := time.Unix(100, 0)
	recorder.now = func() time.Time { return now }
	if err := recorder.Start(filepath.Join(t.TempDir(), "session.ogg"), 48000); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	frame := &model.AudioFrame{
		Data:              make([]byte, 480*2),
		SampleRate:        48000,
		NumChannels:       1,
		SamplesPerChannel: 480,
	}
	recorder.RecordInput(frame)
	recorder.RecordInput(frame)

	if got := recorder.inFrames[1].receivedAt.Sub(recorder.inFrames[0].receivedAt); got != 10*time.Millisecond {
		t.Fatalf("consecutive frame offset = %v, want 10ms media duration", got)
	}
	now = now.Add(time.Second)
	recorder.RecordInput(frame)
	if got := recorder.inFrames[2].receivedAt; !got.Equal(now) {
		t.Fatalf("frame after media gap starts at %v, want wall time %v", got, now)
	}
	recorder.inputNextTime = now.Add(time.Second)
	recorder.RecordInput(frame)
	if got := recorder.inFrames[3].receivedAt; !got.Equal(now.Add(time.Second)) {
		t.Fatalf("buffered frame starts at %v, want media cursor %v", got, now.Add(time.Second))
	}
	if err := recorder.Stop(); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
}

func TestRecorderIOPreservesElapsedSilence(t *testing.T) {
	recorder := NewRecorderIO(&agent.AgentSession{})
	now := time.Unix(100, 0)
	recorder.now = func() time.Time { return now }
	if err := recorder.Start(filepath.Join(t.TempDir(), "session.ogg"), 48000); err != nil {
		t.Fatalf("Start() error = %v", err)
	}

	recorder.RecordOutput(&model.AudioFrame{
		Data:              make([]byte, 480*2),
		SampleRate:        24000,
		NumChannels:       1,
		SamplesPerChannel: 480,
	})
	now = now.Add(time.Second)
	if err := recorder.Stop(); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}

	if recorder.timestamp != 48000 {
		t.Fatalf("encoded timestamp = %d, want one second including trailing silence", recorder.timestamp)
	}
}

func TestRecorderIORecordAuxKeepsPerTrackTimelines(t *testing.T) {
	recorder := NewRecorderIO(&agent.AgentSession{})
	now := time.Unix(100, 0)
	recorder.now = func() time.Time { return now }
	if err := recorder.Start(filepath.Join(t.TempDir(), "session.ogg"), 48000); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	frame := &model.AudioFrame{
		Data:              make([]byte, 480*2),
		SampleRate:        48000,
		NumChannels:       1,
		SamplesPerChannel: 480,
	}

	recorder.RecordAux("track-a", frame)
	recorder.RecordAux("track-b", frame)
	recorder.RecordAux("track-a", frame)
	recorder.RecordAux("track-b", frame)

	if got := recorder.auxFrames[1].receivedAt; !got.Equal(now) {
		t.Fatalf("first frame of second track starts at %v, want wall time %v", got, now)
	}
	if got := recorder.auxFrames[2].receivedAt.Sub(recorder.auxFrames[0].receivedAt); got != 10*time.Millisecond {
		t.Fatalf("consecutive frame offset for track-a = %v, want 10ms media duration", got)
	}
	if got := recorder.auxFrames[3].receivedAt.Sub(recorder.auxFrames[1].receivedAt); got != 10*time.Millisecond {
		t.Fatalf("consecutive frame offset for track-b = %v, want 10ms media duration", got)
	}
	if err := recorder.Stop(); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
}

func TestMixRecordedChannelSumsOverlapAndClamps(t *testing.T) {
	stereo := []int16{100, 0, 32000, 0, -32000, 0}
	frames := []normalizedRecordedFrame{{startSample: 0, samples: []int16{25, 1000, -1000}}}

	mixRecordedChannel(stereo, frames, 0, 0)

	if stereo[0] != 125 {
		t.Fatalf("mixed sample = %d, want 125", stereo[0])
	}
	if stereo[2] != 32767 {
		t.Fatalf("clipped positive sample = %d, want 32767", stereo[2])
	}
	if stereo[4] != -32768 {
		t.Fatalf("clipped negative sample = %d, want -32768", stereo[4])
	}
	if stereo[1] != 0 || stereo[3] != 0 || stereo[5] != 0 {
		t.Fatalf("other channel modified: %v", stereo)
	}
}

func TestMixRecordedChannelHandlesFrameBeforeBuffer(t *testing.T) {
	stereo := make([]int16, 4)
	frames := []normalizedRecordedFrame{{startSample: -1, samples: []int16{111, 222, 333}}}

	mixRecordedChannel(stereo, frames, 0, 1)

	if stereo[1] != 222 || stereo[3] != 333 {
		t.Fatalf("stereo = %v, want frame tail mixed from buffer start on channel 1", stereo)
	}
	if stereo[0] != 0 || stereo[2] != 0 {
		t.Fatalf("channel 0 modified: %v", stereo)
	}
}

type capturingRecordingWriter struct {
	pcm []int16
}

func (w *capturingRecordingWriter) WritePCM(samples []int16) (int, error) {
	w.pcm = append(w.pcm, samples...)
	return len(samples) / 2, nil
}

func (w *capturingRecordingWriter) Close() error { return nil }

func TestRecorderIOFlushMixesAuxOntoOutputChannel(t *testing.T) {
	recorder := NewRecorderIO(&agent.AgentSession{})
	now := time.Unix(100, 0)
	recorder.now = func() time.Time { return now }
	writer := &capturingRecordingWriter{}
	recorder.started = true
	recorder.writer = writer

	pcm := make([]byte, 480*2)
	for i := 0; i < 480; i++ {
		pcm[i*2] = 16
	}
	recorder.RecordAux("track-a", &model.AudioFrame{
		Data:              pcm,
		SampleRate:        48000,
		NumChannels:       1,
		SamplesPerChannel: 480,
	})
	recorder.flush(48000, now.Add(10*time.Millisecond), true)

	if len(writer.pcm) == 0 {
		t.Fatal("no samples written")
	}
	var left, right int64
	for i := 0; i+1 < len(writer.pcm); i += 2 {
		left += int64(writer.pcm[i])
		right += int64(writer.pcm[i+1])
	}
	if left != 0 {
		t.Fatalf("aux audio on input channel, sum = %d, want 0", left)
	}
	if right != 480*16 {
		t.Fatalf("aux audio on output channel sum = %d, want %d", right, 480*16)
	}
}

func TestRecorderIOPreservesBurstAndFollowingGap(t *testing.T) {
	for _, channel := range []string{"input", "output", "aux"} {
		t.Run(channel, func(t *testing.T) {
			r := NewRecorderIO(nil)
			now := time.Unix(100, 0)
			r.now = func() time.Time { return now }
			writer := &capturingRecordingWriter{}
			r.started, r.writer = true, writer
			record := r.RecordInput
			side := 0
			if channel == "output" {
				record, side = r.RecordOutput, 1
			}
			if channel == "aux" {
				record, side = func(f *model.AudioFrame) { r.RecordAux("track", f) }, 1
			}
			for marker := 1; marker <= 41; marker++ {
				if marker == 41 {
					now = now.Add(2 * time.Second)
				}
				data := make([]byte, 960*2)
				for i := 0; i < 960; i++ {
					data[i*2] = byte(marker)
				}
				record(&model.AudioFrame{Data: data, SampleRate: 48000, NumChannels: 1, SamplesPerChannel: 960})
			}
			r.flush(48000, now.Add(20*time.Millisecond), true)
			if len(writer.pcm) != 96960*2 {
				t.Fatalf("samples = %d, want %d", len(writer.pcm), 96960*2)
			}
			// Check frame interiors; timestamp-to-sample conversion can round
			// a boundary by one sample.
			for i := 480; i < 96960; i += 960 {
				want := int16(0)
				if i < 38400 {
					want = int16(i/960 + 1)
				}
				if i >= 96000 {
					want = 41
				}
				if got := writer.pcm[i*2+side]; got != want {
					t.Fatalf("sample %d = %d, want %d (burst order and elapsed gap)", i, got, want)
				}
			}
		})
	}
}

// Delayed input still reaches STT; the recorder must preserve the same samples.
func TestRecorderIOPreservesDelayedFramesAcrossFlush(t *testing.T) {
	for _, channel := range []string{"input", "output", "aux"} {
		t.Run(channel, func(t *testing.T) {
			origin := time.Unix(100, 0)
			now := origin
			recorder := NewRecorderIO(nil)
			writer := &capturingRecordingWriter{}
			recorder.started, recorder.writer = true, writer
			recorder.now = func() time.Time { return now }
			pcm := make([]byte, 480*2)
			for i := 0; i < 480; i++ {
				pcm[i*2] = 16
			}
			frame := &model.AudioFrame{Data: pcm, SampleRate: 48000, NumChannels: 1, SamplesPerChannel: 480}
			record := func() {
				switch channel {
				case "input":
					recorder.RecordInput(frame)
				case "output":
					recorder.RecordOutput(frame)
				case "aux":
					recorder.RecordAux("remote", frame)
				}
			}
			for i := 0; i < 240; i++ {
				now = origin.Add(time.Duration(i) * 10 * time.Millisecond)
				record()
			}
			recorder.flush(48000, origin.Add(2500*time.Millisecond), false)
			// 110ms late, within the accepted 500ms continuity window.
			for i := 0; i < 20; i++ {
				now = origin.Add(2510*time.Millisecond + time.Duration(i)*10*time.Millisecond)
				record()
			}
			recorder.flush(48000, origin.Add(2800*time.Millisecond), true)
			index := 0
			if channel != "input" {
				index = 1
			}
			var sum int64
			for i := index; i < len(writer.pcm); i += 2 {
				sum += int64(writer.pcm[i])
			}
			if sum != 1996800 {
				t.Fatalf("recorded PCM sum = %d, want 1996800 (all 124800 samples)", sum)
			}
		})
	}
}

func TestRecorderIOPeriodicFlushRetainsFutureOutputAndDrainsTail(t *testing.T) {
	origin := time.Unix(100, 0)
	recorder := NewRecorderIO(nil)
	writer := &capturingRecordingWriter{}
	recorder.started, recorder.writer = true, writer
	recorder.now = func() time.Time { return origin }
	pcm := make([]byte, 48000*2)
	for i := 0; i < 48000; i++ {
		pcm[i*2] = 16
	}
	recorder.RecordOutput(&model.AudioFrame{Data: pcm, SampleRate: 48000, NumChannels: 1, SamplesPerChannel: 48000})
	recorder.flush(48000, origin.Add(750*time.Millisecond), false)
	if len(writer.pcm) != 24000 {
		t.Fatalf("periodic flush wrote %d stereo samples, want 24000", len(writer.pcm))
	}
	recorder.flush(48000, origin.Add(2*time.Second), true)
	var sum int64
	for i := 1; i < len(writer.pcm); i += 2 {
		sum += int64(writer.pcm[i])
	}
	if sum != 768000 {
		t.Fatalf("drained PCM sum = %d, want 768000 (one full second)", sum)
	}
	if len(recorder.outFrames) != 0 {
		t.Fatal("final flush retained output frames")
	}
}

func TestRecorderIOFlushPreservesLateOutputAndBufferedInput(t *testing.T) {
	r := NewRecorderIO(nil)
	start := time.Unix(100, 0)
	now := start
	r.now = func() time.Time { return now }
	writer := &capturingRecordingWriter{}
	r.started, r.writer = true, writer
	frame := func(n int, marker byte) *model.AudioFrame {
		data := make([]byte, n*2)
		for i := 0; i < n; i++ {
			data[i*2] = marker
		}
		return &model.AudioFrame{Data: data, SampleRate: 1000, NumChannels: 1, SamplesPerChannel: uint32(n)}
	}
	r.RecordInput(frame(800, 1))
	r.RecordOutput(frame(200, 2))
	now = start.Add(450 * time.Millisecond)
	r.flush(1000, now, false)
	now = start.Add(490 * time.Millisecond)
	r.RecordOutput(frame(200, 3))
	now = start.Add(time.Second)
	r.flush(1000, now, true)
	for i := 0; i < 800; i++ {
		right := int16(0)
		if i < 200 {
			right = 2
		} else if i < 400 {
			right = 3
		}
		if writer.pcm[2*i] != 1 || writer.pcm[2*i+1] != right {
			t.Fatalf("sample %d = %v, want [1 %d]", i, writer.pcm[2*i:2*i+2], right)
		}
	}
}
