package nativeinprocess

import (
	"errors"
	"testing"

	pb "github.com/cavos-io/rtp-agent/interface/worker/livekit/ffipb"
	"google.golang.org/protobuf/proto"
)

func TestDispatchParticipantDeparture(t *testing.T) {
	for _, tt := range []struct {
		name         string
		identity     *string
		reason       *pb.DisconnectReason
		wantReason   pb.DisconnectReason
		reconnecting bool
		malformed    bool
		wantError    bool
	}{
		{name: "client initiated", identity: proto.String("caller"), reason: pb.DisconnectReason_CLIENT_INITIATED.Enum(), wantReason: pb.DisconnectReason_CLIENT_INITIATED},
		{name: "server shutdown", identity: proto.String("caller"), reason: pb.DisconnectReason_SERVER_SHUTDOWN.Enum(), wantReason: pb.DisconnectReason_SERVER_SHUTDOWN},
		{name: "missing reason", identity: proto.String("caller"), wantReason: pb.DisconnectReason_UNKNOWN_REASON},
		{name: "reconnecting", identity: proto.String("caller"), reason: pb.DisconnectReason_CLIENT_INITIATED.Enum(), reconnecting: true},
		{name: "missing identity", wantError: true},
		{name: "malformed payload", identity: proto.String("caller"), malformed: true, wantError: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := newSession(t.Context(), 1)
			t.Cleanup(s.cancel)
			s.departuresEnabled = true
			s.participant = "caller"
			s.reconnecting = tt.reconnecting
			s.room = 1
			s.observeParticipant("caller", true)
			rt := &Runtime{
				rooms:    map[uint64]*Session{1: s},
				sessions: map[*Session]bool{s: true},
				pending:  make(map[uint64]pendingRequest),
				b: nativeBackend{
					request: func(req *pb.FfiRequest) (*pb.FfiResponse, error) {
						if req.GetDisconnect().GetRoomHandle() != 1 || len(s.ParticipantDepartures()) != 1 {
							t.Fatal("selected-source shutdown must follow departure enqueue")
						}
						return &pb.FfiResponse{}, nil
					},
				},
			}
			event := &pb.FfiEvent{Message: &pb.FfiEvent_RoomEvent{RoomEvent: &pb.RoomEvent{
				RoomHandle: proto.Uint64(1),
				Message: &pb.RoomEvent_ParticipantDisconnected{ParticipantDisconnected: &pb.ParticipantDisconnected{
					ParticipantIdentity: tt.identity,
					DisconnectReason:    tt.reason,
				}},
			}}}
			data, err := (proto.MarshalOptions{AllowPartial: true}).Marshal(event)
			if err != nil {
				t.Fatal(err)
			}
			if tt.malformed {
				data = append(data, 0)
			}
			err = rt.dispatch(callbackEvent{data: data})
			if (err != nil) != tt.wantError {
				t.Fatalf("dispatch error = %v, want error: %t", err, tt.wantError)
			}
			if tt.reconnecting || tt.wantError {
				if len(s.ParticipantDepartures()) != 0 || len(s.ParticipantIdentities()) != 1 || s.Err() != nil {
					t.Fatal("departure affected the session")
				}
				return
			}
			select {
			case got := <-s.ParticipantDepartures():
				want := ParticipantDeparture{Identity: "caller", Reason: tt.wantReason}
				if got != want {
					t.Fatalf("departure = %+v, want %+v", got, want)
				}
			default:
				t.Fatal("missing departure")
			}
			if !errors.Is(s.Err(), ErrSourceEnded) {
				t.Fatalf("session error = %v, want ErrSourceEnded", s.Err())
			}
		})
	}
}
