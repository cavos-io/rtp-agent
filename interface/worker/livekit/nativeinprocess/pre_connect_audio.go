package nativeinprocess

import (
	"context"
	pb "github.com/cavos-io/rtp-agent/interface/worker/livekit/ffipb"
	"google.golang.org/protobuf/proto"
	"time"
)

const preConnectTopic = "lk.agent.pre-connect-audio-buffer"
const maxPreConnectTracks = 8
const maxPreConnectBytes = 4 * 1024 * 1024

// PreConnectAudio owns a completed byte stream. Chunk boundaries are retained for
// encoded packets; decoding and replay belong to the room adapter, off the FFI loop.
type PreConnectAudio struct {
	Info     *pb.ByteStreamInfo
	Chunks   [][]byte
	Received time.Time
}
type preConnectReader struct {
	handle   uint64
	audio    PreConnectAudio
	size     int
	deadline time.Time
	timer    *time.Timer
}

func (s *Session) HasPreConnectBuffer() bool { return s.preConnectAdvertised.Load() }

func (s *Session) PreConnectAudio() <-chan PreConnectAudio { return s.preConnectAudio }

// ConnectMicrophoneCallWithPreConnect adds bounded startup audio delivery. A zero
// timeout disables it. Existing connect APIs retain their audio-only behavior.
func (r *Runtime) ConnectMicrophoneCallWithPreConnect(ctx context.Context, url, token, participant, sid string, chat, record bool, timeout time.Duration) (*Session, error) {
	return r.connectSelected(ctx, url, token, participant, sid, true, chat, record, true, timeout)
}

func (s *Session) stopPreConnect() {
	for sid := range s.preConnectReaders {
		s.discardPreConnect(sid)
	}
	s.preConnectComplete = true
}

func (s *Session) discardPreConnect(sid string) {
	reader := s.preConnectReaders[sid]
	reader.timer.Stop()
	delete(s.preConnectReaders, sid)
}

func (s *Session) selectPreConnect(sid string) {
	for candidate, reader := range s.preConnectReaders {
		if candidate != sid || !time.Now().Before(reader.deadline) || s.preConnectStopped.Load() {
			s.discardPreConnect(candidate)
		} else if reader.handle == 0 {
			// EOS arrived before subscription. The channel has one slot and
			// stopPreConnect prevents a second delivery for this session.
			s.preConnectAudio <- reader.audio
			s.stopPreConnect()
			return
		}
	}
}

func (r *Runtime) openPreConnect(s *Session, ev *pb.ByteStreamOpened) error {
	info := ev.GetReader().GetInfo()
	sid := info.GetAttributes()["trackId"]
	if !s.preConnectEnabled || s.preConnectStopped.Load() || s.preConnectComplete || s.closing || s.ctx.Err() != nil || info.GetTopic() != preConnectTopic || ev.GetParticipantIdentity() != s.participant || sid == "" {
		return nil
	}
	if sid != s.trackSID && (s.subscribedOnce || !s.microphonePreConnect[sid]) {
		return nil
	}
	h := ev.GetReader().GetHandle().GetId()
	if h == 0 || info.GetTotalLength() > maxPreConnectBytes || s.preConnectReaders[sid] != nil || len(s.preConnectReaders) >= maxPreConnectTracks {
		return nil
	}
	timeout := s.preConnectTimeout
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	reader := &preConnectReader{handle: h, audio: PreConnectAudio{Info: proto.Clone(info).(*pb.ByteStreamInfo), Received: time.Now()}, deadline: time.Now().Add(timeout)}
	_, err := r.b.request(&pb.FfiRequest{Message: &pb.FfiRequest_ByteReadIncremental{ByteReadIncremental: &pb.ByteStreamReaderReadIncrementalRequest{ReaderHandle: proto.Uint64(h)}}})
	if err != nil {
		return nil
	}
	// take_handle transfers the reader to the native task, as for text streams.
	ev.Reader.Handle.Id = proto.Uint64(0)
	reader.timer = time.AfterFunc(timeout, r.notify)
	if s.preConnectReaders == nil {
		s.preConnectReaders = make(map[string]*preConnectReader)
	}
	s.preConnectReaders[sid] = reader
	return nil
}
func (r *Runtime) preConnectEvent(ev *pb.ByteStreamReaderEvent) error {
	for s := range r.sessions {
		for sid, reader := range s.preConnectReaders {
			if reader.handle == 0 || reader.handle != ev.GetReaderHandle() {
				continue
			}
			if s.preConnectStopped.Load() || !time.Now().Before(reader.deadline) || s.closing || s.ctx.Err() != nil {
				s.discardPreConnect(sid)
				return nil
			}
			if chunk := ev.GetChunkReceived(); chunk != nil {
				data := chunk.GetContent()
				bytes, chunks := len(data), 1
				for _, pending := range s.preConnectReaders {
					bytes += pending.size
					chunks += len(pending.audio.Chunks)
				}
				if bytes > maxPreConnectBytes || chunks > 4096 {
					s.discardPreConnect(sid)
					return nil
				}
				reader.audio.Chunks = append(reader.audio.Chunks, append([]byte(nil), data...))
				reader.size += len(data)
			}
			if end := ev.GetEos(); end != nil {
				if end.GetError() != nil {
					s.discardPreConnect(sid)
				} else {
					reader.handle = 0
					if s.subscribedOnce {
						s.selectPreConnect(s.trackSID)
					}
				}
			}
			return nil
		}
	}
	return nil
}

// StopPreConnectAudio stops accepting late startup streams after replay or timeout.
func (s *Session) StopPreConnectAudio() { s.preConnectStopped.Store(true); s.rt.notify() }

// InputSubscribed closes when the selected microphone first becomes available.
func (s *Session) InputSubscribed() <-chan struct{} { return s.subscribed }
