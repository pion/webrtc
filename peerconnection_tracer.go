// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

//go:build !js

package webrtc

// PeerConnectionTrace is a set of hooks for PeerConnection API calls and
// events, intended for diagnostics such as rtcstats or webrtc-internals style
// dumps. It mirrors libWebRTC's PeerConnectionTracerInterface.
//
// Any field may be nil. Hooks may be called concurrently from different
// goroutines and must not block or call back into the PeerConnection.
// Arguments must not be retained or modified past the call; serialize what
// is needed instead.
type PeerConnectionTrace struct {
	// OnCreate is the first event, with the configuration as the application supplied it.
	OnCreate func(Configuration)

	OnCreateOffer        func(*OfferOptions)
	OnCreateOfferSuccess func(*SessionDescription)
	OnCreateOfferFailure func(error)

	OnCreateAnswer        func(*AnswerOptions)
	OnCreateAnswerSuccess func(*SessionDescription)
	OnCreateAnswerFailure func(error)

	// OnSetLocalDescription has an empty SDP when the application relies on the
	// last created offer or answer. Success carries the applied description.
	OnSetLocalDescription        func(*SessionDescription)
	OnSetLocalDescriptionSuccess func(*SessionDescription)
	OnSetLocalDescriptionFailure func(error)

	OnSetRemoteDescription        func(*SessionDescription)
	OnSetRemoteDescriptionSuccess func()
	OnSetRemoteDescriptionFailure func(error)

	// OnSetConfiguration is called when SetConfiguration succeeded.
	OnSetConfiguration func(Configuration)

	OnClose func()

	// OnICECandidate mirrors OnICECandidate, nil signals the end of gathering.
	OnICECandidate func(*ICECandidate)

	OnAddICECandidate        func(ICECandidateInit)
	OnAddICECandidateSuccess func()
	OnAddICECandidateFailure func(error)

	// OnCreateDataChannel is called when CreateDataChannel succeeded.
	OnCreateDataChannel func(*DataChannel)
	// OnDataChannel is called for data channels opened by the remote peer.
	OnDataChannel func(*DataChannel)

	// OnAddTransceiver is called when AddTransceiverFromKind or AddTransceiverFromTrack
	// succeeded. The track is nil for the former.
	OnAddTransceiver func(RTPCodecType, TrackLocal, ...RTPTransceiverInit)
	// OnAddTrack is called when AddTrack succeeded.
	OnAddTrack func(TrackLocal)
	// OnTrack mirrors OnTrack.
	OnTrack func(*TrackRemote, *RTPReceiver)

	OnSignalingStateChange     func(SignalingState)
	OnICEConnectionStateChange func(ICEConnectionState)
	OnConnectionStateChange    func(PeerConnectionState)
	OnICEGatheringStateChange  func(ICEGatheringState)
	OnNegotiationNeeded        func()
}

// NewPeerConnectionWithTrace is like NewPeerConnection but attaches trace
// to the PeerConnection for its whole lifetime.
func (api *API) NewPeerConnectionWithTrace(
	configuration Configuration,
	trace *PeerConnectionTrace,
) (*PeerConnection, error) {
	return api.newPeerConnection(configuration, trace)
}
