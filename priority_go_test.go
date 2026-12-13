// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

//go:build !js

package webrtc

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestPriorityDCEP(t *testing.T) {
	for weight, priority := range map[uint16]PriorityType{
		0: PriorityTypeVeryLow, 128: PriorityTypeVeryLow,
		129: PriorityTypeLow, 256: PriorityTypeLow,
		257: PriorityTypeMedium, 512: PriorityTypeMedium,
		513: PriorityTypeHigh, 65535: PriorityTypeHigh,
	} {
		require.Equal(t, priority, priorityFromDCEP(weight))
	}

	for i, weight := range []uint16{128, 256, 512, 1024} {
		require.Equal(t, weight, (PriorityTypeVeryLow + PriorityType(i)).dcep())
	}
}

func TestPriorityPeerConnection(t *testing.T) {
	offer, answer, err := newPair()
	require.NoError(t, err)
	defer closePairNow(t, offer, answer)

	received := make(chan PriorityType, 1)
	answer.OnDataChannel(func(channel *DataChannel) {
		if channel.Label() == "control" {
			received <- channel.Priority()
		}
	})
	high := PriorityTypeHigh
	channel, err := offer.CreateDataChannel("control", &DataChannelInit{Priority: &high})
	require.NoError(t, err)
	require.Equal(t, high, channel.Priority())
	aux, err := offer.CreateDataChannel("aux", nil)
	require.NoError(t, err)
	require.Equal(t, PriorityTypeLow, aux.Priority())

	video, err := offer.AddTransceiverFromKind(RTPCodecTypeVideo, RTPTransceiverInit{
		Direction: RTPTransceiverDirectionSendonly,
		SendEncodings: []RTPEncodingParameters{{
			RTPCodingParameters: RTPCodingParameters{SSRC: 1},
			Priority:            PriorityTypeHigh, NetworkPriority: PriorityTypeMedium,
		}},
	})
	require.NoError(t, err)
	audio, err := offer.AddTransceiverFromKind(RTPCodecTypeAudio, RTPTransceiverInit{
		Direction: RTPTransceiverDirectionSendonly,
		SendEncodings: []RTPEncodingParameters{{
			RTPCodingParameters: RTPCodingParameters{SSRC: 2},
			Priority:            PriorityTypeMedium,
		}},
	})
	require.NoError(t, err)
	require.NoError(t, signalPair(offer, answer))

	select {
	case priority := <-received:
		require.Equal(t, high, priority)
	case <-time.After(5 * time.Second):
		require.FailNow(t, "missing remote data channel")
	}

	params := video.Sender().GetParameters().Encodings[0]
	require.Equal(t, PriorityTypeHigh, params.Priority)
	require.Equal(t, PriorityTypeMedium, params.NetworkPriority)
	require.Equal(t, PriorityTypeUnknown, audio.Sender().GetParameters().Encodings[0].NetworkPriority)
	require.True(t, offer.dtlsTransport.rtpScheduler.enabled.Load())

	priority := offer.api.priorities
	rtp := []byte{0x80, 96, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1}
	require.Equal(t, byte(36), priority.lookup(rtp))
	require.Zero(t, answer.api.priorities.lookup(rtp))
	require.Equal(t, byte(46), priority.lookup([]byte{0x80, 200, 0, 1, 0, 0, 0, 2}))
	require.Equal(t, byte(18), priority.lookup(append([]byte{23}, make([]byte, 12)...)))
	require.Zero(t, priority.lookup([]byte{0x80, 96}))
	require.NoError(t, video.Sender().Stop())
	require.Zero(t, priority.lookup(rtp))
}

func TestPriorityDefaultsAndValidation(t *testing.T) {
	pc, err := NewPeerConnection(Configuration{})
	require.NoError(t, err)
	defer func() { require.NoError(t, pc.Close()) }()

	transceiver, err := pc.AddTransceiverFromKind(RTPCodecTypeVideo)
	require.NoError(t, err)
	params := transceiver.Sender().GetParameters()
	require.Equal(t, PriorityTypeLow, params.Encodings[0].Priority)
	require.Equal(t, PriorityTypeUnknown, params.Encodings[0].NetworkPriority)

	invalid := PriorityTypeHigh + 1
	_, err = pc.CreateDataChannel("invalid", &DataChannelInit{Priority: &invalid})
	require.ErrorIs(t, err, ErrUnknownType)
	params.Encodings[0].NetworkPriority = invalid
	require.ErrorIs(t, transceiver.Sender().Send(params), ErrUnknownType)
	require.False(t, pc.api.priorities.enabled.Load())
}

func TestPriorityDSCP(t *testing.T) {
	for kind, expected := range map[RTPCodecType][]byte{
		RTPCodecTypeAudio:   {1, 0, 46, 46},
		RTPCodecTypeVideo:   {1, 0, 36, 34},
		RTPCodecTypeUnknown: {1, 0, 10, 18},
	} {
		for i, dscp := range expected {
			require.Equal(t, dscp, (PriorityTypeVeryLow + PriorityType(i)).dscp(kind))
		}
	}
}

func TestPriorityScheduler(t *testing.T) {
	var scheduler rtpScheduler
	low := &RTPSender{priority: PriorityTypeVeryLow}
	high := &RTPSender{priority: PriorityTypeHigh}
	scheduler.acquire(high, 100)
	writes := make(chan *RTPSender, 3)
	for _, sender := range []*RTPSender{low, high, high} {
		go func() {
			scheduler.acquire(sender, 100)
			writes <- sender
			scheduler.release()
		}()
	}
	require.Eventually(t, func() bool {
		scheduler.mu.Lock()
		defer scheduler.mu.Unlock()

		return len(scheduler.waiting) == 3
	}, time.Second, time.Millisecond)
	scheduler.release()

	for _, want := range []*RTPSender{high, high, low} {
		select {
		case got := <-writes:
			require.Same(t, want, got)
		case <-time.After(time.Second):
			require.FailNow(t, "RTP writer stalled")
		}
	}
}
