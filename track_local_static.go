// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

//go:build !js

package webrtc

import (
	"bytes"
	"errors"
	"io"
	"math"
	"strings"
	"sync"

	"github.com/pion/rtp"
	rtpv3 "github.com/pion/rtp/v3"
	"github.com/pion/sdp/v3"
	"github.com/pion/webrtc/v5/pkg/media"
)

type trackBinding struct {
	id                          string
	ssrc, ssrcRTX, ssrcFEC      SSRC
	payloadType, payloadTypeRTX PayloadType
	writeStream                 TrackLocalWriter
	state                       *rtpSendState
}

// TrackLocalStaticRTP  is a TrackLocal that has a pre-set codec and accepts RTP Packets.
// If you wish to send a media.Sample use TrackLocalStaticSample.
type TrackLocalStaticRTP struct {
	mu                sync.RWMutex
	bindings          []trackBinding
	codec             RTPCodecCapability
	payloader         func(RTPCodecCapability) (rtpv3.Payloader, error)
	id, rid, streamID string
}

// NewTrackLocalStaticRTP returns a TrackLocalStaticRTP.
func NewTrackLocalStaticRTP(
	c RTPCodecCapability,
	id, streamID string,
	options ...func(*TrackLocalStaticRTP),
) (*TrackLocalStaticRTP, error) {
	t := &TrackLocalStaticRTP{
		codec:    c,
		bindings: []trackBinding{},
		id:       id,
		streamID: streamID,
	}

	for _, option := range options {
		option(t)
	}

	return t, nil
}

// WithRTPStreamID sets the RTP stream ID for this TrackLocalStaticRTP.
func WithRTPStreamID(rid string) func(*TrackLocalStaticRTP) {
	return func(t *TrackLocalStaticRTP) {
		t.rid = rid
	}
}

// WithPayloader sets the payloader factory for a sample track.
func WithPayloader(h func(RTPCodecCapability) (rtpv3.Payloader, error)) func(*TrackLocalStaticRTP) {
	return func(s *TrackLocalStaticRTP) {
		s.payloader = h
	}
}

// Bind selects the negotiated codec for this track.
func (s *TrackLocalStaticRTP) Bind(ctx TrackLocalContext) (RTPCodecParameters, error) {
	return s.bind(ctx, nil)
}

func (s *TrackLocalStaticRTP) bind(ctx TrackLocalContext, sample *TrackLocalStaticSample) (RTPCodecParameters, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	codecs := ctx.CodecParameters()
	codec, match := codecParametersFuzzySearch(RTPCodecParameters{RTPCodecCapability: s.codec}, codecs)
	if match == codecMatchNone {
		return RTPCodecParameters{}, ErrUnsupportedCodec
	}

	binding := trackBinding{
		id:             ctx.ID(),
		ssrc:           ctx.SSRC(),
		ssrcRTX:        ctx.SSRCRetransmission(),
		ssrcFEC:        ctx.SSRCForwardErrorCorrection(),
		payloadType:    codec.PayloadType,
		payloadTypeRTX: findRTXPayloadType(codec.PayloadType, codecs),
		writeStream:    ctx.WriteStream(),
	}
	if sample != nil {
		if writer, ok := binding.writeStream.(*interceptorToTrackLocalWriter); ok {
			writer.sample = true
			binding.state = &writer.state
		} else {
			state := newRTPSendState()
			binding.state = &state
		}
		binding.state.payloadBudget = samplePayloadBudget(ctx.HeaderExtensions())
		if binding.state.payloadBudget <= 0 {
			return codec, io.ErrShortBuffer
		}
	}
	if sample != nil && sample.payloader == nil {
		factory := s.payloader
		if factory == nil {
			factory = payloaderForCodec
		}
		payloader, err := factory(codec.RTPCodecCapability)
		if err != nil {
			return codec, err
		}
		if payloader == nil {
			return codec, ErrNoPayloaderForCodec
		}
		sample.payloader = payloader
		sample.clockRate = float64(codec.ClockRate)
	}
	s.bindings = append(s.bindings, binding)

	return codec, nil
}

// Unbind implements the teardown logic when the track is no longer needed. This happens
// because a track has been stopped.
func (s *TrackLocalStaticRTP) Unbind(t TrackLocalContext) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	for i := range s.bindings {
		if s.bindings[i].id == t.ID() {
			s.bindings[i] = s.bindings[len(s.bindings)-1]
			s.bindings[len(s.bindings)-1] = trackBinding{}
			s.bindings = s.bindings[:len(s.bindings)-1]

			return nil
		}
	}

	return ErrUnbindFailed
}

// ID is the unique identifier for this Track. This should be unique for the
// stream, but doesn't have to globally unique. A common example would be 'audio' or 'video'
// and StreamID would be 'desktop' or 'webcam'.
func (s *TrackLocalStaticRTP) ID() string { return s.id }

// StreamID is the group this track belongs too. This must be unique.
func (s *TrackLocalStaticRTP) StreamID() string { return s.streamID }

// RID is the RTP stream identifier.
func (s *TrackLocalStaticRTP) RID() string { return s.rid }

// Kind controls if this TrackLocal is audio or video.
func (s *TrackLocalStaticRTP) Kind() RTPCodecType {
	switch {
	case strings.HasPrefix(s.codec.MimeType, "audio/"):
		return RTPCodecTypeAudio
	case strings.HasPrefix(s.codec.MimeType, "video/"):
		return RTPCodecTypeVideo
	default:
		return RTPCodecType(0)
	}
}

// Codec gets the Codec of the track.
func (s *TrackLocalStaticRTP) Codec() RTPCodecCapability {
	return s.codec
}

// packetPool is a pool of packets used by WriteRTP and Write below
// nolint:gochecknoglobals
var rtpPacketPool = sync.Pool{
	New: func() any {
		return &rtp.Packet{}
	},
}

func resetPacketPoolAllocation(localPacket *rtp.Packet) {
	*localPacket = rtp.Packet{}
	rtpPacketPool.Put(localPacket)
}

func getPacketAllocationFromPool() *rtp.Packet {
	ipacket := rtpPacketPool.Get()

	return ipacket.(*rtp.Packet) //nolint:forcetypeassert
}

// WriteRTP writes a RTP Packet to the TrackLocalStaticRTP
// If one PeerConnection fails the packets will still be sent to
// all PeerConnections. The error message will contain the ID of the failed
// PeerConnections so you can remove them.
func (s *TrackLocalStaticRTP) WriteRTP(p *rtp.Packet) error {
	packet := getPacketAllocationFromPool()

	defer resetPacketPoolAllocation(packet)

	*packet = *p

	return s.writeRTP(packet)
}

// writeRTP is like WriteRTP, except that it may modify the packet p.
func (s *TrackLocalStaticRTP) writeRTP(packet *rtp.Packet) error {
	s.mu.RLock()
	defer s.mu.RUnlock()

	writeErrs := []error{}
	header := packet.Header

	for _, b := range s.bindings {
		// Every binding belongs to a different RTPSender, whose interceptors may modify the header in place
		// (e.g. add header extensions using the IDs negotiated with that peer). Start each one from a fresh
		// copy so that those changes are not sent to the following bindings.
		packet.Header = header.Clone()
		packet.Header.SSRC = uint32(b.ssrc)
		packet.Header.PayloadType = uint8(b.payloadType)
		// b.writeStream.WriteRTP below expects header and payload separately, so value of Packet.PaddingSize
		// would be lost. Copy it to Packet.Header.PaddingSize to avoid that problem.
		if packet.PaddingSize != 0 && packet.Header.PaddingSize == 0 {
			packet.Header.PaddingSize = packet.PaddingSize
		}
		if _, err := b.writeStream.WriteRTP(&packet.Header, packet.Payload); err != nil {
			writeErrs = append(writeErrs, err)
		}
	}

	return errors.Join(writeErrs...)
}

// Write writes a RTP Packet as a buffer to the TrackLocalStaticRTP
// If one PeerConnection fails the packets will still be sent to
// all PeerConnections. The error message will contain the ID of the failed
// PeerConnections so you can remove them.
func (s *TrackLocalStaticRTP) Write(b []byte) (n int, err error) {
	packet := getPacketAllocationFromPool()

	defer resetPacketPoolAllocation(packet)

	if err = packet.Unmarshal(b); err != nil {
		return 0, err
	}

	return len(b), s.writeRTP(packet)
}

// TrackLocalStaticSample is a TrackLocal that has a pre-set codec and accepts Samples.
// If you wish to send a RTP Packet use TrackLocalStaticRTP.
type TrackLocalStaticSample struct {
	rtpTrack *TrackLocalStaticRTP

	// Guarded by rtpTrack.mu.
	payloader rtpv3.Payloader
	clockRate float64
	payload   [outboundMTU - 12]byte
}

// NewTrackLocalStaticSample returns a TrackLocalStaticSample.
func NewTrackLocalStaticSample(
	c RTPCodecCapability,
	id, streamID string,
	options ...func(*TrackLocalStaticRTP),
) (*TrackLocalStaticSample, error) {
	rtpTrack, err := NewTrackLocalStaticRTP(c, id, streamID, options...)
	if err != nil {
		return nil, err
	}

	return &TrackLocalStaticSample{
		rtpTrack: rtpTrack,
	}, nil
}

// ID is the unique identifier for this Track. This should be unique for the
// stream, but doesn't have to globally unique. A common example would be 'audio' or 'video'
// and StreamID would be 'desktop' or 'webcam'.
func (s *TrackLocalStaticSample) ID() string { return s.rtpTrack.ID() }

// StreamID is the group this track belongs too. This must be unique.
func (s *TrackLocalStaticSample) StreamID() string { return s.rtpTrack.StreamID() }

// RID is the RTP stream identifier.
func (s *TrackLocalStaticSample) RID() string { return s.rtpTrack.RID() }

// Kind controls if this TrackLocal is audio or video.
func (s *TrackLocalStaticSample) Kind() RTPCodecType { return s.rtpTrack.Kind() }

// Codec gets the Codec of the track.
func (s *TrackLocalStaticSample) Codec() RTPCodecCapability {
	return s.rtpTrack.Codec()
}

// Bind connects a sample source to a negotiated RTP encoding.
func (s *TrackLocalStaticSample) Bind(ctx TrackLocalContext) (RTPCodecParameters, error) {
	return s.rtpTrack.bind(ctx, s)
}

// Unbind removes the encoding from the sample track.
func (s *TrackLocalStaticSample) Unbind(t TrackLocalContext) error {
	return s.rtpTrack.Unbind(t)
}

func (b *trackBinding) writeFragment(fragment rtpv3.PayloadFragment, padding uint8) error {
	header := rtp.Header{
		Version:        2,
		SSRC:           uint32(b.ssrc),
		PayloadType:    uint8(b.payloadType),
		SequenceNumber: b.state.sequenceNumber,
		Timestamp:      b.state.timestamp + fragment.TimestampOffset,
		Marker:         fragment.Marker,
		Padding:        padding != 0,
		PaddingSize:    padding,
	}
	if header.MarshalSize()+len(fragment.Payload)+int(padding) > outboundMTU {
		return io.ErrShortBuffer
	}

	b.state.started = true
	b.state.sequenceNumber++
	_, err := b.writeStream.WriteRTP(&header, fragment.Payload)

	return err
}

// Reserve room for the fixed-size extensions that can be added by interceptors.
func samplePayloadBudget(extensions []RTPHeaderExtensionParameter) int {
	size := 0
	for _, ext := range extensions {
		switch ext.URI {
		case sdp.TransportCCURI:
			size += 2 + rtp.TransportCCExtension{}.MarshalSize()
		case sdp.ABSSendTimeURI:
			size += 2 + rtp.AbsSendTimeExtension{}.MarshalSize()
		case sdp.AudioLevelURI:
			size += 2 + rtp.AudioLevelExtension{}.MarshalSize()
		}
	}
	if size != 0 {
		size = 4 + ((size + 3) &^ 3)
	}

	return outboundMTU - 12 - size
}

func (s *TrackLocalStaticSample) packetize(sample media.Sample, emit func(rtpv3.PayloadFragment)) error {
	budget := len(s.payload)
	for i := range s.rtpTrack.bindings {
		budget = min(budget, s.rtpTrack.bindings[i].state.payloadBudget)
	}
	input := rtpv3.MediaSample{Payload: sample.Data, Metadata: sample.Metadata}

	return s.payloader.PacketizeTo(s.payload[:budget:budget], input, func(fragment rtpv3.PayloadFragment) error {
		if len(fragment.Extensions) != 0 {
			return errors.ErrUnsupported
		}
		emit(fragment)

		return nil
	})
}

func (s *TrackLocalStaticSample) skipDropped(count uint16, ticks float64) {
	if count == 0 {
		return
	}
	for i := range s.rtpTrack.bindings {
		state := s.rtpTrack.bindings[i].state
		state.sequenceNumber += count
		state.advance(ticks * float64(count))
	}
}

// WriteSample packetizes the sample once for all bindings.
// Metadata must match the payloader or be nil.
func (s *TrackLocalStaticSample) WriteSample(sample media.Sample) error {
	s.rtpTrack.mu.Lock()
	defer s.rtpTrack.mu.Unlock()

	bindings := s.rtpTrack.bindings
	if len(bindings) == 0 {
		return nil
	}

	var writeErrs []error
	ticks := sample.Duration.Seconds() * s.clockRate
	emitted := false
	err := s.packetize(sample, func(fragment rtpv3.PayloadFragment) {
		if !emitted {
			s.skipDropped(sample.PrevDroppedPackets, ticks)
			emitted = true
		}
		// FlexFEC retains the payload beyond this callback.
		fragment.Payload = bytes.Clone(fragment.Payload)
		for i := range bindings {
			if err := bindings[i].writeFragment(fragment, 0); err != nil {
				writeErrs = append(writeErrs, err)
			}
		}
	})
	if err != nil {
		if !emitted {
			return err
		}
		writeErrs = append(writeErrs, err)
	} else if !emitted {
		s.skipDropped(sample.PrevDroppedPackets, ticks)
	}
	for i := range bindings {
		bindings[i].state.advance(ticks)
	}

	return errors.Join(writeErrs...)
}

// GeneratePadding sends padding packets without advancing the sample clock.
func (s *TrackLocalStaticSample) GeneratePadding(samples uint32) error {
	s.rtpTrack.mu.Lock()
	defer s.rtpTrack.mu.Unlock()

	var writeErrs []error
	for i := range s.rtpTrack.bindings {
		for range samples {
			if err := s.rtpTrack.bindings[i].writeFragment(rtpv3.PayloadFragment{}, math.MaxUint8); err != nil {
				writeErrs = append(writeErrs, err)
			}
		}
	}

	return errors.Join(writeErrs...)
}
