// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

//go:build !js

package webrtc

import (
	"encoding/binary"
	"errors"
	"net"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/pion/ice/v5"
	"github.com/pion/interceptor"
	"github.com/pion/interceptor/pkg/rtpfb"
	"github.com/pion/rtp"
	"github.com/stretchr/testify/require"
)

type priorityRTPWrite struct {
	sequence uint16
	dscp     ice.DSCP
	ecn      ice.ECN
}

// Record the traffic class at the ICE boundary, even on platforms without per-packet marking.
type priorityRecordingConn struct {
	net.Conn
	mu     sync.Mutex
	writes []priorityRTPWrite
}

func (c *priorityRecordingConn) WriteWithTrafficClass(packet []byte, dscp ice.DSCP, ecn ice.ECN) (int, error) {
	if matchSRTP(packet) {
		c.mu.Lock()
		c.writes = append(c.writes, priorityRTPWrite{binary.BigEndian.Uint16(packet[2:4]), dscp, ecn})
		c.mu.Unlock()
	}

	if runtime.GOOS == "linux" {
		if writer, ok := c.Conn.(trafficClassWriter); ok {
			return writer.WriteWithTrafficClass(packet, dscp, ecn)
		}
	}

	return c.Conn.Write(packet)
}

func TestPriorityProbeTWCC(t *testing.T) {
	media, registry := &MediaEngine{}, &interceptor.Registry{}
	require.NoError(t, media.RegisterDefaultCodecs())
	feedback, err := rtpfb.NewInterceptor()
	require.NoError(t, err)
	registry.Add(feedback)
	require.NoError(t, ConfigureTWCCHeaderExtensionSender(media, registry))
	require.NoError(t, RegisterDefaultInterceptors(media, registry))
	offer, err := NewAPI(WithMediaEngine(media), WithInterceptorRegistry(registry)).NewPeerConnection(Configuration{})
	require.NoError(t, err)
	answer, err := NewPeerConnection(Configuration{})
	require.NoError(t, err)
	defer closePairNow(t, offer, answer)

	track, err := NewTrackLocalStaticRTP(RTPCodecCapability{MimeType: MimeTypeVP8}, "video", "pion")
	require.NoError(t, err)
	transceiver, err := offer.AddTransceiverFromTrack(track, RTPTransceiverInit{
		Direction:     RTPTransceiverDirectionSendonly,
		SendEncodings: []RTPEncodingParameters{{NetworkPriority: PriorityTypeHigh}},
	})
	require.NoError(t, err)
	require.NoError(t, signalPairWithOptions(offer, answer, withDisableInitialDataChannel(true)))
	waitForSRTP(t, offer, answer)

	transport := offer.iceTransport
	transport.lock.Lock()
	recorder := &priorityRecordingConn{Conn: transport.conn}
	transport.conn = recorder
	transport.lock.Unlock()

	sender := transceiver.Sender()
	receiver := answer.GetReceivers()[0]
	require.Eventually(t, receiver.haveReceived, 5*time.Second, time.Millisecond)
	remote := receiver.Track()
	deadline := time.Now().Add(5 * time.Second)
	require.NoError(t, remote.SetReadDeadline(deadline))
	require.NoError(t, sender.SetReadDeadline(deadline))
	ssrc := uint32(sender.GetParameters().Encodings[0].SSRC)
	require.ErrorIs(t, sender.ProbeNetworkPriority(rtp.Header{SSRC: ssrc + 1}), errProbeSSRC)
	require.NoError(t, sender.ProbeNetworkPriority(rtp.Header{SSRC: ssrc, SequenceNumber: 100, Timestamp: 9000}))
	// The first media packet must remain unmarked until the sender processes feedback.
	packet := &rtp.Packet{Header: rtp.Header{Version: 2, SequenceNumber: 102, Timestamp: 9000}, Payload: []byte{1}}
	require.NoError(t, track.WriteRTP(packet))
	for _, sequence := range []uint16{100, 101} {
		probe, _, readErr := remote.ReadRTP()
		require.NoError(t, readErr)
		require.Equal(t, sequence, probe.SequenceNumber)
		require.True(t, probe.Padding)
		require.Empty(t, probe.Payload)
	}
	for acked := 0; acked < 2; {
		_, attrs, readErr := sender.ReadRTCP()
		require.NoError(t, readErr)
		report, _ := attrs.Get(rtpfb.CCFBAttributesKey).(rtpfb.Report)
		for _, result := range report.PacketReports {
			require.True(t, result.IsTWCC && result.Arrived)
			acked++
		}
	}
	packet.SequenceNumber++
	require.NoError(t, track.WriteRTP(packet))
	for _, sequence := range []uint16{102, 103} {
		mediaPacket, _, readErr := remote.ReadRTP()
		require.NoError(t, readErr)
		require.Equal(t, sequence, mediaPacket.SequenceNumber)
		require.Equal(t, packet.Payload, mediaPacket.Payload)
	}

	transport.onSelectedCandidatePairChange(nil)
	packet.SequenceNumber++
	require.NoError(t, track.WriteRTP(packet))
	afterChange, _, err := remote.ReadRTP()
	require.NoError(t, err)
	require.Equal(t, packet.SequenceNumber, afterChange.SequenceNumber)

	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	require.Equal(t, []priorityRTPWrite{{100, 34, 0}, {101, 0, 0}, {103, 34, 0}}, recorder.writes)
}

func TestPriorityProbeUnsupported(t *testing.T) {
	transport := &ICETransport{}
	encoding := &trackEncoding{ssrc: 1, ssrcRTX: 2, ssrcFEC: 3}
	marking, err := transport.prepareMarking(encoding, 46)
	require.NoError(t, err)
	marking.pending.Store(&probePacket{ssrc: 1, seq: 7, dscp: 46})

	// A connection without per-packet marking must never send the probe
	// as ordinary traffic. Media still goes through the normal writer.
	writer := &errConn{writeErr: errTestWriteFailed}
	packet := []byte{0xa0, 96, 0, 7, 0, 0, 0, 0, 0, 0, 0, 1, 1}
	_, err = transport.writeWithPriority(writer, packet)
	require.ErrorIs(t, err, errors.ErrUnsupported)
	packet[0] = 0x80
	_, err = transport.writeWithPriority(writer, packet)
	require.ErrorIs(t, err, errTestWriteFailed)

	for _, ssrc := range []SSRC{1, 2, 3} {
		require.Same(t, marking, transport.marking(ssrc))
	}
	transport.removeMarking(encoding)
	for _, ssrc := range []SSRC{1, 2, 3} {
		require.Nil(t, transport.marking(ssrc))
	}
}
