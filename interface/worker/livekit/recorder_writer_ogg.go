//go:build !ffmpeg

package livekit

import (
	"errors"
	"fmt"

	"github.com/hraban/opus"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4/pkg/media/oggwriter"
)

const RecordingFileName = "audio.ogg"

type oggRecordingWriter struct {
	writer         *oggwriter.OggWriter
	encoder        *opus.Encoder
	sampleRate     int
	pending        []int16
	sequenceNumber uint16
	timestamp      uint32
}

func newRecordingWriter(outputPath string, sampleRate int) (recordingWriter, error) {
	writer, err := oggwriter.New(outputPath, uint32(sampleRate), 2)
	if err != nil {
		return nil, fmt.Errorf("failed to create ogg writer: %w", err)
	}
	encoder, err := opus.NewEncoder(sampleRate, 2, opus.AppAudio)
	if err != nil {
		_ = writer.Close()
		return nil, fmt.Errorf("failed to create opus encoder: %w", err)
	}
	w := &oggRecordingWriter{writer: writer, encoder: encoder, sampleRate: sampleRate}
	// Pion's Ogg header advertises 3840 samples of pre-skip at 48kHz (80ms).
	// Supply that pre-roll before caller audio so decoding skips silence rather
	// than the first 80ms of the recording. Keep it outside WritePCM's returned
	// sample count: RecorderIO tracks only caller audio on its media timeline.
	if _, err := w.WritePCM(make([]int16, sampleRate*80/1000*2)); err != nil {
		_ = writer.Close()
		return nil, fmt.Errorf("write ogg pre-roll: %w", err)
	}
	return w, nil
}

func (w *oggRecordingWriter) WritePCM(stereo []int16) (int, error) {
	packetSize := 2 * (w.sampleRate / 50)
	accepted := len(stereo) / 2
	if len(w.pending) > 0 {
		n := min(packetSize-len(w.pending), len(stereo))
		w.pending = append(w.pending, stereo[:n]...)
		stereo = stereo[n:]
		if len(w.pending) < packetSize {
			return accepted, nil
		}
		if err := w.writePacket(w.pending); err != nil {
			return 0, err
		}
		w.pending = w.pending[:0]
	}
	for len(stereo) >= packetSize {
		if err := w.writePacket(stereo[:packetSize]); err != nil {
			return accepted - len(stereo)/2, err
		}
		stereo = stereo[packetSize:]
	}
	w.pending = append(w.pending, stereo...)
	return accepted, nil
}

func (w *oggRecordingWriter) writePacket(samples []int16) error {
	var opusBuf [4000]byte
	n, err := w.encoder.Encode(samples, opusBuf[:])
	if err != nil {
		return fmt.Errorf("encode opus: %w", err)
	}
	packet := &rtp.Packet{
		Header:  rtp.Header{Version: 2, PayloadType: 111, SequenceNumber: w.sequenceNumber, Timestamp: w.timestamp},
		Payload: opusBuf[:n],
	}
	if err := w.writer.WriteRTP(packet); err != nil {
		return fmt.Errorf("write ogg packet: %w", err)
	}
	w.sequenceNumber++
	w.timestamp += uint32(len(samples) / 2)
	return nil
}

func (w *oggRecordingWriter) Close() error {
	var err error
	if len(w.pending) > 0 {
		packet := make([]int16, 2*(w.sampleRate/50))
		copy(packet, w.pending)
		err = w.writePacket(packet)
	}
	return errors.Join(err, w.writer.Close())
}
