// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

//go:build !js

package webrtc

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/rtp"
	rtpv3 "github.com/pion/rtp/v3"
	"github.com/pion/rtp/v3/codecs"
	"github.com/pion/transport/v5/test"
	"github.com/pion/webrtc/v5/pkg/media"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// If a remote doesn't support a Codec used by a `TrackLocalStatic`
// an error should be returned to the user.
func Test_TrackLocalStatic_NoCodecIntersection(t *testing.T) {
	lim := test.TimeOut(time.Second * 30)
	defer lim.Stop()

	report := test.CheckRoutines(t)
	defer report()

	track, err := NewTrackLocalStaticSample(RTPCodecCapability{MimeType: MimeTypeVP8}, "video", "pion")
	assert.NoError(t, err)

	t.Run("Offerer", func(t *testing.T) {
		pc, err := NewPeerConnection(Configuration{})
		assert.NoError(t, err)

		noCodecPC, err := NewAPI(WithMediaEngine(&MediaEngine{})).NewPeerConnection(Configuration{})
		assert.NoError(t, err)

		sender, err := pc.AddTrack(track)
		assert.NoError(t, err)

		assert.NoError(t, signalPair(pc, noCodecPC))
		assert.False(t, sender.hasSent())
		assert.Equal(t, RTPTransceiverDirectionInactive, pc.GetTransceivers()[0].getCurrentDirection())

		closePairNow(t, noCodecPC, pc)
	})

	t.Run("Answerer", func(t *testing.T) {
		pc, err := NewPeerConnection(Configuration{})
		assert.NoError(t, err)

		mediaEngine := &MediaEngine{}
		assert.NoError(t, mediaEngine.RegisterCodec(RTPCodecParameters{RTPCodecCapability: RTPCodecCapability{MimeType: "video/VP9", ClockRate: 90000, Channels: 0, SDPFmtpLine: "", RTCPFeedback: nil}, PayloadType: 96}, RTPCodecTypeVideo))

		vp9OnlyPC, err := NewAPI(WithMediaEngine(mediaEngine)).NewPeerConnection(Configuration{})
		assert.NoError(t, err)

		_, err = vp9OnlyPC.AddTransceiverFromKind(RTPCodecTypeVideo)
		assert.NoError(t, err)

		_, err = pc.AddTrack(track)
		assert.NoError(t, err)

		assert.True(t, errors.Is(signalPair(vp9OnlyPC, pc), ErrUnsupportedCodec))

		closePairNow(t, vp9OnlyPC, pc)
	})

	t.Run("Local", func(t *testing.T) {
		offerer, answerer, err := newPair()
		assert.NoError(t, err)

		invalidCodecTrack, err := NewTrackLocalStaticSample(RTPCodecCapability{MimeType: "video/invalid-codec"}, "video", "pion")
		assert.NoError(t, err)

		_, err = offerer.AddTrack(invalidCodecTrack)
		assert.NoError(t, err)

		assert.True(t, errors.Is(signalPair(offerer, answerer), ErrUnsupportedCodec))
		closePairNow(t, offerer, answerer)
	})
}

// Assert that Bind/Unbind happens when expected.
func Test_TrackLocalStatic_Closed(t *testing.T) {
	lim := test.TimeOut(time.Second * 30)
	defer lim.Stop()

	report := test.CheckRoutines(t)
	defer report()

	pcOffer, pcAnswer, err := newPair()
	assert.NoError(t, err)

	_, err = pcAnswer.AddTransceiverFromKind(RTPCodecTypeVideo)
	assert.NoError(t, err)

	vp8Writer, err := NewTrackLocalStaticRTP(RTPCodecCapability{MimeType: MimeTypeVP8}, "video", "pion")
	assert.NoError(t, err)

	_, err = pcOffer.AddTrack(vp8Writer)
	assert.NoError(t, err)

	assert.Equal(t, len(vp8Writer.bindings), 0, "No binding should exist before signaling")

	assert.NoError(t, signalPair(pcOffer, pcAnswer))

	assert.Equal(t, len(vp8Writer.bindings), 1, "binding should exist after signaling")

	closePairNow(t, pcOffer, pcAnswer)

	assert.Equal(t, len(vp8Writer.bindings), 0, "No binding should exist after close")
}

func Test_TrackLocalStatic_PayloadType(t *testing.T) {
	lim := test.TimeOut(time.Second * 30)
	defer lim.Stop()

	report := test.CheckRoutines(t)
	defer report()

	mediaEngineOne := &MediaEngine{}
	assert.NoError(t, mediaEngineOne.RegisterCodec(RTPCodecParameters{RTPCodecCapability: RTPCodecCapability{MimeType: "video/VP8", ClockRate: 90000, Channels: 0, SDPFmtpLine: "", RTCPFeedback: nil}, PayloadType: 100}, RTPCodecTypeVideo))

	mediaEngineTwo := &MediaEngine{}
	assert.NoError(t, mediaEngineTwo.RegisterCodec(RTPCodecParameters{RTPCodecCapability: RTPCodecCapability{MimeType: "video/VP8", ClockRate: 90000, Channels: 0, SDPFmtpLine: "", RTCPFeedback: nil}, PayloadType: 200}, RTPCodecTypeVideo))

	offerer, err := NewAPI(WithMediaEngine(mediaEngineOne)).NewPeerConnection(Configuration{})
	assert.NoError(t, err)

	answerer, err := NewAPI(WithMediaEngine(mediaEngineTwo)).NewPeerConnection(Configuration{})
	assert.NoError(t, err)

	track, err := NewTrackLocalStaticSample(RTPCodecCapability{MimeType: MimeTypeVP8}, "video", "pion")
	assert.NoError(t, err)

	_, err = offerer.AddTransceiverFromKind(RTPCodecTypeVideo)
	assert.NoError(t, err)

	_, err = answerer.AddTrack(track)
	assert.NoError(t, err)

	onTrackFired, onTrackFiredFunc := context.WithCancel(context.Background())
	offerer.OnTrack(func(track *TrackRemote, _ *RTPReceiver) {
		_, _, readErr := track.ReadRTP()
		assert.NoError(t, readErr)
		assert.Equal(t, track.PayloadType(), PayloadType(100))
		assert.Equal(t, track.Codec().RTPCodecCapability.MimeType, "video/VP8")

		onTrackFiredFunc()
	})

	assert.NoError(t, signalPair(offerer, answerer))

	sendVideoUntilDone(t, onTrackFired.Done(), []*TrackLocalStaticSample{track})

	closePairNow(t, offerer, answerer)
}

// Assert that writing to a Track doesn't modify the input
// Even though we can pass a pointer we shouldn't modify the incoming value.
func Test_TrackLocalStatic_Mutate_Input(t *testing.T) {
	lim := test.TimeOut(time.Second * 30)
	defer lim.Stop()

	report := test.CheckRoutines(t)
	defer report()

	pcOffer, pcAnswer, err := newPair()
	assert.NoError(t, err)

	vp8Writer, err := NewTrackLocalStaticRTP(RTPCodecCapability{MimeType: MimeTypeVP8}, "video", "pion")
	assert.NoError(t, err)

	_, err = pcOffer.AddTrack(vp8Writer)
	assert.NoError(t, err)

	assert.NoError(t, signalPair(pcOffer, pcAnswer))

	pkt := &rtp.Packet{Header: rtp.Header{SSRC: 1, PayloadType: 1}}
	assert.NoError(t, vp8Writer.WriteRTP(pkt))

	assert.Equal(t, pkt.Header.SSRC, uint32(1))
	assert.Equal(t, pkt.Header.PayloadType, uint8(1))

	closePairNow(t, pcOffer, pcAnswer)
}

// Assert that writing to a Track that has Binded (but not connected)
// does not block.
func Test_TrackLocalStatic_Binding_NonBlocking(t *testing.T) {
	lim := test.TimeOut(time.Second * 5)
	defer lim.Stop()

	report := test.CheckRoutines(t)
	defer report()

	pcOffer, pcAnswer, err := newPair()
	assert.NoError(t, err)

	_, err = pcOffer.AddTransceiverFromKind(RTPCodecTypeVideo)
	assert.NoError(t, err)

	vp8Writer, err := NewTrackLocalStaticRTP(RTPCodecCapability{MimeType: MimeTypeVP8}, "video", "pion")
	assert.NoError(t, err)

	_, err = pcAnswer.AddTrack(vp8Writer)
	assert.NoError(t, err)

	offer, err := pcOffer.CreateOffer(nil)
	assert.NoError(t, err)

	assert.NoError(t, pcAnswer.SetRemoteDescription(offer))

	answer, err := pcAnswer.CreateAnswer(nil)
	assert.NoError(t, err)
	assert.NoError(t, pcAnswer.SetLocalDescription(answer))

	_, err = vp8Writer.Write(make([]byte, 20))
	assert.NoError(t, err)

	closePairNow(t, pcOffer, pcAnswer)
}

func BenchmarkTrackLocalWrite(b *testing.B) {
	offerPC, answerPC, err := newPair()
	defer closePairNow(b, offerPC, answerPC)
	if err != nil {
		b.Fatalf("Failed to create a PC pair for testing")
	}

	track, err := NewTrackLocalStaticRTP(RTPCodecCapability{MimeType: MimeTypeVP8}, "video", "pion")
	assert.NoError(b, err)

	_, err = offerPC.AddTrack(track)
	assert.NoError(b, err)

	_, err = answerPC.AddTransceiverFromKind(RTPCodecTypeVideo)
	assert.NoError(b, err)

	b.SetBytes(1024)

	buf := make([]byte, 1024)
	for i := 0; i < b.N; i++ {
		_, err := track.Write(buf)
		assert.NoError(b, err)
	}
}

func Test_TrackLocalStatic_Padding(t *testing.T) {
	defer test.TimeOut(30 * time.Second).Stop()

	mediaEngineOne := &MediaEngine{}
	assert.NoError(t, mediaEngineOne.RegisterCodec(RTPCodecParameters{RTPCodecCapability: RTPCodecCapability{MimeType: "video/VP8", ClockRate: 90000, Channels: 0, SDPFmtpLine: "", RTCPFeedback: nil}, PayloadType: 100}, RTPCodecTypeVideo))

	mediaEngineTwo := &MediaEngine{}
	assert.NoError(t, mediaEngineTwo.RegisterCodec(RTPCodecParameters{RTPCodecCapability: RTPCodecCapability{MimeType: "video/VP8", ClockRate: 90000, Channels: 0, SDPFmtpLine: "", RTCPFeedback: nil}, PayloadType: 200}, RTPCodecTypeVideo))

	offerer, err := NewAPI(WithMediaEngine(mediaEngineOne)).NewPeerConnection(Configuration{})
	assert.NoError(t, err)

	answerer, err := NewAPI(WithMediaEngine(mediaEngineTwo)).NewPeerConnection(Configuration{})
	assert.NoError(t, err)

	track, err := NewTrackLocalStaticRTP(RTPCodecCapability{MimeType: MimeTypeVP8}, "video", "pion")
	assert.NoError(t, err)

	_, err = offerer.AddTransceiverFromKind(RTPCodecTypeVideo)
	assert.NoError(t, err)

	_, err = answerer.AddTrack(track)
	assert.NoError(t, err)

	onTrackFired, onTrackFiredFunc := context.WithCancel(context.Background())

	offerer.OnTrack(func(track *TrackRemote, _ *RTPReceiver) {
		for range 20 {
			// Padding payload
			p, _, e := track.ReadRTP()
			assert.NoError(t, e)
			assert.True(t, p.Padding)
			assert.Equal(t, p.PaddingSize, byte(255))
			assert.Equal(t, p.Header.PaddingSize, byte(255))
		}

		assert.Equal(t, track.PayloadType(), PayloadType(100))
		assert.Equal(t, track.Codec().RTPCodecCapability.MimeType, "video/VP8")

		onTrackFiredFunc()
	})

	assert.NoError(t, signalPair(offerer, answerer))

	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	defer closePairNow(t, offerer, answerer)
	var seq uint16
	for {
		select {
		case <-ticker.C:
			packet := &rtp.Packet{Header: rtp.Header{Version: 2, Padding: true, SequenceNumber: seq}}
			switch seq % 3 {
			case 0:
				packet.Header.PaddingSize = 255
			case 1:
				// Some callers include the padding bytes in the payload.
				packet.Payload = make([]byte, 255)
				packet.Payload[254] = 255
			case 2:
				packet.PaddingSize = 255 //nolint:staticcheck // Cover the deprecated field.
			}
			require.NoError(t, track.WriteRTP(packet))
			seq++
		case <-onTrackFired.Done():
			return
		}
	}
}

func Test_TrackLocalStatic_RTX(t *testing.T) {
	defer test.TimeOut(time.Second * 30).Stop()
	defer test.CheckRoutines(t)()

	offerer, answerer, err := newPair()
	assert.NoError(t, err)

	track, err := NewTrackLocalStaticRTP(RTPCodecCapability{MimeType: MimeTypeVP8}, "video", "pion")
	assert.NoError(t, err)

	_, err = offerer.AddTrack(track)
	assert.NoError(t, err)

	assert.NoError(t, signalPair(offerer, answerer))

	track.mu.Lock()
	assert.NotZero(t, track.bindings[0].ssrcRTX)
	assert.NotZero(t, track.bindings[0].payloadTypeRTX)
	track.mu.Unlock()

	closePairNow(t, offerer, answerer)
}

type customCodecPayloader struct {
	invokeCount atomic.Int32
	extensions  []rtpv3.PayloadExtension
}

func (c *customCodecPayloader) PacketizeTo(
	dst []byte, sample rtpv3.MediaSample, emit func(rtpv3.PayloadFragment) error,
) error {
	c.invokeCount.Add(1)
	if len(sample.Payload) > len(dst) {
		return io.ErrShortBuffer
	}
	n := copy(dst, sample.Payload)

	return emit(rtpv3.PayloadFragment{Payload: dst[:n:n], Marker: true, Extensions: c.extensions})
}

func Test_TrackLocalStatic_HeaderExtensionIDs(t *testing.T) {
	codec := RTPCodecCapability{MimeType: MimeTypeVP8}
	source := []RTPHeaderExtensionParameter{{URI: "a", ID: 1}, {URI: "b", ID: 2}}
	track, err := NewTrackLocalStaticRTP(codec, "rtp", "pion", WithRTPSourceHeaderExtensions(source))
	require.NoError(t, err)
	var first, second []rtp.Header
	sender := newRecordingRTPSender(t, track, &first, RTPHeaderExtensionParameter{URI: "a", ID: 2})
	other := newRecordingRTPSender(t, track, &second, RTPHeaderExtensionParameter{URI: "a", ID: 19})

	packet := &rtp.Packet{Header: rtp.Header{Version: 2}}
	require.NoError(t, packet.SetExtension(1, []byte{10}))
	require.NoError(t, packet.SetExtension(2, []byte{20}))
	require.NoError(t, track.WriteRTP(packet))
	assert.Equal(t, []byte{20}, packet.GetExtension(2))

	payloader := &customCodecPayloader{extensions: []rtpv3.PayloadExtension{{URI: "a", Payload: []byte{10}}}}
	samples, err := NewTrackLocalStaticSample(codec, "sample", "pion",
		WithPayloader(func(RTPCodecCapability) (rtpv3.Payloader, error) { return payloader, nil }))
	require.NoError(t, err)
	require.NoError(t, sender.ReplaceTrack(samples))
	require.NoError(t, other.ReplaceTrack(samples))
	require.NoError(t, samples.WriteSample(media.Sample{Data: []byte{1}}))

	require.Len(t, first, 2)
	require.Len(t, second, 2)
	for i := range first {
		assert.Equal(t, []uint8{2}, first[i].GetExtensionIDs())
		assert.Equal(t, []byte{10}, first[i].GetExtension(2))
		assert.Equal(t, []uint8{19}, second[i].GetExtensionIDs())
		assert.Equal(t, []byte{10}, second[i].GetExtension(19))
		assert.Equal(t, uint16(rtp.ExtensionProfileTwoByte), second[i].ExtensionProfile)
	}
}

func Test_TrackLocalStatic_Payloader(t *testing.T) {
	const mimeTypeCustomCodec = "video/custom-codec"

	mediaEngine := &MediaEngine{}
	assert.NoError(t, mediaEngine.RegisterCodec(RTPCodecParameters{RTPCodecCapability: RTPCodecCapability{MimeType: mimeTypeCustomCodec, ClockRate: 90000, Channels: 0, SDPFmtpLine: "", RTCPFeedback: nil}, PayloadType: 96}, RTPCodecTypeVideo))

	offerer, err := NewAPI(WithMediaEngine(mediaEngine)).NewPeerConnection(Configuration{})
	assert.NoError(t, err)

	answerer, err := NewAPI(WithMediaEngine(mediaEngine)).NewPeerConnection(Configuration{})
	assert.NoError(t, err)

	customPayloader := &customCodecPayloader{}
	track, err := NewTrackLocalStaticSample(
		RTPCodecCapability{MimeType: mimeTypeCustomCodec},
		"video",
		"pion",
		WithPayloader(func(c RTPCodecCapability) (rtpv3.Payloader, error) {
			require.Equal(t, c.MimeType, mimeTypeCustomCodec)

			return customPayloader, nil
		}),
	)
	assert.NoError(t, err)

	_, err = offerer.AddTrack(track)
	assert.NoError(t, err)

	onTrackFired, onTrackFiredFunc := context.WithCancel(context.Background())
	answerer.OnTrack(func(remote *TrackRemote, _ *RTPReceiver) {
		_, _, readErr := remote.ReadRTP()
		assert.NoError(t, readErr)
		onTrackFiredFunc()
	})

	assert.NoError(t, signalPair(offerer, answerer))

	sendVideoUntilDone(t, onTrackFired.Done(), []*TrackLocalStaticSample{track})

	closePairNow(t, offerer, answerer)
	assert.Positive(t, customPayloader.invokeCount.Load())
}

type recordingTrackWriter struct {
	packets []rtp.Packet
	err     error
}

func (w *recordingTrackWriter) WriteRTP(header *rtp.Header, payload []byte) (int, error) {
	if w.err != nil {
		return 0, w.err
	}
	w.packets = append(w.packets, rtp.Packet{Header: header.Clone(), Payload: payload})

	return len(payload), nil
}

func (*recordingTrackWriter) Write([]byte) (int, error) {
	return 0, errors.ErrUnsupported
}

func sampleTrackContext(id string, writer TrackLocalWriter) *baseTrackLocalContext {
	return &baseTrackLocalContext{
		id:          id,
		ssrc:        0x1234,
		writeStream: writer,
		params: RTPParameters{Codecs: []RTPCodecParameters{{
			RTPCodecCapability: RTPCodecCapability{MimeType: MimeTypeVP8, ClockRate: 90000},
			PayloadType:        96,
		}}},
	}
}

func Test_TrackLocalStaticRTP_Unbind_ErrUnbindFailed(t *testing.T) {
	track, err := NewTrackLocalStaticRTP(RTPCodecCapability{MimeType: MimeTypeVP8}, "video", "pion")
	require.NoError(t, err)

	ctx := sampleTrackContext("nonexistent-id", &recordingTrackWriter{})

	err = track.Unbind(ctx)
	require.ErrorIs(t, err, ErrUnbindFailed)
}

func Test_TrackLocalStaticRTP_Kind_Default(t *testing.T) {
	track, err := NewTrackLocalStaticRTP(RTPCodecCapability{MimeType: "application/unknown"}, "id", "stream")
	require.NoError(t, err)

	require.Equal(t, RTPCodecType(0), track.Kind())
}

func Test_TrackLocalStaticRTP_Codec_ReturnsConfiguredCodec(t *testing.T) {
	testCapability := RTPCodecCapability{
		MimeType:     MimeTypeVP8,
		ClockRate:    90000,
		Channels:     0,
		SDPFmtpLine:  "profile-id=0",
		RTCPFeedback: []RTCPFeedback{{Type: "nack"}, {Type: "ccm", Parameter: "fir"}},
	}

	track, err := NewTrackLocalStaticRTP(testCapability, "video", "pion")
	require.NoError(t, err)

	got := track.Codec()
	require.Equal(t, testCapability, got)
}

var errWriteBoom = errors.New("fake write failure")

func Test_TrackLocalStaticRTP_writeRTP_ReturnsError(t *testing.T) {
	track, err := NewTrackLocalStaticRTP(RTPCodecCapability{MimeType: MimeTypeVP8}, "id", "stream")
	require.NoError(t, err)

	writer := &recordingTrackWriter{err: &net.OpError{Op: "write", Net: "udp", Err: errWriteBoom}}
	_, err = track.Bind(sampleTrackContext("b1", writer))
	require.NoError(t, err)

	pkt := &rtp.Packet{Payload: []byte{0x01, 0x02, 0x03}}

	err = track.writeRTP(pkt)
	require.Error(t, err)
	require.Contains(t, err.Error(), errWriteBoom.Error())
	require.ErrorIs(t, err, errWriteBoom)
	var writeErr *net.OpError
	require.ErrorAs(t, err, &writeErr)
}

func Test_TrackLocalStaticRTP_Write_UnmarshalError(t *testing.T) {
	track, err := NewTrackLocalStaticRTP(RTPCodecCapability{MimeType: MimeTypeVP8}, "id", "stream")
	require.NoError(t, err)

	n, werr := track.Write([]byte{0x80}) // < 12-byte RTP header
	require.Error(t, werr)
	require.Equal(t, 0, n)
}

func Test_TrackLocalStaticSample_Codec_ReturnsConfiguredCodec(t *testing.T) {
	testCapability := RTPCodecCapability{
		MimeType:     MimeTypeVP8,
		ClockRate:    90000,
		Channels:     0,
		SDPFmtpLine:  "profile-id=0",
		RTCPFeedback: []RTCPFeedback{{Type: "nack"}, {Type: "ccm", Parameter: "fir"}},
	}

	sample, err := NewTrackLocalStaticSample(testCapability, "video", "pion")
	require.NoError(t, err)

	got := sample.Codec()
	require.Equal(t, testCapability, got)
}

var errPayloaderBoom = errors.New("payloader boom")

func Test_TrackLocalStaticSample_Bind_PayloaderError(t *testing.T) {
	var attempts int
	track, err := NewTrackLocalStaticSample(RTPCodecCapability{MimeType: MimeTypeVP8}, "video", "pion",
		WithPayloader(func(RTPCodecCapability) (rtpv3.Payloader, error) {
			attempts++
			if attempts == 1 {
				return nil, errPayloaderBoom
			}

			return &customCodecPayloader{}, nil
		}),
	)
	require.NoError(t, err)

	failed := &recordingTrackWriter{}
	ctx := sampleTrackContext("failed", failed)
	_, err = track.Bind(ctx)
	require.ErrorIs(t, err, errPayloaderBoom)
	require.ErrorIs(t, track.Unbind(ctx), ErrUnbindFailed)

	writer := &recordingTrackWriter{}
	_, err = track.Bind(sampleTrackContext("retry", writer))
	require.NoError(t, err)
	require.NoError(t, track.WriteSample(media.Sample{Data: []byte{1}}))
	require.Empty(t, failed.packets)
	require.Len(t, writer.packets, 1)
	require.Equal(t, []byte{1}, writer.packets[0].Payload)
}

func Test_TrackLocalStaticSample_WriteSample_AppendErrors(t *testing.T) {
	track, err := NewTrackLocalStaticSample(RTPCodecCapability{MimeType: MimeTypeVP8}, "video", "pion")
	require.NoError(t, err)
	_, err = track.Bind(sampleTrackContext("first", &recordingTrackWriter{err: errWriteBoom}))
	require.NoError(t, err)
	_, err = track.Bind(sampleTrackContext("second", &recordingTrackWriter{err: io.ErrClosedPipe}))
	require.NoError(t, err)
	writer := &recordingTrackWriter{}
	_, err = track.Bind(sampleTrackContext("healthy", writer))
	require.NoError(t, err)

	err = track.WriteSample(media.Sample{
		Data: make([]byte, outboundMTU), Duration: 20 * time.Millisecond, PrevDroppedPackets: 3,
	})
	require.ErrorIs(t, err, errWriteBoom)
	require.ErrorIs(t, err, io.ErrClosedPipe)
	require.Len(t, writer.packets, 2)
	for i, packet := range writer.packets {
		assert.Equal(t, uint16(3+i), packet.SequenceNumber) //nolint:gosec // Two fragments.
		assert.Equal(t, uint32(3*1800), packet.Timestamp)
		assert.Equal(t, i == 1, packet.Marker)
		assert.Equal(t, uint32(0x1234), packet.SSRC)
		assert.Equal(t, uint8(96), packet.PayloadType)
	}
}

func bindPCMUTrack(t *testing.T, writer TrackLocalWriter) *TrackLocalStaticSample {
	t.Helper()

	codec := RTPCodecCapability{MimeType: MimeTypePCMU, ClockRate: 8000, Channels: 1}
	track, err := NewTrackLocalStaticSample(codec, "audio", "pion")
	require.NoError(t, err)
	ctx := sampleTrackContext("audio", writer)
	ctx.params.Codecs[0] = RTPCodecParameters{RTPCodecCapability: codec, PayloadType: 0}
	_, err = track.Bind(ctx)
	require.NoError(t, err)

	return track
}

func Test_TrackLocalStaticSample_WriteSample_RejectedMetadata(t *testing.T) {
	writer := &recordingTrackWriter{}
	track := bindPCMUTrack(t, writer)
	sample := media.Sample{
		Data: []byte{1}, Duration: time.Millisecond, PrevDroppedPackets: 2,
		Metadata: codecs.AV1Metadata{},
	}
	require.Error(t, track.WriteSample(sample))
	require.Empty(t, writer.packets)

	sample.Metadata = codecs.AudioMetadata{}
	require.NoError(t, track.WriteSample(sample))
	require.Len(t, writer.packets, 1)
	assert.Equal(t, uint16(2), writer.packets[0].SequenceNumber)
	assert.Equal(t, uint32(16), writer.packets[0].Timestamp)
}

func Test_TrackLocalStaticSample_WriteSample_AudioFragments(t *testing.T) {
	writer := &recordingTrackWriter{}
	track := bindPCMUTrack(t, writer)

	data := make([]byte, 1200)
	for i := range data {
		data[i] = byte(i % 251)
	}
	expected := bytes.Clone(data)
	require.NoError(t, track.WriteSample(media.Sample{
		Data: data, Duration: 150 * time.Millisecond, Metadata: codecs.AudioMetadata{TalkspurtStart: true},
	}))
	require.Len(t, writer.packets, 2)
	clear(data)
	require.NoError(t, track.WriteSample(media.Sample{Data: []byte{0x77}, Duration: time.Millisecond}))
	require.Len(t, writer.packets, 3)
	first, second, next := writer.packets[0], writer.packets[1], writer.packets[2]
	assert.Equal(t, uint16(0), first.SequenceNumber)
	assert.Equal(t, uint32(0), first.Timestamp)
	assert.True(t, first.Marker)
	assert.Equal(t, len(first.Payload), int(second.Timestamp))
	assert.False(t, second.Marker)
	split := len(first.Payload)
	require.Positive(t, split)
	require.Less(t, split, len(expected))
	assert.Equal(t, expected[:split], first.Payload)
	assert.Equal(t, expected[split:], second.Payload)
	assert.Equal(t, uint32(1200), next.Timestamp)
	assert.False(t, next.Marker)
	assert.Equal(t, []byte{0x77}, next.Payload)
}

func Test_TrackLocalStaticSample_GeneratePadding(t *testing.T) {
	track, err := NewTrackLocalStaticSample(RTPCodecCapability{MimeType: MimeTypeVP8}, "video", "pion")
	require.NoError(t, err)
	require.NoError(t, track.GeneratePadding(10))

	writer := &recordingTrackWriter{}
	ctx := sampleTrackContext("video", writer)
	ctx.rtpState.sequenceNumber = math.MaxUint16
	_, err = track.Bind(ctx)
	require.NoError(t, err)
	require.NoError(t, track.GeneratePadding(0))
	require.NoError(t, track.GeneratePadding(2))
	sample := media.Sample{Data: []byte{1}, Duration: 20 * time.Millisecond}
	require.NoError(t, track.WriteSample(sample))
	require.NoError(t, track.GeneratePadding(1))
	require.NoError(t, track.WriteSample(sample))

	require.Len(t, writer.packets, 5)
	for i, packet := range writer.packets {
		assert.Equal(t, []uint16{65535, 0, 1, 2, 3}[i], packet.SequenceNumber)
		assert.Equal(t, []uint32{0, 0, 0, 1800, 1800}[i], packet.Timestamp)
		if i == 2 || i == 4 {
			assert.False(t, packet.Padding)
			assert.True(t, packet.Marker)

			continue
		}
		assert.True(t, packet.Padding)
		assert.False(t, packet.Marker)
		assert.Equal(t, byte(255), packet.Header.PaddingSize)
		assert.Empty(t, packet.Payload)
	}
}

func Test_TrackLocalStaticSample_GeneratePadding_AppendsAndReturnsError(t *testing.T) {
	track, err := NewTrackLocalStaticSample(RTPCodecCapability{MimeType: MimeTypeVP8}, "video", "pion")
	require.NoError(t, err)
	_, err = track.Bind(sampleTrackContext("failed", &recordingTrackWriter{err: errWriteBoom}))
	require.NoError(t, err)
	writer := &recordingTrackWriter{}
	_, err = track.Bind(sampleTrackContext("healthy", writer))
	require.NoError(t, err)

	require.ErrorIs(t, track.GeneratePadding(7), errWriteBoom)
	require.Len(t, writer.packets, 7)
}

func Test_TrackRemote_Msid(t *testing.T) {
	t.Run("Populated", func(t *testing.T) {
		tr := newTrackRemote(RTPCodecTypeVideo, 1234, 0, "", nil)

		tr.mu.Lock()
		tr.id = "video"
		tr.streamID = "desktop"
		tr.mu.Unlock()

		require.Equal(t, "desktop video", tr.Msid())
	})

	t.Run("Empty", func(t *testing.T) {
		tr := newTrackRemote(RTPCodecTypeAudio, 0, 0, "", nil)
		require.Equal(t, " ", tr.Msid())
	})
}

func Test_TrackRemote_checkAndUpdateTrack_ShortPacket(t *testing.T) {
	tr := newTrackRemote(RTPCodecTypeVideo, 0, 0, "", &RTPReceiver{api: &API{mediaEngine: &MediaEngine{}}, kind: RTPCodecTypeVideo})

	err := tr.checkAndUpdateTrack([]byte{0x80})
	require.ErrorIs(t, err, errRTPTooShort)
}

func Test_TrackRemote_checkAndUpdateTrack_CodecNotFound(t *testing.T) {
	me := &MediaEngine{} // intentionally empty: no codecs registered.
	api := &API{mediaEngine: me}
	recv := &RTPReceiver{api: api, kind: RTPCodecTypeVideo}
	tr := newTrackRemote(RTPCodecTypeVideo, 0, 0, "", recv)

	// minimal RTP header-sized buffer with a payload type byte.
	b := []byte{0x80, 96}

	err := tr.checkAndUpdateTrack(b)
	require.ErrorIs(t, err, ErrCodecNotFound)
}

func Test_TrackRemote_ReadRTP_UnmarshalError(t *testing.T) {
	me := &MediaEngine{}
	require.NoError(t, me.RegisterCodec(RTPCodecParameters{RTPCodecCapability: RTPCodecCapability{MimeType: MimeTypeVP8, ClockRate: 90000}, PayloadType: 96}, RTPCodecTypeVideo))

	api := &API{
		mediaEngine:   me,
		settingEngine: &SettingEngine{},
	}

	recv := &RTPReceiver{
		api:  api,
		kind: RTPCodecTypeVideo,
	}

	tr := newTrackRemote(RTPCodecTypeVideo, 0, 0, "", recv)

	tr.mu.Lock()
	tr.peekedPackets = []*peekedPacket{{payload: []byte{0x80, 96}}}
	tr.mu.Unlock()

	pkt, attrs, err := tr.ReadRTP()
	require.Error(t, err, "expected Unmarshal to fail on too-short RTP data")
	require.Nil(t, pkt)
	require.Nil(t, attrs)
}

func TestBaseTrackLocalContext_HeaderExtensions_ReturnsParams(t *testing.T) {
	hdrs := []RTPHeaderExtensionParameter{
		{URI: "urn:ietf:params:rtp-hdrext:sdes:mid", ID: 1},
		{URI: "urn:ietf:params:rtp-hdrext:sdes:rtp-stream-id", ID: 2},
	}

	ctx := baseTrackLocalContext{
		params: RTPParameters{
			HeaderExtensions: hdrs,
		},
	}

	got := ctx.HeaderExtensions()
	require.Equal(t, hdrs, got)

	got[0].URI = "changed"
	assert.Equal(t, "changed", ctx.params.HeaderExtensions[0].URI)
}

func TestBaseTrackLocalContext_HeaderExtensions_NilWhenUnset(t *testing.T) {
	var ctx baseTrackLocalContext
	assert.Nil(t, ctx.HeaderExtensions())
}

func TestTrackLocalStaticSample_WriteSample_NoTimestampDrift(t *testing.T) {
	testSampleTimestamps(t, false)
}

func TestTrackLocalStaticSample_WriteSample_DroppedPackets_NoDrift(t *testing.T) {
	testSampleTimestamps(t, true)
}

func testSampleTimestamps(t *testing.T, withDrops bool) {
	t.Helper()

	const frameDuration = time.Second / 60
	track, err := NewTrackLocalStaticSample(RTPCodecCapability{MimeType: MimeTypeVP8}, "video", "pion")
	require.NoError(t, err)
	writer := &recordingTrackWriter{}
	codec, err := track.Bind(sampleTrackContext("video", writer))
	require.NoError(t, err)

	var elapsed time.Duration
	var nextSequence uint16
	sample := media.Sample{Data: []byte{0}, Duration: frameDuration}
	for i := range int(time.Hour / frameDuration) {
		sample.PrevDroppedPackets = 0
		if withDrops && (i+1)%300 == 0 {
			sample.PrevDroppedPackets = uint16((i/300)%3 + 1) //nolint:gosec // Between one and three.
		}
		writer.packets = writer.packets[:0]
		if err = track.WriteSample(sample); err != nil {
			require.NoError(t, err)
		}

		elapsed += frameDuration * (1 + time.Duration(sample.PrevDroppedPackets))
		nextSequence += 1 + sample.PrevDroppedPackets
	}

	writer.packets = writer.packets[:0]
	require.NoError(t, track.WriteSample(media.Sample{Data: []byte{1}}))
	require.Len(t, writer.packets, 1)
	expected := elapsed.Nanoseconds() * int64(codec.ClockRate) / int64(time.Second)
	assert.Equal(t, expected, int64(writer.packets[0].Timestamp))
	assert.Equal(t, nextSequence, writer.packets[0].SequenceNumber)
}
