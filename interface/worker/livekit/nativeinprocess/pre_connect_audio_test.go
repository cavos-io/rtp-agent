package nativeinprocess

import (
	"context"
	pb "github.com/cavos-io/rtp-agent/interface/worker/livekit/ffipb"
	"google.golang.org/protobuf/proto"
	"testing"
	"time"
)

func TestPreConnectStreamSelectionAndSingleDelivery(t *testing.T) {
	r := &Runtime{sessions: map[*Session]bool{}, wake: make(chan struct{}, 1), b: nativeBackend{request: func(q *pb.FfiRequest) (*pb.FfiResponse, error) {
		if q.GetByteReadIncremental() == nil {
			t.Fatal(q)
		}
		return &pb.FfiResponse{}, nil
	}}}
	s := newSession(context.Background(), 1)
	defer s.cancel()
	s.participant = "caller"
	s.trackSID = "track"
	s.subscribedOnce = true
	s.preConnectEnabled = true
	r.sessions[s] = true
	opened := func(sender, track string, h uint64) *pb.ByteStreamOpened {
		return &pb.ByteStreamOpened{ParticipantIdentity: proto.String(sender), Reader: &pb.OwnedByteStreamReader{Handle: &pb.FfiOwnedHandle{Id: proto.Uint64(h)}, Info: &pb.ByteStreamInfo{Topic: proto.String(preConnectTopic), Attributes: map[string]string{"trackId": track, "sampleRate": "24000", "channels": "1"}, MimeType: proto.String("audio/pcm")}}}
	}
	for _, ev := range []*pb.ByteStreamOpened{opened("other", "track", 1), opened("caller", "other", 2)} {
		if err := r.openPreConnect(s, ev); err != nil {
			t.Fatal(err)
		}
		if len(s.preConnectReaders) != 0 {
			t.Fatal("unselected stream accepted")
		}
	}
	ev := opened("caller", "track", 3)
	if err := r.openPreConnect(s, ev); err != nil {
		t.Fatal(err)
	}
	if ev.Reader.Handle.GetId() != 0 {
		t.Fatal("reader ownership not transferred")
	}
	chunk := &pb.ByteStreamReaderEvent{ReaderHandle: proto.Uint64(3), Detail: &pb.ByteStreamReaderEvent_ChunkReceived{ChunkReceived: &pb.ByteStreamReaderChunkReceived{Content: []byte{1, 0}}}}
	if err := r.preConnectEvent(chunk); err != nil {
		t.Fatal(err)
	}
	if len(s.preConnectAudio) != 0 {
		t.Fatal("partial audio delivered")
	}
	end := &pb.ByteStreamReaderEvent{ReaderHandle: proto.Uint64(3), Detail: &pb.ByteStreamReaderEvent_Eos{Eos: &pb.ByteStreamReaderEOS{}}}
	if err := r.preConnectEvent(end); err != nil {
		t.Fatal(err)
	}
	got := <-s.PreConnectAudio()
	if len(got.Chunks) != 1 || got.Chunks[0][0] != 1 {
		t.Fatal(got)
	}
	if err := r.openPreConnect(s, opened("caller", "track", 4)); err != nil {
		t.Fatal(err)
	}
	if len(s.preConnectReaders) != 0 {
		t.Fatal("duplicate stream accepted")
	}
	if err := r.preConnectEvent(end); err != nil {
		t.Fatal(err)
	}
	if len(s.preConnectAudio) != 0 {
		t.Fatal("duplicate delivery")
	}
}

func TestPreConnectReaderTimeoutAndClose(t *testing.T) {
	s := newSession(context.Background(), 1)
	defer s.cancel()
	s.preConnectReaders = map[string]*preConnectReader{"track": {handle: 1, timer: time.NewTimer(time.Hour)}}
	s.stopPreConnect()
	if len(s.preConnectReaders) != 0 {
		t.Fatal("reader retained")
	}
	s.finish(nil)
	if _, ok := <-s.PreConnectAudio(); ok {
		t.Fatal("channel not closed")
	}
}

func TestPreConnectRejectsDisabledLateAndOversize(t *testing.T) {
	for _, mode := range []string{"disabled", "stopped", "size", "wrong-topic", "wrong-track", "wrong-sender", "closed"} {
		t.Run(mode, func(t *testing.T) {
			s := newSession(context.Background(), 1)
			defer s.cancel()
			s.participant = "caller"
			s.trackSID = "track"
			s.preConnectEnabled = true
			ev := &pb.ByteStreamOpened{ParticipantIdentity: proto.String("caller"), Reader: &pb.OwnedByteStreamReader{Handle: &pb.FfiOwnedHandle{Id: proto.Uint64(12)}, Info: &pb.ByteStreamInfo{Topic: proto.String(preConnectTopic), Attributes: map[string]string{"trackId": "track"}}}}
			switch mode {
			case "disabled":
				s.preConnectEnabled = false
			case "stopped":
				s.preConnectStopped.Store(true)
			case "size":
				ev.Reader.Info.TotalLength = proto.Uint64(maxPreConnectBytes + 1)
			case "wrong-topic":
				ev.Reader.Info.Topic = proto.String("other")
			case "wrong-track":
				ev.Reader.Info.Attributes["trackId"] = "other"
			case "wrong-sender":
				ev.ParticipantIdentity = proto.String("other")
			case "closed":
				s.cancel()
			}
			r := &Runtime{b: nativeBackend{request: func(*pb.FfiRequest) (*pb.FfiResponse, error) { t.Fatal("rejected stream consumed"); return nil, nil }}}
			if err := r.openPreConnect(s, ev); err != nil {
				t.Fatal(err)
			}
			if ev.Reader.Handle.GetId() != 12 || len(s.preConnectReaders) != 0 {
				t.Fatal("rejected reader ownership lost")
			}
		})
	}
}
func TestPreConnectExpiresAndKeepsSessionsIsolated(t *testing.T) {
	r := &Runtime{sessions: map[*Session]bool{}}
	a := newSession(context.Background(), 1)
	defer a.cancel()
	b := newSession(context.Background(), 1)
	defer b.cancel()
	r.sessions[a] = true
	r.sessions[b] = true
	a.preConnectReaders = map[string]*preConnectReader{"track": {handle: 1, deadline: time.Now().Add(-time.Second), timer: time.NewTimer(time.Hour)}}
	b.preConnectReaders = map[string]*preConnectReader{"track": {handle: 2, deadline: time.Now().Add(time.Hour), timer: time.NewTimer(time.Hour)}}
	defer b.stopPreConnect()
	end := &pb.ByteStreamReaderEvent{ReaderHandle: proto.Uint64(1), Detail: &pb.ByteStreamReaderEvent_Eos{Eos: &pb.ByteStreamReaderEOS{}}}
	if err := r.preConnectEvent(end); err != nil {
		t.Fatal(err)
	}
	if len(a.preConnectReaders) != 0 || len(b.preConnectReaders) == 0 || len(a.preConnectAudio) != 0 || len(b.preConnectAudio) != 0 {
		t.Fatal("late audio delivered or crossed session")
	}
}

func TestPreConnectFailureNeverDeliversPartialAudio(t *testing.T) {
	for _, mode := range []string{"eos-error", "byte-limit", "chunk-limit"} {
		t.Run(mode, func(t *testing.T) {
			s := newSession(context.Background(), 1)
			defer s.cancel()
			reader := &preConnectReader{handle: 9, deadline: time.Now().Add(time.Hour), timer: time.NewTimer(time.Hour)}
			s.preConnectReaders = map[string]*preConnectReader{"track": reader}
			defer s.stopPreConnect()
			r := &Runtime{sessions: map[*Session]bool{s: true}}
			var ev *pb.ByteStreamReaderEvent
			switch mode {
			case "eos-error":
				ev = &pb.ByteStreamReaderEvent{ReaderHandle: proto.Uint64(9), Detail: &pb.ByteStreamReaderEvent_Eos{Eos: &pb.ByteStreamReaderEOS{Error: &pb.StreamError{}}}}
			case "byte-limit":
				reader.size = maxPreConnectBytes
			case "chunk-limit":
				reader.audio.Chunks = make([][]byte, 4096)
			}
			if ev == nil {
				ev = &pb.ByteStreamReaderEvent{ReaderHandle: proto.Uint64(9), Detail: &pb.ByteStreamReaderEvent_ChunkReceived{ChunkReceived: &pb.ByteStreamReaderChunkReceived{Content: []byte{1}}}}
			}
			if err := r.preConnectEvent(ev); err != nil {
				t.Fatal(err)
			}
			if len(s.preConnectReaders) != 0 || len(s.preConnectAudio) != 0 {
				t.Fatal("partial stream retained/delivered")
			}
		})
	}
}

func TestPreConnectWaitUsesSelectedMicrophoneFeature(t *testing.T) {
	s := newSession(context.Background(), 1)
	defer s.cancel()
	s.microphone, s.participant, s.trackSID = true, "caller", "mic"
	publication := &pb.TrackPublicationInfo{
		Sid: proto.String("mic"), Kind: pb.TrackKind_KIND_AUDIO.Enum(), Source: pb.TrackSource_SOURCE_MICROPHONE.Enum(),
	}
	s.observePublication("caller", publication)
	if s.HasPreConnectBuffer() {
		t.Fatal("ordinary microphone would delay live audio")
	}
	publication.AudioFeatures = []pb.AudioTrackFeature{pb.AudioTrackFeature_TF_PRECONNECT_BUFFER}
	s.observePublication("other", publication)
	publication.Sid = proto.String("other-track")
	s.observePublication("caller", publication)
	if s.HasPreConnectBuffer() {
		t.Fatal("unselected publication enabled startup buffering")
	}
	publication.Sid = proto.String("mic")
	s.observePublication("caller", publication)
	if !s.HasPreConnectBuffer() {
		t.Fatal("selected microphone lost its startup buffer")
	}
}

func TestFirstSubscriptionUsesReplacementMicrophoneFeature(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		replacementBuffered     bool
		finishAfterSubscription bool
	}{
		{"replacement completed before subscription", true, false},
		{"replacement completed after subscription", true, true},
		{"only original buffered", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSession(context.Background(), 1)
			defer s.cancel()
			s.microphone, s.participant, s.trackSID = true, "caller", "old"
			s.preConnectEnabled = true
			defer s.stopPreConnect()
			for _, sid := range []string{"old", "new"} {
				pub := &pb.TrackPublicationInfo{Sid: proto.String(sid), Kind: pb.TrackKind_KIND_AUDIO.Enum(), Source: pb.TrackSource_SOURCE_MICROPHONE.Enum()}
				if (sid == "new") == tc.replacementBuffered {
					pub.AudioFeatures = []pb.AudioTrackFeature{pb.AudioTrackFeature_TF_PRECONNECT_BUFFER}
				}
				s.observePublication("caller", pub)
			}
			r := &Runtime{rooms: map[uint64]*Session{1: s}, streams: map[uint64]*Session{}, b: nativeBackend{
				request: func(*pb.FfiRequest) (*pb.FfiResponse, error) {
					return &pb.FfiResponse{Message: &pb.FfiResponse_NewAudioStream{NewAudioStream: &pb.NewAudioStreamResponse{Stream: &pb.OwnedAudioStream{Handle: &pb.FfiOwnedHandle{Id: proto.Uint64(3)}}}}}, nil
				},
				drop: func(uint64) error { return nil },
			}}
			r.sessions = map[*Session]bool{s: true}
			r.wake = make(chan struct{}, 1)
			// Finish the original stream before either microphone subscribes.
			open := func(sid string, handle uint64) {
				t.Helper()
				ev := &pb.ByteStreamOpened{ParticipantIdentity: proto.String("caller"), Reader: &pb.OwnedByteStreamReader{
					Handle: &pb.FfiOwnedHandle{Id: proto.Uint64(handle)},
					Info:   &pb.ByteStreamInfo{Topic: proto.String(preConnectTopic), Attributes: map[string]string{"trackId": sid}},
				}}
				if err := r.openPreConnect(s, ev); err != nil || ev.Reader.Handle.GetId() != 0 {
					t.Fatalf("stream %s discarded, err %v", sid, err)
				}
			}
			end := func(handle uint64) {
				t.Helper()
				if err := r.preConnectEvent(&pb.ByteStreamReaderEvent{ReaderHandle: proto.Uint64(handle), Detail: &pb.ByteStreamReaderEvent_Eos{Eos: &pb.ByteStreamReaderEOS{}}}); err != nil {
					t.Fatal(err)
				}
			}
			open("old", 10)
			end(10)
			if tc.replacementBuffered {
				open("new", 11)
				chunk := &pb.ByteStreamReaderEvent{ReaderHandle: proto.Uint64(11), Detail: &pb.ByteStreamReaderEvent_ChunkReceived{ChunkReceived: &pb.ByteStreamReaderChunkReceived{Content: []byte("replacement audio")}}}
				if err := r.preConnectEvent(chunk); err != nil {
					t.Fatal(err)
				}
				if !tc.finishAfterSubscription {
					end(11)
				}
			}
			if len(s.preConnectAudio) != 0 {
				t.Fatal("audio delivered before subscription")
			}
			sub := &pb.TrackSubscribed{ParticipantIdentity: proto.String("caller"), Track: &pb.OwnedTrack{Info: &pb.TrackInfo{Sid: proto.String("new")}, Handle: &pb.FfiOwnedHandle{Id: proto.Uint64(2)}}}
			events := make(chan callbackEvent, 1)
			sendFake(t, events, &pb.FfiEvent{Message: &pb.FfiEvent_RoomEvent{RoomEvent: &pb.RoomEvent{RoomHandle: proto.Uint64(1), Message: &pb.RoomEvent_TrackSubscribed{TrackSubscribed: sub}}}})
			if err := r.dispatch(<-events); err != nil {
				t.Fatal(err)
			}
			select {
			case <-s.InputSubscribed():
			default:
				t.Fatal("replacement microphone never subscribed")
			}
			if tc.finishAfterSubscription {
				end(11)
			}
			if tc.replacementBuffered {
				select {
				case audio := <-s.PreConnectAudio():
					if len(audio.Chunks) != 1 || string(audio.Chunks[0]) != "replacement audio" {
						t.Fatalf("unexpected replay payload %q", audio.Chunks)
					}
					if got := audio.Info.GetAttributes()["trackId"]; got != "new" {
						t.Fatalf("replayed %q, want new", got)
					}
				default:
					t.Fatal("early replacement stream never delivered")
				}
			} else if len(s.preConnectAudio) != 0 {
				t.Fatal("original track audio leaked into replacement")
			}
			if s.InputTrackSID() != "new" || s.HasPreConnectBuffer() != tc.replacementBuffered {
				t.Fatalf("subscribed SID %q, buffered %v; want new, buffered %v", s.InputTrackSID(), s.HasPreConnectBuffer(), tc.replacementBuffered)
			}
		})
	}
}
