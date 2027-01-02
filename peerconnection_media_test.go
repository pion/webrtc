// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

//go:build !js

package webrtc

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/interceptor"
	mock_interceptor "github.com/pion/interceptor/pkg/mock"
	"github.com/pion/logging"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
	"github.com/pion/sdp/v3"
	"github.com/pion/transport/v5/test"
	"github.com/pion/transport/v5/vnet"
	"github.com/pion/webrtc/v5/internal/fmtp"
	"github.com/pion/webrtc/v5/internal/util"
	"github.com/pion/webrtc/v5/pkg/media"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	errIncomingTrackIDInvalid    = errors.New("incoming Track ID is invalid")
	errIncomingTrackLabelInvalid = errors.New("incoming Track Label is invalid")
	errNoTransceiverwithMid      = errors.New("no transceiver with mid")
)

/*
Integration test for bi-directional peers

This asserts we can send RTP and RTCP both ways, and blocks until
each side gets something (and asserts payload contents)
*/
//nolint:cyclop
func TestPeerConnection_Media_Sample(t *testing.T) {
	const (
		expectedTrackID  = "video"
		expectedStreamID = "pion"
	)

	lim := test.TimeOut(time.Second * 30)
	defer lim.Stop()

	report := test.CheckRoutines(t)
	defer report()

	pcOffer, pcAnswer, err := newPair()
	assert.NoError(t, err)

	awaitRTPRecv := make(chan bool)
	awaitRTPRecvClosed := make(chan bool)
	awaitRTPSend := make(chan bool)

	awaitRTCPSenderRecv := make(chan bool)
	awaitRTCPSenderSend := make(chan error)

	awaitRTCPReceiverRecv := make(chan error)
	awaitRTCPReceiverSend := make(chan error)

	trackMetadataValid := make(chan error)
	peerConnectionConnected := make(chan struct{})

	pcAnswer.OnTrack(func(track *TrackRemote, receiver *RTPReceiver) {
		if track.ID() != expectedTrackID {
			trackMetadataValid <- fmt.Errorf("%w: expected(%s) actual(%s)", errIncomingTrackIDInvalid, expectedTrackID, track.ID())

			return
		}

		if track.StreamID() != expectedStreamID {
			trackMetadataValid <- fmt.Errorf("%w: expected(%s) actual(%s)", errIncomingTrackLabelInvalid, expectedStreamID, track.StreamID())

			return
		}
		close(trackMetadataValid)

		go func() {
			for {
				time.Sleep(time.Millisecond * 100)
				if routineErr := pcAnswer.WriteRTCP([]rtcp.Packet{&rtcp.RapidResynchronizationRequest{SenderSSRC: uint32(track.SSRC()), MediaSSRC: uint32(track.SSRC())}}); routineErr != nil {
					awaitRTCPReceiverSend <- routineErr

					return
				}

				select {
				case <-awaitRTCPSenderRecv:
					close(awaitRTCPReceiverSend)

					return
				default:
				}
			}
		}()

		go func() {
			_, _, routineErr := receiver.Read(make([]byte, 1400))
			if routineErr != nil {
				awaitRTCPReceiverRecv <- routineErr
			} else {
				close(awaitRTCPReceiverRecv)
			}
		}()

		haveClosedAwaitRTPRecv := false
		for {
			p, _, routineErr := track.ReadRTP()
			if routineErr != nil {
				close(awaitRTPRecvClosed)

				return
			}

			var vp8Packet codecs.VP8Packet
			payload, decodeErr := vp8Packet.Unmarshal(p.Payload)
			if assert.NoError(t, decodeErr) && bytes.Equal(payload, []byte{0x00}) && !haveClosedAwaitRTPRecv {
				haveClosedAwaitRTPRecv = true
				close(awaitRTPRecv)
			}
		}
	})

	vp8Track, err := NewTrackLocalStaticSample(RTPCodecCapability{MimeType: MimeTypeVP8}, expectedTrackID, expectedStreamID)
	assert.NoError(t, err)
	sender, err := pcOffer.AddTrack(vp8Track)
	assert.NoError(t, err)

	// Wait for PeerConnection to be fully connected (DTLS + SRTP ready)
	pcOffer.OnConnectionStateChange(func(state PeerConnectionState) {
		if state == PeerConnectionStateConnected {
			close(peerConnectionConnected)
		}
	})

	go func() {
		// Wait for DTLS/SRTP to be ready before sending media
		<-peerConnectionConnected

		for {
			time.Sleep(time.Millisecond * 100)
			if routineErr := vp8Track.WriteSample(media.Sample{Data: []byte{0x00}, Duration: time.Second}); routineErr != nil {
				//nolint:forbidigo // not a test failure
				fmt.Println(routineErr)
			}

			select {
			case <-awaitRTPRecv:
				close(awaitRTPSend)

				return
			default:
			}
		}
	}()

	go func() {
		<-awaitRTPSend
		parameters := sender.GetParameters()
		for {
			time.Sleep(time.Millisecond * 100)
			if routineErr := pcOffer.WriteRTCP([]rtcp.Packet{&rtcp.PictureLossIndication{SenderSSRC: uint32(parameters.Encodings[0].SSRC), MediaSSRC: uint32(parameters.Encodings[0].SSRC)}}); routineErr != nil {
				awaitRTCPSenderSend <- routineErr
			}

			select {
			case <-awaitRTCPReceiverRecv:
				close(awaitRTCPSenderSend)

				return
			default:
			}
		}
	}()

	go func() {
		if _, _, routineErr := sender.Read(make([]byte, 1400)); routineErr == nil {
			close(awaitRTCPSenderRecv)
		}
	}()

	assert.NoError(t, signalPair(pcOffer, pcAnswer))

	err, ok := <-trackMetadataValid
	assert.NoError(t, err)
	assert.False(t, ok)

	<-awaitRTPRecv
	<-awaitRTPSend

	<-awaitRTCPSenderRecv
	err, ok = <-awaitRTCPSenderSend
	assert.NoError(t, err)
	assert.False(t, ok)

	<-awaitRTCPReceiverRecv
	err, ok = <-awaitRTCPReceiverSend
	assert.NoError(t, err)
	assert.False(t, ok)

	closePairNow(t, pcOffer, pcAnswer)
	<-awaitRTPRecvClosed
}

// PeerConnection should be able to be torn down at anytime
// This test adds an input track and asserts
// OnTrack fires even though no media packets arrive
// No goroutine leaks
// No deadlocks on shutdown.
func TestPeerConnection_Media_Shutdown(t *testing.T) { //nolint:cyclop
	iceCompleteAnswer := make(chan struct{})
	iceCompleteOffer := make(chan struct{})

	lim := test.TimeOut(time.Second * 30)
	defer lim.Stop()

	report := test.CheckRoutines(t)
	defer report()

	pcOffer, pcAnswer, err := newPair()
	assert.NoError(t, err)

	_, err = pcOffer.AddTransceiverFromKind(RTPCodecTypeVideo, RTPTransceiverInit{Direction: RTPTransceiverDirectionRecvonly})
	assert.NoError(t, err)

	_, err = pcAnswer.AddTransceiverFromKind(RTPCodecTypeAudio, RTPTransceiverInit{Direction: RTPTransceiverDirectionRecvonly})
	assert.NoError(t, err)

	opusTrack, err := NewTrackLocalStaticSample(RTPCodecCapability{MimeType: MimeTypeOpus}, "audio", "pion1")
	assert.NoError(t, err)

	vp8Track, err := NewTrackLocalStaticSample(RTPCodecCapability{MimeType: MimeTypeVP8}, "video", "pion2")
	assert.NoError(t, err)

	_, err = pcOffer.AddTrack(opusTrack)
	assert.NoError(t, err)
	_, err = pcAnswer.AddTrack(vp8Track)
	assert.NoError(t, err)

	onTrackFired := make(chan struct{})

	pcAnswer.OnTrack(func(track *TrackRemote, _ *RTPReceiver) {
		assert.Zero(t, track.PayloadType())
		assert.Empty(t, track.Codec())
		close(onTrackFired)
	})

	pcAnswer.OnICEConnectionStateChange(func(iceState ICEConnectionState) {
		if iceState == ICEConnectionStateConnected {
			close(iceCompleteAnswer)
		}
	})
	pcOffer.OnICEConnectionStateChange(func(iceState ICEConnectionState) {
		if iceState == ICEConnectionStateConnected {
			close(iceCompleteOffer)
		}
	})

	err = signalPair(pcOffer, pcAnswer)
	assert.NoError(t, err)
	<-iceCompleteAnswer
	<-iceCompleteOffer

	// Each PeerConnection should have one sender, one receiver and one transceiver
	for _, pc := range []*PeerConnection{pcOffer, pcAnswer} {
		senders := pc.GetSenders()
		assert.Len(t, senders, 1, "Each PeerConnection should have one RTPSender")

		receivers := pc.GetReceivers()
		assert.Len(t, receivers, 2, "Each PeerConnection should have two RTPReceivers")

		transceivers := pc.GetTransceivers()
		assert.Len(t, transceivers, 2, "Each PeerConnection should have two RTPTransceivers")
	}

	<-onTrackFired
	closePairNow(t, pcOffer, pcAnswer)
}

// Integration test for behavior around media and disconnected peers
// Sending RTP and RTCP to a disconnected Peer shouldn't return an error.

func TestPeerConnection_Media_Disconnected(t *testing.T) { //nolint:cyclop
	lim := test.TimeOut(time.Second * 30)
	defer lim.Stop()

	report := test.CheckRoutines(t)
	defer report()

	s := SettingEngine{}
	s.SetICETimeouts(time.Second/2, time.Second/2, time.Second/8)

	mediaEngine := &MediaEngine{}
	assert.NoError(t, mediaEngine.RegisterDefaultCodecs())

	pcOffer, pcAnswer, wan := createVNetPair(t, nil)

	keepPackets := &atomic.Bool{}
	keepPackets.Store(true)

	// Add a filter that monitors the traffic on the router
	wan.AddChunkFilter(func(vnet.Chunk) bool {
		return keepPackets.Load()
	})

	vp8Track, err := NewTrackLocalStaticSample(RTPCodecCapability{MimeType: MimeTypeVP8}, "video", "pion2")
	assert.NoError(t, err)

	vp8Sender, err := pcOffer.AddTrack(vp8Track)
	assert.NoError(t, err)

	haveDisconnected := make(chan error)
	pcOffer.OnICEConnectionStateChange(func(iceState ICEConnectionState) {
		if iceState == ICEConnectionStateDisconnected {
			close(haveDisconnected)
		} else if iceState == ICEConnectionStateConnected {
			// Assert that DTLS is done by pull remote certificate, don't tear down the PC early
			for {
				if len(vp8Sender.Transport().GetRemoteCertificate()) != 0 {
					if pcAnswer.sctpTransport.association() != nil {
						break
					}
				}

				time.Sleep(10 * time.Millisecond)
			}

			keepPackets.Store(false)
		}
	})

	assert.NoError(t, signalPair(pcOffer, pcAnswer))

	err, ok := <-haveDisconnected
	assert.False(t, ok)
	assert.NoError(t, err)
	for i := 0; i <= 5; i++ {
		err = vp8Track.WriteSample(media.Sample{Data: []byte{0x00}, Duration: time.Second})
		assert.NoError(t, err)
		err = pcOffer.WriteRTCP([]rtcp.Packet{&rtcp.PictureLossIndication{MediaSSRC: 0}})
		assert.NoError(t, err)
	}

	assert.NoError(t, wan.Stop())
	closePairNow(t, pcOffer, pcAnswer)
}

type undeclaredSsrcLogger struct{ unhandledSimulcastError chan struct{} }

func (u *undeclaredSsrcLogger) Trace(string)          {}
func (u *undeclaredSsrcLogger) Tracef(string, ...any) {}
func (u *undeclaredSsrcLogger) Debug(string)          {}
func (u *undeclaredSsrcLogger) Debugf(string, ...any) {}
func (u *undeclaredSsrcLogger) Info(string)           {}
func (u *undeclaredSsrcLogger) Infof(string, ...any)  {}
func (u *undeclaredSsrcLogger) Warn(string)           {}
func (u *undeclaredSsrcLogger) Warnf(string, ...any)  {}
func (u *undeclaredSsrcLogger) Error(string)          {}
func (u *undeclaredSsrcLogger) Errorf(format string, _ ...any) {
	if format == incomingUnhandledRTPSsrc {
		close(u.unhandledSimulcastError)
	}
}

type undeclaredSsrcLoggerFactory struct{ unhandledSimulcastError chan struct{} }

func (u *undeclaredSsrcLoggerFactory) NewLogger(string) logging.LeveledLogger {
	return &undeclaredSsrcLogger{u.unhandledSimulcastError}
}

// Filter SSRC lines.
func filterSsrc(offer string) (filteredSDP string) {
	scanner := bufio.NewScanner(strings.NewReader(offer))
	for scanner.Scan() {
		l := scanner.Text()
		if strings.HasPrefix(l, "a=ssrc") {
			continue
		}

		filteredSDP += l + "\n"
	}

	return
}

func filterSDPExtensions(offer string) (filteredSDP string) {
	scanner := bufio.NewScanner(strings.NewReader(offer))
	for scanner.Scan() {
		l := scanner.Text()
		if strings.HasPrefix(l, "a=extmap") {
			continue
		}

		filteredSDP += l + "\n"
	}

	return
}

// If a SessionDescription has a single media section and no SSRC
// assume that it is meant to handle all RTP packets.
func TestUndeclaredSSRC(t *testing.T) {
	lim := test.TimeOut(time.Second * 30)
	defer lim.Stop()

	report := test.CheckRoutines(t)
	defer report()

	t.Run("No SSRC", func(t *testing.T) {
		pcOffer, pcAnswer, err := newPair()
		assert.NoError(t, err)

		vp8Writer, err := NewTrackLocalStaticSample(RTPCodecCapability{MimeType: MimeTypeVP8}, "video", "pion2")
		assert.NoError(t, err)

		_, err = pcOffer.AddTrack(vp8Writer)
		assert.NoError(t, err)

		onTrackFired := make(chan struct{})
		pcAnswer.OnTrack(func(trackRemote *TrackRemote, _ *RTPReceiver) {
			assert.Equal(t, trackRemote.StreamID(), vp8Writer.StreamID())
			assert.Equal(t, trackRemote.ID(), vp8Writer.ID())
			close(onTrackFired)
		})

		offer, err := pcOffer.CreateOffer(nil)
		assert.NoError(t, err)

		offerGatheringComplete := GatheringCompletePromise(pcOffer)
		assert.NoError(t, pcOffer.SetLocalDescription(offer))
		<-offerGatheringComplete

		offer.SDP = filterSsrc(pcOffer.LocalDescription().SDP)
		assert.NoError(t, pcAnswer.SetRemoteDescription(offer))

		answer, err := pcAnswer.CreateAnswer(nil)
		assert.NoError(t, err)

		answerGatheringComplete := GatheringCompletePromise(pcAnswer)
		assert.NoError(t, pcAnswer.SetLocalDescription(answer))
		<-answerGatheringComplete

		assert.NoError(t, pcOffer.SetRemoteDescription(*pcAnswer.LocalDescription()))

		sendVideoUntilDone(t, onTrackFired, []*TrackLocalStaticSample{vp8Writer})
		closePairNow(t, pcOffer, pcAnswer)
	})

	t.Run("Has RID", func(t *testing.T) {
		unhandledSimulcastError := make(chan struct{})

		mediaEngine := &MediaEngine{}
		assert.NoError(t, mediaEngine.RegisterDefaultCodecs())

		pcOffer, pcAnswer, err := NewAPI(WithSettingEngine(SettingEngine{LoggerFactory: &undeclaredSsrcLoggerFactory{unhandledSimulcastError}}), WithMediaEngine(mediaEngine)).newPair(Configuration{})
		assert.NoError(t, err)

		vp8Writer, err := NewTrackLocalStaticSample(RTPCodecCapability{MimeType: MimeTypeVP8}, "video", "pion2")
		assert.NoError(t, err)

		_, err = pcOffer.AddTrack(vp8Writer)
		assert.NoError(t, err)

		offer, err := pcOffer.CreateOffer(nil)
		assert.NoError(t, err)

		offerGatheringComplete := GatheringCompletePromise(pcOffer)
		assert.NoError(t, pcOffer.SetLocalDescription(offer))
		<-offerGatheringComplete

		// Append RID to end of SessionDescription. Will not be considered unhandled anymore
		offer.SDP = filterSsrc(pcOffer.LocalDescription().SDP) + "a=" + sdpAttributeRid + "\r\n"
		assert.NoError(t, pcAnswer.SetRemoteDescription(offer))

		answer, err := pcAnswer.CreateAnswer(nil)
		assert.NoError(t, err)

		answerGatheringComplete := GatheringCompletePromise(pcAnswer)
		assert.NoError(t, pcAnswer.SetLocalDescription(answer))
		<-answerGatheringComplete

		assert.NoError(t, pcOffer.SetRemoteDescription(*pcAnswer.LocalDescription()))

		sendVideoUntilDone(t, unhandledSimulcastError, []*TrackLocalStaticSample{vp8Writer})
		closePairNow(t, pcOffer, pcAnswer)
	})

	t.Run("multiple media sections, no sdp extensions", func(t *testing.T) {
		pcOffer, pcAnswer, err := newPair()
		assert.NoError(t, err)

		vp8Writer, err := NewTrackLocalStaticSample(RTPCodecCapability{MimeType: MimeTypeVP8}, "video", "pion")
		assert.NoError(t, err)

		_, err = pcOffer.CreateDataChannel("data", nil)
		assert.NoError(t, err)

		_, err = pcOffer.AddTrack(vp8Writer)
		assert.NoError(t, err)

		opusWriter, err := NewTrackLocalStaticSample(RTPCodecCapability{MimeType: MimeTypeOpus}, "audio", "pion")
		assert.NoError(t, err)

		_, err = pcOffer.AddTrack(opusWriter)
		assert.NoError(t, err)

		onVideoTrackFired := make(chan struct{})
		onAudioTrackFired := make(chan struct{})

		gotVideo, gotAudio := false, false
		pcAnswer.OnTrack(func(trackRemote *TrackRemote, _ *RTPReceiver) {
			switch trackRemote.Kind() {
			case RTPCodecTypeVideo:
				assert.False(t, gotVideo, "already got video track")
				assert.Equal(t, trackRemote.StreamID(), vp8Writer.StreamID())
				assert.Equal(t, trackRemote.ID(), vp8Writer.ID())
				gotVideo = true
				onVideoTrackFired <- struct{}{}
			case RTPCodecTypeAudio:
				assert.False(t, gotAudio, "already got audio track")
				assert.Equal(t, trackRemote.StreamID(), opusWriter.StreamID())
				assert.Equal(t, trackRemote.ID(), opusWriter.ID())
				gotAudio = true
				onAudioTrackFired <- struct{}{}
			default:
				assert.Fail(t, "unexpected track kind", trackRemote.Kind())
			}
		})

		offer, err := pcOffer.CreateOffer(nil)
		assert.NoError(t, err)

		offerGatheringComplete := GatheringCompletePromise(pcOffer)
		assert.NoError(t, pcOffer.SetLocalDescription(offer))
		<-offerGatheringComplete

		offer.SDP = filterSDPExtensions(filterSsrc(pcOffer.LocalDescription().SDP))
		assert.NoError(t, pcAnswer.SetRemoteDescription(offer))

		answer, err := pcAnswer.CreateAnswer(nil)
		assert.NoError(t, err)

		answerGatheringComplete := GatheringCompletePromise(pcAnswer)
		assert.NoError(t, pcAnswer.SetLocalDescription(answer))
		<-answerGatheringComplete

		assert.NoError(t, pcOffer.SetRemoteDescription(*pcAnswer.LocalDescription()))

		wait := sync.WaitGroup{}
		wait.Add(2)
		go func() {
			sendVideoUntilDone(t, onVideoTrackFired, []*TrackLocalStaticSample{vp8Writer})
			wait.Done()
		}()
		go func() {
			sendVideoUntilDone(t, onAudioTrackFired, []*TrackLocalStaticSample{opusWriter})
			wait.Done()
		}()

		wait.Wait()
		closePairNow(t, pcOffer, pcAnswer)
	})

	t.Run("findMediaSectionByPayloadType test", func(t *testing.T) {
		parsed := &SessionDescription{
			parsed: &sdp.SessionDescription{
				MediaDescriptions: []*sdp.MediaDescription{
					{
						MediaName: sdp.MediaName{
							Media:   "video",
							Protos:  []string{"UDP", "TLS", "RTP", "SAVPF"},
							Formats: []string{"96", "97", "98", "99", "BAD", "100", "101", "102"},
						},
					},
					{
						MediaName: sdp.MediaName{
							Media:   "audio",
							Protos:  []string{"UDP", "TLS", "RTP", "SAVPF"},
							Formats: []string{"8", "9", "101"},
						},
					},
					{
						MediaName: sdp.MediaName{
							Media:   "application",
							Protos:  []string{"UDP", "DTLS", "SCTP"},
							Formats: []string{"webrtc-datachannel"},
						},
					},
				},
			},
		}
		peer := &PeerConnection{}

		video, ok := peer.findMediaSectionByPayloadType(96, parsed)
		assert.True(t, ok)
		assert.NotNil(t, video)
		assert.Equal(t, "video", video.MediaName.Media)

		audio, ok := peer.findMediaSectionByPayloadType(8, parsed)
		assert.True(t, ok)
		assert.NotNil(t, audio)
		assert.Equal(t, "audio", audio.MediaName.Media)

		missing, ok := peer.findMediaSectionByPayloadType(42, parsed)
		assert.False(t, ok)
		assert.Nil(t, missing)
	})
}

func TestUndeclaredSSRC_ExistingTransceiver(t *testing.T) {
	lim := test.TimeOut(time.Second * 30)
	defer lim.Stop()

	report := test.CheckRoutines(t)
	defer report()

	pcOffer, pcAnswer, err := newPair()
	require.NoError(t, err)
	defer closePairNow(t, pcOffer, pcAnswer)

	audioTrack, err := NewTrackLocalStaticSample(RTPCodecCapability{MimeType: MimeTypeOpus}, "audio", "pion")
	require.NoError(t, err)
	_, err = pcOffer.AddTrack(audioTrack)
	require.NoError(t, err)

	type onTrackEvent struct {
		track    *TrackRemote
		receiver *RTPReceiver
	}
	onTrackFired := make(chan onTrackEvent, 4)
	pcAnswer.OnTrack(func(track *TrackRemote, receiver *RTPReceiver) {
		onTrackFired <- onTrackEvent{track: track, receiver: receiver}
	})

	require.NoError(t, signalPairWithOptions(pcOffer, pcAnswer, withDisableInitialDataChannel(true)))

	sendDone := make(chan struct{})
	sendStopped := make(chan struct{})
	go func() {
		defer close(sendStopped)
		sendVideoUntilDone(t, sendDone, []*TrackLocalStaticSample{audioTrack})
	}()
	defer func() {
		close(sendDone)
		<-sendStopped
	}()

	var firstEvent onTrackEvent
	select {
	case firstEvent = <-onTrackFired:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "timed out waiting for the initial track")
	}
	require.Equal(t, "0", firstEvent.receiver.RTPTransceiver().Mid())

	offer, err := pcOffer.CreateOffer(nil)
	require.NoError(t, err)
	offerGatheringComplete := GatheringCompletePromise(pcOffer)
	require.NoError(t, pcOffer.SetLocalDescription(offer))
	<-offerGatheringComplete

	offer.SDP = filterSsrc(pcOffer.LocalDescription().SDP)
	require.NoError(t, pcAnswer.SetRemoteDescription(offer))

	answer, err := pcAnswer.CreateAnswer(nil)
	require.NoError(t, err)
	answerGatheringComplete := GatheringCompletePromise(pcAnswer)
	require.NoError(t, pcAnswer.SetLocalDescription(answer))
	<-answerGatheringComplete
	require.NoError(t, pcOffer.SetRemoteDescription(*pcAnswer.LocalDescription()))

	var secondEvent onTrackEvent
	select {
	case secondEvent = <-onTrackFired:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "timed out waiting for the undeclared SSRC track")
	}

	transceivers := pcAnswer.GetTransceivers()
	require.Len(t, transceivers, 1)
	assert.Equal(t, "0", transceivers[0].Mid())
	assert.Equal(t, "0", secondEvent.receiver.RTPTransceiver().Mid())
	assert.Equal(t, firstEvent.track.SSRC(), secondEvent.track.SSRC())
	assert.Equal(t, audioTrack.ID(), secondEvent.track.ID())
	assert.Equal(t, audioTrack.StreamID(), secondEvent.track.StreamID())

	offer, err = pcOffer.CreateOffer(nil)
	require.NoError(t, err)
	offerGatheringComplete = GatheringCompletePromise(pcOffer)
	require.NoError(t, pcOffer.SetLocalDescription(offer))
	<-offerGatheringComplete

	require.NoError(t, pcAnswer.SetRemoteDescription(offer))

	answer, err = pcAnswer.CreateAnswer(nil)
	require.NoError(t, err)
	answerGatheringComplete = GatheringCompletePromise(pcAnswer)
	require.NoError(t, pcAnswer.SetLocalDescription(answer))
	<-answerGatheringComplete
	require.NoError(t, pcOffer.SetRemoteDescription(*pcAnswer.LocalDescription()))

	packetReceived := make(chan *rtp.Packet, 1)
	readFailed := make(chan error, 1)
	go func() {
		packet, _, readErr := secondEvent.track.ReadRTP()
		if readErr != nil {
			readFailed <- readErr

			return
		}
		packetReceived <- packet
	}()

	select {
	case packet := <-packetReceived:
		assert.Equal(t, uint32(firstEvent.track.SSRC()), packet.SSRC)
	case readErr := <-readFailed:
		require.NoError(t, readErr)
	case <-time.After(10 * time.Second):
		require.FailNow(t, "timed out waiting for RTP after restoring a=ssrc")
	}

	assert.Len(t, pcAnswer.GetTransceivers(), 1)
}

func TestAddTransceiverFromTrackSendOnly(t *testing.T) {
	lim := test.TimeOut(time.Second * 30)
	defer lim.Stop()

	report := test.CheckRoutines(t)
	defer report()

	pc, err := NewPeerConnection(Configuration{})
	assert.NoError(t, err)

	track, err := NewTrackLocalStaticSample(RTPCodecCapability{MimeType: "audio/Opus"}, "track-id", "stream-id")
	assert.NoError(t, err)

	transceiver, err := pc.AddTransceiverFromTrack(track, RTPTransceiverInit{Direction: RTPTransceiverDirectionSendonly})
	assert.NoError(t, err)

	assert.Nil(t, transceiver.Receiver(), "Transceiver shouldn't have a receiver")
	assert.NotNil(t, transceiver.Sender(), "Transceiver should have a sender")
	assert.Len(t, pc.GetTransceivers(), 1, "PeerConnection should have one transceiver")
	assert.Len(t, pc.GetSenders(), 1, "PeerConnection should have one sender")

	offer, err := pc.CreateOffer(nil)
	assert.NoError(t, err)

	assert.Truef(t, offerMediaHasDirection(offer, RTPCodecTypeAudio, RTPTransceiverDirectionSendonly), "Direction on SDP is not %s", RTPTransceiverDirectionSendonly)

	assert.NoError(t, pc.Close())
}

func TestAddTransceiverFromTrackSendRecv(t *testing.T) {
	lim := test.TimeOut(time.Second * 30)
	defer lim.Stop()

	report := test.CheckRoutines(t)
	defer report()

	pc, err := NewPeerConnection(Configuration{})
	assert.NoError(t, err)

	track, err := NewTrackLocalStaticSample(RTPCodecCapability{MimeType: "audio/Opus"}, "track-id", "stream-id")
	assert.NoError(t, err)

	transceiver, err := pc.AddTransceiverFromTrack(track, RTPTransceiverInit{Direction: RTPTransceiverDirectionSendrecv})
	assert.NoError(t, err)
	assert.NotNil(t, transceiver.Receiver(), "Transceiver should have a receiver")
	assert.NotNil(t, transceiver.Sender(), "Transceiver should have a sender")
	assert.Len(t, pc.GetTransceivers(), 1, "PeerConnection should have one transceiver")

	offer, err := pc.CreateOffer(nil)
	assert.NoError(t, err)

	assert.Truef(t, offerMediaHasDirection(offer, RTPCodecTypeAudio, RTPTransceiverDirectionSendrecv), "Direction on SDP is not %s", RTPTransceiverDirectionSendrecv)
	assert.NoError(t, pc.Close())
}

func TestAddTransceiverAddTrack_Reuse(t *testing.T) {
	t.Run("reuse test", func(t *testing.T) {
		pc, err := NewPeerConnection(Configuration{})
		assert.NoError(t, err)

		tr, err := pc.AddTransceiverFromKind(RTPCodecTypeVideo, RTPTransceiverInit{Direction: RTPTransceiverDirectionRecvonly})
		assert.NoError(t, err)

		assert.Equal(t, []*RTPTransceiver{tr}, pc.GetTransceivers())

		addTrack := func() (TrackLocal, *RTPSender) {
			track, err := NewTrackLocalStaticSample(RTPCodecCapability{MimeType: MimeTypeVP8}, "foo", "bar")
			assert.NoError(t, err)

			sender, err := pc.AddTrack(track)
			assert.NoError(t, err)

			return track, sender
		}

		track1, sender1 := addTrack()
		assert.Equal(t, 1, len(pc.GetTransceivers()))
		assert.Equal(t, sender1, tr.Sender())
		assert.Equal(t, track1, tr.Sender().Track())
		require.NoError(t, pc.RemoveTrack(sender1))

		track2, _ := addTrack()
		assert.Equal(t, 1, len(pc.GetTransceivers()))
		assert.Equal(t, track2, tr.Sender().Track())

		addTrack()
		assert.Equal(t, 2, len(pc.GetTransceivers()))

		assert.NoError(t, pc.Close())
	})

	t.Run("reuse remote direction test", func(t *testing.T) {
		testCases := []struct {
			remoteDirection         RTPTransceiverDirection
			remoteDirectionNoSender RTPTransceiverDirection // direction should switch to this on track removal
			isSendAllowed           bool
		}{
			{
				remoteDirection:         RTPTransceiverDirectionSendrecv,
				remoteDirectionNoSender: RTPTransceiverDirectionRecvonly,
				isSendAllowed:           true,
			},
			{
				remoteDirection:         RTPTransceiverDirectionSendonly,
				remoteDirectionNoSender: RTPTransceiverDirectionInactive,
				isSendAllowed:           false,
			},
		}

		for _, testCase := range testCases {
			t.Run(testCase.remoteDirection.String(), func(t *testing.T) {
				pcOffer, pcAnswer, err := newPair()
				assert.NoError(t, err)

				remoteTrack, err := NewTrackLocalStaticSample(RTPCodecCapability{MimeType: MimeTypeH264, SDPFmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42001f"}, "track-id", "track-label")
				assert.NoError(t, err)

				remoteTransceiver, err := pcOffer.AddTransceiverFromTrack(remoteTrack, RTPTransceiverInit{Direction: testCase.remoteDirection})
				assert.NoError(t, err)

				var remoteSender *RTPSender
				for _, tr := range pcOffer.GetTransceivers() {
					if tr == remoteTransceiver {
						remoteSender = tr.Sender()

						break
					}
				}

				addTrack := func() (TrackLocal, *RTPSender) {
					track, err1 := NewTrackLocalStaticSample(RTPCodecCapability{MimeType: MimeTypeVP8}, "foo", "bar")
					assert.NoError(t, err1)

					sender, err1 := pcAnswer.AddTrack(track)
					assert.NoError(t, err1)

					return track, sender
				}

				offer, err := pcOffer.CreateOffer(nil)
				assert.NoError(t, err)
				assert.NoError(t, pcOffer.SetLocalDescription(offer))

				assert.NoError(t, pcAnswer.SetRemoteDescription(offer))
				// should have created local transceiver from remote description
				localTransceivers := pcAnswer.GetTransceivers()
				assert.Equal(t, 1, len(localTransceivers))
				assert.Equal(t, testCase.remoteDirection, localTransceivers[0].getCurrentRemoteDirection())

				localTrack, localSender := addTrack()
				localTransceivers = pcAnswer.GetTransceivers()
				if testCase.isSendAllowed {
					assert.Equal(t, 1, len(localTransceivers))
					assert.Equal(t, localSender, localTransceivers[0].Sender())
					assert.Equal(t, localTrack, localTransceivers[0].Sender().Track())
				} else {
					assert.Equal(t, 2, len(localTransceivers))
					assert.Equal(t, localSender, localTransceivers[1].Sender())
					assert.Equal(t, localTrack, localTransceivers[1].Sender().Track())
				}

				answer, err := pcAnswer.CreateAnswer(nil)
				assert.NoError(t, err)
				assert.NoError(t, pcAnswer.SetLocalDescription(answer))
				assert.NoError(t, pcOffer.SetRemoteDescription(answer))

				// even if send was not allowed and answering side created a new transcever,
				// it would not have been added to answer because there was no media section
				// to assign it to, so the offer side should still see only one transceiver.
				assert.Equal(t, 1, len(pcOffer.GetTransceivers()))

				// remove local track and do a negotiation to clear sender from answer
				require.NoError(t, pcAnswer.RemoveTrack(localSender))

				offer, err = pcOffer.CreateOffer(nil)
				assert.NoError(t, err)
				assert.NoError(t, pcOffer.SetLocalDescription(offer))
				assert.NoError(t, pcAnswer.SetRemoteDescription(offer))
				assert.Equal(t, testCase.remoteDirection, localTransceivers[0].getCurrentRemoteDirection())

				answer, err = pcAnswer.CreateAnswer(nil)
				assert.NoError(t, err)
				assert.NoError(t, pcAnswer.SetLocalDescription(answer))
				assert.NoError(t, pcOffer.SetRemoteDescription(answer))

				// remove remote track from offer to change current remote direction
				require.NoError(t, pcOffer.RemoveTrack(remoteSender))

				offer, err = pcOffer.CreateOffer(nil)
				assert.NoError(t, err)
				assert.NoError(t, pcOffer.SetLocalDescription(offer))
				assert.NoError(t, pcAnswer.SetRemoteDescription(offer))
				assert.Equal(t, testCase.remoteDirectionNoSender, localTransceivers[0].getCurrentRemoteDirection())

				// try adding again
				localTrack, localSender = addTrack()
				localTransceivers = pcAnswer.GetTransceivers()
				if testCase.isSendAllowed {
					assert.Equal(t, 1, len(localTransceivers))
					assert.Equal(t, localSender, localTransceivers[0].Sender())
					assert.Equal(t, localTrack, localTransceivers[0].Sender().Track())
				} else {
					// the unmatched local transceiver should be re-usable
					assert.Equal(t, 2, len(localTransceivers))
					assert.Equal(t, localSender, localTransceivers[1].Sender())
					assert.Equal(t, localTrack, localTransceivers[1].Sender().Track())
				}

				answer, err = pcAnswer.CreateAnswer(nil)
				assert.NoError(t, err)
				assert.NoError(t, pcAnswer.SetLocalDescription(answer))
				assert.NoError(t, pcOffer.SetRemoteDescription(answer))

				closePairNow(t, pcOffer, pcAnswer)
			})
		}
	})
}

func TestAddTransceiverFromRemoteDescription(t *testing.T) {
	lim := test.TimeOut(time.Second * 30)
	defer lim.Stop()

	report := test.CheckRoutines(t)
	defer report()

	// offer side
	mediaEngineOffer := &MediaEngine{}
	// offer side has fewer codecs than answer side
	for _, codec := range []RTPCodecParameters{
		{
			RTPCodecCapability: RTPCodecCapability{"video/rtx", 90000, 0, "apt=50", nil},
			PayloadType:        51,
		},
		{
			RTPCodecCapability: RTPCodecCapability{"video/vp9", 90000, 0, "", nil},
			PayloadType:        50,
		},
		{
			RTPCodecCapability: RTPCodecCapability{"video/vp8", 90000, 0, "", nil},
			PayloadType:        52,
		},
		{
			RTPCodecCapability: RTPCodecCapability{"video/rtx", 90000, 0, "apt=52", nil},
			PayloadType:        53,
		},
	} {
		assert.NoError(t, mediaEngineOffer.RegisterCodec(codec, RTPCodecTypeVideo))
	}
	pcOffer, err := NewAPI(WithMediaEngine(mediaEngineOffer)).NewPeerConnection(Configuration{})
	assert.NoError(t, err)

	// answer side
	mediaEngineAnswer := &MediaEngine{}
	// answer has more codecs than offer side and in different order
	for _, codec := range []RTPCodecParameters{
		{
			RTPCodecCapability: RTPCodecCapability{"video/vp8", 90000, 0, "", nil},
			PayloadType:        82,
		},
		{
			RTPCodecCapability: RTPCodecCapability{"video/rtx", 90000, 0, "apt=82", nil},
			PayloadType:        83,
		},
		{
			RTPCodecCapability: RTPCodecCapability{"video/vp9", 90000, 0, "", nil},
			PayloadType:        80,
		},
		{
			RTPCodecCapability: RTPCodecCapability{"video/rtx", 90000, 0, "apt=80", nil},
			PayloadType:        81,
		},
		{
			RTPCodecCapability: RTPCodecCapability{"video/av1", 90000, 0, "", nil},
			PayloadType:        84,
		},
		{
			RTPCodecCapability: RTPCodecCapability{"video/rtx", 90000, 0, "apt=84", nil},
			PayloadType:        85,
		},
		{
			RTPCodecCapability: RTPCodecCapability{"video/h265", 90000, 0, "", nil},
			PayloadType:        86,
		},
		{
			RTPCodecCapability: RTPCodecCapability{"video/rtx", 90000, 0, "apt=86", nil},
			PayloadType:        87,
		},
	} {
		assert.NoError(t, mediaEngineAnswer.RegisterCodec(codec, RTPCodecTypeVideo))
	}
	pcAnswer, err := NewAPI(WithMediaEngine(mediaEngineAnswer)).NewPeerConnection(Configuration{})
	assert.NoError(t, err)

	track1, err := NewTrackLocalStaticSample(RTPCodecCapability{MimeType: MimeTypeVP8}, "video", "pion1")
	require.NoError(t, err)

	_, err = pcOffer.AddTransceiverFromTrack(track1)
	assert.NoError(t, err)

	offer, err := pcOffer.CreateOffer(nil)
	assert.NoError(t, err)
	assert.NoError(t, pcOffer.SetLocalDescription(offer))

	// this should create a transceiver on answer side from remote description and
	// set codec prefereces with order of codecs in offer using the corresponding
	// payload types from the media engine codecs
	assert.NoError(t, pcAnswer.SetRemoteDescription(offer))

	answerSideTransceivers := pcAnswer.GetTransceivers()
	assert.Equal(t, 1, len(answerSideTransceivers))

	// media engine updates negotiated codecs from remote description,
	// so payload type will be what is in the offer
	// all rtx are placed later and could be in any order
	checkPreferredCodecs := func(
		actualPreferredCodecs []RTPCodecParameters,
		expectedPreferredCodecsPrimary []RTPCodecParameters,
		expectedPreferredCodecsRTX []RTPCodecParameters,
	) {
		assert.Equal(t, len(expectedPreferredCodecsPrimary)+len(expectedPreferredCodecsRTX), len(actualPreferredCodecs))

		for i, expectedPreferredCodec := range expectedPreferredCodecsPrimary {
			expectedFmtp := fmtp.Parse(expectedPreferredCodec.RTPCodecCapability.MimeType, expectedPreferredCodec.RTPCodecCapability.ClockRate, expectedPreferredCodec.RTPCodecCapability.Channels, expectedPreferredCodec.RTPCodecCapability.SDPFmtpLine)
			actualFmtp := fmtp.Parse(actualPreferredCodecs[i].RTPCodecCapability.MimeType, actualPreferredCodecs[i].RTPCodecCapability.ClockRate, actualPreferredCodecs[i].RTPCodecCapability.Channels, actualPreferredCodecs[i].RTPCodecCapability.SDPFmtpLine)
			assert.True(t, expectedFmtp.Match(actualFmtp))
		}

		for _, expectedPreferredCodec := range expectedPreferredCodecsRTX {
			expectedFmtp := fmtp.Parse(expectedPreferredCodec.RTPCodecCapability.MimeType, expectedPreferredCodec.RTPCodecCapability.ClockRate, expectedPreferredCodec.RTPCodecCapability.Channels, expectedPreferredCodec.RTPCodecCapability.SDPFmtpLine)

			found := false
			for j := len(expectedPreferredCodecsPrimary); j < len(actualPreferredCodecs); j++ {
				actualFmtp := fmtp.Parse(actualPreferredCodecs[j].RTPCodecCapability.MimeType, actualPreferredCodecs[j].RTPCodecCapability.ClockRate, actualPreferredCodecs[j].RTPCodecCapability.Channels, actualPreferredCodecs[j].RTPCodecCapability.SDPFmtpLine)
				if expectedFmtp.Match(actualFmtp) {
					found = true

					break
				}
			}
			assert.True(t, found)
		}
	}

	preferredCodecsPrimary := []RTPCodecParameters{
		{
			RTPCodecCapability: RTPCodecCapability{"video/vp9", 90000, 0, "", nil},
			PayloadType:        50,
		},
		{
			RTPCodecCapability: RTPCodecCapability{"video/vp8", 90000, 0, "", nil},
			PayloadType:        52,
		},
	}
	preferredCodecsRTX := []RTPCodecParameters{
		{
			RTPCodecCapability: RTPCodecCapability{"video/rtx", 90000, 0, "apt=50", nil},
			PayloadType:        51,
		},
		{
			RTPCodecCapability: RTPCodecCapability{"video/rtx", 90000, 0, "apt=52", nil},
			PayloadType:        53,
		},
	}

	checkPreferredCodecs(answerSideTransceivers[0].getCodecs(), preferredCodecsPrimary, preferredCodecsRTX)

	assert.NoError(t, pcOffer.Close())
	assert.NoError(t, pcAnswer.Close())
}

func TestAddTransceiverAddTrack_NewRTPSender_Error(t *testing.T) {
	pc, err := NewPeerConnection(Configuration{})
	assert.NoError(t, err)

	_, err = pc.AddTransceiverFromKind(RTPCodecTypeVideo, RTPTransceiverInit{Direction: RTPTransceiverDirectionRecvonly})
	assert.NoError(t, err)

	dtlsTransport := pc.dtlsTransport
	pc.dtlsTransport = nil

	track, err := NewTrackLocalStaticSample(RTPCodecCapability{MimeType: MimeTypeVP8}, "foo", "bar")
	assert.NoError(t, err)

	_, err = pc.AddTrack(track)
	assert.Error(t, err, "DTLSTransport must not be nil")

	assert.Equal(t, 1, len(pc.GetTransceivers()))

	pc.dtlsTransport = dtlsTransport
	assert.NoError(t, pc.Close())
}

func TestRtpSenderReceiver_ReadClose_Error(t *testing.T) {
	pc, err := NewPeerConnection(Configuration{})
	assert.NoError(t, err)

	tr, err := pc.AddTransceiverFromKind(RTPCodecTypeVideo, RTPTransceiverInit{Direction: RTPTransceiverDirectionSendrecv})
	assert.NoError(t, err)

	sender, receiver := tr.Sender(), tr.Receiver()
	assert.NoError(t, sender.Stop())
	_, _, err = sender.Read(make([]byte, 0, 1400))
	assert.ErrorIs(t, err, io.ErrClosedPipe)

	assert.NoError(t, receiver.Stop())
	_, _, err = receiver.Read(make([]byte, 0, 1400))
	assert.ErrorIs(t, err, io.ErrClosedPipe)

	assert.NoError(t, pc.Close())
}

// nolint: dupl
func TestAddTransceiverFromKind(t *testing.T) {
	lim := test.TimeOut(time.Second * 30)
	defer lim.Stop()

	report := test.CheckRoutines(t)
	defer report()

	pc, err := NewPeerConnection(Configuration{})
	assert.NoError(t, err)

	transceiver, err := pc.AddTransceiverFromKind(RTPCodecTypeVideo, RTPTransceiverInit{Direction: RTPTransceiverDirectionRecvonly})
	assert.NoError(t, err)

	assert.NotNil(t, transceiver.Receiver(), "Transceiver should have a receiver")
	assert.Nil(t, transceiver.Sender(), "Transceiver shouldn't have a sender")

	offer, err := pc.CreateOffer(nil)
	assert.NoError(t, err)

	assert.Truef(t, offerMediaHasDirection(offer, RTPCodecTypeVideo, RTPTransceiverDirectionRecvonly), "Direction on SDP is not %s", RTPTransceiverDirectionRecvonly)
	assert.NoError(t, pc.Close())
}

func TestAddTransceiverFromTrackFailsRecvOnly(t *testing.T) {
	lim := test.TimeOut(time.Second * 30)
	defer lim.Stop()

	report := test.CheckRoutines(t)
	defer report()

	pc, err := NewPeerConnection(Configuration{})
	assert.NoError(t, err)

	track, err := NewTrackLocalStaticSample(RTPCodecCapability{MimeType: MimeTypeH264, SDPFmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42001f"}, "track-id", "track-label")
	assert.NoError(t, err)

	transceiver, err := pc.AddTransceiverFromTrack(track, RTPTransceiverInit{Direction: RTPTransceiverDirectionRecvonly})

	assert.Nil(t, transceiver, "AddTransceiverFromTrack shouldn't succeed with Direction RTPTransceiverDirectionRecvonly")

	assert.NotNil(t, err)
	assert.NoError(t, pc.Close())
}

// TestPeerConnection_Start_Only_Negotiated_Senders tests that only
// the current negotiated transceivers senders provided in an
// offer/answer are started.
func TestPeerConnection_Start_Only_Negotiated_Senders(t *testing.T) {
	lim := test.TimeOut(time.Second * 30)
	defer lim.Stop()

	report := test.CheckRoutines(t)
	defer report()

	pcOffer, err := NewPeerConnection(Configuration{})
	assert.NoError(t, err)
	defer func() { assert.NoError(t, pcOffer.Close()) }()

	pcAnswer, err := NewPeerConnection(Configuration{})
	assert.NoError(t, err)
	defer func() { assert.NoError(t, pcAnswer.Close()) }()

	track1, err := NewTrackLocalStaticSample(RTPCodecCapability{MimeType: MimeTypeVP8}, "video", "pion1")
	require.NoError(t, err)

	sender1, err := pcOffer.AddTrack(track1)
	require.NoError(t, err)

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

	// Add a new track between providing the offer and applying the answer

	track2, err := NewTrackLocalStaticSample(RTPCodecCapability{MimeType: MimeTypeVP8}, "video", "pion2")
	require.NoError(t, err)

	sender2, err := pcOffer.AddTrack(track2)
	require.NoError(t, err)

	// apply answer so we'll test generateMatchedSDP
	assert.NoError(t, pcOffer.SetRemoteDescription(*pcAnswer.LocalDescription()))

	// Wait for senders to be started by startTransports spawned goroutine
	pcOffer.ops.Done()

	// sender1 should be started but sender2 should not be started
	assert.True(t, sender1.hasSent(), "sender1 is not started but should be started")
	assert.False(t, sender2.hasSent(), "sender2 is started but should not be started")
}

// TestPeerConnection_Start_Right_Receiver tests that the right
// receiver (the receiver which transceiver has the same media section as the track)
// is started for the specified track.
func TestPeerConnection_Start_Right_Receiver(t *testing.T) {
	isTransceiverReceiverStarted := func(pc *PeerConnection, mid string) (bool, error) {
		for _, transceiver := range pc.GetTransceivers() {
			if transceiver.Mid() != mid {
				continue
			}

			return transceiver.Receiver() != nil && transceiver.Receiver().haveReceived(), nil
		}

		return false, fmt.Errorf("%w: %q", errNoTransceiverwithMid, mid)
	}

	lim := test.TimeOut(time.Second * 30)
	defer lim.Stop()

	report := test.CheckRoutines(t)
	defer report()

	pcOffer, pcAnswer, err := newPair()
	require.NoError(t, err)

	_, err = pcAnswer.AddTransceiverFromKind(RTPCodecTypeVideo, RTPTransceiverInit{Direction: RTPTransceiverDirectionRecvonly})
	assert.NoError(t, err)

	track1, err := NewTrackLocalStaticSample(RTPCodecCapability{MimeType: MimeTypeVP8}, "video", "pion1")
	require.NoError(t, err)

	sender1, err := pcOffer.AddTrack(track1)
	require.NoError(t, err)

	assert.NoError(t, signalPair(pcOffer, pcAnswer))

	pcOffer.ops.Done()
	pcAnswer.ops.Done()

	// transceiver with mid 0 should be started
	started, err := isTransceiverReceiverStarted(pcAnswer, "0")
	assert.NoError(t, err)
	assert.True(t, started, "transceiver with mid 0 should be started")

	// Remove track
	assert.NoError(t, pcOffer.RemoveTrack(sender1))

	assert.NoError(t, signalPair(pcOffer, pcAnswer))

	pcOffer.ops.Done()
	pcAnswer.ops.Done()

	// transceiver with mid 0 should not be started
	started, err = isTransceiverReceiverStarted(pcAnswer, "0")
	assert.NoError(t, err)
	assert.False(t, started, "transceiver with mid 0 should not be started")

	// Add a new transceiver (we're not using AddTrack since it'll reuse the transceiver with mid 0)
	_, err = pcOffer.AddTransceiverFromTrack(track1)
	assert.NoError(t, err)

	_, err = pcAnswer.AddTransceiverFromKind(RTPCodecTypeVideo, RTPTransceiverInit{Direction: RTPTransceiverDirectionRecvonly})
	assert.NoError(t, err)

	assert.NoError(t, signalPair(pcOffer, pcAnswer))

	pcOffer.ops.Done()
	pcAnswer.ops.Done()

	// transceiver with mid 0 should not be started
	started, err = isTransceiverReceiverStarted(pcAnswer, "0")
	assert.NoError(t, err)
	assert.False(t, started, "transceiver with mid 0 should not be started")
	// transceiver with mid 2 should be started
	started, err = isTransceiverReceiverStarted(pcAnswer, "2")
	assert.NoError(t, err)
	assert.True(t, started, "transceiver with mid 2 should be started")

	closePairNow(t, pcOffer, pcAnswer)
}

//nolint:cyclop
func TestPeerConnection_Simulcast_Probe(t *testing.T) {
	lim := test.TimeOut(time.Second * 30) //nolint
	defer lim.Stop()

	report := test.CheckRoutines(t)
	defer report()

	// Assert that failed Simulcast probing doesn't cause
	// the handleUndeclaredSSRC to be leaked
	t.Run("Leak", func(t *testing.T) {
		track, err := NewTrackLocalStaticRTP(RTPCodecCapability{MimeType: MimeTypeVP8}, "video", "pion")
		assert.NoError(t, err)

		offerer, answerer, err := newPair()
		assert.NoError(t, err)

		_, err = offerer.AddTrack(track)
		assert.NoError(t, err)

		ticker := time.NewTicker(time.Millisecond * 20)
		defer ticker.Stop()
		testFinished := make(chan struct{})
		seenFiveStreams, seenFiveStreamsCancel := context.WithCancel(context.Background())

		go func() {
			for {
				select {
				case <-testFinished:
					return
				case <-ticker.C:
					answerer.dtlsTransport.lock.Lock()
					if len(answerer.dtlsTransport.simulcastStreams) >= 5 {
						seenFiveStreamsCancel()
					}
					answerer.dtlsTransport.lock.Unlock()

					track.mu.Lock()
					if len(track.bindings) == 1 {
						_, err = track.bindings[0].writeStream.WriteRTP(&rtp.Header{Version: 2, SSRC: util.RandUint32()}, []byte{0, 1, 2, 3, 4, 5})
						assert.NoError(t, err)
					}
					track.mu.Unlock()
				}
			}
		}()

		assert.NoError(t, signalPair(offerer, answerer))

		peerConnectionConnected := untilConnectionState(PeerConnectionStateConnected, offerer, answerer)
		<-peerConnectionConnected

		<-seenFiveStreams.Done()

		closePairNow(t, offerer, answerer)
		close(testFinished)
	})

	// Assert that we can send just one packet with Simulcast IDs (using extensions) and they will be properly received
	t.Run("ExtractIDs", func(t *testing.T) {
		offerer, answerer, err := newPair()
		assert.NoError(t, err)

		rids := []string{"layer_1", "layer_2", "layer_3"}
		ridSelected := rids[0]

		onTrackCalled := &atomic.Bool{}
		answerer.OnTrack(func(remote *TrackRemote, receiver *RTPReceiver) {
			if remote.RID() != ridSelected {
				return
			}
			_, _, readErr := remote.ReadRTP()
			assert.NoError(t, readErr)
			onTrackCalled.Store(true)
		})

		vp8WriterA, err := NewTrackLocalStaticRTP(RTPCodecCapability{MimeType: MimeTypeVP8}, "video", "pion1", WithRTPStreamID(rids[0]))
		assert.NoError(t, err)

		vp8WriterB, err := NewTrackLocalStaticRTP(RTPCodecCapability{MimeType: MimeTypeVP8}, "video", "pion1", WithRTPStreamID(rids[1]))
		assert.NoError(t, err)

		vp8WriterC, err := NewTrackLocalStaticRTP(RTPCodecCapability{MimeType: MimeTypeVP8}, "video", "pion1", WithRTPStreamID(rids[2]))
		assert.NoError(t, err)

		sender, err := offerer.AddTrack(vp8WriterA)
		assert.NoError(t, err)
		assert.NotNil(t, sender)

		assert.NoError(t, sender.AddEncoding(vp8WriterB))
		assert.NoError(t, sender.AddEncoding(vp8WriterC))

		assert.NoError(t, signalPair(offerer, answerer))

		peerConnectionConnected := untilConnectionState(PeerConnectionStateConnected, offerer, answerer)
		<-peerConnectionConnected

		parameters := sender.GetParameters()

		var midID, ridID uint8
		for _, extension := range parameters.HeaderExtensions {
			switch extension.URI {
			case sdp.SDESMidURI:
				midID = uint8(extension.ID) //nolint:gosec // G115
			case sdp.SDESRTPStreamIDURI:
				ridID = uint8(extension.ID) //nolint:gosec // G115
			}
		}
		assert.NotZero(t, midID)
		assert.NotZero(t, ridID)

		ticker := time.NewTicker(time.Millisecond * 20)
		defer ticker.Stop()
		testFinished := make(chan struct{})
		seenOneStream, seenOneStreamCancel := context.WithCancel(context.Background())

		go func() {
			sentOnePacket := false

			senderTrack := vp8WriterA

			for {
				select {
				case <-testFinished:
					return
				case <-ticker.C:
					answerer.dtlsTransport.lock.Lock()
					if len(answerer.dtlsTransport.simulcastStreams) >= 1 {
						seenOneStreamCancel()
					}
					answerer.dtlsTransport.lock.Unlock()

					senderTrack.mu.Lock()

					// We send just one packet with the RID, that's the point of this test
					if !sentOnePacket && len(senderTrack.bindings) > 0 {
						sentOnePacket = true

						header := &rtp.Header{
							Version:     2,
							PayloadType: uint8(senderTrack.bindings[0].payloadType),
							SSRC:        util.RandUint32(),
						}
						header.Extension = true
						header.ExtensionProfile = 0x1000
						assert.NoError(t, header.SetExtension(midID, []byte("0")))
						assert.NoError(t, header.SetExtension(ridID, []byte(ridSelected)))

						_, err = senderTrack.bindings[0].writeStream.WriteRTP(header, []byte{0, 1, 2, 3, 4, 5})
						assert.NoError(t, err)
					}

					senderTrack.mu.Unlock()
				}
			}
		}()

		<-seenOneStream.Done()

		require.Eventually(t, onTrackCalled.Load, time.Second, time.Millisecond)

		closePairNow(t, offerer, answerer)
		close(testFinished)
	})

	// Assert that NonSimulcast Traffic isn't incorrectly broken by the probe
	t.Run("Break NonSimulcast", func(t *testing.T) {
		unhandledSimulcastError := make(chan struct{})

		mediaEngine := &MediaEngine{}
		assert.NoError(t, mediaEngine.RegisterDefaultCodecs())
		assert.NoError(t, ConfigureSimulcastExtensionHeaders(mediaEngine))

		pcOffer, pcAnswer, err := NewAPI(WithSettingEngine(SettingEngine{LoggerFactory: &undeclaredSsrcLoggerFactory{unhandledSimulcastError}}), WithMediaEngine(mediaEngine)).newPair(Configuration{})
		require.NoError(t, err)
		defer closePairNow(t, pcOffer, pcAnswer)

		firstTrack, err := NewTrackLocalStaticRTP(RTPCodecCapability{MimeType: MimeTypeVP8}, "firstTrack", "firstTrack")
		assert.NoError(t, err)

		_, err = pcOffer.AddTrack(firstTrack)
		assert.NoError(t, err)

		secondTrack, err := NewTrackLocalStaticRTP(RTPCodecCapability{MimeType: MimeTypeVP8}, "secondTrack", "secondTrack")
		assert.NoError(t, err)

		_, err = pcOffer.AddTrack(secondTrack)
		assert.NoError(t, err)

		peerConnectionConnected := untilConnectionState(PeerConnectionStateConnected, pcOffer, pcAnswer)
		require.NoError(t, signalPairWithModification(pcOffer, pcAnswer, func(sessionDescription string) (filtered string) {
			firstVideo := false

			scanner := bufio.NewScanner(strings.NewReader(sessionDescription))
			for scanner.Scan() {
				if strings.HasPrefix(scanner.Text(), "m=video") {
					firstVideo = !firstVideo
				}
				// Hide the first track's SSRCs while preserving the offered media sections.
				if firstVideo && strings.HasPrefix(scanner.Text(), "a=ssrc") {
					continue
				}

				filtered += scanner.Text() + "\r\n"
			}

			return
		}))

		<-peerConnectionConnected

		// Padded media must exhaust the probe budget while the SSRC is undeclared.
		for sequenceNumber := range uint16(simulcastProbeCount + 1) {
			require.NoError(t, firstTrack.WriteRTP(&rtp.Packet{
				Header:  rtp.Header{Version: 2, SequenceNumber: sequenceNumber, Padding: true, PaddingSize: 2},
				Payload: []byte{0x00},
			}))
		}
		select {
		case <-unhandledSimulcastError:
		case <-time.After(5 * time.Second):
			require.FailNow(t, "padded media did not exhaust the probe budget")
		}

		trackReceived := make(chan struct{})
		pcAnswer.OnTrack(func(trackRemote *TrackRemote, _ *RTPReceiver) {
			if trackRemote.ID() != firstTrack.ID() {
				return
			}

			_, _, readErr := trackRemote.Read(make([]byte, 1500))
			assert.NoError(t, readErr)
			close(trackReceived)
		})

		require.NoError(t, signalPair(pcOffer, pcAnswer))
		select {
		case <-trackReceived:
		case <-time.After(5 * time.Second):
			require.FailNow(t, "declared track did not receive buffered RTP")
		}
	})
}

// Assert that a track gets every packet, in order, when the simulcast probe
// is still waiting on its SSRC. The probe and the track must not both read it.
func TestPeerConnection_SimulcastProbe_ConcurrentRead(t *testing.T) { //nolint:cyclop
	lim := test.TimeOut(time.Second * 30)
	defer lim.Stop()

	const packetCount = uint16(30)

	mediaEngine := &MediaEngine{}
	require.NoError(t, mediaEngine.RegisterDefaultCodecs())
	require.NoError(t, ConfigureSimulcastExtensionHeaders(mediaEngine))
	pcOffer, pcAnswer, err := NewAPI(WithMediaEngine(mediaEngine)).newPair(Configuration{})
	require.NoError(t, err)
	defer closePairNow(t, pcOffer, pcAnswer)

	// Two sections, so an undeclared SSRC can't be resolved without probing.
	probed, err := NewTrackLocalStaticRTP(RTPCodecCapability{MimeType: MimeTypeVP8}, "probed", "probed")
	require.NoError(t, err)
	_, err = pcOffer.AddTrack(probed)
	require.NoError(t, err)
	other, err := NewTrackLocalStaticRTP(RTPCodecCapability{MimeType: MimeTypeVP8}, "other", "other")
	require.NoError(t, err)
	_, err = pcOffer.AddTrack(other)
	require.NoError(t, err)

	reading := make(chan struct{})
	received := make(chan []uint16, 1)
	pcAnswer.OnTrack(func(track *TrackRemote, _ *RTPReceiver) {
		if track.ID() != probed.ID() {
			return
		}

		close(reading)
		sequenceNumbers := []uint16{}
		for len(sequenceNumbers) < int(packetCount) {
			assert.NoError(t, track.SetReadDeadline(time.Now().Add(2*time.Second)))
			packet, _, readErr := track.ReadRTP()
			if readErr != nil {
				break
			}
			sequenceNumbers = append(sequenceNumbers, packet.SequenceNumber)
		}
		received <- sequenceNumbers
	})

	connected := untilConnectionState(PeerConnectionStateConnected, pcOffer, pcAnswer)
	require.NoError(t, signalPairWithModification(pcOffer, pcAnswer, func(sdp string) string {
		lines, videoSections := []string{}, 0
		for line := range strings.Lines(sdp) {
			if strings.HasPrefix(line, "m=video") {
				videoSections++
			}
			if videoSections != 1 || !strings.HasPrefix(line, "a=ssrc") {
				lines = append(lines, line)
			}
		}

		return strings.Join(lines, "")
	}))
	<-connected

	expected := []uint16{}
	send := func() {
		expected = append(expected, uint16(len(expected)+1)) //nolint:gosec // G115
		assert.NoError(t, probed.WriteRTP(&rtp.Packet{
			Header: rtp.Header{Version: 2, SequenceNumber: expected[len(expected)-1]}, Payload: []byte{0x00},
		}))
		time.Sleep(20 * time.Millisecond)
	}

	// This packet has no MID or RID. The probe peeks it and waits for another.
	send()

	// Declare the SSRC, so the track starts reading while the probe is waiting.
	require.NoError(t, signalPair(pcOffer, pcAnswer))
	select {
	case <-reading:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "OnTrack was not called")
	}
	for len(expected) < int(packetCount) {
		send()
	}

	assert.Equal(t, expected, <-received)
}

// Assert that CreateOffer returns an error for a RTPSender with no codecs
// pion/webrtc#1702
// .
func TestPeerConnection_CreateOffer_NoCodecs(t *testing.T) {
	lim := test.TimeOut(time.Second * 30)
	defer lim.Stop()

	report := test.CheckRoutines(t)
	defer report()

	mediaEngine := &MediaEngine{}

	pc, err := NewAPI(WithMediaEngine(mediaEngine)).NewPeerConnection(Configuration{})
	assert.NoError(t, err)

	track, err := NewTrackLocalStaticRTP(RTPCodecCapability{MimeType: MimeTypeVP8}, "video", "pion")
	assert.NoError(t, err)

	_, err = pc.AddTrack(track)
	assert.NoError(t, err)

	_, err = pc.CreateOffer(nil)
	assert.Equal(t, err, ErrSenderWithNoCodecs)

	assert.NoError(t, pc.Close())
}

// Assert that AddTrack is thread-safe.
func TestPeerConnection_RaceReplaceTrack(t *testing.T) {
	pc, err := NewPeerConnection(Configuration{})
	assert.NoError(t, err)

	addTrack := func() *TrackLocalStaticSample {
		track, err := NewTrackLocalStaticSample(RTPCodecCapability{MimeType: MimeTypeVP8}, "foo", "bar")
		assert.NoError(t, err)
		_, err = pc.AddTrack(track)
		assert.NoError(t, err)

		return track
	}

	for range 10 {
		addTrack()
	}
	for _, tr := range pc.GetTransceivers() {
		assert.NoError(t, pc.RemoveTrack(tr.Sender()))
	}

	var wg sync.WaitGroup
	tracks := make([]*TrackLocalStaticSample, 10)
	wg.Add(10)
	for i := range 10 {
		go func(j int) {
			tracks[j] = addTrack()
			wg.Done()
		}(i)
	}

	wg.Wait()

	for _, track := range tracks {
		have := false
		for _, t := range pc.GetTransceivers() {
			if t.Sender() != nil && t.Sender().Track() == track {
				have = true

				break
			}
		}
		assert.True(t, have, "track was added but not found on senders")
	}

	assert.NoError(t, pc.Close())
}

func TestPeerConnection_Simulcast(t *testing.T) { //nolint:cyclop
	lim := test.TimeOut(time.Second * 30)
	defer lim.Stop()

	report := test.CheckRoutines(t)
	defer report()

	rids := []string{"a", "b", "c"}
	for _, name := range []string{"E2E", "RTCP", "SSRC"} {
		t.Run(name, func(t *testing.T) {
			api := NewAPI()
			if name == "SSRC" {
				mediaEngine := &MediaEngine{}
				registry := &interceptor.Registry{}
				require.NoError(t, mediaEngine.RegisterDefaultCodecs())
				require.NoError(t, ConfigureNack(mediaEngine, registry))
				api = NewAPI(WithMediaEngine(mediaEngine), WithInterceptorRegistry(registry))
			}
			pcOffer, pcAnswer, err := api.newPair(Configuration{})
			require.NoError(t, err)
			defer closePairNow(t, pcOffer, pcAnswer)

			var sender *RTPSender
			var tracks []*TrackLocalStaticRTP
			for _, rid := range rids {
				track, trackErr := NewTrackLocalStaticRTP(RTPCodecCapability{MimeType: MimeTypeVP8}, "video", "stream", WithRTPStreamID(rid))
				require.NoError(t, trackErr)
				if sender == nil {
					sender, err = pcOffer.AddTrack(track)
					require.NoError(t, err)
				} else {
					require.NoError(t, sender.AddEncoding(track))
				}
				tracks = append(tracks, track)
			}

			var midID, ridID uint8
			for _, extension := range sender.GetParameters().HeaderExtensions {
				switch extension.URI {
				case sdp.SDESMidURI:
					midID = uint8(extension.ID) //nolint:gosec // G115
				case sdp.SDESRTPStreamIDURI:
					ridID = uint8(extension.ID) //nolint:gosec // G115
				}
			}

			switch name {
			case "E2E":
				assert.NotZero(t, midID)
				assert.NotZero(t, ridID)
				var ridMapLock sync.RWMutex
				ridMap := map[string]int{}

				assertRidCorrect := func(t *testing.T) {
					t.Helper()

					ridMapLock.Lock()
					defer ridMapLock.Unlock()

					for _, rid := range rids {
						assert.Equal(t, ridMap[rid], 1)
					}
					assert.Equal(t, len(ridMap), 3)
				}

				var packetsRead atomic.Int32
				ridsFullfilled := func() bool { return packetsRead.Load() == 3 }
				tracksReady, tracksReadyCancel := context.WithCancel(t.Context())
				defer tracksReadyCancel()

				pcAnswer.OnTrack(func(trackRemote *TrackRemote, _ *RTPReceiver) {
					assert.Zero(t, trackRemote.SSRC())
					assert.Zero(t, trackRemote.PayloadType())
					assert.Empty(t, trackRemote.Codec())
					assert.NoError(t, trackRemote.SetReadDeadline(time.Now().Add(10*time.Second)))
					ridMapLock.Lock()
					ridMap[trackRemote.RID()]++
					if len(ridMap) == len(rids) {
						tracksReadyCancel()
					}
					ridMapLock.Unlock()

					packet, _, readErr := trackRemote.ReadRTP()
					if !assert.NoError(t, readErr) {
						return
					}
					assert.Equal(t, uint32(trackRemote.SSRC()), packet.SSRC)
					assert.Equal(t, MimeTypeVP8, trackRemote.Codec().MimeType)
					packetsRead.Add(1)
				})

				parameters := sender.GetParameters()
				assert.Equal(t, "a", parameters.Encodings[0].RID)
				assert.Equal(t, "b", parameters.Encodings[1].RID)
				assert.Equal(t, "c", parameters.Encodings[2].RID)

				assert.NoError(t, signalPair(pcOffer, pcAnswer))
				<-tracksReady.Done()

				// Padding-only packets should not exhaust the remaining simulcast probe budget.
				var sequenceNumber uint16
				for sequenceNumber = 0; sequenceNumber < simulcastProbeCount+10; sequenceNumber++ {
					time.Sleep(20 * time.Millisecond)

					for _, track := range tracks {
						pkt := &rtp.Packet{
							Header: rtp.Header{
								Version:        2,
								SequenceNumber: sequenceNumber,
								PayloadType:    96,
								Padding:        sequenceNumber >= simulcastProbeCount-1,
							},
							Payload: []byte{0x00, 0x02},
						}

						assert.NoError(t, track.WriteRTP(pkt))
					}
				}
				assert.False(t, ridsFullfilled(), "Simulcast probe should not be fulfilled by padding only packets")

				for ; !ridsFullfilled(); sequenceNumber++ {
					time.Sleep(20 * time.Millisecond)

					for _, track := range tracks {
						pkt := &rtp.Packet{
							Header: rtp.Header{
								Version:        2,
								SequenceNumber: sequenceNumber,
								PayloadType:    96,
							},
							Payload: []byte{0x00},
						}
						assert.NoError(t, pkt.Header.SetExtension(midID, []byte("0")))
						assert.NoError(t, pkt.Header.SetExtension(ridID, []byte(track.RID())))

						assert.NoError(t, track.WriteRTP(pkt))
					}
				}

				assertRidCorrect(t)
			case "RTCP":
				assert.NotZero(t, midID)
				assert.NotZero(t, ridID)
				rtcpCounter := uint64(0)
				pcAnswer.OnTrack(func(trackRemote *TrackRemote, receiver *RTPReceiver) {
					assert.NoError(t, receiver.SetReadDeadlineSimulcast(time.Now().Add(10*time.Second), trackRemote.RID()))
					_, _, simulcastReadErr := receiver.ReadSimulcastRTCP(trackRemote.RID())
					assert.NoError(t, simulcastReadErr)
					atomic.AddUint64(&rtcpCounter, 1)
				})

				assert.NoError(t, signalPair(pcOffer, pcAnswer))

				for sequenceNumber := uint16(0); atomic.LoadUint64(&rtcpCounter) < 3; sequenceNumber++ {
					time.Sleep(20 * time.Millisecond)

					for _, track := range tracks {
						pkt := &rtp.Packet{
							Header: rtp.Header{
								Version:        2,
								SequenceNumber: sequenceNumber,
								PayloadType:    96,
							},
							Payload: []byte{0x00},
						}
						assert.NoError(t, pkt.Header.SetExtension(midID, []byte("0")))
						assert.NoError(t, pkt.Header.SetExtension(ridID, []byte(track.RID())))

						assert.NoError(t, track.WriteRTP(pkt))
					}
				}
			case "SSRC":
				received := make(chan *TrackRemote, len(tracks))
				pcAnswer.OnTrack(func(track *TrackRemote, _ *RTPReceiver) { received <- track })
				connected := untilConnectionState(PeerConnectionStateConnected, pcOffer, pcAnswer)
				for _, layerCount := range []int{2, 3} {
					encodings := sender.GetParameters().Encodings[:layerCount]
					sequenceNumber := uint16(layerCount) //nolint:gosec // G115
					group := []string{"SIM"}
					for _, encoding := range encodings {
						group = append(group, fmt.Sprint(encoding.SSRC))
					}
					require.NoError(t, signalPairWithModification(pcOffer, pcAnswer, func(raw string) string {
						description := &sdp.SessionDescription{}
						require.NoError(t, description.Unmarshal([]byte(raw)))
						for _, media := range description.MediaDescriptions {
							if media.MediaName.Media != RTPCodecTypeVideo.String() {
								continue
							}
							media.Attributes = slices.DeleteFunc(media.Attributes, func(attr sdp.Attribute) bool {
								return attr.Key == "rid" || attr.Key == "simulcast" || attr.Key == "msid" ||
									(attr.Key == "ssrc" && strings.Contains(attr.Value, "msid:"))
							})
							media.Attributes = append([]sdp.Attribute{{Key: "ssrc-group", Value: strings.Join(group, " ")}}, media.Attributes...)
							media.WithValueAttribute("msid", "stream video")
						}
						encoded, marshalErr := description.Marshal()
						require.NoError(t, marshalErr)

						return string(encoded)
					}))
					<-connected

					for _, track := range tracks[:layerCount] {
						require.NoError(t, track.WriteRTP(&rtp.Packet{Header: rtp.Header{Version: 2, SequenceNumber: sequenceNumber}, Payload: []byte("video")}))
					}

					receivers := pcAnswer.GetReceivers()
					require.Len(t, receivers, 1)
					receiver := receivers[0]
					seen := map[SSRC]bool{}
					for range encodings {
						var track *TrackRemote
						select {
						case track = <-received:
						case <-time.After(5 * time.Second):
							require.FailNow(t, "missing simulcast layer")
						}
						require.False(t, seen[track.SSRC()], "duplicate layer")
						seen[track.SSRC()] = true
						pos := slices.IndexFunc(encodings, func(encoding RTPEncodingParameters) bool {
							return encoding.SSRC == track.SSRC()
						})
						require.NotEqual(t, -1, pos)
						require.Equal(t, encodings[pos].RTX.SSRC, track.RtxSSRC())
						require.Empty(t, track.RID())
						require.Equal(t, "video", track.ID())
						require.Equal(t, "stream", track.StreamID())
						require.NoError(t, track.SetReadDeadline(time.Now().Add(time.Second)))
						packet, _, readErr := track.ReadRTP()
						require.NoError(t, readErr)
						require.Equal(t, uint32(track.SSRC()), packet.SSRC)
						require.Equal(t, []byte("video"), packet.Payload)
						require.NoError(t, pcAnswer.WriteRTCP([]rtcp.Packet{&rtcp.TransportLayerNack{MediaSSRC: uint32(track.SSRC()), Nacks: []rtcp.NackPair{{PacketID: sequenceNumber}}}}))
						require.NoError(t, sender.SetReadDeadlineSimulcast(time.Now().Add(time.Second), encodings[pos].RID))
						_, _, readErr = sender.ReadSimulcastRTCP(encodings[pos].RID)
						require.NoError(t, readErr)
						repaired, attributes, readErr := track.ReadRTP()
						require.NoError(t, readErr)
						require.Equal(t, packet, repaired)
						require.Equal(t, uint32(track.RtxSSRC()), attributes.Get(AttributeRtxSsrc))
					}

					for _, encoding := range encodings {
						require.True(t, seen[encoding.SSRC])
						report := &rtcp.SenderReport{SSRC: uint32(encoding.SSRC), PacketCount: 123}
						require.NoError(t, pcOffer.WriteRTCP([]rtcp.Packet{report}))
						require.NoError(t, receiver.SetReadDeadlineSimulcastSSRC(time.Now().Add(time.Second), encoding.SSRC))
						packets, _, readErr := receiver.ReadSimulcastSSRCRTCP(encoding.SSRC)
						require.NoError(t, readErr)
						require.Equal(t, []rtcp.Packet{report}, packets)

						require.NoError(t, receiver.SetReadDeadlineSimulcastSSRC(time.Now(), encoding.SSRC))
						_, _, readErr = receiver.ReadSimulcastSSRC(make([]byte, 1500), encoding.SSRC)
						require.Error(t, readErr)
					}
					require.Error(t, receiver.SetReadDeadlineSimulcastSSRC(time.Now(), 0))
					_, _, err = receiver.ReadSimulcastSSRCRTCP(0)
					require.Error(t, err)
				}
			}
		})
	}
}

type simulcastTestTrackLocal struct {
	*TrackLocalStaticRTP
}

// don't use ssrc&payload in bindings to let the test write different stream packets.
func (s *simulcastTestTrackLocal) WriteRTP(pkt *rtp.Packet) error {
	packet := getPacketAllocationFromPool()

	defer resetPacketPoolAllocation(packet)

	*packet = *pkt

	s.mu.RLock()
	defer s.mu.RUnlock()

	writeErrs := []error{}

	for _, b := range s.bindings {
		if _, err := b.writeStream.WriteRTP(&packet.Header, packet.Payload); err != nil {
			writeErrs = append(writeErrs, err)
		}
	}

	return errors.Join(writeErrs...)
}

func TestPeerConnection_RIDSetRTX(t *testing.T) { //nolint:cyclop
	for _, primaryFirst := range []bool{true, false} {
		name := "RTX first"
		if primaryFirst {
			name = "primary first"
		}
		t.Run(name, func(t *testing.T) {
			lim := test.TimeOut(time.Second * 30)
			defer lim.Stop()

			report := test.CheckRoutines(t)
			defer report()

			mediaEngine := &MediaEngine{}
			require.NoError(t, mediaEngine.RegisterDefaultCodecs())
			require.NoError(t, ConfigureSimulcastExtensionHeaders(mediaEngine))
			ir := &interceptor.Registry{}
			require.NoError(t, ConfigureNack(mediaEngine, ir))
			ir.Add(&mock_interceptor.Factory{NewInterceptorFn: func(string) (interceptor.Interceptor, error) {
				return &mock_interceptor.Interceptor{BindRemoteStreamFn: func(info *interceptor.StreamInfo, next interceptor.RTPProcessor) interceptor.RTPProcessor {
					return interceptor.RTPProcessorFunc(func(b []byte, attributes interceptor.Attributes) error {
						var header rtp.Header
						_, readErr := header.Unmarshal(b)
						assert.NoError(t, readErr)
						assert.Equal(t, info.SSRC, header.SSRC)
						if attributes == nil {
							attributes = make(interceptor.Attributes)
						}
						attributes.Set("interceptor_ssrc", header.SSRC)

						// Interceptors may forward a packet in their own buffer.
						return next.Process(slices.Clone(b), attributes)
					})
				}}, nil
			}})
			api := NewAPI(WithMediaEngine(mediaEngine), WithInterceptorRegistry(ir))
			pcOffer, pcAnswer, err := api.newPair(Configuration{})
			require.NoError(t, err)
			defer closePairNow(t, pcOffer, pcAnswer)

			const rid = "a"
			primaryTrack, err := NewTrackLocalStaticRTP(RTPCodecCapability{MimeType: MimeTypeVP8}, "video", "pion", WithRTPStreamID(rid))
			require.NoError(t, err)
			secondTrack, err := NewTrackLocalStaticRTP(RTPCodecCapability{MimeType: MimeTypeVP8}, "video", "pion", WithRTPStreamID("b"))
			require.NoError(t, err)
			writer := &simulcastTestTrackLocal{primaryTrack}
			sender, err := pcOffer.AddTrack(writer)
			require.NoError(t, err)
			require.NoError(t, sender.AddEncoding(&simulcastTestTrackLocal{secondTrack}))

			tracks := make(chan *TrackRemote, 1)
			pcAnswer.OnTrack(func(track *TrackRemote, _ *RTPReceiver) {
				if track.RID() == rid {
					tracks <- track
				}
			})

			connected := untilConnectionState(PeerConnectionStateConnected, pcOffer, pcAnswer)
			require.NoError(t, signalPairWithModification(pcOffer, pcAnswer, func(raw string) string {
				lines := strings.Split(raw, "\r\n")
				filtered := lines[:0]
				for _, line := range lines {
					if strings.HasPrefix(line, "a=ssrc") || strings.HasPrefix(line, "a=rtcp-fb:97") {
						continue
					}
					filtered = append(filtered, line)
				}

				return strings.Join(filtered, "\r\n")
			}))
			<-connected

			parameters := sender.GetParameters()
			var midID, ridID, rsidID uint8
			for _, extension := range parameters.HeaderExtensions {
				switch extension.URI {
				case sdp.SDESMidURI:
					midID = uint8(extension.ID) //nolint:gosec // G115
				case sdp.SDESRTPStreamIDURI:
					ridID = uint8(extension.ID) //nolint:gosec // G115
				case sdp.SDESRepairRTPStreamIDURI:
					rsidID = uint8(extension.ID) //nolint:gosec // G115
				}
			}
			require.NotZero(t, midID)
			require.NotZero(t, ridID)
			require.NotZero(t, rsidID)
			mid := sender.rtpTransceiver.Mid()
			require.NotEmpty(t, mid)

			receivers := pcAnswer.GetReceivers()
			require.Len(t, receivers, 1)
			receiver := receivers[0]
			type repairState struct {
				found, primaryBound, repairBound bool
				associated                       bool
			}
			snapshot := func() repairState {
				receiver.mu.RLock()
				defer receiver.mu.RUnlock()
				for i := range receiver.tracks {
					if receiver.tracks[i].track.RID() != rid {
						continue
					}

					return repairState{
						found:        true,
						primaryBound: receiver.tracks[i].streamInfo != nil,
						repairBound:  receiver.tracks[i].repairStreamInfo != nil,
						associated:   receiver.tracks[i].rtpReader != nil && receiver.tracks[i].rtpReader.repair.Load() != nil,
					}
				}

				return repairState{}
			}

			var sequenceNumber uint16
			send := func(repair bool) error {
				sequenceNumber++
				header := rtp.Header{
					Version:        2,
					SequenceNumber: sequenceNumber,
					PayloadType:    96,
					SSRC:           1111,
				}
				payload := []byte{0xAA}
				if repair {
					header.PayloadType = 97
					header.SSRC = 2222
					payload = []byte{0, 1, 0xAA}
				}
				if err := header.SetExtension(midID, []byte(mid)); err != nil {
					return err
				}
				if repair {
					if err := header.SetExtension(rsidID, []byte(rid)); err != nil {
						return err
					}
				} else if err := header.SetExtension(ridID, []byte(rid)); err != nil {
					return err
				}

				return writer.WriteRTP(&rtp.Packet{Header: header, Payload: payload})
			}
			sendUntil := func(repair bool, ready func(repairState) bool) {
				t.Helper()
				require.EventuallyWithT(t, func(c *assert.CollectT) {
					state := snapshot()
					if assert.True(c, ready(state), "waiting for RID/RSID binding: %+v", state) {
						return
					}
					assert.NoError(c, send(repair))
				}, 5*time.Second, 20*time.Millisecond)
			}

			firstIsRepair := !primaryFirst
			sendUntil(firstIsRepair, func(state repairState) bool {
				if primaryFirst {
					return state.primaryBound
				}

				return state.repairBound
			})
			firstState := snapshot()
			require.True(t, firstState.found)
			assert.False(t, firstState.associated)
			sendUntil(primaryFirst, func(state repairState) bool {
				return state.primaryBound && state.repairBound && state.associated
			})
			track := <-tracks
			require.NoError(t, track.SetReadDeadline(time.Now().Add(time.Second)))
			require.NoError(t, send(true))
			for {
				packet, attributes, readErr := track.ReadRTP()
				require.NoError(t, readErr)
				if attributes.Get(AttributeRtxSsrc) == uint32(2222) {
					assert.Equal(t, uint32(1111), attributes.Get("interceptor_ssrc"), "recovered RTX is reinjected into the primary chain")
					assert.Equal(t, uint32(1111), packet.SSRC)
					assert.Equal(t, uint8(96), packet.PayloadType)
					assert.Equal(t, uint16(1), packet.SequenceNumber)
					assert.Equal(t, []byte{0xAA}, packet.Payload)

					break
				}
			}
			// Drain queued packets, then block with no more primary RTP coming.
			require.NoError(t, track.SetReadDeadline(time.Now().Add(50*time.Millisecond)))
			for {
				_, _, readErr := track.ReadRTP()
				if readErr != nil {
					var timeout net.Error
					require.ErrorAs(t, readErr, &timeout)
					require.True(t, timeout.Timeout())

					break
				}
			}
			require.NoError(t, track.SetReadDeadline(time.Now().Add(time.Second)))
			started, done := make(chan struct{}), make(chan struct{})
			go func() {
				defer close(done)
				close(started)
				packet, attributes, readErr := track.ReadRTP()
				if assert.NoError(t, readErr) {
					assert.Equal(t, uint16(1), packet.SequenceNumber)
					assert.Equal(t, uint32(2222), attributes.Get(AttributeRtxSsrc))
					assert.Equal(t, uint32(1111), attributes.Get("interceptor_ssrc"), "recovered RTX is reinjected into the primary chain")
				}
			}()
			<-started
			require.NoError(t, send(true))
			<-done
		})
	}
}

func TestPeerConnection_Simulcast_RTX(t *testing.T) { //nolint:cyclop
	lim := test.TimeOut(time.Second * 30)
	defer lim.Stop()

	report := test.CheckRoutines(t)
	defer report()

	rids := []string{"a", "b"}
	pcOffer, pcAnswer, err := newPair()
	assert.NoError(t, err)

	vp8WriterAStatic, err := NewTrackLocalStaticRTP(RTPCodecCapability{MimeType: MimeTypeVP8}, "video", "pion2", WithRTPStreamID(rids[0]))
	assert.NoError(t, err)

	vp8WriterBStatic, err := NewTrackLocalStaticRTP(RTPCodecCapability{MimeType: MimeTypeVP8}, "video", "pion2", WithRTPStreamID(rids[1]))
	assert.NoError(t, err)

	vp8WriterA, vp8WriterB := &simulcastTestTrackLocal{vp8WriterAStatic}, &simulcastTestTrackLocal{vp8WriterBStatic}

	sender, err := pcOffer.AddTrack(vp8WriterA)
	assert.NoError(t, err)
	assert.NotNil(t, sender)

	assert.NoError(t, sender.AddEncoding(vp8WriterB))

	var ridMapLock sync.RWMutex
	ridMap := map[string]int{}

	assertRidCorrect := func(t *testing.T) {
		t.Helper()

		ridMapLock.Lock()
		defer ridMapLock.Unlock()

		for _, rid := range rids {
			assert.Equal(t, ridMap[rid], 1)
		}
		assert.Equal(t, len(ridMap), 2)
	}

	var streamsRead atomic.Int32
	ridsFullfilled := func() bool { return streamsRead.Load() == 2 }

	var rtxPacketRead atomic.Int32
	var wg sync.WaitGroup
	wg.Add(2)

	pcAnswer.OnTrack(func(trackRemote *TrackRemote, _ *RTPReceiver) {
		ridMapLock.Lock()
		ridMap[trackRemote.RID()] = ridMap[trackRemote.RID()] + 1
		ridMapLock.Unlock()

		defer wg.Done()

		firstPacket := true
		for {
			_, attr, rerr := trackRemote.ReadRTP()
			if rerr != nil {
				break
			}
			if firstPacket {
				streamsRead.Add(1)
				firstPacket = false
			}
			if pt, ok := attr.Get(AttributeRtxPayloadType).(byte); ok {
				if pt == 97 {
					rtxPacketRead.Add(1)
				}
			}
		}
	})

	parameters := sender.GetParameters()
	assert.Equal(t, "a", parameters.Encodings[0].RID)
	assert.Equal(t, "b", parameters.Encodings[1].RID)

	var midID, ridID, rsid uint8
	for _, extension := range parameters.HeaderExtensions {
		switch extension.URI {
		case sdp.SDESMidURI:
			midID = uint8(extension.ID) //nolint:gosec // G115
		case sdp.SDESRTPStreamIDURI:
			ridID = uint8(extension.ID) //nolint:gosec // G115
		case sdp.SDESRepairRTPStreamIDURI:
			rsid = uint8(extension.ID) //nolint:gosec // G115
		}
	}
	assert.NotZero(t, midID)
	assert.NotZero(t, ridID)
	assert.NotZero(t, rsid)

	assert.NoError(t, signalPairWithModification(pcOffer, pcAnswer, func(sdp string) string {
		// Original chrome sdp contains no ssrc info https://pastebin.com/raw/JTjX6zg6
		re := regexp.MustCompile("(?m)[\r\n]+^.*a=ssrc.*$")
		res := re.ReplaceAllString(sdp, "")

		return res
	}))

	// padding only packets should not affect simulcast probe
	var sequenceNumber uint16
	for sequenceNumber = 0; sequenceNumber < simulcastProbeCount+10; sequenceNumber++ {
		time.Sleep(20 * time.Millisecond)

		for i, track := range []*simulcastTestTrackLocal{vp8WriterA, vp8WriterB} {
			pkt := &rtp.Packet{
				Header: rtp.Header{
					Version:        2,
					SequenceNumber: sequenceNumber,
					PayloadType:    96,
					Padding:        true,
					SSRC:           uint32(i + 1), //nolint:gosec // G115
				},
				Payload: []byte{0x00, 0x02},
			}

			assert.NoError(t, track.WriteRTP(pkt))
		}
	}
	assert.False(t, ridsFullfilled(), "Simulcast probe should not be fulfilled by padding only packets")

	for ; !ridsFullfilled(); sequenceNumber++ {
		time.Sleep(20 * time.Millisecond)

		for i, track := range []*simulcastTestTrackLocal{vp8WriterA, vp8WriterB} {
			pkt := &rtp.Packet{
				Header: rtp.Header{
					Version:        2,
					SequenceNumber: sequenceNumber,
					PayloadType:    96,
					SSRC:           uint32(i + 1), //nolint:gosec // G115
				},
				Payload: []byte{0x00},
			}
			assert.NoError(t, pkt.Header.SetExtension(midID, []byte("0")))
			assert.NoError(t, pkt.Header.SetExtension(ridID, []byte(track.RID())))

			assert.NoError(t, track.WriteRTP(pkt))
		}
	}

	assertRidCorrect(t)

	for range simulcastProbeCount + 10 {
		sequenceNumber++
		time.Sleep(10 * time.Millisecond)

		for j, track := range []*simulcastTestTrackLocal{vp8WriterA, vp8WriterB} {
			pkt := &rtp.Packet{
				Header: rtp.Header{
					Version:        2,
					SequenceNumber: sequenceNumber,
					PayloadType:    97,
					SSRC:           uint32(100 + j), //nolint:gosec // G115
				},
				Payload: []byte{0x00, 0x00, 0x00, 0x00, 0x00},
			}
			assert.NoError(t, pkt.Header.SetExtension(midID, []byte("0")))
			assert.NoError(t, pkt.Header.SetExtension(ridID, []byte(track.RID())))
			assert.NoError(t, pkt.Header.SetExtension(rsid, []byte(track.RID())))

			assert.NoError(t, track.WriteRTP(pkt))
		}
	}

	for ; rtxPacketRead.Load() == 0; sequenceNumber++ {
		time.Sleep(20 * time.Millisecond)

		for i, track := range []*simulcastTestTrackLocal{vp8WriterA, vp8WriterB} {
			pkt := &rtp.Packet{
				Header: rtp.Header{
					Version:        2,
					SequenceNumber: sequenceNumber,
					PayloadType:    96,
					SSRC:           uint32(i + 1), //nolint:gosec // G115
				},
				Payload: []byte{0x00},
			}
			assert.NoError(t, pkt.Header.SetExtension(midID, []byte("0")))
			assert.NoError(t, pkt.Header.SetExtension(ridID, []byte(track.RID())))

			assert.NoError(t, track.WriteRTP(pkt))
		}
	}

	closePairNow(t, pcOffer, pcAnswer)

	wg.Wait()

	assert.Greater(t, rtxPacketRead.Load(), int32(0), "no rtx packet read")
}

func TestPeerConnection_Simulcast_LateRIDRSIDAfterReceiverClosed(t *testing.T) { //nolint:cyclop
	lim := test.TimeOut(time.Second * 30)
	defer lim.Stop()

	report := test.CheckRoutines(t)
	defer report()

	rids := []string{"a", "b"}
	pcOffer, pcAnswer, err := newPair()
	require.NoError(t, err)
	defer closePairNow(t, pcOffer, pcAnswer)

	vp8WriterAStatic, err := NewTrackLocalStaticRTP(RTPCodecCapability{MimeType: MimeTypeVP8}, "video", "pion2", WithRTPStreamID(rids[0]))
	require.NoError(t, err)

	vp8WriterBStatic, err := NewTrackLocalStaticRTP(RTPCodecCapability{MimeType: MimeTypeVP8}, "video", "pion2", WithRTPStreamID(rids[1]))
	require.NoError(t, err)

	vp8WriterA, vp8WriterB := &simulcastTestTrackLocal{vp8WriterAStatic}, &simulcastTestTrackLocal{vp8WriterBStatic}

	sender, err := pcOffer.AddTrack(vp8WriterA)
	require.NoError(t, err)
	require.NotNil(t, sender)
	require.NoError(t, sender.AddEncoding(vp8WriterB))

	receiverStopped := make(chan struct{})
	var stopOnce sync.Once
	var receiverOnce sync.Once
	var answerReceiver *RTPReceiver
	ridMap := map[string]struct{}{}
	var ridMu sync.Mutex

	pcAnswer.OnTrack(func(trackRemote *TrackRemote, receiver *RTPReceiver) {
		_, _, readErr := trackRemote.ReadRTP()
		if !assert.NoError(t, readErr) {
			return
		}

		receiverOnce.Do(func() {
			answerReceiver = receiver
		})

		ridMu.Lock()
		ridMap[trackRemote.RID()] = struct{}{}
		ready := len(ridMap) == len(rids)
		ridMu.Unlock()

		if ready {
			stopOnce.Do(func() {
				assert.NoError(t, receiver.Stop())
				close(receiverStopped)
			})
		}
	})

	parameters := sender.GetParameters()
	var midID, ridID, rsidID uint8
	for _, extension := range parameters.HeaderExtensions {
		switch extension.URI {
		case sdp.SDESMidURI:
			midID = uint8(extension.ID) //nolint:gosec // G115
		case sdp.SDESRTPStreamIDURI:
			ridID = uint8(extension.ID) //nolint:gosec // G115
		case sdp.SDESRepairRTPStreamIDURI:
			rsidID = uint8(extension.ID) //nolint:gosec // G115
		}
	}
	require.NotZero(t, midID)
	require.NotZero(t, ridID)
	require.NotZero(t, rsidID)

	require.NoError(t, signalPairWithModification(pcOffer, pcAnswer, func(sdp string) string {
		re := regexp.MustCompile("(?m)[\r\n]+^.*a=ssrc.*$")

		return re.ReplaceAllString(sdp, "")
	}))

	sequenceNumber := uint16(0)
	deadline := time.Now().Add(10 * time.Second)

sendRIDs:
	for {
		assert.False(t, time.Now().After(deadline), "timed out waiting for receiver to stop")

		for i, track := range []*simulcastTestTrackLocal{vp8WriterA, vp8WriterB} {
			sequenceNumber++
			pkt := &rtp.Packet{
				Header: rtp.Header{
					Version:        2,
					SequenceNumber: sequenceNumber,
					PayloadType:    96,
					SSRC:           uint32(i + 1), //nolint:gosec // G115
				},
				Payload: []byte{0x00},
			}
			require.NoError(t, pkt.Header.SetExtension(midID, []byte("0")))
			require.NoError(t, pkt.Header.SetExtension(ridID, []byte(track.RID())))
			require.NoError(t, track.WriteRTP(pkt))
		}

		select {
		case <-receiverStopped:
			break sendRIDs
		default:
			time.Sleep(20 * time.Millisecond)
		}
	}

	assert.NotNil(t, answerReceiver, "expected receiver to be set")

	assertNoRepairStreams := func() {
		answerReceiver.mu.RLock()
		defer answerReceiver.mu.RUnlock()

		for _, track := range answerReceiver.tracks {
			assert.Nil(t, track.repairReader, "expected repair stream to be nil")
		}
	}

	assertNoRepairStreams()

	for i := range 50 {
		sequenceNumber++
		pkt := &rtp.Packet{
			Header: rtp.Header{
				Version:        2,
				SequenceNumber: sequenceNumber,
				PayloadType:    96,
				SSRC:           uint32(1000 + i), //nolint:gosec // G115
			},
			Payload: []byte{0x00},
		}
		require.NoError(t, pkt.Header.SetExtension(midID, []byte("0")))
		require.NoError(t, pkt.Header.SetExtension(ridID, []byte(vp8WriterA.RID())))
		require.NoError(t, vp8WriterA.WriteRTP(pkt))
	}

	for i := range 50 {
		sequenceNumber++
		pkt := &rtp.Packet{
			Header: rtp.Header{
				Version:        2,
				SequenceNumber: sequenceNumber,
				PayloadType:    97,
				SSRC:           uint32(2000 + i), //nolint:gosec // G115
			},
			Payload: []byte{0x00, 0x00, 0x00, 0x00, 0x00},
		}
		require.NoError(t, pkt.Header.SetExtension(midID, []byte("0")))
		require.NoError(t, pkt.Header.SetExtension(ridID, []byte(vp8WriterA.RID())))
		require.NoError(t, pkt.Header.SetExtension(rsidID, []byte(vp8WriterA.RID())))
		require.NoError(t, vp8WriterA.WriteRTP(pkt))
	}

	for range 10 {
		assertNoRepairStreams()
		time.Sleep(100 * time.Millisecond)
	}
}

// Everytime we receive a new SSRC we probe it and try to determine the proper way to handle it.
// In most cases a Track explicitly declares a SSRC and a OnTrack is fired. In two cases we don't
// know the SSRC ahead of time
// * Undeclared SSRC in a single media section (https://github.com/pion/webrtc/issues/880)
// * Simulcast
//
// The Undeclared SSRC processing code would run before Simulcast. If a Simulcast Offer/Answer only
// contained one Media Section we would never fire the OnTrack. We would assume it was a failed
// Undeclared SSRC processing. This test asserts that we properly handled this.
func TestPeerConnection_Simulcast_NoDataChannel(t *testing.T) {
	lim := test.TimeOut(time.Second * 30)
	defer lim.Stop()

	report := test.CheckRoutines(t)
	defer report()

	pcSender, pcReceiver, err := newPair()
	assert.NoError(t, err)

	var wg sync.WaitGroup
	wg.Add(4)

	var connectionWg sync.WaitGroup
	connectionWg.Add(2)

	connectionStateChangeHandler := func(state PeerConnectionState) {
		if state == PeerConnectionStateConnected {
			connectionWg.Done()
		}
	}

	pcSender.OnConnectionStateChange(connectionStateChangeHandler)
	pcReceiver.OnConnectionStateChange(connectionStateChangeHandler)

	pcReceiver.OnTrack(func(*TrackRemote, *RTPReceiver) {
		defer wg.Done()
	})

	go func() {
		defer wg.Done()
		vp8WriterA, err := NewTrackLocalStaticRTP(RTPCodecCapability{MimeType: MimeTypeVP8}, "video", "pion", WithRTPStreamID("a"))
		assert.NoError(t, err)

		sender, err := pcSender.AddTrack(vp8WriterA)
		assert.NoError(t, err)
		assert.NotNil(t, sender)

		vp8WriterB, err := NewTrackLocalStaticRTP(RTPCodecCapability{MimeType: MimeTypeVP8}, "video", "pion", WithRTPStreamID("b"))
		assert.NoError(t, err)
		err = sender.AddEncoding(vp8WriterB)
		assert.NoError(t, err)

		vp8WriterC, err := NewTrackLocalStaticRTP(RTPCodecCapability{MimeType: MimeTypeVP8}, "video", "pion", WithRTPStreamID("c"))
		assert.NoError(t, err)
		err = sender.AddEncoding(vp8WriterC)
		assert.NoError(t, err)

		parameters := sender.GetParameters()
		var midID, ridID, rsidID uint8
		for _, extension := range parameters.HeaderExtensions {
			switch extension.URI {
			case sdp.SDESMidURI:
				midID = uint8(extension.ID) //nolint:gosec // G115
			case sdp.SDESRTPStreamIDURI:
				ridID = uint8(extension.ID) //nolint:gosec // G115
			case sdp.SDESRepairRTPStreamIDURI:
				rsidID = uint8(extension.ID) //nolint:gosec // G115
			}
		}
		assert.NotZero(t, midID)
		assert.NotZero(t, ridID)
		assert.NotZero(t, rsidID)

		// signaling
		offerSDP, err := pcSender.CreateOffer(nil)
		assert.NoError(t, err)
		err = pcSender.SetLocalDescription(offerSDP)
		assert.NoError(t, err)

		err = pcReceiver.SetRemoteDescription(offerSDP)
		assert.NoError(t, err)
		answerSDP, err := pcReceiver.CreateAnswer(nil)
		assert.NoError(t, err)

		answerGatheringComplete := GatheringCompletePromise(pcReceiver)
		err = pcReceiver.SetLocalDescription(answerSDP)
		assert.NoError(t, err)
		<-answerGatheringComplete

		assert.NoError(t, pcSender.SetRemoteDescription(*pcReceiver.LocalDescription()))

		connectionWg.Wait()

		var seqNo uint16
		for range 100 {
			pkt := &rtp.Packet{
				Header: rtp.Header{
					Version:        2,
					SequenceNumber: seqNo,
					PayloadType:    96,
				},
				Payload: []byte{0x00, 0x00},
			}

			assert.NoError(t, pkt.SetExtension(ridID, []byte("a")))
			assert.NoError(t, pkt.SetExtension(midID, []byte(sender.rtpTransceiver.Mid())))
			assert.NoError(t, vp8WriterA.WriteRTP(pkt))

			assert.NoError(t, pkt.SetExtension(ridID, []byte("b")))
			assert.NoError(t, pkt.SetExtension(midID, []byte(sender.rtpTransceiver.Mid())))
			assert.NoError(t, vp8WriterB.WriteRTP(pkt))

			assert.NoError(t, pkt.SetExtension(ridID, []byte("c")))
			assert.NoError(t, pkt.SetExtension(midID, []byte(sender.rtpTransceiver.Mid())))
			assert.NoError(t, vp8WriterC.WriteRTP(pkt))

			seqNo++
		}
	}()

	wg.Wait()

	closePairNow(t, pcSender, pcReceiver)
}

// Check that PayloadType of 0 is handled correctly. At one point
// we incorrectly assumed 0 meant an invalid stream and wouldn't update things
// properly.
func TestPeerConnection_Zero_PayloadType(t *testing.T) {
	lim := test.TimeOut(time.Second * 5)
	defer lim.Stop()

	report := test.CheckRoutines(t)
	defer report()

	pcOffer, pcAnswer, err := newPair()
	require.NoError(t, err)

	audioTrack, err := NewTrackLocalStaticSample(RTPCodecCapability{MimeType: MimeTypePCMU}, "audio", "audio")
	require.NoError(t, err)

	_, err = pcOffer.AddTrack(audioTrack)
	require.NoError(t, err)

	trackFired := make(chan struct{})

	pcAnswer.OnTrack(func(track *TrackRemote, _ *RTPReceiver) {
		_, _, readErr := track.ReadRTP()
		require.NoError(t, readErr)
		require.Equal(t, track.Codec().MimeType, MimeTypePCMU)
		close(trackFired)
	})

	assert.NoError(t, signalPair(pcOffer, pcAnswer))

	func() {
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()

		for {
			select {
			case <-trackFired:
				return
			case <-ticker.C:
				if routineErr := audioTrack.WriteSample(media.Sample{Data: []byte{0x00}, Duration: time.Second}); routineErr != nil {
					//nolint:forbidigo // not a test failure
					fmt.Println(routineErr)
				}
			}
		}
	}()

	closePairNow(t, pcOffer, pcAnswer)
}

// Assert that NACKs work E2E with no extra configuration. If media is sent over a lossy connection
// the user gets retransmitted RTP packets with no extra configuration.
func Test_PeerConnection_RTX_E2E(t *testing.T) { //nolint:cyclop
	defer test.TimeOut(time.Second * 30).Stop()

	pcOffer, pcAnswer, wan := createVNetPair(t, nil)

	track, err := NewTrackLocalStaticSample(RTPCodecCapability{MimeType: MimeTypeVP8}, "track-id", "stream-id")
	assert.NoError(t, err)

	rtpSender, err := pcOffer.AddTrack(track)
	assert.NoError(t, err)

	// Create context for coordinated cleanup
	testCtx := t.Context()

	// RTCP reader with proper cleanup
	go func() {
		rtcpBuf := make([]byte, 1500)
		for {
			select {
			case <-testCtx.Done():
				return
			default:
				if _, _, rtcpErr := rtpSender.Read(rtcpBuf); rtcpErr != nil {
					return
				}
			}
		}
	}()

	rtxSsrc := rtpSender.GetParameters().Encodings[0].RTX.SSRC
	ssrc := rtpSender.GetParameters().Encodings[0].SSRC

	rtxRead, rtxReadCancel := context.WithCancel(context.Background())
	defer rtxReadCancel() // Ensure cleanup even if RTX is never detected

	// Track whether we've seen RTX
	var rtxDetected atomic.Bool

	// OnTrack with proper cleanup
	pcAnswer.OnTrack(func(track *TrackRemote, _ *RTPReceiver) {
		for {
			select {
			case <-testCtx.Done():
				return
			default:
			}

			pkt, attributes, readRTPErr := track.ReadRTP()
			if readRTPErr != nil {
				return
			}

			// Validate packet - fail fast if unexpected
			if !assert.NotNil(t, pkt) {
				return
			}
			if !assert.Equal(t, uint32(ssrc), pkt.SSRC, "Unexpected SSRC") {
				return
			}
			if !assert.Equal(t, uint8(rtpSender.GetParameters().Codecs[0].PayloadType), pkt.PayloadType, "Unexpected payload type") {
				return
			}

			// Check if this is an RTX retransmission
			rtxPayloadType := attributes.Get(AttributeRtxPayloadType)
			rtxSequenceNumber := attributes.Get(AttributeRtxSequenceNumber)
			rtxSSRC := attributes.Get(AttributeRtxSsrc)
			if rtxPayloadType != nil && rtxSequenceNumber != nil && rtxSSRC != nil {
				// Validate RTX attributes
				if !assert.Equal(t, uint8(97), rtxPayloadType, "Unexpected RTX payload type") {
					return
				}
				if !assert.Equal(t, uint32(rtxSsrc), rtxSSRC, "Unexpected RTX SSRC") {
					return
				}

				// RTX detected successfully
				if rtxDetected.CompareAndSwap(false, true) {
					rtxReadCancel()

					return
				}
			}
		}
	})

	// Signal pair first to negotiate codecs
	assert.NoError(t, signalPairWithModification(pcOffer, pcAnswer, func(sdp string) string {
		return strings.ReplaceAll(sdp, "apt=96\r\n", "rtx-time=3000;apt=96\r\n")
	}))

	// Get the negotiated payload type for the media codec
	mediaPayloadType := uint8(rtpSender.GetParameters().Codecs[0].PayloadType)

	// Use deterministic packet dropping: drop every 5th packet (20% loss)
	// This is more realistic and provides faster, more consistent test results
	var packetCount atomic.Uint32
	wan.AddChunkFilter(func(c vnet.Chunk) bool {
		// Only filter RTP packets (not RTCP, STUN, etc)
		h := &rtp.Header{}
		if _, err := h.Unmarshal(c.UserData()); err != nil {
			return true // Not an RTP packet, let it through
		}

		// Drop every 5th media packet to trigger NACK/RTX
		if h.PayloadType == mediaPayloadType {
			count := packetCount.Add(1)
			if count%5 == 0 {
				return false // Drop this packet
			}
		}

		return true
	})

	// Send packets until RTX is detected or timeout
	// With 20% loss, we should see RTX within a few seconds
	rtxTimeout := time.NewTimer(10 * time.Second)
	defer rtxTimeout.Stop()

	func() {
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()

		for {
			select {
			case <-ticker.C:
				writeErr := track.WriteSample(media.Sample{Data: []byte{0x00}, Duration: time.Second})
				assert.NoError(t, writeErr)
			case <-rtxRead.Done():

				return
			case <-rtxTimeout.C:
				assert.Fail(t, "RTX packet not detected within timeout - NACK/RTX mechanism may not be working")

				return
			}
		}
	}()

	// Verify RTX was actually detected
	assert.True(t, rtxDetected.Load(), "RTX packet should have been detected")

	// Close peer connections before stopping the network
	closePairNow(t, pcOffer, pcAnswer)
	assert.NoError(t, wan.Stop())
}

// Assert that we don't drop any packets during the probe.
func TestPeerConnection_Simulcast_Probe_PacketLoss(t *testing.T) { //nolint:cyclop
	lim := test.TimeOut(time.Second * 30)
	defer lim.Stop()

	report := test.CheckRoutines(t)
	defer report()

	const rtpPktCount = 10
	pcOffer, pcAnswer, wan := createVNetPair(t, nil)

	rids := []string{"a", "b", "c"}
	vp8WriterA, err := NewTrackLocalStaticRTP(RTPCodecCapability{MimeType: MimeTypeVP8}, "video", "pion2", WithRTPStreamID(rids[0]))
	assert.NoError(t, err)

	vp8WriterB, err := NewTrackLocalStaticRTP(RTPCodecCapability{MimeType: MimeTypeVP8}, "video", "pion2", WithRTPStreamID(rids[1]))
	assert.NoError(t, err)

	vp8WriterC, err := NewTrackLocalStaticRTP(RTPCodecCapability{MimeType: MimeTypeVP8}, "video", "pion2", WithRTPStreamID(rids[2]))
	assert.NoError(t, err)

	sender, err := pcOffer.AddTrack(vp8WriterA)
	assert.NoError(t, err)
	assert.NotNil(t, sender)

	assert.NoError(t, sender.AddEncoding(vp8WriterB))
	assert.NoError(t, sender.AddEncoding(vp8WriterC))

	expectedBuffer := make([]byte, outboundMTU*rtpPktCount)
	_, err = rand.Read(expectedBuffer)
	assert.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	pcAnswer.OnTrack(func(trackRemote *TrackRemote, _ *RTPReceiver) {
		if trackRemote.RID() != vp8WriterA.RID() {
			return
		}

		actualBuffer := []byte{}

		for range rtpPktCount {
			pkt, _, err := trackRemote.ReadRTP()
			assert.NoError(t, err)

			actualBuffer = append(actualBuffer, pkt.Payload...)
		}

		assert.Equal(t, actualBuffer, expectedBuffer)
		cancel()
	})

	var midID, ridID uint8
	for _, extension := range sender.GetParameters().HeaderExtensions {
		switch extension.URI {
		case sdp.SDESMidURI:
			midID = uint8(extension.ID) //nolint:gosec // G115
		case sdp.SDESRTPStreamIDURI:
			ridID = uint8(extension.ID) //nolint:gosec // G115
		}
	}
	assert.NotZero(t, midID)
	assert.NotZero(t, ridID)

	assert.NoError(t, signalPairWithModification(pcOffer, pcAnswer, func(sdp string) string {
		// Original chrome sdp contains no ssrc info https://pastebin.com/raw/JTjX6zg6
		re := regexp.MustCompile("(?m)[\r\n]+^.*a=ssrc.*$")
		res := re.ReplaceAllString(sdp, "")

		return res
	}))

	peerConnectionConnected := untilConnectionState(PeerConnectionStateConnected, pcOffer, pcAnswer)
	<-peerConnectionConnected

	for sequenceNumber := range uint16(rtpPktCount) {
		pkt := &rtp.Packet{
			Header: rtp.Header{
				Version:        2,
				PayloadType:    96,
				SequenceNumber: sequenceNumber,
			},
		}

		// MID and RID can arrive in different packets. Keep every packet
		// buffered for the track, including the ones before either ID.
		switch sequenceNumber {
		case 4:
			assert.NoError(t, pkt.SetExtension(midID, []byte("0")))
		case 5:
			assert.NoError(t, pkt.SetExtension(ridID, []byte(vp8WriterA.RID())))
		}

		offset := int(sequenceNumber) * outboundMTU
		pkt.Payload = expectedBuffer[offset : offset+outboundMTU]
		assert.NoError(t, vp8WriterA.WriteRTP(pkt))
	}

	<-ctx.Done()
	assert.NoError(t, wan.Stop())
	closePairNow(t, pcOffer, pcAnswer)
}

// BenchmarkPeerConnection_Media_WriteRead measures a WriteRTP on a local track through the
// interceptor chain, SRTP and the loopback network, to a Read on the remote track.
// An empty interceptor registry is used so allocations of the default interceptors
// don't dominate the measurement. Note that b.ReportAllocs counts allocations across
// all goroutines, so the write and read paths (of both peers) are measured together.
func BenchmarkPeerConnection_Media_WriteRead(b *testing.B) {
	mediaEngine := &MediaEngine{}
	require.NoError(b, mediaEngine.RegisterDefaultCodecs())

	offerPC, answerPC, err := NewAPI(WithMediaEngine(mediaEngine), WithInterceptorRegistry(&interceptor.Registry{})).newPair(Configuration{})
	require.NoError(b, err)
	defer closePairNow(b, offerPC, answerPC)

	track, err := NewTrackLocalStaticRTP(RTPCodecCapability{MimeType: MimeTypeVP8}, "video", "pion")
	require.NoError(b, err)

	_, err = offerPC.AddTrack(track)
	require.NoError(b, err)

	remoteTrackChan := make(chan *TrackRemote, 1)
	answerPC.OnTrack(func(remote *TrackRemote, _ *RTPReceiver) {
		_, _, readErr := remote.ReadRTP()
		require.NoError(b, readErr)
		remoteTrackChan <- remote
	})

	require.NoError(b, signalPair(offerPC, answerPC))

	packet := &rtp.Packet{
		Header:  rtp.Header{Version: 2},
		Payload: make([]byte, 1000),
	}
	writePacket := func() {
		packet.SequenceNumber++
		packet.Timestamp += 3000
		require.NoError(b, track.WriteRTP(packet))
	}

	// Packets are dropped until the connection is up, so write until one is received.
	var remoteTrack *TrackRemote
	for remoteTrack == nil {
		writePacket()
		select {
		case remoteTrack = <-remoteTrackChan:
		case <-time.After(20 * time.Millisecond):
		}
	}

	// Drain packets queued while waiting for the first read.
	readBuf := make([]byte, receiveMTU)
	for {
		require.NoError(b, remoteTrack.SetReadDeadline(time.Now().Add(50*time.Millisecond)))
		if _, _, err = remoteTrack.Read(readBuf); err != nil {
			break
		}
	}
	require.NoError(b, remoteTrack.SetReadDeadline(time.Now().Add(time.Minute)))

	b.ReportAllocs()
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		writePacket()
		if _, _, err = remoteTrack.Read(readBuf); err != nil {
			b.Fatal(err)
		}
	}

	b.StopTimer()
}
