// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

//go:build !js

package webrtc

import (
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync/atomic"

	"github.com/pion/ice/v5"
	"github.com/pion/interceptor"
	"github.com/pion/interceptor/pkg/rtpfb"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
)

// RFC 8837, Table 1. Use interactive video and the lowest drop precedence in each class.
func (p PriorityType) dscp(kind RTPCodecType) uint8 {
	switch kind {
	case RTPCodecTypeAudio:
		return [...]uint8{0, 1, 0, 46, 46}[p] // EF
	case RTPCodecTypeVideo:
		return [...]uint8{0, 1, 0, 36, 34}[p] // AF42, AF41
	default:
		return 0
	}
}

type rtpMarking struct {
	dscp    ice.DSCP
	probe   *rtpfb.MarkingProbe
	sending atomic.Bool
	pending atomic.Pointer[probePacket]
}

type probePacket struct {
	ssrc SSRC
	seq  uint16
	dscp ice.DSCP
	sent atomic.Bool
}

func (p *probePacket) matches(ssrc SSRC, packet []byte) bool {
	return p.ssrc == ssrc && !isRTCP(packet) && packet[0]&0x20 != 0 &&
		p.seq == binary.BigEndian.Uint16(packet[2:4])
}

// ProbeNetworkPriority sends a marked RTP padding packet and an unmarked control.
// Reserve two consecutive sequence numbers starting at header.SequenceNumber on
// header.SSRC. Supply the timestamp and any required stream identification
// extensions. The sender fills in the version and payload type.
//
// Register the rtpfb interceptor, negotiate congestion feedback and keep reading
// RTCP. For TWCC, also register ConfigureTWCCHeaderExtensionSender. Writes must
// be synchronous. A nil error only means both probes were sent. Media remains
// unmarked until delivery is confirmed. Probe again after an ICE path change.
func (r *RTPSender) ProbeNetworkPriority(header rtp.Header) error {
	marking, writer, err := r.prepareProbe(&header)
	if err != nil {
		return err
	}
	if !marking.sending.CompareAndSwap(false, true) {
		return errProbeInProgress
	}
	defer marking.sending.Store(false)

	return marking.probe.Send(header, func(h *rtp.Header, dscp uint8, _ rtcp.ECN) error {
		packet := &probePacket{ssrc: SSRC(h.SSRC), seq: h.SequenceNumber, dscp: ice.DSCP(dscp)}
		marking.pending.Store(packet)
		defer marking.pending.Store(nil)

		if _, err := writer.WriteRTP(h, nil); err != nil {
			return err
		}
		if !packet.sent.Load() {
			return io.ErrShortWrite
		}

		return nil
	})
}

func (r *RTPSender) prepareProbe(header *rtp.Header) (*rtpMarking, TrackLocalWriter, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.hasStopped() {
		return nil, nil, errRTPSenderStopped
	}
	if !r.hasSent() {
		return nil, nil, errRTPSenderSendNotCalled
	}

	transport := r.transport.iceTransport
	for _, encoding := range r.trackEncodings {
		if encoding.ssrc == 0 || encoding.ssrc != SSRC(header.SSRC) || encoding.track == nil {
			continue
		}
		header.Version = 2
		header.PayloadType = uint8(encoding.context.params.Codecs[0].PayloadType)
		dscp := encoding.networkPriority.orDefault(r.priority).dscp(r.kind)
		marking, err := transport.prepareMarking(encoding, dscp)

		return marking, encoding.context.writeStream, err
	}

	return nil, nil, errProbeSSRC
}

func (t *ICETransport) prepareMarking(encoding *trackEncoding, dscp uint8) (*rtpMarking, error) {
	if active := t.marking(encoding.ssrc); active != nil {
		if active != encoding.marking {
			return nil, errProbeSSRC
		}

		return active, nil
	}

	probe, err := rtpfb.NewMarkingProbe(dscp, rtcp.ECNNonECT)
	if err != nil {
		return nil, err
	}
	encoding.marking = &rtpMarking{dscp: ice.DSCP(dscp), probe: probe}
	for _, ssrc := range []SSRC{encoding.ssrc, encoding.ssrcRTX, encoding.ssrcFEC} {
		if ssrc != 0 {
			t.markings.Store(ssrc, encoding.marking)
		}
	}

	return encoding.marking, nil
}

func (t *ICETransport) marking(ssrc SSRC) *rtpMarking {
	value, _ := t.markings.Load(ssrc)
	marking, _ := value.(*rtpMarking)

	return marking
}

func (t *ICETransport) removeMarking(encoding *trackEncoding) {
	for _, ssrc := range []SSRC{encoding.ssrc, encoding.ssrcRTX, encoding.ssrcFEC} {
		t.markings.CompareAndDelete(ssrc, encoding.marking)
	}
}

// TWCC reports read by one sender may contain feedback for other senders.
func (t *ICETransport) observeMarkings(reader interceptor.RTCPReader) interceptor.RTCPReader {
	return interceptor.RTCPReaderFunc(func(b []byte, a interceptor.Attributes) (int, interceptor.Attributes, error) {
		n, attrs, err := reader.Read(b, a)
		if report, ok := attrs.Get(rtpfb.CCFBAttributesKey).(rtpfb.Report); ok {
			for i, pkt := range report.PacketReports {
				if marking := t.marking(SSRC(pkt.SSRC)); marking != nil {
					marking.probe.Observe(rtpfb.Report{PacketReports: report.PacketReports[i : i+1]})
				}
			}
		}

		return n, attrs, err
	})
}

type trafficClassWriter interface {
	WriteWithTrafficClass([]byte, ice.DSCP, ice.ECN) (int, error)
}

// SRTP and SRTCP leave the sender SSRC in the clear. Only the exact padding
// packet being written can bypass the delivery check.
func (t *ICETransport) writeWithPriority(conn net.Conn, packet []byte) (int, error) {
	var ssrc SSRC
	switch {
	case len(packet) >= 12 && matchSRTP(packet):
		ssrc = SSRC(binary.BigEndian.Uint32(packet[8:12]))
	case len(packet) >= 8 && matchSRTCP(packet):
		ssrc = SSRC(binary.BigEndian.Uint32(packet[4:8]))
	default:
		return conn.Write(packet)
	}

	marking := t.marking(ssrc)
	if marking == nil {
		return conn.Write(packet)
	}

	return marking.write(conn, ssrc, packet)
}

func (marking *rtpMarking) write(conn net.Conn, ssrc SSRC, packet []byte) (int, error) {
	writer, supported := conn.(trafficClassWriter)
	if p := marking.pending.Load(); p != nil && p.matches(ssrc, packet) {
		if !supported {
			return 0, errors.ErrUnsupported
		}
		n, err := writer.WriteWithTrafficClass(packet, p.dscp, 0)
		p.sent.Store(err == nil && n == len(packet))

		return n, err
	}

	if supported && marking.probe.Result() == rtpfb.ProbeDelivered {
		n, err := writer.WriteWithTrafficClass(packet, marking.dscp, 0)
		if n != 0 || !errors.Is(err, errors.ErrUnsupported) {
			return n, err
		}
	}

	return conn.Write(packet)
}
