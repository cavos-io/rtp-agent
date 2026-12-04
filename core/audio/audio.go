package audio

import (
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/cavos-io/rtp-agent/core/audio/codecs"
	"github.com/cavos-io/rtp-agent/core/audio/model"
)

type AudioFrame = model.AudioFrame

const minProgressiveMS = 20

type AudioByteStreamOptions struct {
	Progressive bool
}

type AudioFramesFromFileOptions struct {
	SampleRate  int
	NumChannels int
	DecoderType codecs.DecoderType
}

// AudioByteStream groups small audio frames into larger ones for processing
type AudioByteStream struct {
	SampleRate        uint32
	NumChannels       uint32
	SamplesPerChannel uint32

	buffer               []byte
	bytesPerSample       uint32
	targetBytesPerFrame  uint32
	initialBytesPerFrame uint32
	currentBytesPerFrame uint32
}

func NewAudioByteStream(sampleRate, numChannels, samplesPerChannel uint32) *AudioByteStream {
	return NewAudioByteStreamWithOptions(sampleRate, numChannels, samplesPerChannel, AudioByteStreamOptions{})
}

func NewAudioByteStreamWithOptions(sampleRate, numChannels, samplesPerChannel uint32, options AudioByteStreamOptions) *AudioByteStream {
	if samplesPerChannel == 0 {
		samplesPerChannel = sampleRate / 10
	}
	bytesPerSample := numChannels * 2 // int16
	targetBytesPerFrame := samplesPerChannel * bytesPerSample
	initialBytesPerFrame := targetBytesPerFrame
	if options.Progressive {
		minSamples := sampleRate * minProgressiveMS / 1000
		if minSamples < samplesPerChannel {
			initialBytesPerFrame = minSamples * bytesPerSample
		}
	}
	return &AudioByteStream{
		SampleRate:           sampleRate,
		NumChannels:          numChannels,
		SamplesPerChannel:    samplesPerChannel,
		buffer:               make([]byte, 0),
		bytesPerSample:       bytesPerSample,
		targetBytesPerFrame:  targetBytesPerFrame,
		initialBytesPerFrame: initialBytesPerFrame,
		currentBytesPerFrame: initialBytesPerFrame,
	}
}

func (s *AudioByteStream) Push(data []byte) []*model.AudioFrame {
	s.buffer = append(s.buffer, data...)

	var frames []*model.AudioFrame
	for uint32(len(s.buffer)) >= s.currentBytesPerFrame {
		frameData := append([]byte(nil), s.buffer[:s.currentBytesPerFrame]...)
		s.buffer = s.buffer[s.currentBytesPerFrame:]
		samplesPerChannel := uint32(len(frameData)) / s.bytesPerSample

		frames = append(frames, &model.AudioFrame{
			Data:              frameData,
			SampleRate:        s.SampleRate,
			NumChannels:       s.NumChannels,
			SamplesPerChannel: samplesPerChannel,
		})
		if s.currentBytesPerFrame < s.targetBytesPerFrame {
			s.currentBytesPerFrame = minUint32(s.currentBytesPerFrame*2, s.targetBytesPerFrame)
		}
	}
	return frames
}

func (s *AudioByteStream) Write(data []byte) []*model.AudioFrame {
	return s.Push(data)
}

func (s *AudioByteStream) Flush() []*model.AudioFrame {
	if len(s.buffer) == 0 {
		return nil
	}
	if uint32(len(s.buffer))%s.bytesPerSample != 0 {
		return nil
	}

	frame := &model.AudioFrame{
		Data:              append([]byte(nil), s.buffer...),
		SampleRate:        s.SampleRate,
		NumChannels:       s.NumChannels,
		SamplesPerChannel: uint32(len(s.buffer)) / s.bytesPerSample,
	}
	s.buffer = nil
	return []*model.AudioFrame{frame}
}

func (s *AudioByteStream) Clear() {
	s.buffer = nil
	s.currentBytesPerFrame = s.initialBytesPerFrame
}

func SilenceFrame(duration float64, sampleRate uint32, numChannels uint32) *model.AudioFrame {
	samples := uint32(duration * float64(sampleRate))
	return &model.AudioFrame{
		Data:              make([]byte, samples*numChannels*2),
		SampleRate:        sampleRate,
		NumChannels:       numChannels,
		SamplesPerChannel: samples,
	}
}

func SilenceFrameLike(frame *model.AudioFrame) *model.AudioFrame {
	if frame == nil {
		return nil
	}
	return &model.AudioFrame{
		Data:              make([]byte, len(frame.Data)),
		SampleRate:        frame.SampleRate,
		NumChannels:       frame.NumChannels,
		SamplesPerChannel: frame.SamplesPerChannel,
		ParticipantID:     frame.ParticipantID,
	}
}

func CalculateAudioDuration(frames []*model.AudioFrame) float64 {
	var duration float64
	for _, frame := range frames {
		if frame == nil || frame.SampleRate == 0 {
			continue
		}
		duration += float64(frame.SamplesPerChannel) / float64(frame.SampleRate)
	}
	return duration
}

func CalculateFrameDuration(frame *model.AudioFrame) float64 {
	if frame == nil || frame.SampleRate == 0 {
		return 0
	}
	return float64(frame.SamplesPerChannel) / float64(frame.SampleRate)
}

func ResampleAudioFrame(frame *model.AudioFrame, outputRate uint32) (*model.AudioFrame, error) {
	if frame == nil || outputRate == 0 || frame.SampleRate == outputRate {
		return frame, nil
	}
	if frame.SampleRate == 0 {
		return nil, fmt.Errorf("cannot resample audio with zero sample rate")
	}
	if frame.NumChannels == 0 {
		return nil, fmt.Errorf("cannot resample audio with zero channels")
	}
	if len(frame.Data)%2 != 0 {
		return nil, fmt.Errorf("cannot resample non-16-bit PCM audio")
	}
	expectedBytes := int(frame.SamplesPerChannel * frame.NumChannels * 2)
	if len(frame.Data) < expectedBytes {
		return nil, fmt.Errorf("audio frame data is shorter than declared sample count")
	}
	if frame.SamplesPerChannel == 0 {
		return &model.AudioFrame{
			Data:              nil,
			SampleRate:        outputRate,
			NumChannels:       frame.NumChannels,
			SamplesPerChannel: 0,
			ParticipantID:     frame.ParticipantID,
		}, nil
	}

	inRate := frame.SampleRate
	channels := frame.NumChannels
	outSamples := uint32((uint64(frame.SamplesPerChannel)*uint64(outputRate) + uint64(inRate) - 1) / uint64(inRate))
	if outSamples == 0 && frame.SamplesPerChannel > 0 {
		outSamples = 1
	}
	if filter := antiAliasFilter(inRate, outputRate); filter != nil {
		return downsampleFrame(frame, filter, outputRate, outSamples), nil
	}
	out := make([]byte, int(outSamples*channels*2))

	inputSamples := int(frame.SamplesPerChannel)
	outputSamples := int(outSamples)
	channelCount := int(channels)
	for outIdx := 0; outIdx < outputSamples; outIdx++ {
		srcIdx := 0
		if outputSamples > 0 {
			srcIdx = int(uint64(outIdx) * uint64(inRate) / uint64(outputRate))
		}
		if srcIdx >= inputSamples {
			srcIdx = inputSamples - 1
		}
		for ch := 0; ch < channelCount; ch++ {
			inOffset := (srcIdx*channelCount + ch) * 2
			outOffset := (outIdx*channelCount + ch) * 2
			copy(out[outOffset:outOffset+2], frame.Data[inOffset:inOffset+2])
		}
	}

	return &model.AudioFrame{
		Data:              out,
		SampleRate:        outputRate,
		NumChannels:       channels,
		SamplesPerChannel: outSamples,
		ParticipantID:     frame.ParticipantID,
	}, nil
}

// StreamingResampler preserves interpolation state across frame boundaries.
// Create one per continuous audio segment and call Flush at the segment end.
type StreamingResampler struct {
	inputRate  uint32
	outputRate uint32
	channels   uint32
	filter     *lowPassFilter
	samples    []int16 // pending input, first frame at absolute index consumed
	consumed   uint64
	nextOutput uint64
}

func NewStreamingResampler(inputRate, outputRate, channels uint32) (*StreamingResampler, error) {
	if inputRate == 0 || outputRate == 0 || channels == 0 {
		return nil, fmt.Errorf("resampler rates and channels must be non-zero")
	}
	return &StreamingResampler{
		inputRate:  inputRate,
		outputRate: outputRate,
		channels:   channels,
		filter:     antiAliasFilter(inputRate, outputRate),
	}, nil
}

func (r *StreamingResampler) Push(frame *model.AudioFrame) (*model.AudioFrame, error) {
	if frame == nil {
		return nil, nil
	}
	if frame.SampleRate != r.inputRate || frame.NumChannels != r.channels {
		return nil, fmt.Errorf("audio format changed from %d Hz/%d channels to %d Hz/%d channels", r.inputRate, r.channels, frame.SampleRate, frame.NumChannels)
	}
	if len(frame.Data)%2 != 0 {
		return nil, fmt.Errorf("cannot resample non-16-bit PCM audio")
	}
	wantBytes := int(frame.SamplesPerChannel * frame.NumChannels * 2)
	if len(frame.Data) < wantBytes {
		return nil, fmt.Errorf("audio frame data is shorter than declared sample count")
	}
	for i := 0; i < wantBytes; i += 2 {
		r.samples = append(r.samples, int16(binary.LittleEndian.Uint16(frame.Data[i:i+2])))
	}
	return r.output(false, frame.ParticipantID), nil
}

func (r *StreamingResampler) Flush() *model.AudioFrame {
	return r.output(true, "")
}

func (r *StreamingResampler) output(flush bool, participantID string) *model.AudioFrame {
	channels := uint64(r.channels)
	available := r.consumed + uint64(len(r.samples))/channels

	start := r.nextOutput
	for r.canOutput(r.nextOutput, available, flush) {
		r.nextOutput++
	}
	count := r.nextOutput - start
	if count == 0 {
		return nil
	}

	data := make([]byte, int(count)*int(channels)*2)
	var scratch []float64
	if r.filter != nil {
		scratch = make([]float64, 0, r.filter.width())
	}
	for outputIndex := uint64(0); outputIndex < count; outputIndex++ {
		position := (start + outputIndex) * uint64(r.inputRate)
		index := position / uint64(r.outputRate)
		remainder := position % uint64(r.outputRate)
		var taps []float64
		if r.filter != nil {
			taps = r.filter.taps(remainder, scratch)
		}
		next := index + 1
		if next >= available {
			next = index
		}
		for channel := uint64(0); channel < channels; channel++ {
			var value int16
			if r.filter != nil {
				value = r.filter.convolve(taps, r.samples, r.consumed, available-r.consumed, index, int(channels), int(channel))
			} else {
				a := int64(r.sampleAt(index, channel))
				b := int64(r.sampleAt(next, channel))
				value = int16(a + (b-a)*int64(remainder)/int64(r.outputRate))
			}
			offset := (outputIndex*channels + channel) * 2
			binary.LittleEndian.PutUint16(data[offset:offset+2], uint16(value))
		}
	}
	r.discardUnreachableInput()

	return &model.AudioFrame{
		Data:              data,
		SampleRate:        r.outputRate,
		NumChannels:       r.channels,
		SamplesPerChannel: uint32(count),
		ParticipantID:     participantID,
	}
}

func (r *StreamingResampler) canOutput(output, available uint64, flush bool) bool {
	index := output * uint64(r.inputRate) / uint64(r.outputRate)
	if index >= available {
		return false
	}
	if flush {
		return true
	}
	if r.filter != nil {
		return index+uint64(r.filter.halfTaps)+1 <= available
	}
	return index+1 < available
}

func (r *StreamingResampler) sampleAt(index, channel uint64) int16 {
	return r.samples[(index-r.consumed)*uint64(r.channels)+channel]
}

func (r *StreamingResampler) discardUnreachableInput() {
	keep := r.nextOutput * uint64(r.inputRate) / uint64(r.outputRate)
	if r.filter != nil {
		if keep > uint64(r.filter.halfTaps) {
			keep -= uint64(r.filter.halfTaps)
		} else {
			keep = 0
		}
	}
	if keep <= r.consumed {
		return
	}
	drop := keep - r.consumed
	if frames := uint64(len(r.samples)) / uint64(r.channels); drop > frames {
		drop = frames
	}
	r.samples = append(r.samples[:0], r.samples[drop*uint64(r.channels):]...)
	r.consumed += drop
}

func minUint32(a, b uint32) uint32 {
	if a < b {
		return a
	}
	return b
}

type AudioArrayBuffer struct {
	buffer     []int16
	startIndex int
	sampleRate uint32
}

func NewAudioArrayBuffer(bufferSize int, sampleRate uint32) *AudioArrayBuffer {
	return &AudioArrayBuffer{
		buffer:     make([]int16, bufferSize),
		sampleRate: sampleRate,
	}
}

func (b *AudioArrayBuffer) PushFrame(frame *model.AudioFrame) (int, error) {
	if frame == nil {
		return 0, nil
	}
	if int(frame.SamplesPerChannel) > len(b.buffer) {
		return 0, fmt.Errorf("frame samples (%d) are greater than the buffer size (%d)", frame.SamplesPerChannel, len(b.buffer))
	}
	if frame.NumChannels == 0 {
		return 0, fmt.Errorf("frame has no channels")
	}
	if frame.SampleRate != 0 && b.sampleRate != 0 && frame.SampleRate != b.sampleRate {
		return 0, fmt.Errorf("frame sample rate %d does not match buffer sample rate %d", frame.SampleRate, b.sampleRate)
	}

	samples := int(frame.SamplesPerChannel)
	shiftSize := b.startIndex + samples - len(b.buffer)
	if shiftSize > 0 {
		b.Shift(shiftSize)
	}
	for i := 0; i < samples; i++ {
		b.buffer[b.startIndex+i] = mixedFrameSample(frame, i)
	}
	b.startIndex += samples
	return samples, nil
}

func (b *AudioArrayBuffer) Shift(size int) {
	if size > b.startIndex {
		size = b.startIndex
	}
	if size <= 0 {
		return
	}
	copy(b.buffer[:b.startIndex-size], b.buffer[size:b.startIndex])
	clear(b.buffer[b.startIndex-size : b.startIndex])
	b.startIndex -= size
}

func (b *AudioArrayBuffer) Read() []int16 {
	out := make([]int16, b.startIndex)
	copy(out, b.buffer[:b.startIndex])
	return out
}

func (b *AudioArrayBuffer) Reset() {
	clear(b.buffer)
	b.startIndex = 0
}

func (b *AudioArrayBuffer) Len() int {
	return b.startIndex
}

func mixedFrameSample(frame *model.AudioFrame, sampleIndex int) int16 {
	channels := int(frame.NumChannels)
	if channels <= 1 {
		return int16FromLE(frame.Data[sampleIndex*2:])
	}
	var sum int32
	for channel := 0; channel < channels; channel++ {
		offset := (sampleIndex*channels + channel) * 2
		sum += int32(int16FromLE(frame.Data[offset:]))
	}
	return int16(sum / int32(channels))
}

func int16FromLE(data []byte) int16 {
	if len(data) < 2 {
		return 0
	}
	return int16(uint16(data[0]) | uint16(data[1])<<8)
}

func AudioFramesFromFile(path string, options AudioFramesFromFileOptions) ([]*model.AudioFrame, error) {
	if options.SampleRate == 0 {
		options.SampleRate = 48000
	}
	if options.NumChannels == 0 {
		options.NumChannels = 1
	}
	decoderType := options.DecoderType
	if decoderType == "" {
		decoderType = decoderTypeFromPath(path)
	}
	if decoderType == codecs.DecoderTypePCM {
		return pcmFramesFromFile(path, options.SampleRate, options.NumChannels)
	}

	decoder, err := newAudioFileDecoder(decoderType, options)
	if err != nil {
		return nil, err
	}
	defer decoder.Close()

	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	buf := make([]byte, 4096)
	for {
		n, readErr := file.Read(buf)
		if n > 0 {
			decoder.Push(buf[:n])
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return nil, readErr
		}
	}
	decoder.EndInput()

	var frames []*model.AudioFrame
	for {
		frame, nextErr := decoder.Next()
		if nextErr != nil {
			if strings.Contains(nextErr.Error(), "decoder closed") {
				return frames, nil
			}
			return nil, nextErr
		}
		frames = append(frames, frame)
	}
}

func pcmFramesFromFile(path string, sampleRate int, numChannels int) ([]*model.AudioFrame, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, nil
	}
	samplesPerChannel := len(data) / (numChannels * 2)
	return []*model.AudioFrame{{
		Data:              append([]byte(nil), data...),
		SampleRate:        uint32(sampleRate),
		NumChannels:       uint32(numChannels),
		SamplesPerChannel: uint32(samplesPerChannel),
	}}, nil
}

func decoderTypeFromPath(path string) codecs.DecoderType {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".mp3":
		return codecs.DecoderTypeMP3
	default:
		return codecs.DecoderTypePCM
	}
}

func newAudioFileDecoder(decoderType codecs.DecoderType, options AudioFramesFromFileOptions) (codecs.AudioStreamDecoder, error) {
	switch decoderType {
	case codecs.DecoderTypePCM:
		return codecs.NewPCMAudioStreamDecoder(options.SampleRate, options.NumChannels), nil
	case codecs.DecoderTypeMP3:
		return codecs.NewMP3AudioStreamDecoder(), nil
	default:
		return nil, fmt.Errorf("unsupported decoder type: %s", decoderType)
	}
}
