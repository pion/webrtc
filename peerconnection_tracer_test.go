// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

//go:build !js

package webrtc

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/pion/transport/v5/test"
	"github.com/pion/webrtc/v5/pkg/media"
	"github.com/stretchr/testify/assert"
)

type recordingTracer struct {
	mu     sync.Mutex
	events []string
	notify chan struct{}
}

func newRecordingTracer() *recordingTracer {
	return &recordingTracer{notify: make(chan struct{}, 1)}
}

func (r *recordingTracer) record(event string) {
	r.mu.Lock()
	r.events = append(r.events, event)
	r.mu.Unlock()
	select {
	case r.notify <- struct{}{}:
	default:
	}
}

func (r *recordingTracer) Events() []string {
	r.mu.Lock()
	defer r.mu.Unlock()

	return slices.Clone(r.events)
}

func (r *recordingTracer) waitFor(t *testing.T, event string) {
	t.Helper()
	timeout := time.After(10 * time.Second)
	for !slices.Contains(r.Events(), event) {
		select {
		case <-r.notify:
		case <-timeout:
			assert.FailNow(t, "timed out waiting for trace event", event)
		}
	}
}

func (r *recordingTracer) OnCreate(Configuration)                   { r.record("create") }
func (r *recordingTracer) OnCreateOffer(*OfferOptions)              { r.record("createOffer") }
func (r *recordingTracer) OnCreateOfferSuccess(*SessionDescription) { r.record("createOfferOnSuccess") }
func (r *recordingTracer) OnCreateOfferFailure(error)               { r.record("createOfferOnFailure") }
func (r *recordingTracer) OnCreateAnswer(*AnswerOptions)            { r.record("createAnswer") }
func (r *recordingTracer) OnCreateAnswerSuccess(*SessionDescription) {
	r.record("createAnswerOnSuccess")
}
func (r *recordingTracer) OnCreateAnswerFailure(error)               { r.record("createAnswerOnFailure") }
func (r *recordingTracer) OnSetLocalDescription(*SessionDescription) { r.record("setLocalDescription") }
func (r *recordingTracer) OnSetLocalDescriptionFailure(error) {
	r.record("setLocalDescriptionOnFailure")
}

func (r *recordingTracer) OnSetRemoteDescription(*SessionDescription) {
	r.record("setRemoteDescription")
}
func (r *recordingTracer) OnSetRemoteDescriptionSuccess() { r.record("setRemoteDescriptionOnSuccess") }
func (r *recordingTracer) OnSetRemoteDescriptionFailure(error) {
	r.record("setRemoteDescriptionOnFailure")
}
func (r *recordingTracer) OnSetConfiguration(Configuration)   { r.record("setConfiguration") }
func (r *recordingTracer) OnClose()                           { r.record("close") }
func (r *recordingTracer) OnAddICECandidate(ICECandidateInit) { r.record("addIceCandidate") }
func (r *recordingTracer) OnAddICECandidateSuccess()          { r.record("addIceCandidateOnSuccess") }
func (r *recordingTracer) OnAddICECandidateFailure(error)     { r.record("addIceCandidateOnFailure") }
func (r *recordingTracer) OnCreateDataChannel(*DataChannel)   { r.record("createDataChannel") }
func (r *recordingTracer) OnDataChannel(*DataChannel)         { r.record("ondatachannel") }
func (r *recordingTracer) OnAddTransceiver(RTPCodecType, TrackLocal, ...RTPTransceiverInit) {
	r.record("addTransceiver")
}
func (r *recordingTracer) OnAddTrack(TrackLocal)              { r.record("addTrack") }
func (r *recordingTracer) OnTrack(*TrackRemote, *RTPReceiver) { r.record("ontrack") }
func (r *recordingTracer) OnSignalingStateChange(s SignalingState) {
	r.record("onsignalingstatechange " + s.String())
}

func (r *recordingTracer) OnICEConnectionStateChange(s ICEConnectionState) {
	r.record("oniceconnectionstatechange " + s.String())
}

func (r *recordingTracer) OnConnectionStateChange(s PeerConnectionState) {
	r.record("onconnectionstatechange " + s.String())
}

func (r *recordingTracer) OnICEGatheringStateChange(s ICEGatheringState) {
	r.record("onicegatheringstatechange " + s.String())
}
func (r *recordingTracer) OnNegotiationNeeded() { r.record("onnegotiationneeded") }

func (r *recordingTracer) OnSetLocalDescriptionSuccess(description *SessionDescription) {
	if description != nil && description.SDP != "" {
		r.record("setLocalDescriptionOnSuccess")
	}
}

func (r *recordingTracer) OnICECandidate(candidate *ICECandidate) {
	if candidate == nil {
		r.record("onicecandidate null")
	} else {
		r.record("onicecandidate")
	}
}

func (r *recordingTracer) trace() *PeerConnectionTrace {
	return &PeerConnectionTrace{
		OnCreate:                      r.OnCreate,
		OnCreateOffer:                 r.OnCreateOffer,
		OnCreateOfferSuccess:          r.OnCreateOfferSuccess,
		OnCreateOfferFailure:          r.OnCreateOfferFailure,
		OnCreateAnswer:                r.OnCreateAnswer,
		OnCreateAnswerSuccess:         r.OnCreateAnswerSuccess,
		OnCreateAnswerFailure:         r.OnCreateAnswerFailure,
		OnSetLocalDescription:         r.OnSetLocalDescription,
		OnSetLocalDescriptionFailure:  r.OnSetLocalDescriptionFailure,
		OnSetRemoteDescription:        r.OnSetRemoteDescription,
		OnSetRemoteDescriptionSuccess: r.OnSetRemoteDescriptionSuccess,
		OnSetRemoteDescriptionFailure: r.OnSetRemoteDescriptionFailure,
		OnSetConfiguration:            r.OnSetConfiguration,
		OnClose:                       r.OnClose,
		OnAddICECandidate:             r.OnAddICECandidate,
		OnAddICECandidateSuccess:      r.OnAddICECandidateSuccess,
		OnAddICECandidateFailure:      r.OnAddICECandidateFailure,
		OnCreateDataChannel:           r.OnCreateDataChannel,
		OnDataChannel:                 r.OnDataChannel,
		OnAddTransceiver:              r.OnAddTransceiver,
		OnAddTrack:                    r.OnAddTrack,
		OnTrack:                       r.OnTrack,
		OnSignalingStateChange:        r.OnSignalingStateChange,
		OnICEConnectionStateChange:    r.OnICEConnectionStateChange,
		OnConnectionStateChange:       r.OnConnectionStateChange,
		OnICEGatheringStateChange:     r.OnICEGatheringStateChange,
		OnNegotiationNeeded:           r.OnNegotiationNeeded,
		OnSetLocalDescriptionSuccess:  r.OnSetLocalDescriptionSuccess,
		OnICECandidate:                r.OnICECandidate,
	}
}

// assertSubsequence checks that expected appears in events in this order.
func assertSubsequence(t *testing.T, events, expected []string) {
	t.Helper()
	i := 0
	for _, e := range events {
		if i < len(expected) && e == expected[i] {
			i++
		}
	}
	assert.Equal(t, len(expected), i, "expected %v in order, got %v", expected, events)
}

func TestPeerConnectionTracer_Negotiation(t *testing.T) {
	lim := test.TimeOut(time.Second * 30)
	defer lim.Stop()

	report := test.CheckRoutines(t)
	defer report()

	api := NewAPI()
	offerTracer, answerTracer := newRecordingTracer(), newRecordingTracer()
	pcOffer, err := api.NewPeerConnectionWithTrace(Configuration{}, offerTracer.trace())
	assert.NoError(t, err)
	pcAnswer, err := api.NewPeerConnectionWithTrace(Configuration{}, answerTracer.trace())
	assert.NoError(t, err)

	track, err := NewTrackLocalStaticSample(RTPCodecCapability{MimeType: MimeTypeVP8}, "video", "pion")
	assert.NoError(t, err)
	_, err = pcOffer.AddTrack(track)
	assert.NoError(t, err)
	_, err = pcOffer.AddTransceiverFromKind(RTPCodecTypeAudio, RTPTransceiverInit{
		Direction: RTPTransceiverDirectionRecvonly,
	})
	assert.NoError(t, err)

	connected := untilConnectionState(PeerConnectionStateConnected, pcOffer, pcAnswer)
	assert.NoError(t, signalPair(pcOffer, pcAnswer))
	<-connected

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(20 * time.Millisecond):
				_ = track.WriteSample(media.Sample{Data: []byte{0x00}, Duration: time.Second})
			}
		}
	}()
	answerTracer.waitFor(t, "ontrack")
	answerTracer.waitFor(t, "ondatachannel")
	cancel()

	closePairNow(t, pcOffer, pcAnswer)

	offerEvents := offerTracer.Events()
	assertSubsequence(t, offerEvents, []string{
		"create",
		"addTrack",
		"addTransceiver",
		"createDataChannel",
		"createOffer",
		"createOfferOnSuccess",
		"setLocalDescription",
		"onsignalingstatechange have-local-offer",
		"setLocalDescriptionOnSuccess",
		"setRemoteDescription",
		"onsignalingstatechange stable",
		"setRemoteDescriptionOnSuccess",
		"close",
	})
	assertSubsequence(t, offerEvents, []string{
		"onicegatheringstatechange gathering",
		"onicecandidate",
		"onicegatheringstatechange complete",
		"onicecandidate null",
	})
	assertSubsequence(t, offerEvents, []string{
		"oniceconnectionstatechange checking",
		"oniceconnectionstatechange connected",
	})
	assertSubsequence(t, offerEvents, []string{
		"onconnectionstatechange connecting",
		"onconnectionstatechange connected",
	})
	assert.Contains(t, offerEvents, "onnegotiationneeded")

	assertSubsequence(t, answerTracer.Events(), []string{
		"create",
		"setRemoteDescription",
		"onsignalingstatechange have-remote-offer",
		"setRemoteDescriptionOnSuccess",
		"createAnswer",
		"createAnswerOnSuccess",
		"setLocalDescription",
		"onsignalingstatechange stable",
		"setLocalDescriptionOnSuccess",
		"close",
	})
}

func TestPeerConnectionTracer_Failures(t *testing.T) {
	tracer := newRecordingTracer()
	pc, err := NewAPI().NewPeerConnectionWithTrace(Configuration{}, tracer.trace())
	assert.NoError(t, err)

	_, err = pc.CreateAnswer(nil)
	assert.Error(t, err)
	assert.Error(t, pc.AddICECandidate(ICECandidateInit{Candidate: "candidate:invalid"}))
	assert.Error(t, pc.SetRemoteDescription(SessionDescription{Type: SDPTypeOffer, SDP: "invalid"}))
	assert.Error(t, pc.SetLocalDescription(SessionDescription{Type: SDPTypeAnswer, SDP: "invalid"}))
	assert.Error(t, pc.SetConfiguration(Configuration{BundlePolicy: BundlePolicyMaxBundle}))
	assert.NoError(t, pc.SetConfiguration(Configuration{}))
	assert.NoError(t, pc.Close())

	assert.Equal(t, []string{
		"create",
		"createAnswer",
		"createAnswerOnFailure",
		"addIceCandidate",
		"addIceCandidateOnFailure",
		"setRemoteDescription",
		"setRemoteDescriptionOnFailure",
		"setLocalDescription",
		"setLocalDescriptionOnFailure",
		"setConfiguration",
		"close",
	}, tracer.Events())
}

func TestPeerConnectionTrace_PartialHooks(t *testing.T) {
	report := test.CheckRoutines(t)
	defer report()

	closed := false
	pc, err := NewAPI().NewPeerConnectionWithTrace(Configuration{}, &PeerConnectionTrace{
		OnClose: func() { closed = true },
	})
	assert.NoError(t, err)

	_, err = pc.CreateDataChannel("data", nil)
	assert.NoError(t, err)
	offer, err := pc.CreateOffer(nil)
	assert.NoError(t, err)
	assert.NoError(t, pc.SetLocalDescription(offer))

	assert.NoError(t, pc.Close())
	assert.True(t, closed)
}
