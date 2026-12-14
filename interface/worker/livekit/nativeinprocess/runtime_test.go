package nativeinprocess

import (
	"context"
	"errors"
	pb "github.com/cavos-io/rtp-agent/interface/worker/livekit/ffipb"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestBoundedDeliveryIsolatesStalledSession(t *testing.T) {
	a, b := newSession(context.Background(), 2), newSession(context.Background(), 2)
	for i := 0; i < 2; i++ {
		if err := a.deliver(Frame{PCM: []int16{int16(i)}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.deliver(Frame{PCM: []int16{3}}); !errors.Is(err, ErrBackpressure) {
		t.Fatal("overflow must fail visibly", err)
	}
	if err := b.deliver(Frame{PCM: []int16{9}}); err != nil {
		t.Fatal(err)
	}
	if got := <-b.Frames(); got.PCM[0] != 9 {
		t.Fatal("session contamination")
	}
	for i := 0; i < 2; i++ {
		if got := <-a.Frames(); got.PCM[0] != int16(i) {
			t.Fatal("burst order changed")
		}
	}
}
func TestDeliveryCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	s := newSession(ctx, 2)
	cancel()
	if err := s.deliver(Frame{}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	s.finish(context.Canceled)
	select {
	case <-s.Done():
	case <-time.After(time.Second):
		t.Fatal("no completion")
	}
	if !errors.Is(s.Err(), context.Canceled) {
		t.Fatal(s.Err())
	}
}

func TestUnboundedPCMDeliveryIsolatesStalledSession(t *testing.T) {
	const burst = 128
	events := make(chan callbackEvent, burst+1)
	requests := make(chan *pb.FfiRequest, 8)
	handle := func(id uint64) *pb.FfiOwnedHandle { return &pb.FfiOwnedHandle{Id: proto.Uint64(id)} }
	var outputHandle uint64 = 100
	rt := startRuntime(nativeBackend{
		events: events,
		request: func(req *pb.FfiRequest) (*pb.FfiResponse, error) {
			switch {
			case req.GetReadyForRoomEvent() != nil:
			case req.GetNewAudioSource() != nil:
				outputHandle++
				return &pb.FfiResponse{Message: &pb.FfiResponse_NewAudioSource{NewAudioSource: &pb.NewAudioSourceResponse{Source: &pb.OwnedAudioSource{Handle: handle(outputHandle)}}}}, nil
			case req.GetCreateAudioTrack() != nil:
				outputHandle++
				return &pb.FfiResponse{Message: &pb.FfiResponse_CreateAudioTrack{CreateAudioTrack: &pb.CreateAudioTrackResponse{Track: &pb.OwnedTrack{Handle: handle(outputHandle)}}}}, nil
			case req.GetNewAudioStream() != nil:
				stream := &pb.OwnedAudioStream{Handle: handle(req.GetNewAudioStream().GetTrackHandle() + 1)}
				return &pb.FfiResponse{Message: &pb.FfiResponse_NewAudioStream{NewAudioStream: &pb.NewAudioStreamResponse{Stream: stream}}}, nil
			default:
				requests <- req
			}
			return &pb.FfiResponse{}, nil
		},
		drop: func(uint64) error { return nil }, dispose: func() {}, overflow: func() bool { return false },
		pcm: func(info *pb.AudioFrameBufferInfo) ([]int16, error) { return []int16{int16(info.GetDataPtr())}, nil },
	})
	t.Cleanup(func() {
		if t.Failed() {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			// Terminate the fake transport even if the test failed before acknowledging a request.
			select {
			case events <- callbackEvent{data: []byte{0xff}}:
			case <-rt.done:
			case <-ctx.Done():
			}
			_ = rt.Close(ctx)
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	nextRequest := func() *pb.FfiRequest {
		t.Helper()
		select {
		case req := <-requests:
			return req
		case <-ctx.Done():
			t.Fatal("timed out waiting for FFI request")
			return nil
		}
	}
	connect := func(sessionCtx context.Context, room uint64) *Session {
		t.Helper()
		s, err := rt.ConnectSelected(sessionCtx, "ws://local", "token", "caller", "mic")
		if err != nil {
			t.Fatal(err)
		}
		req := nextRequest().GetConnect()
		if req == nil {
			t.Fatal("expected connect request")
		}
		result := &pb.ConnectCallback_Result{Room: &pb.OwnedRoom{Handle: handle(room)}, LocalParticipant: &pb.OwnedParticipant{Handle: handle(room + 1)}}
		sendFake(t, events, &pb.FfiEvent{Message: &pb.FfiEvent_Connect{Connect: &pb.ConnectCallback{AsyncId: req.RequestAsyncId, Message: &pb.ConnectCallback_Result_{Result: result}}}})
		publish := nextRequest().GetPublishTrack()
		if publish == nil {
			t.Fatal("expected publish request")
		}
		sendFake(t, events, &pb.FfiEvent{Message: &pb.FfiEvent_PublishTrack{PublishTrack: &pb.PublishTrackCallback{AsyncId: publish.RequestAsyncId}}})
		track := &pb.OwnedTrack{Handle: handle(room + 2), Info: &pb.TrackInfo{Sid: proto.String("mic")}}
		subscribed := &pb.TrackSubscribed{ParticipantIdentity: proto.String("caller"), Track: track}
		roomEvent := &pb.RoomEvent{RoomHandle: proto.Uint64(room), Message: &pb.RoomEvent_TrackSubscribed{TrackSubscribed: subscribed}}
		sendFake(t, events, &pb.FfiEvent{Message: &pb.FfiEvent_RoomEvent{RoomEvent: roomEvent}})
		if err := s.WaitSubscribed(ctx); err != nil {
			t.Fatal(err)
		}
		return s
	}
	timestamp := func(sample uint64) int64 { return int64(sample)*20_000_000 + 7 }
	sendPCM := func(room, sample uint64) {
		t.Helper()
		frame := &pb.OwnedAudioFrameBuffer{Info: &pb.AudioFrameBufferInfo{DataPtr: proto.Uint64(sample)}}
		stream := &pb.AudioStreamEvent{StreamHandle: proto.Uint64(room + 3), Message: &pb.AudioStreamEvent_FrameReceived{FrameReceived: &pb.AudioFrameReceived{Frame: frame}}}
		event := &pb.FfiEvent{Message: &pb.FfiEvent_AudioStreamEvent{AudioStreamEvent: stream}}
		fillRequired(event.ProtoReflect())
		data, err := proto.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		select {
		case events <- callbackEvent{data: data, at: timestamp(sample)}:
		case <-ctx.Done():
			t.Fatal("timed out sending PCM event")
		}
	}
	expectPCM := func(s *Session, sample uint64) {
		t.Helper()
		select {
		case f, ok := <-s.Frames():
			if !ok || f.At != timestamp(sample) || len(f.PCM) != 1 || f.PCM[0] != int16(sample) {
				t.Fatalf("sample %d: got %+v, open=%t", sample, f, ok)
			}
		case <-ctx.Done():
			t.Fatalf("timed out reading sample %d", sample)
		}
	}

	firstCtx, cancelFirst := context.WithCancel(ctx)
	defer cancelFirst()
	secondCtx, cancelSecond := context.WithCancel(ctx)
	defer cancelSecond()
	first, second := connect(firstCtx, 10), connect(secondCtx, 20)
	for sample := uint64(1); sample <= burst; sample++ {
		sendPCM(10, sample)
	}
	sendPCM(20, 1000)
	expectPCM(second, 1000)
	select {
	case req := <-requests:
		t.Fatalf("unexpected FFI request while the PCM reader was paused: %T", req.Message)
	default:
	}
	for sample := uint64(1); sample <= burst; sample++ {
		expectPCM(first, sample)
	}

	for sample := uint64(burst + 1); sample <= 2*burst; sample++ {
		sendPCM(10, sample)
	}
	sendPCM(20, 1001)
	expectPCM(second, 1001)
	ackDisconnect := func(room uint64, req *pb.DisconnectRequest) {
		t.Helper()
		if req.GetRoomHandle() != room {
			t.Fatalf("expected disconnect for room %d, got %v", room, req)
		}
		sendFake(t, events, &pb.FfiEvent{Message: &pb.FfiEvent_Disconnect{Disconnect: &pb.DisconnectCallback{AsyncId: req.RequestAsyncId}}})
	}
	cancelFirst()
	disconnect := nextRequest().GetDisconnect()
	select {
	case <-first.pcmQueue.done:
		if first.pcmQueue.pending != nil {
			t.Fatal("PCM backlog retained after queue stopped")
		}
	case <-ctx.Done():
		t.Fatal("PCM queue did not stop without a reader")
	}
	select {
	case <-first.Frames():
		t.Fatal("PCM channel became readable before disconnect acknowledgement")
	case <-first.Done():
		t.Fatal("session closed before disconnect acknowledgement")
	default:
	}
	ackDisconnect(10, disconnect)
	if err := first.Close(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case _, ok := <-first.Frames():
		if ok {
			t.Fatal("PCM remained after shutdown")
		}
	default:
		t.Fatal("PCM channel remained open after shutdown")
	}
	sendPCM(20, 1002)
	expectPCM(second, 1002)
	cancelSecond()
	ackDisconnect(20, nextRequest().GetDisconnect())
	if err := rt.Close(ctx); err != nil {
		t.Fatal(err)
	}
}

// fakeBackend exercises ownership/cancellation deterministically; live native
// behavior is checked separately by TestNativeWrapperLocal.
func TestCancelLateConnectRetainsOwnership(t *testing.T) {
	events := make(chan callbackEvent, 8)
	requests := make(chan *pb.FfiRequest, 8)
	var droppedMu sync.Mutex
	var dropped []uint64
	var disposed atomic.Bool
	b := nativeBackend{events: events, request: func(req *pb.FfiRequest) (*pb.FfiResponse, error) { requests <- req; return &pb.FfiResponse{}, nil }, drop: func(h uint64) error {
		if h != 0 {
			droppedMu.Lock()
			dropped = append(dropped, h)
			droppedMu.Unlock()
		}
		return nil
	}, dispose: func() { disposed.Store(true) }, overflow: func() bool { return false }}
	rt := startRuntime(b)
	cleanupCtx, cancelCleanup := context.WithTimeout(context.Background(), time.Second)
	defer cancelCleanup()
	defer rt.Close(cleanupCtx)
	ctx, cancel := context.WithCancel(context.Background())
	s, e := rt.Connect(ctx, "ws://local", "token")
	if e != nil {
		t.Fatal(e)
	}
	req := <-requests
	id := req.GetConnect().GetRequestAsyncId()
	cancel()
	waitCtx, stop := context.WithCancel(context.Background())
	stop()
	if e = s.Close(waitCtx); !errors.Is(e, context.Canceled) {
		t.Fatal(e)
	}
	if disposed.Load() {
		t.Fatal("disposed with connect in flight")
	}
	result := &pb.ConnectCallback_Result{Room: &pb.OwnedRoom{Handle: &pb.FfiOwnedHandle{Id: proto.Uint64(10)}}, LocalParticipant: &pb.OwnedParticipant{Handle: &pb.FfiOwnedHandle{Id: proto.Uint64(11)}}}
	sendFake(t, events, &pb.FfiEvent{Message: &pb.FfiEvent_Connect{Connect: &pb.ConnectCallback{AsyncId: proto.Uint64(id), Message: &pb.ConnectCallback_Result_{Result: result}}}})
	req = <-requests
	if req.GetReadyForRoomEvent().GetRoomHandle() != 10 {
		t.Fatalf("late room must acknowledge readiness before disconnect, got %T", req.Message)
	}
	req = <-requests
	if req.GetDisconnect().GetRoomHandle() != 10 {
		t.Fatal("late room was not disconnected")
	}
	sendFake(t, events, &pb.FfiEvent{Message: &pb.FfiEvent_Disconnect{Disconnect: &pb.DisconnectCallback{AsyncId: proto.Uint64(req.GetDisconnect().GetRequestAsyncId())}}})
	if e = s.Close(cleanupCtx); e != nil {
		t.Fatal(e)
	}
	if e = rt.Close(cleanupCtx); e != nil {
		t.Fatal(e)
	}
	droppedMu.Lock()
	defer droppedMu.Unlock()
	if len(dropped) != 2 || dropped[0] != 11 || dropped[1] != 10 {
		t.Fatalf("handles=%v", dropped)
	}
	if !disposed.Load() {
		t.Fatal("no final disposal")
	}
}
func TestFFIPanicPreservesOriginalMessage(t *testing.T) {
	const message = "timed out waiting for ReadyForRoomEventRequest (room_handle=10)"
	events := make(chan callbackEvent, 1)
	sendFake(t, events, &pb.FfiEvent{Message: &pb.FfiEvent_Panic{Panic: &pb.Panic{Message: proto.String(message)}}})
	err := (&Runtime{}).dispatch(<-events)
	if err == nil || err.Error() != "native panic callback: "+message {
		t.Fatalf("panic diagnostic: %v", err)
	}
}

func sendFake(t *testing.T, ch chan callbackEvent, ev *pb.FfiEvent) {
	t.Helper()
	fillRequired(ev.ProtoReflect())
	data, e := proto.Marshal(ev)
	if e != nil {
		t.Fatal(e)
	}
	ch <- callbackEvent{data: data}
}

func TestFailedConnectDoesNotStopOtherSessions(t *testing.T) {
	events := make(chan callbackEvent, 8)
	ids := make(chan uint64, 8)
	rt := startRuntime(nativeBackend{events: events, request: func(req *pb.FfiRequest) (*pb.FfiResponse, error) {
		ids <- req.GetConnect().GetRequestAsyncId()
		return &pb.FfiResponse{}, nil
	}, drop: func(uint64) error { return nil }, dispose: func() {}, overflow: func() bool { return false }})
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	defer rt.Close(ctx)
	a, e := rt.Connect(ctx, "local", "a")
	if e != nil {
		t.Fatal(e)
	}
	aid := <-ids
	b, e := rt.Connect(ctx, "local", "b")
	if e != nil {
		t.Fatal(e)
	}
	bid := <-ids
	sendFake(t, events, &pb.FfiEvent{Message: &pb.FfiEvent_Connect{Connect: &pb.ConnectCallback{AsyncId: proto.Uint64(aid), Message: &pb.ConnectCallback_Error{Error: "rejected"}}}})
	select {
	case <-a.Done():
	case <-ctx.Done():
		t.Fatal("failed connection never ended")
	}
	if a.Err() == nil {
		t.Fatal("failure hidden")
	}
	select {
	case <-b.Done():
		t.Fatal("unrelated session closed")
	default:
	}
	sendFake(t, events, &pb.FfiEvent{Message: &pb.FfiEvent_Connect{Connect: &pb.ConnectCallback{AsyncId: proto.Uint64(bid), Message: &pb.ConnectCallback_Error{Error: "fixture cleanup"}}}})
	if e = rt.Close(ctx); e != nil {
		t.Fatal(e)
	}
}

// Supply unrelated required proto2 metadata so fixtures remain wire-valid.
func fillRequired(m protoreflect.Message) {
	fields := m.Descriptor().Fields()
	for i := 0; i < fields.Len(); i++ {
		f := fields.Get(i)
		if f.Cardinality() == protoreflect.Required && !m.Has(f) {
			if f.Kind() == protoreflect.MessageKind {
				m.Mutable(f)
			} else {
				m.Set(f, f.Default())
			}
		}
		if f.Kind() == protoreflect.MessageKind && !f.IsList() && !f.IsMap() && m.Has(f) {
			fillRequired(m.Get(f).Message())
		}
	}
}

func TestShutdownWaitsForPendingConnect(t *testing.T) {
	events := make(chan callbackEvent, 4)
	ids := make(chan uint64, 1)
	var disposed atomic.Bool
	rt := startRuntime(nativeBackend{events: events, request: func(req *pb.FfiRequest) (*pb.FfiResponse, error) {
		ids <- req.GetConnect().GetRequestAsyncId()
		return &pb.FfiResponse{}, nil
	}, drop: func(uint64) error { return nil }, dispose: func() { disposed.Store(true) }, overflow: func() bool { return false }})
	s, e := rt.Connect(context.Background(), "local", "token")
	if e != nil {
		t.Fatal(e)
	}
	id := <-ids
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if e = rt.Close(canceled); !errors.Is(e, context.Canceled) {
		t.Fatal(e)
	}
	if disposed.Load() {
		t.Fatal("disposed before pending native connect completed")
	}
	sendFake(t, events, &pb.FfiEvent{Message: &pb.FfiEvent_Connect{Connect: &pb.ConnectCallback{AsyncId: proto.Uint64(id), Message: &pb.ConnectCallback_Error{Error: "fixture completion"}}}})
	ctx, stop := context.WithTimeout(context.Background(), time.Second)
	defer stop()
	if e = rt.Close(ctx); e != nil {
		t.Fatal(e)
	}
	select {
	case <-s.Done():
	default:
		t.Fatal("session unfinished")
	}
	if !disposed.Load() {
		t.Fatal("no disposal")
	}
}

func TestMalformedCallbackFailsRuntimeAndSessions(t *testing.T) {
	events := make(chan callbackEvent, 1)
	started := make(chan struct{}, 1)
	var disposed atomic.Bool
	rt := startRuntime(nativeBackend{events: events, request: func(*pb.FfiRequest) (*pb.FfiResponse, error) { started <- struct{}{}; return &pb.FfiResponse{}, nil }, drop: func(uint64) error { return nil }, dispose: func() { disposed.Store(true) }, overflow: func() bool { return false }})
	s, e := rt.Connect(context.Background(), "local", "token")
	if e != nil {
		t.Fatal(e)
	}
	<-started
	events <- callbackEvent{data: []byte{0xff}}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	select {
	case <-s.Done():
	case <-ctx.Done():
		t.Fatal("fatal event not delivered")
	}
	if s.Err() == nil {
		t.Fatal("runtime error hidden from session")
	}
	if e = rt.Close(ctx); e == nil {
		t.Fatal("runtime error hidden from owner")
	}
	if !disposed.Load() {
		t.Fatal("no global cleanup after fatal event")
	}
}

func TestCanceledCaptureIsNotSubmitted(t *testing.T) {
	called := false
	rt := &Runtime{sessions: make(map[*Session]bool), b: nativeBackend{capture: func(uint64, uint64, []int16) error { called = true; return nil }}}
	s := newSession(context.Background(), 1)
	s.published = true
	rt.sessions[s] = true
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	reply := make(chan error, 1)
	if e := rt.handle(command{s: s, ctx: ctx, pcm: []int16{1}, reply: reply}); e != nil {
		t.Fatal(e)
	}
	if e := <-reply; !errors.Is(e, context.Canceled) {
		t.Fatal(e)
	}
	if called {
		t.Fatal("submitted capture after cancellation")
	}
}

func TestLateCaptureCompletionAndBusyRejection(t *testing.T) {
	rt := &Runtime{sessions: make(map[*Session]bool), pending: make(map[uint64]pendingRequest), b: nativeBackend{capture: func(uint64, uint64, []int16) error { return nil }, drop: func(uint64) error { return nil }}}
	s := newSession(context.Background(), 1)
	s.published = true
	rt.sessions[s] = true
	first, second := make(chan error, 1), make(chan error, 1)
	if e := rt.handle(command{s: s, ctx: context.Background(), pcm: []int16{1}, reply: first}); e != nil {
		t.Fatal(e)
	}
	if e := rt.handle(command{s: s, ctx: context.Background(), pcm: []int16{2}, reply: second}); e != nil {
		t.Fatal(e)
	}
	if e := <-second; !errors.Is(e, ErrCaptureBusy) {
		t.Fatal(e)
	}
	// Disconnect may finish before a queued capture callback. The pending request
	// remains owned until its callback; it must not target a later session.
	rt.finish(s, context.Canceled)
	ev := &pb.FfiEvent{Message: &pb.FfiEvent_CaptureAudioFrame{CaptureAudioFrame: &pb.CaptureAudioFrameCallback{AsyncId: proto.Uint64(1)}}}
	data, e := proto.Marshal(ev)
	if e != nil {
		t.Fatal(e)
	}
	if e = rt.dispatch(callbackEvent{data: data}); e != nil {
		t.Fatal(e)
	}
	if e = <-first; e != nil {
		t.Fatal(e)
	}
	if len(rt.pending) != 0 || s.captureBusy {
		t.Fatal("late capture ownership leaked")
	}
}
