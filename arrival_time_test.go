// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

//go:build !js

package webrtc

import (
	"testing"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/transport/v5/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Packets read late must still carry the time they were received.
func TestTrackRemoteArrivalTime(t *testing.T) {
	lim := test.TimeOut(time.Second * 30)
	defer lim.Stop()

	report := test.CheckRoutines(t)
	defer report()

	sender, receiver, err := newPair()
	require.NoError(t, err)

	track, err := NewTrackLocalStaticRTP(RTPCodecCapability{MimeType: MimeTypeVP8}, "video", "pion")
	require.NoError(t, err)
	_, err = sender.AddTrack(track)
	require.NoError(t, err)

	const packets, gap = 4, 40 * time.Millisecond
	written := make(chan struct{})
	arrivals := make(chan []time.Time, 1)
	receiver.OnTrack(func(trackRemote *TrackRemote, _ *RTPReceiver) {
		<-written
		var times []time.Time
		for range packets {
			_, attrs, readErr := trackRemote.ReadRTP()
			if !assert.NoError(t, readErr) {
				break
			}
			arrival, ok := attrs.GetArrivalTime()
			assert.True(t, ok)
			times = append(times, arrival)
		}
		arrivals <- times
	})

	connected := untilConnectionState(PeerConnectionStateConnected, sender, receiver)
	require.NoError(t, signalPair(sender, receiver))
	<-connected

	for i := range packets {
		require.NoError(t, track.WriteRTP(&rtp.Packet{
			Header:  rtp.Header{Version: 2, SequenceNumber: uint16(i)}, //nolint:gosec // G115
			Payload: []byte{0x00},
		}))
		time.Sleep(gap)
	}
	close(written)

	times := <-arrivals
	require.Len(t, times, packets)
	for i := 1; i < packets; i++ {
		assert.Greater(t, times[i].Sub(times[i-1]), gap/2)
	}

	closePairNow(t, sender, receiver)
}
