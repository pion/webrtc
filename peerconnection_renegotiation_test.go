// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

//go:build !js

package webrtc

import (
	"bufio"
	"context"
	"errors"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/sdp/v3"
	"github.com/pion/transport/v5/test"
	"github.com/pion/webrtc/v5/internal/util"
	"github.com/pion/webrtc/v5/pkg/media"
	"github.com/pion/webrtc/v5/pkg/rtcerr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func sendVideoUntilDone(t *testing.T, done <-chan struct{}, tracks []*TrackLocalStaticSample) {
	t.Helper()

	for {
		select {
		case <-time.After(20 * time.Millisecond):
			for _, track := range tracks {
				assert.NoError(t, track.WriteSample(media.Sample{Data: []byte{0x00}, Duration: 20 * time.Millisecond}))
			}
		case <-done:
			return
		}
	}
}

func sdpMidHasSsrc(offer SessionDescription, mid string, ssrc SSRC) bool {
	for _, media := range offer.parsed.MediaDescriptions {
		cmid, ok := media.Attribute("mid")
		if !ok {
			continue
		}
		if cmid != mid {
			continue
		}
		cssrc, ok := media.Attribute("ssrc")
		if !ok {
			continue
		}
		parts := strings.Split(cssrc, " ")

		ssrcInt64, err := strconv.ParseUint(parts[0], 10, 32)
		if err != nil {
			continue
		}

		if uint32(ssrcInt64) == uint32(ssrc) {
			return true
		}
	}

	return false
}

func TestPeerConnection_Renegotiation_AddRecvonlyTransceiver(t *testing.T) {
	type testCase struct {
		name          string
		answererSends bool
	}

	testCases := []testCase{
		// Assert the following behaviors:
		// - Offerer can add a recvonly transceiver
		// - During negotiation, answerer peer adds an inactive (or sendonly) transceiver
		// - Offerer can add a track
		// - Answerer can receive the RTP packets.
		{"add recvonly, then receive from answerer", false},
		// Assert the following behaviors:
		// - Offerer can add a recvonly transceiver
		// - During negotiation, answerer peer adds an inactive (or sendonly) transceiver
		// - Answerer can add a track to the existing sendonly transceiver
		// - Offerer can receive the RTP packets.
		{"add recvonly, then send to answerer", true},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			lim := test.TimeOut(time.Second * 30)
			defer lim.Stop()

			report := test.CheckRoutines(t)
			defer report()

			pcOffer, pcAnswer, err := newPair()
			assert.NoError(t, err)

			_, err = pcOffer.AddTransceiverFromKind(RTPCodecTypeVideo, RTPTransceiverInit{Direction: RTPTransceiverDirectionRecvonly})
			assert.NoError(t, err)

			assert.NoError(t, signalPair(pcOffer, pcAnswer))

			localTrack, err := NewTrackLocalStaticSample(RTPCodecCapability{MimeType: "video/VP8"}, "track-one", "stream-one")
			require.NoError(t, err)

			if tc.answererSends {
				_, err = pcAnswer.AddTrack(localTrack)
			} else {
				_, err = pcOffer.AddTrack(localTrack)
			}

			require.NoError(t, err)

			onTrackFired, onTrackFiredFunc := context.WithCancel(context.Background())

			if tc.answererSends {
				pcOffer.OnTrack(func(*TrackRemote, *RTPReceiver) {
					onTrackFiredFunc()
				})
				assert.NoError(t, signalPair(pcAnswer, pcOffer))
			} else {
				pcAnswer.OnTrack(func(*TrackRemote, *RTPReceiver) {
					onTrackFiredFunc()
				})
				assert.NoError(t, signalPair(pcOffer, pcAnswer))
			}

			sendVideoUntilDone(t, onTrackFired.Done(), []*TrackLocalStaticSample{localTrack})

			closePairNow(t, pcOffer, pcAnswer)
		})
	}
}

//	Assert the following behaviors
//
// - We are able to call AddTrack after signaling
// - OnTrack is NOT called on the other side until after SetRemoteDescription
// - We are able to re-negotiate and AddTrack is properly called.
func TestPeerConnection_Renegotiation_AddTrack(t *testing.T) {
	lim := test.TimeOut(time.Second * 30)
	defer lim.Stop()

	report := test.CheckRoutines(t)
	defer report()

	pcOffer, pcAnswer, err := newPair()
	assert.NoError(t, err)

	haveRenegotiated := &atomic.Bool{}
	onTrackFired, onTrackFiredFunc := context.WithCancel(context.Background())
	pcAnswer.OnTrack(func(*TrackRemote, *RTPReceiver) {
		assert.True(t, haveRenegotiated.Load(), "OnTrack was called before renegotiation")
		onTrackFiredFunc()
	})

	assert.NoError(t, signalPair(pcOffer, pcAnswer))

	_, err = pcAnswer.AddTransceiverFromKind(RTPCodecTypeVideo, RTPTransceiverInit{Direction: RTPTransceiverDirectionRecvonly})
	assert.NoError(t, err)

	vp8Track, err := NewTrackLocalStaticSample(RTPCodecCapability{MimeType: MimeTypeVP8}, "foo", "bar")
	assert.NoError(t, err)

	sender, err := pcOffer.AddTrack(vp8Track)
	assert.NoError(t, err)

	// Send 10 packets, OnTrack MUST not be fired
	for i := 0; i <= 10; i++ {
		assert.NoError(t, vp8Track.WriteSample(media.Sample{Data: []byte{0x00}, Duration: time.Second}))
		time.Sleep(20 * time.Millisecond)
	}

	haveRenegotiated.Store(true)
	assert.False(t, sender.isNegotiated())
	offer, err := pcOffer.CreateOffer(nil)
	assert.True(t, sender.isNegotiated())
	assert.NoError(t, err)
	assert.NoError(t, pcOffer.SetLocalDescription(offer))
	assert.NoError(t, pcAnswer.SetRemoteDescription(offer))
	answer, err := pcAnswer.CreateAnswer(nil)
	assert.NoError(t, err)

	assert.NoError(t, pcAnswer.SetLocalDescription(answer))

	pcOffer.ops.Done()
	assert.Equal(t, 0, len(vp8Track.rtpTrack.bindings))

	assert.NoError(t, pcOffer.SetRemoteDescription(answer))

	pcOffer.ops.Done()
	assert.Equal(t, 1, len(vp8Track.rtpTrack.bindings))

	sendVideoUntilDone(t, onTrackFired.Done(), []*TrackLocalStaticSample{vp8Track})

	closePairNow(t, pcOffer, pcAnswer)
}

// Assert that adding tracks across multiple renegotiations performs as expected.
func TestPeerConnection_Renegotiation_AddTrack_Multiple(t *testing.T) {
	addTrackWithLabel := func(trackID string, pcOffer, pcAnswer *PeerConnection) *TrackLocalStaticSample {
		_, err := pcAnswer.AddTransceiverFromKind(RTPCodecTypeVideo, RTPTransceiverInit{Direction: RTPTransceiverDirectionRecvonly})
		assert.NoError(t, err)

		track, err := NewTrackLocalStaticSample(RTPCodecCapability{MimeType: MimeTypeVP8}, trackID, trackID)
		assert.NoError(t, err)

		_, err = pcOffer.AddTrack(track)
		assert.NoError(t, err)

		return track
	}

	trackIDs := []string{util.MathRandAlpha(16), util.MathRandAlpha(16), util.MathRandAlpha(16)}
	outboundTracks := []*TrackLocalStaticSample{}
	onTrackCount := map[string]int{}
	onTrackChan := make(chan struct{}, 1)

	lim := test.TimeOut(time.Second * 30)
	defer lim.Stop()

	report := test.CheckRoutines(t)
	defer report()

	pcOffer, pcAnswer, err := newPair()
	assert.NoError(t, err)

	pcAnswer.OnTrack(func(track *TrackRemote, _ *RTPReceiver) {
		onTrackCount[track.ID()]++
		onTrackChan <- struct{}{}
	})

	assert.NoError(t, signalPair(pcOffer, pcAnswer))

	for i := range trackIDs {
		outboundTracks = append(outboundTracks, addTrackWithLabel(trackIDs[i], pcOffer, pcAnswer))
		assert.NoError(t, signalPair(pcOffer, pcAnswer))
		sendVideoUntilDone(t, onTrackChan, outboundTracks)
	}

	closePairNow(t, pcOffer, pcAnswer)

	assert.Equal(t, onTrackCount[trackIDs[0]], 1)
	assert.Equal(t, onTrackCount[trackIDs[1]], 1)
	assert.Equal(t, onTrackCount[trackIDs[2]], 1)
}

// Assert that renegotiation triggers OnTrack() with correct ID and label from
// remote side, even when a transceiver was added before the actual track data
// was received. This happens when we add a transceiver on the server, create
// an offer on the server and the browser's answer contains the same SSRC, but
// a track hasn't been added on the browser side yet. The browser can add a
// track later and renegotiate, and track ID and label will be set by the time
// first packets are received.
func TestPeerConnection_Renegotiation_AddTrack_Rename(t *testing.T) {
	lim := test.TimeOut(time.Second * 30)
	defer lim.Stop()

	report := test.CheckRoutines(t)
	defer report()

	pcOffer, pcAnswer, err := newPair()
	assert.NoError(t, err)

	haveRenegotiated := &atomic.Bool{}
	onTrackFired, onTrackFiredFunc := context.WithCancel(context.Background())
	var atomicRemoteTrack atomic.Value
	pcOffer.OnTrack(func(track *TrackRemote, _ *RTPReceiver) {
		assert.True(t, haveRenegotiated.Load(), "OnTrack was called before renegotiation")
		onTrackFiredFunc()
		atomicRemoteTrack.Store(track)
	})

	_, err = pcOffer.AddTransceiverFromKind(RTPCodecTypeVideo, RTPTransceiverInit{Direction: RTPTransceiverDirectionRecvonly})
	assert.NoError(t, err)
	vp8Track, err := NewTrackLocalStaticSample(RTPCodecCapability{MimeType: MimeTypeVP8}, "foo1", "bar1")
	assert.NoError(t, err)
	_, err = pcAnswer.AddTrack(vp8Track)
	assert.NoError(t, err)

	assert.NoError(t, signalPair(pcOffer, pcAnswer))

	vp8Track.rtpTrack.id = "foo2"
	vp8Track.rtpTrack.streamID = "bar2"

	haveRenegotiated.Store(true)
	assert.NoError(t, signalPair(pcOffer, pcAnswer))

	sendVideoUntilDone(t, onTrackFired.Done(), []*TrackLocalStaticSample{vp8Track})

	closePairNow(t, pcOffer, pcAnswer)

	remoteTrack, ok := atomicRemoteTrack.Load().(*TrackRemote)
	require.True(t, ok)
	require.NotNil(t, remoteTrack)
	assert.Equal(t, "foo2", remoteTrack.ID())
	assert.Equal(t, "bar2", remoteTrack.StreamID())
}

// TestPeerConnection_Transceiver_Mid tests that we'll provide the same
// transceiver for a media id on successive offer/answer.
func TestPeerConnection_Transceiver_Mid(t *testing.T) {
	lim := test.TimeOut(time.Second * 30)
	defer lim.Stop()

	report := test.CheckRoutines(t)
	defer report()

	pcOffer, err := NewPeerConnection(Configuration{})
	assert.NoError(t, err)

	pcAnswer, err := NewPeerConnection(Configuration{})
	assert.NoError(t, err)

	track1, err := NewTrackLocalStaticSample(RTPCodecCapability{MimeType: MimeTypeVP8}, "video", "pion1")
	require.NoError(t, err)

	sender1, err := pcOffer.AddTrack(track1)
	require.NoError(t, err)

	track2, err := NewTrackLocalStaticSample(RTPCodecCapability{MimeType: MimeTypeVP8}, "video", "pion2")
	require.NoError(t, err)

	sender2, err := pcOffer.AddTrack(track2)
	require.NoError(t, err)

	// this will create the initial offer using generateUnmatchedSDP
	offer, err := pcOffer.CreateOffer(nil)
	assert.NoError(t, err)

	offerGatheringComplete := GatheringCompletePromise(pcOffer)
	assert.NoError(t, pcOffer.SetLocalDescription(offer))
	<-offerGatheringComplete

	assert.NoError(t, pcAnswer.SetRemoteDescription(*pcOffer.LocalDescription()))

	answer, err := pcAnswer.CreateAnswer(nil)
	assert.NoError(t, err)

	answerGatheringComplete := GatheringCompletePromise(pcAnswer)
	assert.NoError(t, pcAnswer.SetLocalDescription(answer))
	<-answerGatheringComplete

	// apply answer so we'll test generateMatchedSDP
	assert.NoError(t, pcOffer.SetRemoteDescription(*pcAnswer.LocalDescription()))

	pcOffer.ops.Done()
	pcAnswer.ops.Done()

	// Must have 3 media descriptions (2 video channels)
	assert.Equal(t, len(offer.parsed.MediaDescriptions), 2)

	assert.True(t, sdpMidHasSsrc(offer, "0", sender1.trackEncodings[0].ssrc), "Expected mid %q with ssrc %d, offer.SDP: %s", "0", sender1.trackEncodings[0].ssrc, offer.SDP)

	// Remove first track, must keep same number of media
	// descriptions and same track ssrc for mid 1 as previous
	assert.NoError(t, pcOffer.RemoveTrack(sender1))

	offer, err = pcOffer.CreateOffer(nil)
	assert.NoError(t, err)
	assert.NoError(t, pcOffer.SetLocalDescription(offer))

	assert.Equal(t, len(offer.parsed.MediaDescriptions), 2)

	assert.True(t, sdpMidHasSsrc(offer, "1", sender2.trackEncodings[0].ssrc), "Expected mid %q with ssrc %d, offer.SDP: %s", "1", sender2.trackEncodings[0].ssrc, offer.SDP)

	_, err = pcAnswer.CreateAnswer(nil)
	assert.Equal(t, err, &rtcerr.InvalidStateError{Err: ErrIncorrectSignalingState})

	pcOffer.ops.Done()
	pcAnswer.ops.Done()

	assert.NoError(t, pcAnswer.SetRemoteDescription(offer))
	answer, err = pcAnswer.CreateAnswer(nil)
	assert.NoError(t, err)
	assert.NoError(t, pcOffer.SetRemoteDescription(answer))

	track3, err := NewTrackLocalStaticSample(RTPCodecCapability{MimeType: MimeTypeVP8}, "video", "pion3")
	require.NoError(t, err)

	sender3, err := pcOffer.AddTrack(track3)
	require.NoError(t, err)

	offer, err = pcOffer.CreateOffer(nil)
	assert.NoError(t, err)

	// We reuse the existing non-sending transceiver
	assert.Equal(t, len(offer.parsed.MediaDescriptions), 2)

	assert.True(t, sdpMidHasSsrc(offer, "0", sender3.trackEncodings[0].ssrc), "Expected mid %q with ssrc %d, offer.sdp: %s", "0", sender3.trackEncodings[0].ssrc, offer.SDP)
	assert.True(t, sdpMidHasSsrc(offer, "1", sender2.trackEncodings[0].ssrc), "Expected mid %q with ssrc %d, offer.sdp: %s", "1", sender2.trackEncodings[0].ssrc, offer.SDP)

	closePairNow(t, pcOffer, pcAnswer)
}

func TestPeerConnection_Renegotiation_CodecChange(t *testing.T) {
	lim := test.TimeOut(time.Second * 30)
	defer lim.Stop()

	report := test.CheckRoutines(t)
	defer report()

	pcOffer, err := NewPeerConnection(Configuration{})
	assert.NoError(t, err)

	pcAnswer, err := NewPeerConnection(Configuration{})
	assert.NoError(t, err)

	track1, err := NewTrackLocalStaticSample(RTPCodecCapability{MimeType: MimeTypeVP8}, "video1", "pion1")
	require.NoError(t, err)

	track2, err := NewTrackLocalStaticSample(RTPCodecCapability{MimeType: MimeTypeVP8}, "video2", "pion2")
	require.NoError(t, err)

	sender1, err := pcOffer.AddTrack(track1)
	require.NoError(t, err)

	_, err = pcAnswer.AddTransceiverFromKind(RTPCodecTypeVideo, RTPTransceiverInit{Direction: RTPTransceiverDirectionRecvonly})
	require.NoError(t, err)

	tracksCh := make(chan *TrackRemote)
	tracksClosed := make(chan struct{})
	pcAnswer.OnTrack(func(track *TrackRemote, _ *RTPReceiver) {
		tracksCh <- track
		for {
			if _, _, readErr := track.ReadRTP(); errors.Is(readErr, io.EOF) {
				tracksClosed <- struct{}{}

				return
			}
		}
	})

	err = signalPair(pcOffer, pcAnswer)
	require.NoError(t, err)

	transceivers := pcOffer.GetTransceivers()
	require.Equal(t, 1, len(transceivers))
	require.Equal(t, "0", transceivers[0].Mid())

	transceivers = pcAnswer.GetTransceivers()
	require.Equal(t, 1, len(transceivers))
	require.Equal(t, "0", transceivers[0].Mid())

	ctx, cancel := context.WithCancel(context.Background())
	sendingDone := make(chan struct{})
	go func() {
		defer close(sendingDone)
		sendVideoUntilDone(t, ctx.Done(), []*TrackLocalStaticSample{track1})
	}()

	remoteTrack1 := <-tracksCh
	cancel()
	<-sendingDone

	assert.Equal(t, "video1", remoteTrack1.ID())
	assert.Equal(t, "pion1", remoteTrack1.StreamID())

	require.NoError(t, pcOffer.RemoveTrack(sender1))

	require.NoError(t, signalPair(pcOffer, pcAnswer))
	<-tracksClosed

	sender2, err := pcOffer.AddTrack(track2)
	require.NoError(t, err)
	require.NoError(t, signalPair(pcOffer, pcAnswer))
	transceivers = pcOffer.GetTransceivers()
	require.Equal(t, 1, len(transceivers))
	require.Equal(t, "0", transceivers[0].Mid())

	transceivers = pcAnswer.GetTransceivers()
	require.Equal(t, 1, len(transceivers))
	require.Equal(t, "0", transceivers[0].Mid())

	ctx, cancel = context.WithCancel(context.Background())
	sendingDone = make(chan struct{})
	go func() {
		defer close(sendingDone)
		sendVideoUntilDone(t, ctx.Done(), []*TrackLocalStaticSample{track2})
	}()

	remoteTrack2 := <-tracksCh
	cancel()
	<-sendingDone

	require.NoError(t, pcOffer.RemoveTrack(sender2))

	err = signalPair(pcOffer, pcAnswer)
	require.NoError(t, err)
	<-tracksClosed

	assert.Equal(t, "video2", remoteTrack2.ID())
	assert.Equal(t, "pion2", remoteTrack2.StreamID())

	closePairNow(t, pcOffer, pcAnswer)
}

func TestPeerConnection_Renegotiation_RemoveTrack(t *testing.T) {
	lim := test.TimeOut(time.Second * 30)
	defer lim.Stop()

	report := test.CheckRoutines(t)
	defer report()

	pcOffer, pcAnswer, err := newPair()
	assert.NoError(t, err)

	_, err = pcAnswer.AddTransceiverFromKind(RTPCodecTypeVideo, RTPTransceiverInit{Direction: RTPTransceiverDirectionRecvonly})
	assert.NoError(t, err)

	vp8Track, err := NewTrackLocalStaticSample(RTPCodecCapability{MimeType: MimeTypeVP8}, "foo", "bar")
	assert.NoError(t, err)

	sender, err := pcOffer.AddTrack(vp8Track)
	assert.NoError(t, err)

	onTrackFired, onTrackFiredFunc := context.WithCancel(context.Background())
	trackClosed, trackClosedFunc := context.WithCancel(context.Background())

	pcAnswer.OnTrack(func(track *TrackRemote, _ *RTPReceiver) {
		onTrackFiredFunc()

		for {
			if _, _, err := track.ReadRTP(); errors.Is(err, io.EOF) {
				trackClosedFunc()

				return
			}
		}
	})

	assert.NoError(t, signalPair(pcOffer, pcAnswer))
	sendVideoUntilDone(t, onTrackFired.Done(), []*TrackLocalStaticSample{vp8Track})

	assert.NoError(t, pcOffer.RemoveTrack(sender))
	assert.NoError(t, signalPair(pcOffer, pcAnswer))

	<-trackClosed.Done()
	closePairNow(t, pcOffer, pcAnswer)
}

func TestPeerConnection_RoleSwitch(t *testing.T) {
	lim := test.TimeOut(time.Second * 30)
	defer lim.Stop()

	report := test.CheckRoutines(t)
	defer report()

	pcFirstOfferer, pcSecondOfferer, err := newPair()
	assert.NoError(t, err)

	onTrackFired, onTrackFiredFunc := context.WithCancel(context.Background())
	pcFirstOfferer.OnTrack(func(*TrackRemote, *RTPReceiver) {
		onTrackFiredFunc()
	})

	assert.NoError(t, signalPair(pcFirstOfferer, pcSecondOfferer))

	// Add a new Track to the second offerer
	// This asserts that it will match the ordering of the last RemoteDescription,
	// but then also add new Transceivers to the end.
	_, err = pcFirstOfferer.AddTransceiverFromKind(RTPCodecTypeVideo, RTPTransceiverInit{Direction: RTPTransceiverDirectionRecvonly})
	assert.NoError(t, err)

	vp8Track, err := NewTrackLocalStaticSample(RTPCodecCapability{MimeType: MimeTypeVP8}, "foo", "bar")
	assert.NoError(t, err)

	_, err = pcSecondOfferer.AddTrack(vp8Track)
	assert.NoError(t, err)

	assert.NoError(t, signalPair(pcSecondOfferer, pcFirstOfferer))
	sendVideoUntilDone(t, onTrackFired.Done(), []*TrackLocalStaticSample{vp8Track})

	closePairNow(t, pcFirstOfferer, pcSecondOfferer)
}

// Assert that renegotiation doesn't attempt to gather ICE twice
// Before we would attempt to gather multiple times and would put
// the PeerConnection into a broken state.
func TestPeerConnection_Renegotiation_Trickle(t *testing.T) {
	lim := test.TimeOut(time.Second * 30)
	defer lim.Stop()

	report := test.CheckRoutines(t)
	defer report()

	settingEngine := SettingEngine{}
	settingEngine.SetSTUNGatherTimeout(time.Second)

	api := NewAPI(WithSettingEngine(settingEngine))

	// Invalid STUN server on purpose, will stop ICE Gathering from completing in time
	pcOffer, pcAnswer, err := api.newPair(Configuration{ICEServers: []ICEServer{{URLs: []string{"stun:127.0.0.1:5000"}}}})
	assert.NoError(t, err)

	_, err = pcOffer.CreateDataChannel("test-channel", nil)
	assert.NoError(t, err)

	var wg sync.WaitGroup
	wg.Add(2)
	pcOffer.OnICECandidate(func(c *ICECandidate) {
		if c != nil {
			assert.NoError(t, pcAnswer.AddICECandidate(c.ToJSON()))
		} else {
			wg.Done()
		}
	})
	pcAnswer.OnICECandidate(func(c *ICECandidate) {
		if c != nil {
			assert.NoError(t, pcOffer.AddICECandidate(c.ToJSON()))
		} else {
			wg.Done()
		}
	})

	negotiate := func() {
		offer, err := pcOffer.CreateOffer(nil)
		assert.NoError(t, err)

		assert.NoError(t, pcAnswer.SetRemoteDescription(offer))
		assert.NoError(t, pcOffer.SetLocalDescription(offer))

		answer, err := pcAnswer.CreateAnswer(nil)
		assert.NoError(t, err)

		assert.NoError(t, pcOffer.SetRemoteDescription(answer))
		assert.NoError(t, pcAnswer.SetLocalDescription(answer))
	}
	negotiate()
	negotiate()

	pcOffer.ops.Done()
	pcAnswer.ops.Done()
	wg.Wait()

	closePairNow(t, pcOffer, pcAnswer)
}

func TestPeerConnection_Renegotiation_SetLocalDescription(t *testing.T) {
	lim := test.TimeOut(time.Second * 30)
	defer lim.Stop()

	report := test.CheckRoutines(t)
	defer report()

	pcOffer, pcAnswer, err := newPair()
	assert.NoError(t, err)

	onTrackFired, onTrackFiredFunc := context.WithCancel(context.Background())
	pcOffer.OnTrack(func(*TrackRemote, *RTPReceiver) {
		onTrackFiredFunc()
	})

	assert.NoError(t, signalPair(pcOffer, pcAnswer))

	pcOffer.ops.Done()
	pcAnswer.ops.Done()

	_, err = pcOffer.AddTransceiverFromKind(RTPCodecTypeVideo, RTPTransceiverInit{Direction: RTPTransceiverDirectionRecvonly})
	assert.NoError(t, err)

	localTrack, err := NewTrackLocalStaticSample(RTPCodecCapability{MimeType: MimeTypeVP8}, "foo", "bar")
	assert.NoError(t, err)

	sender, err := pcAnswer.AddTrack(localTrack)
	assert.NoError(t, err)

	offer, err := pcOffer.CreateOffer(nil)
	assert.NoError(t, err)
	assert.NoError(t, pcOffer.SetLocalDescription(offer))
	assert.NoError(t, pcAnswer.SetRemoteDescription(offer))
	assert.False(t, sender.isNegotiated())
	answer, err := pcAnswer.CreateAnswer(nil)
	assert.NoError(t, err)
	assert.True(t, sender.isNegotiated())

	pcAnswer.ops.Done()
	assert.Equal(t, 0, len(localTrack.rtpTrack.bindings))

	assert.NoError(t, pcAnswer.SetLocalDescription(answer))

	pcAnswer.ops.Done()
	assert.Equal(t, 1, len(localTrack.rtpTrack.bindings))

	assert.NoError(t, pcOffer.SetRemoteDescription(answer))

	sendVideoUntilDone(t, onTrackFired.Done(), []*TrackLocalStaticSample{localTrack})

	closePairNow(t, pcOffer, pcAnswer)
}

// Issue #346, don't start the SCTP Subsystem if the RemoteDescription doesn't contain one
// Before we would always start it, and re-negotiations would fail because SCTP was in flight.
func TestPeerConnection_Renegotiation_NoApplication(t *testing.T) {
	signalPairExcludeDataChannel := func(pcOffer, pcAnswer *PeerConnection) {
		offer, err := pcOffer.CreateOffer(nil)
		assert.NoError(t, err)
		offerGatheringComplete := GatheringCompletePromise(pcOffer)
		assert.NoError(t, pcOffer.SetLocalDescription(offer))
		<-offerGatheringComplete

		assert.NoError(t, pcAnswer.SetRemoteDescription(*pcOffer.LocalDescription()))

		answer, err := pcAnswer.CreateAnswer(nil)
		assert.NoError(t, err)

		answerGatheringComplete := GatheringCompletePromise(pcAnswer)
		assert.NoError(t, pcAnswer.SetLocalDescription(answer))
		<-answerGatheringComplete

		assert.NoError(t, pcOffer.SetRemoteDescription(*pcAnswer.LocalDescription()))
	}

	lim := test.TimeOut(time.Second * 30)
	defer lim.Stop()

	report := test.CheckRoutines(t)
	defer report()

	pcOffer, pcAnswer, err := newPair()
	assert.NoError(t, err)

	pcOfferConnected, pcOfferConnectedCancel := context.WithCancel(context.Background())
	pcOffer.OnICEConnectionStateChange(func(i ICEConnectionState) {
		if i == ICEConnectionStateConnected {
			pcOfferConnectedCancel()
		}
	})

	pcAnswerConnected, pcAnswerConnectedCancel := context.WithCancel(context.Background())
	pcAnswer.OnICEConnectionStateChange(func(i ICEConnectionState) {
		if i == ICEConnectionStateConnected {
			pcAnswerConnectedCancel()
		}
	})

	_, err = pcOffer.AddTransceiverFromKind(RTPCodecTypeVideo, RTPTransceiverInit{Direction: RTPTransceiverDirectionSendrecv})
	assert.NoError(t, err)

	_, err = pcAnswer.AddTransceiverFromKind(RTPCodecTypeVideo, RTPTransceiverInit{Direction: RTPTransceiverDirectionSendrecv})
	assert.NoError(t, err)

	signalPairExcludeDataChannel(pcOffer, pcAnswer)
	pcOffer.ops.Done()
	pcAnswer.ops.Done()

	signalPairExcludeDataChannel(pcOffer, pcAnswer)
	pcOffer.ops.Done()
	pcAnswer.ops.Done()

	<-pcAnswerConnected.Done()
	<-pcOfferConnected.Done()

	assert.Equal(t, pcOffer.SCTP().State(), SCTPTransportStateConnecting)
	assert.Equal(t, pcAnswer.SCTP().State(), SCTPTransportStateConnecting)

	closePairNow(t, pcOffer, pcAnswer)
}

func TestAddDataChannelDuringRenegotiation(t *testing.T) {
	lim := test.TimeOut(time.Second * 10)
	defer lim.Stop()

	report := test.CheckRoutines(t)
	defer report()

	pcOffer, err := NewPeerConnection(Configuration{})
	assert.NoError(t, err)

	pcAnswer, err := NewPeerConnection(Configuration{})
	assert.NoError(t, err)

	track, err := NewTrackLocalStaticSample(RTPCodecCapability{MimeType: MimeTypeVP8}, "video", "pion")
	assert.NoError(t, err)

	_, err = pcOffer.AddTrack(track)
	assert.NoError(t, err)

	offer, err := pcOffer.CreateOffer(nil)
	assert.NoError(t, err)

	offerGatheringComplete := GatheringCompletePromise(pcOffer)
	assert.NoError(t, pcOffer.SetLocalDescription(offer))
	<-offerGatheringComplete

	assert.NoError(t, pcAnswer.SetRemoteDescription(*pcOffer.LocalDescription()))

	answer, err := pcAnswer.CreateAnswer(nil)
	assert.NoError(t, err)

	answerGatheringComplete := GatheringCompletePromise(pcAnswer)
	assert.NoError(t, pcAnswer.SetLocalDescription(answer))
	<-answerGatheringComplete

	assert.NoError(t, pcOffer.SetRemoteDescription(*pcAnswer.LocalDescription()))

	_, err = pcOffer.CreateDataChannel("data-channel", nil)
	assert.NoError(t, err)

	// Assert that DataChannel is in offer now
	offer, err = pcOffer.CreateOffer(nil)
	assert.NoError(t, err)

	applicationMediaSectionCount := 0
	for _, d := range offer.parsed.MediaDescriptions {
		if d.MediaName.Media == mediaSectionApplication {
			applicationMediaSectionCount++
		}
	}
	assert.Equal(t, applicationMediaSectionCount, 1)

	onDataChannelFired, onDataChannelFiredFunc := context.WithCancel(context.Background())
	pcAnswer.OnDataChannel(func(*DataChannel) {
		onDataChannelFiredFunc()
	})

	assert.NoError(t, signalPair(pcOffer, pcAnswer))

	<-onDataChannelFired.Done()
	closePairNow(t, pcOffer, pcAnswer)
}

// Assert that CreateDataChannel fires OnNegotiationNeeded.
func TestNegotiationCreateDataChannel(t *testing.T) {
	lim := test.TimeOut(time.Second * 30)
	defer lim.Stop()

	report := test.CheckRoutines(t)
	defer report()

	pc, err := NewPeerConnection(Configuration{})
	assert.NoError(t, err)

	var wg sync.WaitGroup
	wg.Add(1)

	pc.OnNegotiationNeeded(func() {
		defer func() {
			wg.Done()
		}()
	})

	// Create DataChannel, wait until OnNegotiationNeeded is fired
	_, err = pc.CreateDataChannel("testChannel", nil)
	assert.NoError(t, err)

	// Wait until OnNegotiationNeeded is fired
	wg.Wait()
	assert.NoError(t, pc.Close())
}

func TestNegotiationNeededRemoveTrack(t *testing.T) {
	var wg sync.WaitGroup
	wg.Add(1)

	report := test.CheckRoutines(t)
	defer report()

	pcOffer, err := NewPeerConnection(Configuration{})
	assert.NoError(t, err)
	pcAnswer, err := NewPeerConnection(Configuration{})
	assert.NoError(t, err)

	track, err := NewTrackLocalStaticSample(RTPCodecCapability{MimeType: MimeTypeVP8}, "video", "pion")
	assert.NoError(t, err)

	pcOffer.OnNegotiationNeeded(func() {
		wg.Add(1)
		offer, createOfferErr := pcOffer.CreateOffer(nil)
		assert.NoError(t, createOfferErr)

		offerGatheringComplete := GatheringCompletePromise(pcOffer)
		assert.NoError(t, pcOffer.SetLocalDescription(offer))

		<-offerGatheringComplete
		assert.NoError(t, pcAnswer.SetRemoteDescription(*pcOffer.LocalDescription()))

		answer, createAnswerErr := pcAnswer.CreateAnswer(nil)
		assert.NoError(t, createAnswerErr)

		answerGatheringComplete := GatheringCompletePromise(pcAnswer)
		assert.NoError(t, pcAnswer.SetLocalDescription(answer))

		<-answerGatheringComplete
		assert.NoError(t, pcOffer.SetRemoteDescription(*pcAnswer.LocalDescription()))
		wg.Done()
		wg.Done()
	})

	sender, err := pcOffer.AddTrack(track)
	assert.NoError(t, err)

	assert.NoError(t, track.WriteSample(media.Sample{Data: []byte{0x00}, Duration: time.Second}))

	wg.Wait()

	wg.Add(1)
	assert.NoError(t, pcOffer.RemoveTrack(sender))

	wg.Wait()

	closePairNow(t, pcOffer, pcAnswer)
}

func TestNegotiationNeededStressOneSided(t *testing.T) {
	lim := test.TimeOut(time.Second * 30)
	defer lim.Stop()

	report := test.CheckRoutines(t)
	defer report()

	pcA, pcB, err := newPair()
	assert.NoError(t, err)

	const expectedTrackCount = 500
	ctx, done := context.WithCancel(context.Background())
	pcA.OnNegotiationNeeded(func() {
		assert.NoError(t, signalPair(pcA, pcB))
		if len(pcB.GetTransceivers()) == expectedTrackCount {
			done()
		}
	})

	for range expectedTrackCount {
		track, err := NewTrackLocalStaticSample(RTPCodecCapability{MimeType: MimeTypeVP8}, "video", "pion")
		assert.NoError(t, err)

		_, err = pcA.AddTrack(track)
		assert.NoError(t, err)
	}
	<-ctx.Done()
	assert.Equal(t, expectedTrackCount, len(pcB.GetTransceivers()))
	closePairNow(t, pcA, pcB)
}

// TestPeerConnection_Renegotiation_DisableTrack asserts that if a remote track is set inactive
// that locally it goes inactive as well.
func TestPeerConnection_Renegotiation_DisableTrack(t *testing.T) {
	lim := test.TimeOut(time.Second * 30)
	defer lim.Stop()

	report := test.CheckRoutines(t)
	defer report()

	pcOffer, pcAnswer, err := newPair()
	assert.NoError(t, err)

	// Create two transceivers
	_, err = pcOffer.AddTransceiverFromKind(RTPCodecTypeVideo)
	assert.NoError(t, err)

	transceiver, err := pcOffer.AddTransceiverFromKind(RTPCodecTypeVideo)
	assert.NoError(t, err)

	assert.NoError(t, signalPair(pcOffer, pcAnswer))

	// Assert we have three active transceivers
	offer, err := pcOffer.CreateOffer(nil)
	assert.NoError(t, err)
	assert.Equal(t, strings.Count(offer.SDP, "a=sendrecv"), 3)

	// Assert we have two active transceivers, one inactive
	assert.NoError(t, transceiver.Stop())
	offer, err = pcOffer.CreateOffer(nil)
	assert.NoError(t, err)
	assert.Equal(t, strings.Count(offer.SDP, "a=sendrecv"), 2)
	assert.Equal(t, strings.Count(offer.SDP, "a=inactive"), 1)

	// Assert that the offer disabled one of our transceivers
	assert.NoError(t, pcAnswer.SetRemoteDescription(offer))
	answer, err := pcAnswer.CreateAnswer(nil)
	assert.NoError(t, err)
	assert.Equal(t, strings.Count(answer.SDP, "a=sendrecv"), 1) // DataChannel
	assert.Equal(t, strings.Count(answer.SDP, "a=recvonly"), 1)
	assert.Equal(t, strings.Count(answer.SDP, "a=inactive"), 1)

	closePairNow(t, pcOffer, pcAnswer)
}

func TestPeerConnection_Renegotiation_PayloadTypesCommitWithAnswer(t *testing.T) {
	lim := test.TimeOut(15 * time.Second)
	defer lim.Stop()

	pcOffer, pcAnswer, err := newPair()
	require.NoError(t, err)
	defer closePairNow(t, pcOffer, pcAnswer)

	localTrack, err := NewTrackLocalStaticRTP(RTPCodecCapability{MimeType: MimeTypeVP8}, "video", "stream")
	require.NoError(t, err)
	transceiver, err := pcOffer.AddTransceiverFromTrack(localTrack)
	require.NoError(t, err)
	connected := untilConnectionState(PeerConnectionStateConnected, pcOffer, pcAnswer)
	require.NoError(t, signalPair(pcOffer, pcAnswer))
	<-connected

	const vp8PayloadType, vp9PayloadType = 96, 98
	receiver := pcAnswer.GetReceivers()[0]
	require.True(t, receiver.remotePayloadTypes().accepts(vp8PayloadType))
	vp9 := findCodecByPayload(transceiver.getCodecs(), vp9PayloadType)
	require.NotNil(t, vp9)
	require.NoError(t, transceiver.SetCodecPreferences([]RTPCodecParameters{*vp9}))

	offer, err := pcOffer.CreateOffer(nil)
	require.NoError(t, err)
	require.NoError(t, pcOffer.SetLocalDescription(offer))
	require.NoError(t, pcAnswer.SetRemoteDescription(offer))
	assert.True(t, receiver.remotePayloadTypes().accepts(vp8PayloadType))

	// The first read should still use the existing codecs while the new offer is pending.
	remoteTrack := receiver.Track()
	require.NotNil(t, remoteTrack)
	require.NoError(t, remoteTrack.SetReadDeadline(time.Now().Add(time.Second)))
	require.NoError(t, localTrack.WriteRTP(&rtp.Packet{
		Header:  rtp.Header{Version: 2},
		Payload: []byte{0x00, 0x01},
	}))
	packet, _, err := remoteTrack.ReadRTP()
	require.NoError(t, err)
	assert.Equal(t, uint8(vp8PayloadType), packet.PayloadType)

	answer, err := pcAnswer.CreateAnswer(nil)
	require.NoError(t, err)
	require.NoError(t, pcAnswer.SetLocalDescription(answer))
	assert.False(t, receiver.remotePayloadTypes().accepts(vp8PayloadType))
	assert.True(t, receiver.remotePayloadTypes().accepts(vp9PayloadType))
	require.NoError(t, pcOffer.SetRemoteDescription(answer))
}

func TestPeerConnection_Renegotiation_Simulcast(t *testing.T) {
	lim := test.TimeOut(time.Second * 30)
	defer lim.Stop()

	report := test.CheckRoutines(t)
	defer report()

	originalRids := []string{"a", "b", "c"}
	signalWithRids := func(sessionDescription string, rids []string) string {
		sessionDescription = strings.SplitAfter(sessionDescription, "a=end-of-candidates\r\n")[0]
		sessionDescription = filterSsrc(sessionDescription)
		for _, rid := range rids {
			sessionDescription += "a=" + sdpAttributeRid + ":" + rid + " send\r\n"
		}

		return sessionDescription + "a=simulcast:send " + strings.Join(rids, ";") + "\r\n"
	}

	var trackMapLock sync.RWMutex
	trackMap := map[string]*TrackRemote{}

	onTrackHandler := func(track *TrackRemote, _ *RTPReceiver) {
		trackMapLock.Lock()
		defer trackMapLock.Unlock()
		trackMap[track.RID()] = track
	}

	sendUntilAllTracksFired := func(vp8Writer *TrackLocalStaticRTP, rids []string) {
		allTracksFired := func() bool {
			trackMapLock.Lock()
			defer trackMapLock.Unlock()

			return len(trackMap) == len(rids)
		}

		for sequenceNumber := uint16(0); !allTracksFired(); sequenceNumber++ {
			time.Sleep(20 * time.Millisecond)

			for ssrc, rid := range rids {
				header := &rtp.Header{
					Version:        2,
					SSRC:           uint32(ssrc + 1), //nolint:gosec // G115
					SequenceNumber: sequenceNumber,
					PayloadType:    96,
				}
				assert.NoError(t, header.SetExtension(1, []byte("0")))
				assert.NoError(t, header.SetExtension(2, []byte(rid)))

				_, err := vp8Writer.bindings[0].writeStream.WriteRTP(header, []byte{0x00})
				assert.NoError(t, err)
			}
		}
	}

	assertTracksClosed := func(t *testing.T) {
		t.Helper()

		trackMapLock.Lock()
		defer trackMapLock.Unlock()

		// New RIDs may already have fired OnTrack during signaling.
		for _, rid := range originalRids {
			track := trackMap[rid]
			require.NotNil(t, track)
			_, _, err := track.ReadRTP()
			assert.Equal(t, err, io.EOF)
		}
	}

	t.Run("Disable Transceiver", func(t *testing.T) {
		trackMap = map[string]*TrackRemote{}
		pcOffer, pcAnswer, err := newPair()
		assert.NoError(t, err)

		vp8Writer, err := NewTrackLocalStaticRTP(RTPCodecCapability{MimeType: MimeTypeVP8}, "video", "pion2")
		assert.NoError(t, err)

		rtpTransceiver, err := pcOffer.AddTransceiverFromTrack(vp8Writer, RTPTransceiverInit{Direction: RTPTransceiverDirectionSendonly})
		assert.NoError(t, err)

		assert.NoError(t, signalPairWithOptions(pcOffer, pcAnswer, withDisableInitialDataChannel(true), withModificationFunc(func(sessionDescription string) string {
			return signalWithRids(sessionDescription, originalRids)
		})))

		pcAnswer.OnTrack(onTrackHandler)
		sendUntilAllTracksFired(vp8Writer, originalRids)

		assert.NoError(t, pcOffer.RemoveTrack(rtpTransceiver.Sender()))
		assert.NoError(t, signalPairWithOptions(pcOffer, pcAnswer, withDisableInitialDataChannel(true), withModificationFunc(func(sessionDescription string) string {
			sessionDescription = strings.SplitAfter(sessionDescription, "a=end-of-candidates\r\n")[0]

			return sessionDescription
		})))

		assertTracksClosed(t)
		closePairNow(t, pcOffer, pcAnswer)
	})

	t.Run("Change RID", func(t *testing.T) {
		trackMap = map[string]*TrackRemote{}
		pcOffer, pcAnswer, err := newPair()
		assert.NoError(t, err)

		vp8Writer, err := NewTrackLocalStaticRTP(RTPCodecCapability{MimeType: MimeTypeVP8}, "video", "pion2")
		assert.NoError(t, err)

		_, err = pcOffer.AddTransceiverFromTrack(vp8Writer, RTPTransceiverInit{Direction: RTPTransceiverDirectionSendonly})
		assert.NoError(t, err)

		assert.NoError(t, signalPairWithOptions(pcOffer, pcAnswer, withDisableInitialDataChannel(true), withModificationFunc(func(sessionDescription string) string {
			return signalWithRids(sessionDescription, originalRids)
		})))

		pcAnswer.OnTrack(onTrackHandler)
		sendUntilAllTracksFired(vp8Writer, originalRids)

		newRids := []string{"d", "e", "f"}
		assert.NoError(t, signalPairWithOptions(pcOffer, pcAnswer, withDisableInitialDataChannel(true), withModificationFunc(func(sessionDescription string) string {
			scanner := bufio.NewScanner(strings.NewReader(sessionDescription))
			sessionDescription = ""
			for scanner.Scan() {
				l := scanner.Text()
				if strings.HasPrefix(l, "a=rid") || strings.HasPrefix(l, "a=simulcast") {
					continue
				}

				sessionDescription += l + "\n"
			}

			return signalWithRids(sessionDescription, newRids)
		})))

		assertTracksClosed(t)
		closePairNow(t, pcOffer, pcAnswer)
	})
}

func TestPeerConnection_RejectedVideoLeavesAudioUsable(t *testing.T) {
	lim := test.TimeOut(15 * time.Second)
	defer lim.Stop()

	audioCodec := RTPCodecCapability{MimeType: MimeTypeOpus, ClockRate: 48000, Channels: 2}
	newPeer := func(videoMimeType string) *PeerConnection {
		mediaEngine := &MediaEngine{}
		require.NoError(t, mediaEngine.RegisterCodec(
			RTPCodecParameters{RTPCodecCapability: audioCodec, PayloadType: 111}, RTPCodecTypeAudio,
		))
		require.NoError(t, mediaEngine.RegisterCodec(RTPCodecParameters{
			RTPCodecCapability: RTPCodecCapability{MimeType: videoMimeType, ClockRate: 90000},
			PayloadType:        96,
		}, RTPCodecTypeVideo))
		peer, err := NewAPI(WithMediaEngine(mediaEngine)).NewPeerConnection(Configuration{})
		require.NoError(t, err)

		return peer
	}
	offerer, answerer := newPeer(MimeTypeVP9), newPeer(MimeTypeVP8)
	defer closePairNow(t, offerer, answerer)

	recvOnly := RTPTransceiverInit{Direction: RTPTransceiverDirectionRecvonly}
	_, err := offerer.AddTransceiverFromKind(RTPCodecTypeAudio, recvOnly)
	require.NoError(t, err)
	videoReceiver, err := offerer.AddTransceiverFromKind(RTPCodecTypeVideo, recvOnly)
	require.NoError(t, err)

	audioTrack, err := NewTrackLocalStaticRTP(audioCodec, "audio", "stream")
	require.NoError(t, err)
	videoTrack, err := NewTrackLocalStaticRTP(RTPCodecCapability{MimeType: MimeTypeVP8}, "video", "stream")
	require.NoError(t, err)
	sendOnly := RTPTransceiverInit{Direction: RTPTransceiverDirectionSendonly}
	_, err = answerer.AddTransceiverFromTrack(audioTrack, sendOnly)
	require.NoError(t, err)
	videoSender, err := answerer.AddTransceiverFromTrack(videoTrack, sendOnly)
	require.NoError(t, err)

	incoming := make(chan *TrackRemote, 1)
	offerer.OnTrack(func(track *TrackRemote, _ *RTPReceiver) { incoming <- track })
	connected := untilConnectionState(PeerConnectionStateConnected, offerer, answerer)
	require.NoError(t, signalPair(offerer, answerer))
	assert.Contains(t, answerer.LocalDescription().SDP, "m=video 0 ")
	assert.Contains(t, answerer.LocalDescription().SDP, "a=inactive")
	assert.False(t, videoSender.Sender().hasSent())
	<-connected
	offerer.ops.Done()

	payload := []byte{0xf8, 0xff, 0xfe}
	require.NoError(t, audioTrack.WriteRTP(&rtp.Packet{Header: rtp.Header{Version: 2}, Payload: payload}))
	track := <-incoming
	pkt, _, err := track.ReadRTP()
	require.NoError(t, err)
	assert.Equal(t, payload, pkt.Payload)

	laterTrack, err := NewTrackLocalStaticRTP(RTPCodecCapability{MimeType: MimeTypeVP9}, "video", "stream")
	require.NoError(t, err)
	_, err = offerer.AddTrack(laterTrack)
	require.NoError(t, err)
	assert.Nil(t, videoReceiver.Sender())
	assert.Len(t, offerer.GetTransceivers(), 3)
}

func TestPeerConnection_Regegotiation_ReuseTransceiver(t *testing.T) {
	lim := test.TimeOut(time.Second * 30)
	defer lim.Stop()

	report := test.CheckRoutines(t)
	defer report()

	pcOffer, pcAnswer, err := newPair()
	assert.NoError(t, err)

	tracksCh := make(chan *TrackRemote, 2)
	pcAnswer.OnTrack(func(tr *TrackRemote, _ *RTPReceiver) {
		if _, _, readErr := tr.ReadRTP(); readErr == nil {
			tracksCh <- tr
		}
	})

	vp8Track, err := NewTrackLocalStaticRTP(RTPCodecCapability{MimeType: MimeTypeVP8}, "foo", "bar")
	assert.NoError(t, err)
	sender, err := pcOffer.AddTrack(vp8Track)
	assert.NoError(t, err)
	assert.NoError(t, signalPair(pcOffer, pcAnswer))

	peerConnectionConnected := untilConnectionState(PeerConnectionStateConnected, pcOffer, pcAnswer)
	<-peerConnectionConnected

	assert.Equal(t, len(pcOffer.GetTransceivers()), 1)
	assert.Equal(t, pcOffer.GetTransceivers()[0].getCurrentDirection(), RTPTransceiverDirectionSendonly)
	assert.NoError(t, pcOffer.RemoveTrack(sender))
	assert.Equal(t, pcOffer.GetTransceivers()[0].getCurrentDirection(), RTPTransceiverDirectionSendonly)

	// should not reuse tranceiver
	vp8Track2, err := NewTrackLocalStaticSample(RTPCodecCapability{MimeType: MimeTypeVP8}, "foo", "bar")
	assert.NoError(t, err)
	sender2, err := pcOffer.AddTrack(vp8Track2)
	assert.NoError(t, err)
	assert.Equal(t, len(pcOffer.GetTransceivers()), 2)
	assert.NoError(t, signalPair(pcOffer, pcAnswer))
	assert.True(t, sender2.rtpTransceiver == pcOffer.GetTransceivers()[1])

	// should reuse first transceiver
	sender, err = pcOffer.AddTrack(vp8Track)
	assert.NoError(t, err)
	assert.Equal(t, len(pcOffer.GetTransceivers()), 2)
	assert.True(t, sender.rtpTransceiver == pcOffer.GetTransceivers()[0])
	assert.NoError(t, signalPair(pcOffer, pcAnswer))

	ssrcReuse := sender.GetParameters().Encodings[0].SSRC
	for range 10 {
		assert.NoError(t, vp8Track.WriteRTP(&rtp.Packet{Header: rtp.Header{Version: 2}, Payload: []byte{0, 1, 2, 3, 4, 5}}))
		time.Sleep(20 * time.Millisecond)
	}

	// shold not reuse tranceiver between two CreateOffer
	offer, err := pcOffer.CreateOffer(nil)
	assert.NoError(t, err)
	assert.NoError(t, pcOffer.RemoveTrack(sender))
	assert.NoError(t, pcOffer.SetLocalDescription(offer))
	assert.NoError(t, pcAnswer.SetRemoteDescription(offer))
	answer, err := pcAnswer.CreateAnswer(nil)
	assert.NoError(t, pcAnswer.SetLocalDescription(answer))
	assert.NoError(t, err)
	assert.NoError(t, pcOffer.SetRemoteDescription(answer))
	sender3, err := pcOffer.AddTrack(vp8Track)
	ssrcNotReuse := sender3.GetParameters().Encodings[0].SSRC
	assert.NoError(t, err)
	assert.Equal(t, len(pcOffer.GetTransceivers()), 3)
	assert.NoError(t, signalPair(pcOffer, pcAnswer))
	assert.True(t, sender3.rtpTransceiver == pcOffer.GetTransceivers()[2])

	for range 10 {
		assert.NoError(t, vp8Track.WriteRTP(&rtp.Packet{Header: rtp.Header{Version: 2}, Payload: []byte{0, 1, 2, 3, 4, 5}}))
		time.Sleep(20 * time.Millisecond)
	}

	tr1 := <-tracksCh
	tr2 := <-tracksCh
	assert.Equal(t, tr1.SSRC(), ssrcReuse)
	assert.Equal(t, tr2.SSRC(), ssrcNotReuse)

	closePairNow(t, pcOffer, pcAnswer)
}

func TestPeerConnection_Renegotiation_MidConflict(t *testing.T) {
	lim := test.TimeOut(time.Second * 30)
	defer lim.Stop()

	report := test.CheckRoutines(t)
	defer report()

	offerPC, err := NewPeerConnection(Configuration{})
	assert.NoError(t, err)
	answerPC, err := NewPeerConnection(Configuration{})
	assert.NoError(t, err)
	_, err = offerPC.CreateDataChannel("test", nil)
	assert.NoError(t, err)

	_, err = offerPC.AddTransceiverFromKind(RTPCodecTypeVideo, RTPTransceiverInit{Direction: RTPTransceiverDirectionSendonly})
	assert.NoError(t, err)
	_, err = offerPC.AddTransceiverFromKind(RTPCodecTypeAudio, RTPTransceiverInit{Direction: RTPTransceiverDirectionSendonly})
	assert.NoError(t, err)

	offer, err := offerPC.CreateOffer(nil)
	assert.NoError(t, err)
	assert.NoError(t, offerPC.SetLocalDescription(offer))
	assert.NoError(t, answerPC.SetRemoteDescription(offer), offer.SDP)
	answer, err := answerPC.CreateAnswer(nil)
	assert.NoError(t, err)
	assert.NoError(t, answerPC.SetLocalDescription(answer))
	assert.NoError(t, offerPC.SetRemoteDescription(answer))
	assert.Equal(t, SignalingStateStable, offerPC.SignalingState())

	tr, err := offerPC.AddTransceiverFromKind(RTPCodecTypeVideo, RTPTransceiverInit{Direction: RTPTransceiverDirectionSendonly})
	assert.NoError(t, err)
	assert.NoError(t, tr.SetMid("3"))
	_, err = offerPC.AddTransceiverFromKind(RTPCodecTypeVideo, RTPTransceiverInit{Direction: RTPTransceiverDirectionSendrecv})
	assert.NoError(t, err)
	_, err = offerPC.CreateOffer(nil)
	assert.NoError(t, err)

	assert.NoError(t, offerPC.Close())
	assert.NoError(t, answerPC.Close())
}

func TestPeerConnection_Regegotiation_AnswerAddsTrack(t *testing.T) {
	lim := test.TimeOut(time.Second * 30)
	defer lim.Stop()

	report := test.CheckRoutines(t)
	defer report()

	pcOffer, pcAnswer, err := newPair()
	assert.NoError(t, err)

	tracksCh := make(chan *TrackRemote)
	pcOffer.OnTrack(func(track *TrackRemote, _ *RTPReceiver) {
		tracksCh <- track
		for {
			if _, _, readErr := track.ReadRTP(); errors.Is(readErr, io.EOF) {
				return
			}
		}
	})

	vp8Track, err := NewTrackLocalStaticSample(RTPCodecCapability{MimeType: MimeTypeVP8}, "foo", "bar")
	assert.NoError(t, err)
	assert.NoError(t, signalPair(pcOffer, pcAnswer))

	_, err = pcOffer.AddTransceiverFromKind(RTPCodecTypeVideo, RTPTransceiverInit{Direction: RTPTransceiverDirectionRecvonly})
	assert.NoError(t, err)
	assert.NoError(t, signalPair(pcOffer, pcAnswer))

	_, err = pcAnswer.AddTransceiverFromKind(RTPCodecTypeVideo, RTPTransceiverInit{Direction: RTPTransceiverDirectionSendonly})
	assert.NoError(t, err)

	assert.NoError(t, err)
	_, err = pcAnswer.AddTrack(vp8Track)
	assert.NoError(t, err)
	assert.NoError(t, signalPair(pcOffer, pcAnswer))

	ctx, cancel := context.WithCancel(context.Background())

	sendingDone := make(chan struct{})
	go func() {
		defer close(sendingDone)
		sendVideoUntilDone(t, ctx.Done(), []*TrackLocalStaticSample{vp8Track})
	}()

	<-tracksCh
	cancel()
	<-sendingDone

	closePairNow(t, pcOffer, pcAnswer)
}

//nolint:cyclop
func TestPeerConnection_Renegotiation_CodecPreferences(t *testing.T) {
	lim := test.TimeOut(30 * time.Second)
	defer lim.Stop()

	testCases := []struct {
		name                        string
		setExplicitPreferences      bool
		expectedAnswerCodecMimeType string
	}{
		{
			name:                        "update remote-derived preferences",
			expectedAnswerCodecMimeType: MimeTypeH264,
		},
		{
			name:                        "preserve explicit preferences",
			setExplicitPreferences:      true,
			expectedAnswerCodecMimeType: MimeTypeVP8,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			report := test.CheckRoutines(t)
			defer report()

			pcOffer, pcAnswer, err := newPair()
			require.NoError(t, err)
			defer closePairNow(t, pcOffer, pcAnswer)

			offerTransceivers := make([]*RTPTransceiver, 2)
			for i := range offerTransceivers {
				offerTransceivers[i], err = pcOffer.AddTransceiverFromKind(RTPCodecTypeVideo)
				require.NoError(t, err)
			}

			codecByMimeType := func(mimeType string) RTPCodecParameters {
				for _, codec := range offerTransceivers[0].api.mediaEngine.getCodecsByKind(RTPCodecTypeVideo) {
					if strings.EqualFold(codec.MimeType, mimeType) {
						return codec
					}
				}

				require.FailNow(t, "codec is not registered", mimeType)

				return RTPCodecParameters{}
			}

			vp8Codec := codecByMimeType(MimeTypeVP8)
			h264Codec := codecByMimeType(MimeTypeH264)
			for _, transceiver := range offerTransceivers {
				require.NoError(t, transceiver.SetCodecPreferences([]RTPCodecParameters{vp8Codec}))
			}
			require.NoError(t, signalPairWithOptions(pcOffer, pcAnswer, withDisableInitialDataChannel(true)))

			answerTransceivers := pcAnswer.GetTransceivers()
			require.Len(t, answerTransceivers, 2)
			for _, transceiver := range answerTransceivers {
				require.Equal(t, MimeTypeVP8, transceiver.getCodecs()[0].MimeType)
			}
			if testCase.setExplicitPreferences {
				require.NoError(t, answerTransceivers[1].SetCodecPreferences([]RTPCodecParameters{vp8Codec}))
			}

			pcReoffer, err := NewPeerConnection(Configuration{})
			require.NoError(t, err)
			defer func() {
				require.NoError(t, pcReoffer.Close())
			}()

			reofferTransceivers := make([]*RTPTransceiver, 2)
			for i, codec := range []RTPCodecParameters{vp8Codec, h264Codec} {
				reofferTransceivers[i], err = pcReoffer.AddTransceiverFromKind(RTPCodecTypeVideo)
				require.NoError(t, err)
				require.NoError(t, reofferTransceivers[i].SetCodecPreferences([]RTPCodecParameters{codec}))
			}
			offer, err := pcReoffer.CreateOffer(nil)
			require.NoError(t, err)
			require.NoError(t, pcReoffer.SetLocalDescription(offer))
			require.NoError(t, pcAnswer.SetRemoteDescription(offer))

			require.Equal(t, MimeTypeVP8, answerTransceivers[0].getCodecs()[0].MimeType)
			require.Equal(t, testCase.expectedAnswerCodecMimeType, answerTransceivers[1].getCodecs()[0].MimeType)
			if !testCase.setExplicitPreferences {
				answer, err := pcAnswer.CreateAnswer(nil)
				require.NoError(t, err)
				parsed, err := answer.Unmarshal()
				require.NoError(t, err)
				require.Len(t, parsed.MediaDescriptions, 2)
				for i, mimeType := range []string{MimeTypeVP8, MimeTypeH264} {
					require.Equal(t, answerTransceivers[i].Mid(), getMidValue(parsed.MediaDescriptions[i]))
					codecs, err := codecsFromMediaDescription(parsed.MediaDescriptions[i])
					require.NoError(t, err)
					require.NotEmpty(t, codecs)
					require.Equal(t, mimeType, codecs[0].MimeType)
				}
				require.NoError(t, pcAnswer.SetLocalDescription(answer))
				require.NoError(t, pcReoffer.SetRemoteDescription(answer))
				require.Equal(t, SignalingStateStable, pcAnswer.SignalingState())
				require.Equal(t, SignalingStateStable, pcReoffer.SignalingState())
			}
		})
	}
}

func removeCodecAttributes(media *sdp.MediaDescription) {
	media.Attributes = slices.DeleteFunc(media.Attributes, func(attribute sdp.Attribute) bool {
		return attribute.Key == "rtpmap" || attribute.Key == "fmtp" || attribute.Key == "rtcp-fb"
	})
}

func TestPeerConnection_RemoteOffer_RejectedCodecSection(t *testing.T) {
	pcOffer, pcAnswer, err := newPair()
	require.NoError(t, err)
	defer closePairNow(t, pcOffer, pcAnswer)

	for range 2 {
		_, err = pcOffer.AddTransceiverFromKind(RTPCodecTypeVideo)
		require.NoError(t, err)
	}
	offer, err := pcOffer.CreateOffer(nil)
	require.NoError(t, err)
	parsed, err := offer.Unmarshal()
	require.NoError(t, err)
	rejected := parsed.MediaDescriptions[1]
	rejected.MediaName.Port.Value = 0
	rejected.MediaName.Formats = []string{"120"}
	removeCodecAttributes(rejected)
	raw, err := parsed.Marshal()
	require.NoError(t, err)
	offer.SDP = string(raw)
	require.NoError(t, pcAnswer.SetRemoteDescription(offer))
}

func TestNegotiationNeededWithRecvonlyTrack(t *testing.T) {
	lim := test.TimeOut(time.Second * 30)
	defer lim.Stop()

	report := test.CheckRoutines(t)
	defer report()

	pcOffer, pcAnswer, err := newPair()
	assert.NoError(t, err)

	var wg sync.WaitGroup
	wg.Add(1)
	pcAnswer.OnNegotiationNeeded(wg.Done)

	_, err = pcOffer.AddTransceiverFromKind(RTPCodecTypeVideo, RTPTransceiverInit{Direction: RTPTransceiverDirectionRecvonly})
	assert.NoError(t, err)
	assert.NoError(t, signalPair(pcOffer, pcAnswer))

	onDataChannel, onDataChannelCancel := context.WithCancel(context.Background())
	pcAnswer.OnDataChannel(func(*DataChannel) {
		onDataChannelCancel()
	})
	<-onDataChannel.Done()
	wg.Wait()

	closePairNow(t, pcOffer, pcAnswer)
}

func TestNegotiationNotNeededAfterReplaceTrackNil(t *testing.T) {
	lim := test.TimeOut(time.Second * 30)
	defer lim.Stop()

	report := test.CheckRoutines(t)
	defer report()

	pcOffer, err := NewPeerConnection(Configuration{})
	assert.NoError(t, err)

	pcAnswer, err := NewPeerConnection(Configuration{})
	assert.NoError(t, err)

	tr, err := pcOffer.AddTransceiverFromKind(RTPCodecTypeAudio)
	assert.NoError(t, err)

	assert.NoError(t, signalPair(pcOffer, pcAnswer))

	assert.NoError(t, tr.Sender().ReplaceTrack(nil))

	assert.False(t, pcOffer.checkNegotiationNeeded())

	assert.NoError(t, pcOffer.Close())
	assert.NoError(t, pcAnswer.Close())
}

func TestPeerConnection_AnswerRoleAfterAllMediaRejected(t *testing.T) {
	offerer, answerer, err := newPair()
	require.NoError(t, err)
	defer closePairNow(t, offerer, answerer)

	_, err = offerer.AddTransceiverFromKind(RTPCodecTypeVideo)
	require.NoError(t, err)
	offer, err := offerer.CreateOffer(nil)
	require.NoError(t, err)
	parsed, err := offer.Unmarshal()
	require.NoError(t, err)
	require.Len(t, parsed.MediaDescriptions, 1)
	video := parsed.MediaDescriptions[0]
	video.MediaName.Formats = []string{"120"}
	removeCodecAttributes(video)
	video.WithValueAttribute("rtpmap", "120 unknown/90000")
	raw, err := parsed.Marshal()
	require.NoError(t, err)
	offer.SDP = string(raw)

	require.NoError(t, answerer.SetRemoteDescription(offer))
	answer, err := answerer.CreateAnswer(nil)
	require.NoError(t, err)
	require.Len(t, answer.parsed.MediaDescriptions, 1)
	require.Zero(t, answer.parsed.MediaDescriptions[0].MediaName.Port.Value)
	require.Equal(t, DTLSRoleAuto, dtlsRoleFromSDP(answer.parsed))
	require.NoError(t, answerer.SetLocalDescription(answer))

	_, err = offerer.AddTransceiverFromKind(RTPCodecTypeAudio)
	require.NoError(t, err)
	offer, err = offerer.CreateOffer(nil)
	require.NoError(t, err)
	require.NoError(t, answerer.SetRemoteDescription(offer))
	answer, err = answerer.CreateAnswer(nil)
	require.NoError(t, err)
	require.Equal(t, defaultDtlsRoleAnswer, dtlsRoleFromSDP(answer.parsed))
}

// Answers must retain the negotiated DTLS role when the offerer changes,
// including when an ICE restart reuses the DTLS association.
func TestPeerConnection_Renegotiation_DTLSRole(t *testing.T) {
	for _, role := range []DTLSRole{DTLSRoleAuto, DTLSRoleClient, DTLSRoleServer} {
		t.Run(role.String(), func(t *testing.T) {
			lim := test.TimeOut(30 * time.Second)
			defer lim.Stop()
			report := test.CheckRoutines(t)
			defer report()

			settings := SettingEngine{}
			answerRole := defaultDtlsRoleAnswer
			if role != DTLSRoleAuto {
				require.NoError(t, settings.SetAnsweringDTLSRole(role))
				answerRole = role
			}
			api := NewAPI(WithSettingEngine(settings))
			first, err := api.NewPeerConnection(Configuration{})
			require.NoError(t, err)
			second, err := api.NewPeerConnection(Configuration{})
			require.NoError(t, err)
			defer closePairNow(t, first, second)
			connected := untilConnectionState(PeerConnectionStateConnected, first, second)
			require.NoError(t, signalPair(first, second))
			<-connected

			firstRole := DTLSRoleClient
			if answerRole == DTLSRoleClient {
				firstRole = DTLSRoleServer
			}
			for _, restart := range []bool{false, true} {
				for _, pair := range [][2]*PeerConnection{{second, first}, {first, second}} {
					offerer, answerer := pair[0], pair[1]
					offer, offerErr := offerer.CreateOffer(&OfferOptions{ICERestart: restart})
					require.NoError(t, offerErr)
					gathered := GatheringCompletePromise(offerer)
					require.NoError(t, offerer.SetLocalDescription(offer))
					<-gathered
					require.NoError(t, answerer.SetRemoteDescription(*offerer.LocalDescription()))
					answer, answerErr := answerer.CreateAnswer(nil)
					require.NoError(t, answerErr)
					want := answerRole
					if answerer == first {
						want = firstRole
					}
					require.Equal(t, want, dtlsRoleFromSDP(answer.parsed))
					gathered = GatheringCompletePromise(answerer)
					require.NoError(t, answerer.SetLocalDescription(answer))
					<-gathered
					require.NoError(t, offerer.SetRemoteDescription(*answerer.LocalDescription()))
				}
			}
		})
	}
}

func TestPeerConnection_DTLSRestart(t *testing.T) {
	defer test.TimeOut(30 * time.Second).Stop()
	defer test.CheckRoutines(t)()
	first, second, err := newPair()
	require.NoError(t, err)
	defer closePairNow(t, first, second)
	track, err := NewTrackLocalStaticRTP(RTPCodecCapability{MimeType: MimeTypeVP8}, "video", "stream")
	require.NoError(t, err)
	_, err = first.AddTrack(track)
	require.NoError(t, err)
	tracks := make(chan *TrackRemote, 1)
	second.OnTrack(func(track *TrackRemote, _ *RTPReceiver) { tracks <- track })
	messages := make(chan string, 1)
	second.OnDataChannel(func(channel *DataChannel) {
		channel.OnMessage(func(message DataChannelMessage) { messages <- string(message.Data) })
	})
	channel, err := first.CreateDataChannel("restart", nil)
	require.NoError(t, err)
	var remote *TrackRemote
	for sequence := uint16(1); sequence <= 3; sequence++ {
		certificate, engine := first.GetConfiguration().Certificates[0], second.dtlsTransport.dtlsConn
		if previous := first.CurrentLocalDescription(); previous != nil {
			invalid := *previous
			invalid.SDP = strings.Replace(invalid.SDP, "a=mid:", "a=tls-id:restart-without-ice-1234\r\na=mid:", 1)
			require.ErrorIs(t, second.SetRemoteDescription(invalid), ErrDTLSRestartRequiresICERestart)
		}
		offer, offerErr := first.CreateOffer(&OfferOptions{DTLSRestart: true})
		require.NoError(t, offerErr)
		require.NotEmpty(t, remoteTLSID(offer.parsed))
		require.True(t, certificate.Equals(first.GetConfiguration().Certificates[0]))
		require.NoError(t, signalPairWithOptions(first, second, withDisableInitialDataChannel(true),
			withModificationFunc(func(description string) string {
				return strings.ReplaceAll(description, "a=tls-id:"+remoteTLSID(offer.parsed)+"\r\n", "")
			})))
		first.ops.Done()
		second.ops.Done()
		require.NotSame(t, engine, second.dtlsTransport.dtlsConn)
		require.Equal(t, DTLSTransportStateConnected, second.dtlsTransport.State())
		require.Equal(t, first.GetConfiguration().Certificates[0].x509Cert.Raw, second.dtlsTransport.GetRemoteCertificate())
		waitDataChannelOpen(t, channel)
		sendAndExpect(t, channel, messages, strconv.Itoa(int(sequence)))
		require.NoError(t, track.WriteRTP(&rtp.Packet{Header: rtp.Header{Version: 2, SequenceNumber: sequence, Timestamp: uint32(sequence) * 3000}, Payload: []byte{0x10, 0x00}}))
		if remote == nil {
			remote = <-tracks
		}
		require.NoError(t, remote.SetReadDeadline(time.Now().Add(5*time.Second)))
		packet, _, readErr := remote.ReadRTP()
		require.NoError(t, readErr)
		require.Equal(t, sequence, packet.SequenceNumber)
	}

	certificate, engine := first.GetConfiguration().Certificates[0], first.dtlsTransport.dtlsConn
	_, err = first.CreateOffer(&OfferOptions{DTLSRestart: true})
	require.NoError(t, err)
	for _, pair := range [][2]*PeerConnection{{second, first}, {first, second}} {
		require.NoError(t, signalPairWithOptions(pair[0], pair[1], withDisableInitialDataChannel(true)))
		first.ops.Done()
		second.ops.Done()
		require.True(t, certificate.Equals(first.GetConfiguration().Certificates[0]))
		require.Same(t, engine, first.dtlsTransport.dtlsConn)
		require.Empty(t, remoteTLSID(first.CurrentLocalDescription().parsed))
	}
}

func TestPeerConnection_RemoteOfferCannotChangeMediaTypeOfMid(t *testing.T) {
	offerer, answerer, err := newPair()
	require.NoError(t, err)
	defer closePairNow(t, offerer, answerer)

	_, err = offerer.AddTransceiverFromKind(RTPCodecTypeAudio)
	require.NoError(t, err)
	require.NoError(t, signalPair(offerer, answerer))

	offer, err := offerer.CreateOffer(nil)
	require.NoError(t, err)
	for _, mediaType := range []string{"video", "text"} {
		bad := offer
		bad.SDP = strings.Replace(offer.SDP, "\r\nm=audio ", "\r\nm="+mediaType+" ", 1)
		require.NotEqual(t, offer.SDP, bad.SDP)
		var invalidAccess *rtcerr.InvalidAccessError
		err := answerer.SetRemoteDescription(bad)
		require.ErrorAs(t, err, &invalidAccess)
		require.ErrorIs(t, err, errPeerConnRemoteMediaTypeChanged)
		assert.Equal(t, SignalingStateStable, answerer.SignalingState())
	}
	require.NoError(t, answerer.SetRemoteDescription(offer))
}
