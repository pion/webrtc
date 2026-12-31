// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

//go:build !js

package webrtc

import (
	"cmp"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/ice/v5"
	"github.com/pion/interceptor"
	"github.com/pion/interceptor/pkg/stats"
	"github.com/pion/logging"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/sdp/v3"
	"github.com/pion/srtp/v4"
	"github.com/pion/webrtc/v5/internal/util"
	"github.com/pion/webrtc/v5/pkg/rtcerr"
)

// PeerConnection represents a WebRTC connection that establishes a
// peer-to-peer communications with another PeerConnection instance in a
// browser, or to another endpoint implementing the required protocols.
type PeerConnection struct {
	id string
	mu sync.RWMutex

	sdpOrigin sdp.Origin

	// ops is an operations queue which will ensure the enqueued actions are
	// executed in order. It is used for asynchronously, but serially processing
	// remote and local descriptions
	ops *operations

	configuration Configuration

	currentLocalDescription  *SessionDescription
	pendingLocalDescription  *SessionDescription
	currentRemoteDescription *SessionDescription
	pendingRemoteDescription *SessionDescription
	remoteDescriptionChanged chan struct{}
	signalingState           SignalingState
	iceConnectionState       atomic.Value // ICEConnectionState
	connectionState          atomic.Value // PeerConnectionState

	idpLoginURL *string

	isClosed                                *atomic.Bool
	undeclaredStarted                       atomic.Bool // the undeclared media processors run
	isGracefullyClosingOrClosed             bool
	isCloseDone                             chan struct{}
	isGracefulCloseDone                     chan struct{}
	isNegotiationNeeded                     *atomic.Bool
	updateNegotiationNeededFlagOnEmptyChain *atomic.Bool

	lastOffer  string
	lastAnswer string

	lastOfferCertificate    *Certificate
	lastOfferDTLSID         string
	pendingLocalCertificate *Certificate
	certificateIndex        int
	// Whether the remote endpoint can accept trickled ICE candidates.
	canTrickleICECandidates ICETrickleCapability

	// a value containing the last known greater mid value
	// we internally generate mids as numbers. Needed since JSEP
	// requires that when reusing a media section a new unique mid
	// should be defined (see JSEP 3.4.1).
	greaterMid int

	rtpTransceivers        []*RTPTransceiver
	nonMediaBandwidthProbe atomic.Value // RTPReceiver

	onSignalingStateChangeHandler     func(SignalingState)
	onICEConnectionStateChangeHandler atomic.Value // func(ICEConnectionState)
	onConnectionStateChangeHandler    atomic.Value // func(PeerConnectionState)
	onTrackHandler                    func(*TrackRemote, *RTPReceiver)
	onDataChannelHandler              func(*DataChannel)
	onNegotiationNeededHandler        atomic.Value // func()

	iceGatherer   *ICEGatherer
	iceTransport  *ICETransport
	dtlsTransport *DTLSTransport
	dtlsID        string
	sctpTransport *SCTPTransport

	// A reference to the associated API state used by this connection
	api *API
	log logging.LeveledLogger

	interceptorRTCPWriter interceptor.RTCPWriter
	statsGetter           stats.Getter
	finalStats            StatsReport

	simulcastExtensions atomic.Pointer[simulcastExtensionIDs]

	trace *PeerConnectionTrace
}

// NewPeerConnection creates a PeerConnection with the default codecs and interceptors.
//
// If you wish to customize the set of available codecs and/or the set of active interceptors,
// create an API with a custom MediaEngine and/or interceptor.Registry,
// then call [(*API).NewPeerConnection] instead of this function.
func NewPeerConnection(configuration Configuration) (*PeerConnection, error) {
	api := NewAPI()

	return api.NewPeerConnection(configuration)
}

// NewPeerConnection creates a new PeerConnection with the provided configuration against the received API object.
// This method will attach a default set of codecs and interceptors to
// the resulting PeerConnection.  If this behavior is not desired,
// set the set of codecs and interceptors explicitly by using
// [WithMediaEngine] and [WithInterceptorRegistry] when calling [NewAPI].
func (api *API) NewPeerConnection(configuration Configuration) (*PeerConnection, error) {
	return api.newPeerConnection(configuration, nil)
}

//nolint:cyclop
func (api *API) newPeerConnection(configuration Configuration, trace *PeerConnectionTrace) (*PeerConnection, error) {
	// https://w3c.github.io/webrtc-pc/#constructor (Step #2)
	// Some variables defined explicitly despite their implicit zero values to
	// allow better readability to understand what is happening.

	pc := &PeerConnection{
		id: fmt.Sprintf("PeerConnection-%d", time.Now().UnixNano()),
		configuration: Configuration{
			ICEServers:                []ICEServer{},
			ICETransportPolicy:        ICETransportPolicyAll,
			BundlePolicy:              BundlePolicyBalanced,
			RTCPMuxPolicy:             RTCPMuxPolicyRequire,
			Certificates:              []Certificate{},
			ICECandidatePoolSize:      0,
			RTPHeaderEncryptionPolicy: RTPHeaderEncryptionPolicyNegotiate,
		},
		isClosed:                                &atomic.Bool{},
		isCloseDone:                             make(chan struct{}),
		isGracefulCloseDone:                     make(chan struct{}),
		remoteDescriptionChanged:                make(chan struct{}),
		isNegotiationNeeded:                     &atomic.Bool{},
		updateNegotiationNeededFlagOnEmptyChain: &atomic.Bool{},
		lastOffer:                               "",
		lastAnswer:                              "",
		greaterMid:                              -1,
		signalingState:                          SignalingStateStable,

		api:   api,
		log:   api.settingEngine.LoggerFactory.NewLogger("pc"),
		trace: trace,
	}
	pc.onDataChannelHandler = pc.defaultOnDataChannelHandler
	pc.ops = newOperations(pc.updateNegotiationNeededFlagOnEmptyChain, pc.onNegotiationNeeded)

	pc.iceConnectionState.Store(ICEConnectionStateNew)
	pc.connectionState.Store(PeerConnectionStateNew)

	i, err := api.interceptorRegistry.Build(pc.id)
	if err != nil {
		return nil, err
	}

	if getter, ok := lookupStats(pc.id); ok {
		pc.statsGetter = getter
	}

	pc.api = &API{
		settingEngine:       api.settingEngine,
		interceptor:         i,
		defaultInterceptors: api.defaultInterceptors,
	}

	pc.api.mediaEngine = api.mediaEngine.copy()

	if err = pc.initConfiguration(configuration); err != nil {
		return nil, err
	}
	if pc.trace != nil && pc.trace.OnCreate != nil {
		pc.trace.OnCreate(configuration)
	}

	pc.iceGatherer, err = pc.createICEGatherer()
	if err != nil {
		return nil, err
	}

	// Create the ice transport
	iceTransport := pc.createICETransport()
	pc.iceTransport = iceTransport

	// Create the DTLS transport
	dtlsTransport, err := pc.api.NewDTLSTransport(pc.iceTransport, pc.configuration.Certificates)
	if err != nil {
		return nil, err
	}
	pc.dtlsTransport = dtlsTransport
	pc.dtlsTransport.internalOnStateChangeHandler = func(state DTLSTransportState) {
		pc.updateConnectionState(pc.ICEConnectionState(), state)
	}

	// Create the SCTP transport
	pc.sctpTransport = pc.api.NewSCTPTransport(pc.dtlsTransport)

	// Wire up the on datachannel handler
	pc.sctpTransport.OnDataChannel(func(d *DataChannel) {
		pc.mu.RLock()
		handler := pc.onDataChannelHandler
		pc.mu.RUnlock()
		if pc.trace != nil && pc.trace.OnDataChannel != nil {
			pc.trace.OnDataChannel(d)
		}
		if handler != nil {
			handler(d)
		}
	})

	if pc.configuration.ICECandidatePoolSize > 0 {
		if err := pc.iceGatherer.Gather(); err != nil {
			return nil, err
		}
	}

	pc.interceptorRTCPWriter = pc.api.interceptor.BindRTCPWriter(interceptor.RTCPWriterFunc(pc.writeRTCP))

	return pc, nil
}

// initConfiguration defines validation of the specified Configuration and
// its assignment to the internal configuration variable. This function differs
// from its SetConfiguration counterpart because most of the checks do not
// include verification statements related to the existing state. Thus the
// function describes only minor verification of some the struct variables.
func (pc *PeerConnection) initConfiguration(configuration Configuration) error { //nolint:cyclop
	if configuration.PeerIdentity != "" {
		pc.configuration.PeerIdentity = configuration.PeerIdentity
	}

	// https://www.w3.org/TR/webrtc/#constructor (step #3)
	if len(configuration.Certificates) > 0 {
		now := time.Now()
		for _, x509Cert := range configuration.Certificates {
			if !x509Cert.Expires().IsZero() && now.After(x509Cert.Expires()) {
				return &rtcerr.InvalidAccessError{Err: ErrCertificateExpired}
			}
			pc.configuration.Certificates = append(pc.configuration.Certificates, x509Cert)
		}
	} else {
		sk, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return &rtcerr.UnknownError{Err: err}
		}
		certificate, err := GenerateCertificate(sk)
		if err != nil {
			return err
		}
		pc.configuration.Certificates = []Certificate{*certificate}
	}

	if configuration.BundlePolicy != BundlePolicyUnknown {
		pc.configuration.BundlePolicy = configuration.BundlePolicy
	}

	if configuration.RTCPMuxPolicy != RTCPMuxPolicyUnknown {
		pc.configuration.RTCPMuxPolicy = configuration.RTCPMuxPolicy
	}

	if configuration.ICECandidatePoolSize != 0 {
		// Issue #2892, ice candidate pool size greater than 1 is not supported
		if configuration.ICECandidatePoolSize > 1 {
			return &rtcerr.NotSupportedError{Err: errICECandidatePoolSizeTooLarge}
		}

		pc.configuration.ICECandidatePoolSize = configuration.ICECandidatePoolSize
	}

	pc.configuration.ICETransportPolicy = configuration.ICETransportPolicy
	pc.configuration.AlwaysNegotiateDataChannels = configuration.AlwaysNegotiateDataChannels

	sanitizedICEServers := configuration.getICEServers()
	if len(sanitizedICEServers) > 0 {
		for _, server := range sanitizedICEServers {
			if err := server.validate(); err != nil {
				return err
			}
		}
		pc.configuration.ICEServers = sanitizedICEServers
	}

	if configuration.RTPHeaderEncryptionPolicy != RTPHeaderEncryptionPolicyUnknown {
		pc.configuration.RTPHeaderEncryptionPolicy = configuration.RTPHeaderEncryptionPolicy
	}

	return nil
}

// OnSignalingStateChange sets an event handler which is invoked when the
// peer connection's signaling state changes.
func (pc *PeerConnection) OnSignalingStateChange(f func(SignalingState)) {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	pc.onSignalingStateChangeHandler = f
}

func (pc *PeerConnection) onSignalingStateChange(newState SignalingState) {
	pc.mu.RLock()
	handler := pc.onSignalingStateChangeHandler
	pc.mu.RUnlock()

	pc.log.Infof("signaling state changed to %s", newState)
	if pc.trace != nil && pc.trace.OnSignalingStateChange != nil {
		pc.trace.OnSignalingStateChange(newState)
	}
	if handler != nil {
		go handler(newState)
	}
}

// OnDataChannel sets an event handler which is invoked when a data
// channel message arrives from a remote peer.
// When handler is nil, the default handler will be used which closes
// the incoming data channel immediately.
func (pc *PeerConnection) OnDataChannel(f func(*DataChannel)) {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	if f == nil {
		pc.onDataChannelHandler = pc.defaultOnDataChannelHandler

		return
	}
	pc.onDataChannelHandler = f
}

func (pc *PeerConnection) defaultOnDataChannelHandler(d *DataChannel) {
	if d == nil {
		return
	}

	if err := d.Close(); err != nil {
		pc.log.Warnf("Failed to close undeclared DataChannel: %v", err)
	}
}

// OnNegotiationNeeded sets an event handler which is invoked when
// a change has occurred which requires session negotiation.
func (pc *PeerConnection) OnNegotiationNeeded(f func()) {
	pc.onNegotiationNeededHandler.Store(f)
}

// onNegotiationNeeded enqueues negotiationNeededOp if necessary
// caller of this method should hold `pc.mu` lock
// https://www.w3.org/TR/webrtc/#dfn-update-the-negotiation-needed-flag
func (pc *PeerConnection) onNegotiationNeeded() {
	// 4.7.3.1 If the length of connection.[[Operations]] is not 0, then set
	// connection.[[UpdateNegotiationNeededFlagOnEmptyChain]] to true, and abort these steps.
	if !pc.ops.IsEmpty() {
		pc.updateNegotiationNeededFlagOnEmptyChain.Store(true)

		return
	}
	pc.ops.Enqueue(pc.negotiationNeededOp)
}

// https://www.w3.org/TR/webrtc/#dfn-update-the-negotiation-needed-flag
func (pc *PeerConnection) negotiationNeededOp() {
	// 4.7.3.2.1 If connection.[[IsClosed]] is true, abort these steps.
	if pc.isClosed.Load() {
		return
	}

	// 4.7.3.2.2 If the length of connection.[[Operations]] is not 0,
	// then set connection.[[UpdateNegotiationNeededFlagOnEmptyChain]] to
	// true, and abort these steps.
	if !pc.ops.IsEmpty() {
		pc.updateNegotiationNeededFlagOnEmptyChain.Store(true)

		return
	}

	// 4.7.3.2.3 If connection's signaling state is not "stable", abort these steps.
	if pc.SignalingState() != SignalingStateStable {
		return
	}

	// 4.7.3.2.4 If the result of checking if negotiation is needed is false,
	// clear the negotiation-needed flag by setting connection.[[NegotiationNeeded]]
	// to false, and abort these steps.
	if !pc.checkNegotiationNeeded() {
		pc.isNegotiationNeeded.Store(false)

		return
	}

	// 4.7.3.2.5 If connection.[[NegotiationNeeded]] is already true, abort these steps.
	if pc.isNegotiationNeeded.Load() {
		return
	}

	// 4.7.3.2.6 Set connection.[[NegotiationNeeded]] to true.
	pc.isNegotiationNeeded.Store(true)

	// 4.7.3.2.7 Fire an event named negotiationneeded at connection.
	if pc.trace != nil && pc.trace.OnNegotiationNeeded != nil {
		pc.trace.OnNegotiationNeeded()
	}
	if handler, ok := pc.onNegotiationNeededHandler.Load().(func()); ok && handler != nil {
		handler()
	}
}

func (pc *PeerConnection) checkNegotiationNeeded() bool { //nolint:cyclop
	// To check if negotiation is needed for connection, perform the following checks:
	// Skip 1, 2 steps
	// Step 3
	pc.mu.Lock()
	defer pc.mu.Unlock()

	localDesc := pc.currentLocalDescription
	remoteDesc := pc.currentRemoteDescription

	if localDesc == nil {
		return true
	}

	pc.sctpTransport.lock.Lock()
	lenDataChannel := len(pc.sctpTransport.dataChannels)
	pc.sctpTransport.lock.Unlock()

	if lenDataChannel != 0 && haveDataChannel(localDesc) == nil {
		return true
	}

	for _, transceiver := range pc.rtpTransceivers {
		// https://www.w3.org/TR/webrtc/#dfn-update-the-negotiation-needed-flag
		// Step 5.1
		// if t.stopping && !t.stopped {
		// 	return true
		// }
		mid := getByMid(transceiver.Mid(), localDesc)

		// Step 5.2
		if mid == nil {
			return true
		}

		// rejected sections remain in subsequent descriptions,
		if isRejectedMediaSection(mid) {
			continue
		}

		// Step 5.3.1
		if transceiver.Direction() == RTPTransceiverDirectionSendrecv ||
			transceiver.Direction() == RTPTransceiverDirectionSendonly {
			descMsid, okMsid := mid.Attribute(sdp.AttrKeyMsid)
			sender := transceiver.Sender()
			if sender == nil {
				return true
			}
			track := sender.Track()
			if track == nil {
				// Situation when sender's track is nil could happen when
				// a) replaceTrack(nil) is called
				// b) removeTrack() is called, changing the transceiver's direction to inactive
				// As t.Direction() in this branch is either sendrecv or sendonly, we believe (a) option is the case
				// As calling replaceTrack does not require renegotiation, we skip check for this transceiver
				continue
			}
			if !okMsid || descMsid != track.StreamID()+" "+track.ID() {
				return true
			}
		}
		switch localDesc.Type {
		case SDPTypeOffer:
			// Step 5.3.2
			rm := getByMid(transceiver.Mid(), remoteDesc)
			if rm == nil {
				return true
			}

			if getPeerDirection(mid, localDesc.parsed) != transceiver.Direction() &&
				getPeerDirection(rm, remoteDesc.parsed) != transceiver.Direction().Revers() {
				return true
			}
		case SDPTypeAnswer:
			// Step 5.3.3
			if getPeerDirection(mid, localDesc.parsed) != transceiver.Direction() {
				return true
			}
		default:
		}

		// Step 5.4
		// if t.stopped && t.Mid() != "" {
		// 	if getByMid(t.Mid(), localDesc) != nil || getByMid(t.Mid(), remoteDesc) != nil {
		// 		return true
		// 	}
		// }
	}
	// Step 6
	return false
}

// OnICECandidate sets an event handler which is invoked when a new ICE
// candidate is found.
// ICE candidate gathering only begins when SetLocalDescription or
// SetRemoteDescription is called.
// Take note that the handler will be called with a nil pointer when
// gathering is finished.
func (pc *PeerConnection) OnICECandidate(f func(*ICECandidate)) {
	pc.iceGatherer.OnLocalCandidate(f)
}

// OnICEGatheringStateChange sets an event handler which is invoked when the
// ICE candidate gathering state has changed.
func (pc *PeerConnection) OnICEGatheringStateChange(f func(ICEGatheringState)) {
	pc.iceGatherer.OnStateChange(
		func(gathererState ICEGathererState) {
			if pc.isClosed.Load() {
				return
			}
			switch gathererState {
			case ICEGathererStateGathering:
				f(ICEGatheringStateGathering)
			case ICEGathererStateComplete:
				f(ICEGatheringStateComplete)
			default:
				// Other states ignored
			}
		})
}

// OnTrack sets an event handler which is called when remote track
// arrives from a remote peer. Tracks declared in the SDP, including simulcast
// RIDs, are announced without waiting for RTP. Codec and PayloadType are populated
// when RTP is read, and simulcast SSRCs are populated when their streams are identified.
func (pc *PeerConnection) OnTrack(f func(*TrackRemote, *RTPReceiver)) {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	pc.onTrackHandler = f
}

func (pc *PeerConnection) onTrack(t *TrackRemote, r *RTPReceiver) {
	pc.mu.RLock()
	handler := pc.onTrackHandler
	pc.mu.RUnlock()

	pc.log.Debugf("got new track: %+v", t)
	if t != nil {
		if pc.trace != nil && pc.trace.OnTrack != nil {
			pc.trace.OnTrack(t, r)
		}
		if handler != nil {
			go handler(t, r)
		} else {
			pc.log.Warnf("OnTrack unset, unable to handle incoming media streams")
		}
	}
}

// OnICEConnectionStateChange sets an event handler which is called
// when an ICE connection state is changed.
func (pc *PeerConnection) OnICEConnectionStateChange(f func(ICEConnectionState)) {
	pc.onICEConnectionStateChangeHandler.Store(f)
}

func (pc *PeerConnection) onICEConnectionStateChange(cs ICEConnectionState) {
	if pc.isClosed.Load() {
		return
	}
	pc.iceConnectionState.Store(cs)
	pc.log.Infof("ICE connection state changed: %s", cs)
	if pc.trace != nil && pc.trace.OnICEConnectionStateChange != nil {
		pc.trace.OnICEConnectionStateChange(cs)
	}
	if handler, ok := pc.onICEConnectionStateChangeHandler.Load().(func(ICEConnectionState)); ok && handler != nil {
		handler(cs)
	}
}

// OnConnectionStateChange sets an event handler which is called
// when the PeerConnectionState has changed.
func (pc *PeerConnection) OnConnectionStateChange(f func(PeerConnectionState)) {
	pc.onConnectionStateChangeHandler.Store(f)
}

func (pc *PeerConnection) onConnectionStateChange(cs PeerConnectionState) {
	pc.connectionState.Store(cs)
	pc.log.Infof("peer connection state changed: %s", cs)
	if pc.trace != nil && pc.trace.OnConnectionStateChange != nil {
		pc.trace.OnConnectionStateChange(cs)
	}
	if handler, ok := pc.onConnectionStateChangeHandler.Load().(func(PeerConnectionState)); ok && handler != nil {
		go handler(cs)
	}
}

// SetConfiguration updates the configuration of this PeerConnection object.
// https://www.w3.org/TR/webrtc/#dom-rtcpeerconnection-setconfiguration
func (pc *PeerConnection) SetConfiguration(configuration Configuration) (err error) { //nolint:cyclop
	if pc.trace != nil && pc.trace.OnSetConfiguration != nil {
		defer func() {
			if err == nil {
				pc.trace.OnSetConfiguration(configuration)
			}
		}()
	}
	// https://www.w3.org/TR/webrtc/#dom-rtcpeerconnection-setconfiguration (step #2)
	if pc.isClosed.Load() {
		return &rtcerr.InvalidStateError{Err: ErrConnectionClosed}
	}

	// Not in W3C spec, but we validate PeerIdentity cannot be modified.
	if configuration.PeerIdentity != "" {
		if configuration.PeerIdentity != pc.configuration.PeerIdentity {
			return &rtcerr.InvalidModificationError{Err: ErrModifyingPeerIdentity}
		}
	}

	// https://www.w3.org/TR/webrtc/#set-the-configuration (step #3.1 - #3.3)
	if len(configuration.Certificates) > 0 {
		if len(configuration.Certificates) != len(pc.configuration.Certificates) {
			return &rtcerr.InvalidModificationError{Err: ErrModifyingCertificates}
		}

		for i, certificate := range configuration.Certificates {
			if !pc.configuration.Certificates[i].Equals(certificate) {
				return &rtcerr.InvalidModificationError{Err: ErrModifyingCertificates}
			}
		}
		pc.configuration.Certificates = configuration.Certificates
	}

	// https://www.w3.org/TR/webrtc/#set-the-configuration (step #3.4)
	if configuration.BundlePolicy != BundlePolicyUnknown {
		if configuration.BundlePolicy != pc.configuration.BundlePolicy {
			return &rtcerr.InvalidModificationError{Err: ErrModifyingBundlePolicy}
		}
		pc.configuration.BundlePolicy = configuration.BundlePolicy
	}

	// https://www.w3.org/TR/webrtc/#set-the-configuration (step #3.5)
	if configuration.RTCPMuxPolicy != RTCPMuxPolicyUnknown {
		if configuration.RTCPMuxPolicy != pc.configuration.RTCPMuxPolicy {
			return &rtcerr.InvalidModificationError{Err: ErrModifyingRTCPMuxPolicy}
		}
		pc.configuration.RTCPMuxPolicy = configuration.RTCPMuxPolicy
	}

	// RTPHeaderEncryptionPolicy is immutable after construction, like BundlePolicy/RTCPMuxPolicy
	// above; validate it before any of the mutations below are applied.
	if configuration.RTPHeaderEncryptionPolicy != RTPHeaderEncryptionPolicyUnknown {
		if configuration.RTPHeaderEncryptionPolicy != pc.configuration.RTPHeaderEncryptionPolicy {
			return &rtcerr.InvalidModificationError{Err: errModifyingRTPHeaderEncryptionPolicy}
		}
		pc.configuration.RTPHeaderEncryptionPolicy = configuration.RTPHeaderEncryptionPolicy
	}

	// https://www.w3.org/TR/webrtc/#set-the-configuration (step #3.6)
	if configuration.ICECandidatePoolSize != 0 {
		if pc.configuration.ICECandidatePoolSize != configuration.ICECandidatePoolSize &&
			pc.LocalDescription() != nil {
			return &rtcerr.InvalidModificationError{Err: ErrModifyingICECandidatePoolSize}
		}

		// Currently, there is no logic implemented to handle runtime changes to this value.
		// Commenting out to prevent unexpected behavior.
		// nolint:godox
		// TODO: Re-enable this in a future update when proper handling is implemented.
		// pc.configuration.ICECandidatePoolSize = configuration.ICECandidatePoolSize
		pc.log.Warn("Changing ICECandidatePoolSize is not yet supported. The new value will be ignored.")
	}

	// https://www.w3.org/TR/webrtc/#set-the-configuration (step #4-6)
	for _, server := range configuration.ICEServers {
		if err := server.validate(); err != nil {
			return err
		}
	}

	// https://www.w3.org/TR/webrtc/#set-the-configuration (step #7)
	pc.configuration.ICETransportPolicy = configuration.ICETransportPolicy

	// AlwaysNegotiateDataChannels is treated like other zero-value configuration
	// fields: only a non-zero value (true) updates the existing setting.
	if configuration.AlwaysNegotiateDataChannels {
		pc.configuration.AlwaysNegotiateDataChannels = configuration.AlwaysNegotiateDataChannels
	}

	// https://www.w3.org/TR/webrtc/#set-the-configuration (step #8)
	// nolint:godox
	// TODO: If the new ICE candidate pool size changes the existing setting,
	// this may result in immediate gathering of new pooled candidates,
	// or discarding of existing pooled candidates
	if pc.configuration.ICECandidatePoolSize != configuration.ICECandidatePoolSize {
		pc.log.Warn("Dynamic ICE candidate pool adjustment is not yet supported")
	}

	// https://www.w3.org/TR/webrtc/#set-the-configuration (step #9)
	// Update the ICE gatherer so new servers take effect at the next gathering phase.
	if pc.iceGatherer != nil {
		if err := pc.iceGatherer.updateServers(configuration.ICEServers, pc.configuration.ICETransportPolicy); err != nil {
			pc.log.Debugf("Could not update ICE gatherer servers: %v", err)
		}
	}

	pc.configuration.ICEServers = configuration.ICEServers

	return nil
}

// GetConfiguration returns a Configuration object representing the current
// configuration of this PeerConnection object. The returned object is a
// copy and direct mutation on it will not take affect until SetConfiguration
// has been called with Configuration passed as its only argument.
// https://www.w3.org/TR/webrtc/#dom-rtcpeerconnection-getconfiguration
func (pc *PeerConnection) GetConfiguration() Configuration {
	return pc.configuration
}

func (pc *PeerConnection) ID() string {
	pc.mu.RLock()
	defer pc.mu.RUnlock()

	return pc.id
}

// hasLocalDescriptionChanged returns whether local media (rtpTransceivers) has changed
// caller of this method should hold `pc.mu` lock.
func (pc *PeerConnection) hasLocalDescriptionChanged(desc *SessionDescription) bool {
	for _, t := range pc.rtpTransceivers {
		m := getByMid(t.Mid(), desc)
		if m == nil {
			return true
		}

		if !isRejectedMediaSection(m) && getPeerDirection(m, desc.parsed) != t.Direction() {
			return true
		}
	}

	return false
}

func (pc *PeerConnection) nextDTLSCertificate() (*Certificate, error) {
	if len(pc.configuration.Certificates) == 1 {
		pc.log.Warn("Only one certificate configured for DTLS restart; generating a new certificate")

		return GenerateCertificate(pc.configuration.Certificates[0].privateKey)
	}
	next := (pc.certificateIndex + 1) % len(pc.configuration.Certificates)
	certificate := pc.configuration.Certificates[next]
	if !certificate.Expires().IsZero() && time.Now().After(certificate.Expires()) {
		return nil, &rtcerr.InvalidAccessError{Err: ErrCertificateExpired}
	}

	return &certificate, nil
}

// CreateOffer starts the PeerConnection and generates the localDescription
// https://w3c.github.io/webrtc-pc/#dom-rtcpeerconnection-createoffer
//
//nolint:cyclop
func (pc *PeerConnection) CreateOffer(options *OfferOptions) (offer SessionDescription, err error) {
	if pc.trace != nil {
		if pc.trace.OnCreateOffer != nil {
			pc.trace.OnCreateOffer(options)
		}
		defer func() {
			if err != nil && pc.trace.OnCreateOfferFailure != nil {
				pc.trace.OnCreateOfferFailure(err)
			} else if err == nil && pc.trace.OnCreateOfferSuccess != nil {
				pc.trace.OnCreateOfferSuccess(&offer)
			}
		}()
	}
	useIdentity := pc.idpLoginURL != nil
	switch {
	case useIdentity:
		return SessionDescription{}, errIdentityProviderNotImplemented
	case pc.isClosed.Load():
		return SessionDescription{}, &rtcerr.InvalidStateError{Err: ErrConnectionClosed}
	}

	// DTLS restart offers also restart ICE.
	if options != nil && (options.ICERestart || options.DTLSRestart) && pc.iceGatherer.getAgent() != nil {
		if err = pc.iceTransport.restart(); err != nil {
			return SessionDescription{}, err
		}
	}

	var descr *sdp.SessionDescription

	// This may be necessary to recompute if, for example, createOffer was called when only an
	// audio RTCRtpTransceiver was added to connection, but while performing the in-parallel
	// steps to create an offer, a video RTCRtpTransceiver was added, requiring additional
	// inspection of video system resources.
	count := 0
	pc.mu.Lock()
	defer pc.mu.Unlock()
	dtlsID := pc.dtlsID
	if pc.lastOfferDTLSID != "" {
		dtlsID = pc.lastOfferDTLSID
	}
	certificate := pc.lastOfferCertificate
	if options != nil && options.DTLSRestart {
		dtlsID = rand.Text()
		if pc.currentLocalDescription != nil {
			certificate, err = pc.nextDTLSCertificate()
			if err != nil {
				return SessionDescription{}, err
			}
		}
	}
	offerCertificate := pc.configuration.Certificates[pc.certificateIndex]
	if certificate != nil {
		offerCertificate = *certificate
	}
	for {
		// We cache current transceivers to ensure they aren't
		// mutated during offer generation. We later check if they have
		// been mutated and recompute the offer if necessary.
		currentTransceivers := pc.rtpTransceivers

		// in-parallel steps to create an offer
		// https://w3c.github.io/webrtc-pc/#dfn-in-parallel-steps-to-create-an-offer
		// include unmatched local transceivers
		// update the greater mid if the remote description provides a greater one
		if pc.currentRemoteDescription != nil {
			var numericMid int
			for _, media := range pc.currentRemoteDescription.parsed.MediaDescriptions {
				mid := getMidValue(media)
				if mid == "" {
					continue
				}
				numericMid, err = strconv.Atoi(mid)
				if err != nil {
					continue
				}
				if numericMid > pc.greaterMid {
					pc.greaterMid = numericMid
				}
			}
		}
		for _, t := range currentTransceivers {
			if mid := t.Mid(); mid != "" {
				numericMid, errMid := strconv.Atoi(mid)
				if errMid == nil {
					if numericMid > pc.greaterMid {
						pc.greaterMid = numericMid
					}
				}

				continue
			}
			pc.greaterMid++
			err = t.SetMid(strconv.Itoa(pc.greaterMid))
			if err != nil {
				return SessionDescription{}, err
			}
		}

		if pc.currentRemoteDescription == nil {
			descr, err = pc.generateUnmatchedSDP(currentTransceivers, useIdentity, offerCertificate)
		} else {
			descr, err = pc.generateMatchedSDP(
				currentTransceivers,
				useIdentity,
				true, /*includeUnmatched */
				connectionRoleFromDtlsRole(defaultDtlsRoleOffer),
				false,
				offerCertificate,
			)
		}

		if err != nil {
			return SessionDescription{}, err
		}

		if options != nil && options.ICETricklingSupported {
			descr.WithICETrickleAdvertised()
		}
		if pc.api.settingEngine.renomination.enabled {
			descr.WithICERenomination()
		}

		addTLSID(descr, dtlsID)
		updateSDPOrigin(&pc.sdpOrigin, descr)
		sdpBytes, err := descr.Marshal()
		if err != nil {
			return SessionDescription{}, err
		}

		offer = SessionDescription{
			Type:   SDPTypeOffer,
			SDP:    string(sdpBytes),
			parsed: descr,
		}

		// Verify local media hasn't changed during offer
		// generation. Recompute if necessary
		if !pc.hasLocalDescriptionChanged(&offer) {
			break
		}
		count++
		if count >= 128 {
			return SessionDescription{}, errExcessiveRetries
		}
	}

	pc.lastOffer = offer.SDP
	pc.lastOfferDTLSID = dtlsID
	pc.lastOfferCertificate = certificate

	return offer, nil
}

func (pc *PeerConnection) createICEGatherer() (*ICEGatherer, error) {
	gatherer, err := pc.api.NewICEGatherer(ICEGatherOptions{
		ICEServers:           pc.configuration.getICEServers(),
		ICEGatherPolicy:      pc.configuration.ICETransportPolicy,
		ICECandidatePoolSize: pc.configuration.ICECandidatePoolSize,
	})
	if err != nil {
		return nil, err
	}
	if pc.trace != nil && pc.trace.OnICECandidate != nil {
		gatherer.internalOnLocalCandidateHandler.Store(pc.trace.OnICECandidate)
	}
	if pc.trace != nil && pc.trace.OnICEGatheringStateChange != nil {
		gatherer.internalOnStateChangeHandler.Store(func(state ICEGathererState) {
			switch state {
			case ICEGathererStateGathering:
				pc.trace.OnICEGatheringStateChange(ICEGatheringStateGathering)
			case ICEGathererStateComplete:
				pc.trace.OnICEGatheringStateChange(ICEGatheringStateComplete)
			default:
			}
		})
	}

	return gatherer, nil
}

// Update the PeerConnectionState given the state of relevant transports
// https://www.w3.org/TR/webrtc/#rtcpeerconnectionstate-enum
//
//nolint:cyclop
func (pc *PeerConnection) updateConnectionState(
	iceConnectionState ICEConnectionState,
	dtlsTransportState DTLSTransportState,
) {
	// Close sets the closed state without firing an event.
	if pc.isClosed.Load() {
		return
	}

	connectionState := PeerConnectionStateNew
	switch {
	// Any of the RTCIceTransports or RTCDtlsTransports are in a "failed" state.
	case iceConnectionState == ICEConnectionStateFailed || dtlsTransportState == DTLSTransportStateFailed:
		connectionState = PeerConnectionStateFailed

	// Any of the RTCIceTransports or RTCDtlsTransports are in the "disconnected"
	// state and none of them are in the "failed" or "connecting" or "checking" state.  */
	case iceConnectionState == ICEConnectionStateDisconnected:
		connectionState = PeerConnectionStateDisconnected

	// None of the previous states apply and all RTCIceTransports are in the "new" or "closed" state,
	// and all RTCDtlsTransports are in the "new" or "closed" state, or there are no transports.
	case (iceConnectionState == ICEConnectionStateNew || iceConnectionState == ICEConnectionStateClosed) &&
		(dtlsTransportState == DTLSTransportStateNew || dtlsTransportState == DTLSTransportStateClosed):
		connectionState = PeerConnectionStateNew

	// None of the previous states apply and any RTCIceTransport is in the "new" or "checking" state or
	// any RTCDtlsTransport is in the "new" or "connecting" state.
	case (iceConnectionState == ICEConnectionStateNew || iceConnectionState == ICEConnectionStateChecking) ||
		(dtlsTransportState == DTLSTransportStateNew || dtlsTransportState == DTLSTransportStateConnecting):
		connectionState = PeerConnectionStateConnecting

	// All RTCIceTransports and RTCDtlsTransports are in the "connected", "completed" or "closed"
	// state and all RTCDtlsTransports are in the "connected" or "closed" state.
	case (iceConnectionState == ICEConnectionStateConnected ||
		iceConnectionState == ICEConnectionStateCompleted || iceConnectionState == ICEConnectionStateClosed) &&
		(dtlsTransportState == DTLSTransportStateConnected || dtlsTransportState == DTLSTransportStateClosed):
		connectionState = PeerConnectionStateConnected
	}

	if pc.connectionState.Load() == connectionState {
		return
	}

	pc.onConnectionStateChange(connectionState)
}

func (pc *PeerConnection) createICETransport() *ICETransport {
	transport := pc.api.NewICETransport(pc.iceGatherer)
	transport.internalOnConnectionStateChangeHandler.Store(func(state ICETransportState) {
		var cs ICEConnectionState
		switch state {
		case ICETransportStateNew:
			cs = ICEConnectionStateNew
		case ICETransportStateChecking:
			cs = ICEConnectionStateChecking
		case ICETransportStateConnected:
			cs = ICEConnectionStateConnected
		case ICETransportStateCompleted:
			cs = ICEConnectionStateCompleted
		case ICETransportStateFailed:
			cs = ICEConnectionStateFailed
		case ICETransportStateDisconnected:
			cs = ICEConnectionStateDisconnected
		case ICETransportStateClosed:
			cs = ICEConnectionStateClosed
		default:
			pc.log.Warnf("OnConnectionStateChange: unhandled ICE state: %s", state)

			return
		}
		pc.onICEConnectionStateChange(cs)
		pc.updateConnectionState(cs, pc.dtlsTransport.State())
	})

	return transport
}

// CreateAnswer starts the PeerConnection and generates the localDescription.
//
//nolint:cyclop
func (pc *PeerConnection) CreateAnswer(options *AnswerOptions) (answer SessionDescription, err error) {
	if pc.trace != nil {
		if pc.trace.OnCreateAnswer != nil {
			pc.trace.OnCreateAnswer(options)
		}
		defer func() {
			if err != nil && pc.trace.OnCreateAnswerFailure != nil {
				pc.trace.OnCreateAnswerFailure(err)
			} else if err == nil && pc.trace.OnCreateAnswerSuccess != nil {
				pc.trace.OnCreateAnswerSuccess(&answer)
			}
		}()
	}
	useIdentity := pc.idpLoginURL != nil
	remoteDesc := pc.RemoteDescription()
	switch {
	case remoteDesc == nil:
		return SessionDescription{}, &rtcerr.InvalidStateError{Err: ErrNoRemoteDescription}
	case useIdentity:
		return SessionDescription{}, errIdentityProviderNotImplemented
	case pc.isClosed.Load():
		return SessionDescription{}, &rtcerr.InvalidStateError{Err: ErrConnectionClosed}
	case pc.signalingState.Get() != SignalingStateHaveRemoteOffer &&
		pc.signalingState.Get() != SignalingStateHaveLocalPranswer:
		return SessionDescription{}, &rtcerr.InvalidStateError{Err: ErrIncorrectSignalingState}
	}

	connectionRole := connectionRoleFromDtlsRole(pc.api.settingEngine.answeringDTLSRole)
	if connectionRole == sdp.ConnectionRole(0) {
		dtlsRole := dtlsRoleFromSDP(remoteDesc.parsed)
		switch dtlsRole {
		case DTLSRoleClient:
			connectionRole = connectionRoleFromDtlsRole(DTLSRoleServer)
		case DTLSRoleServer:
			connectionRole = connectionRoleFromDtlsRole(DTLSRoleClient)
		default:
			connectionRole = connectionRoleFromDtlsRole(defaultDtlsRoleAnswer)
		}

		// If one of the agents is lite and the other one is not, the lite agent must be the controlled agent.
		// If both or neither agents are lite the offering agent is controlling.
		// RFC 8445 S6.1.1
		if isIceLiteSet(remoteDesc.parsed) && !pc.api.settingEngine.candidates.ICELite {
			connectionRole = connectionRoleFromDtlsRole(DTLSRoleServer)
		}
	}
	pc.mu.Lock()
	defer pc.mu.Unlock()

	restartDTLS := remoteDTLSRestart(pc.currentRemoteDescription, pc.currentLocalDescription, remoteDesc)
	// Preserve the negotiated roles unless restarting DTLS.
	// "the answerer MUST insert an SDP "setup" attribute with an attribute value
	// that does not change the previously negotiated DTLS roles"
	// https://www.rfc-editor.org/info/rfc8842/#section-5.3
	if pc.currentLocalDescription != nil && pc.currentRemoteDescription != nil && !restartDTLS {
		if pc.currentLocalDescription.Type == SDPTypeAnswer {
			// An answer that rejected every media section has no setup role to preserve.
			if role := dtlsRoleFromSDP(pc.currentLocalDescription.parsed); role != DTLSRoleAuto {
				connectionRole = connectionRoleFromDtlsRole(role)
			}
		} else {
			switch dtlsRoleFromSDP(pc.currentRemoteDescription.parsed) {
			case DTLSRoleClient:
				connectionRole = connectionRoleFromDtlsRole(DTLSRoleServer)
			case DTLSRoleServer:
				connectionRole = connectionRoleFromDtlsRole(DTLSRoleClient)
			default:
			}
		}
	}

	descr, err := pc.generateMatchedSDP(
		pc.rtpTransceivers,
		useIdentity,
		false, /*includeUnmatched */
		connectionRole,
		pc.api.settingEngine.ignoreRidPauseForRecv,
		pc.configuration.Certificates[pc.certificateIndex],
	)
	if err != nil {
		return SessionDescription{}, err
	}

	if options != nil && options.ICETricklingSupported {
		descr.WithICETrickleAdvertised()
	}
	if pc.api.settingEngine.renomination.enabled {
		descr.WithICERenomination()
	}

	if remoteTLSID(remoteDesc.parsed) != "" {
		dtlsID := pc.dtlsID
		if dtlsID == "" || restartDTLS {
			dtlsID = rand.Text()
		}
		addTLSID(descr, dtlsID)
	}
	updateSDPOrigin(&pc.sdpOrigin, descr)
	sdpBytes, err := descr.Marshal()
	if err != nil {
		return SessionDescription{}, err
	}

	desc := SessionDescription{
		Type:   SDPTypeAnswer,
		SDP:    string(sdpBytes),
		parsed: descr,
	}
	pc.lastAnswer = desc.SDP

	return desc, nil
}

// 4.4.1.6 Set the SessionDescription
//
//nolint:cyclop
func (pc *PeerConnection) setDescription(sd *SessionDescription, op stateChangeOp) error {
	switch {
	case pc.isClosed.Load():
		return &rtcerr.InvalidStateError{Err: ErrConnectionClosed}
	case NewSDPType(sd.Type.String()) == SDPTypeUnknown:
		return &rtcerr.TypeError{
			Err: fmt.Errorf("%w: '%d' is not a valid enum value of type SDPType", errPeerConnSDPTypeInvalidValue, sd.Type),
		}
	}

	nextState, err := func() (SignalingState, error) {
		pc.mu.Lock()
		defer pc.mu.Unlock()

		cur := pc.SignalingState()
		setLocal := stateChangeOpSetLocal
		setRemote := stateChangeOpSetRemote
		newSDPDoesNotMatchOffer := &rtcerr.InvalidModificationError{Err: errSDPDoesNotMatchOffer}
		newSDPDoesNotMatchAnswer := &rtcerr.InvalidModificationError{Err: errSDPDoesNotMatchAnswer}

		var nextState SignalingState
		var err error
		switch op {
		case setLocal:
			switch sd.Type {
			// stable->SetLocal(offer)->have-local-offer
			case SDPTypeOffer:
				if sd.SDP != pc.lastOffer {
					return nextState, newSDPDoesNotMatchOffer
				}
				nextState, err = checkNextSignalingState(cur, SignalingStateHaveLocalOffer, setLocal, sd.Type)
				if err == nil {
					pc.pendingLocalDescription = sd
					pc.pendingLocalCertificate = pc.lastOfferCertificate
				}
			// have-remote-offer->SetLocal(answer)->stable
			// have-local-pranswer->SetLocal(answer)->stable
			case SDPTypeAnswer:
				if sd.SDP != pc.lastAnswer {
					return nextState, newSDPDoesNotMatchAnswer
				}
				nextState, err = checkNextSignalingState(cur, SignalingStateStable, setLocal, sd.Type)
				if err == nil {
					pc.currentLocalDescription = sd
					pc.currentRemoteDescription = pc.pendingRemoteDescription
					pc.pendingRemoteDescription = nil
					pc.pendingLocalDescription = nil
					pc.dtlsID = remoteTLSID(sd.parsed)
					pc.lastOfferCertificate, pc.pendingLocalCertificate = nil, nil
					pc.lastOfferDTLSID = ""
				}
			case SDPTypeRollback:
				nextState, err = checkNextSignalingState(cur, SignalingStateStable, setLocal, sd.Type)
				if err == nil {
					pc.pendingLocalDescription = nil
					pc.lastOfferCertificate, pc.pendingLocalCertificate = nil, nil
					pc.lastOfferDTLSID = ""
				}
			// have-remote-offer->SetLocal(pranswer)->have-local-pranswer
			case SDPTypePranswer:
				if sd.SDP != pc.lastAnswer {
					return nextState, newSDPDoesNotMatchAnswer
				}
				nextState, err = checkNextSignalingState(cur, SignalingStateHaveLocalPranswer, setLocal, sd.Type)
				if err == nil {
					pc.pendingLocalDescription = sd
				}
			default:
				return nextState, &rtcerr.OperationError{Err: fmt.Errorf("%w: %s(%s)", errPeerConnStateChangeInvalid, op, sd.Type)}
			}
		case setRemote:
			switch sd.Type {
			// stable->SetRemote(offer)->have-remote-offer
			case SDPTypeOffer:
				nextState, err = checkNextSignalingState(cur, SignalingStateHaveRemoteOffer, setRemote, sd.Type)
				if err == nil {
					pc.pendingRemoteDescription = sd
					pc.lastOfferCertificate = nil
					pc.lastOfferDTLSID = ""
				}
			// have-local-offer->SetRemote(answer)->stable
			// have-remote-pranswer->SetRemote(answer)->stable
			case SDPTypeAnswer:
				nextState, err = checkNextSignalingState(cur, SignalingStateStable, setRemote, sd.Type)
				if err == nil {
					pc.currentRemoteDescription = sd
					pc.currentLocalDescription = pc.pendingLocalDescription
					if certificate := pc.pendingLocalCertificate; certificate != nil {
						if len(pc.configuration.Certificates) == 1 {
							pc.configuration.Certificates = []Certificate{*certificate}
						} else {
							pc.certificateIndex = (pc.certificateIndex + 1) % len(pc.configuration.Certificates)
						}
						pc.dtlsTransport.lock.Lock()
						pc.dtlsTransport.certificates = []Certificate{*certificate}
						pc.dtlsTransport.lock.Unlock()
					}
					pc.dtlsID = remoteTLSID(pc.currentLocalDescription.parsed)
					pc.lastOfferCertificate, pc.pendingLocalCertificate = nil, nil
					pc.lastOfferDTLSID = ""
					pc.pendingRemoteDescription = nil
					pc.pendingLocalDescription = nil
				}
			case SDPTypeRollback:
				nextState, err = checkNextSignalingState(cur, SignalingStateStable, setRemote, sd.Type)
				if err == nil {
					pc.pendingRemoteDescription = nil
				}
			// have-local-offer->SetRemote(pranswer)->have-remote-pranswer
			case SDPTypePranswer:
				nextState, err = checkNextSignalingState(cur, SignalingStateHaveRemotePranswer, setRemote, sd.Type)
				if err == nil {
					pc.pendingRemoteDescription = sd
				}
			default:
				return nextState, &rtcerr.OperationError{Err: fmt.Errorf("%w: %s(%s)", errPeerConnStateChangeInvalid, op, sd.Type)}
			}
			if err == nil {
				close(pc.remoteDescriptionChanged)
				pc.remoteDescriptionChanged = make(chan struct{})
			}
		default:
			return nextState, &rtcerr.OperationError{Err: fmt.Errorf("%w: %q", errPeerConnStateChangeUnhandled, op)}
		}

		return nextState, err
	}()

	if err == nil {
		pc.signalingState.Set(nextState)
		if pc.signalingState.Get() == SignalingStateStable {
			pc.isNegotiationNeeded.Store(false)
			pc.mu.Lock()
			pc.onNegotiationNeeded()
			pc.mu.Unlock()
		}
		pc.onSignalingStateChange(nextState)
	}

	return err
}

// SetLocalDescription sets the SessionDescription of the local peer.
//
//nolint:cyclop
func (pc *PeerConnection) SetLocalDescription(desc SessionDescription) (err error) {
	if pc.trace != nil {
		if pc.trace.OnSetLocalDescription != nil {
			pc.trace.OnSetLocalDescription(&desc)
		}
		defer func() {
			if err != nil && pc.trace.OnSetLocalDescriptionFailure != nil {
				pc.trace.OnSetLocalDescriptionFailure(err)
			} else if err == nil && pc.trace.OnSetLocalDescriptionSuccess != nil {
				pc.trace.OnSetLocalDescriptionSuccess(pc.LocalDescription())
			}
		}()
	}
	if pc.isClosed.Load() {
		return &rtcerr.InvalidStateError{Err: ErrConnectionClosed}
	}

	pc.mu.RLock()
	haveLocalDescription := pc.currentLocalDescription != nil
	restartDTLS := remoteDTLSRestart(pc.currentRemoteDescription, pc.currentLocalDescription, pc.pendingRemoteDescription)
	pc.mu.RUnlock()

	// JSEP 5.4
	if desc.SDP == "" {
		switch desc.Type {
		case SDPTypeAnswer, SDPTypePranswer:
			desc.SDP = pc.lastAnswer
		case SDPTypeOffer:
			desc.SDP = pc.lastOffer
		default:
			return &rtcerr.InvalidModificationError{
				Err: fmt.Errorf("%w: %s", errPeerConnSDPTypeInvalidValueSetLocalDescription, desc.Type),
			}
		}
	}

	desc.parsed = &sdp.SessionDescription{}
	if err := desc.parsed.UnmarshalString(desc.SDP); err != nil {
		return err
	}
	if err := pc.setDescription(&desc, stateChangeOpSetLocal); err != nil {
		return err
	}
	pc.dtlsTransport.lock.Lock()
	pc.dtlsTransport.setLocalCertificateStats()
	pc.dtlsTransport.lock.Unlock()

	// Our own local description declares what we're willing to receive (RFC 9335 Section 4). If a
	// renegotiation changes that declaration (for example, an answer that now includes Cryptex where
	// the previous one didn't), reflect it on the already-started SRTP session so incoming Cryptex
	// packets from the peer aren't dropped. This is only computed here; it's applied below, once
	// the rest of this call is guaranteed to succeed.
	pc.mu.Lock()
	newRemoteCryptexMode, cryptexErr := pc.cryptexModeFromSDP(desc.parsed)
	pc.mu.Unlock()
	if cryptexErr != nil {
		// Our own generated/accepted SDP should never fail this check; leave the receive mode
		// unchanged rather than surfacing a spurious error caused by our own description.
		pc.log.Warnf("Unexpected error computing local Cryptex mode from local description: %v", cryptexErr)
	}

	currentTransceivers := append([]*RTPTransceiver{}, pc.GetTransceivers()...)

	if desc.Type == SDPTypeOffer && haveLocalDescription {
		// The peer can report on the offered SSRCs before we get its answer.
		for _, transceiver := range currentTransceivers {
			if sender := transceiver.Sender(); sender != nil {
				sender.reserveRTCPAliases()
			}
		}
	}

	weAnswer := desc.Type == SDPTypeAnswer
	remoteDesc := pc.RemoteDescription()
	if weAnswer && remoteDesc != nil {
		pc.setRemotePayloadTypes(currentTransceivers)
		_ = setRTPTransceiverCurrentDirection(&desc, currentTransceivers, false)
		if err := pc.startRTPSenders(currentTransceivers); err != nil {
			return err
		}
		pc.configureRTPReceivers(haveLocalDescription, remoteDesc, currentTransceivers)
		pc.ops.Enqueue(func() {
			if restartDTLS {
				pc.restartDTLS(remoteDesc, &desc)
			}
			pc.startRTP(remoteDesc, currentTransceivers)
		})
	}

	// Only apply the Cryptex receive mode now that the call above is guaranteed to succeed, and
	// only via the ops queue so this is ordered against the initial negotiation's startTransports
	// call (which sets these same fields) instead of racing it.
	if cryptexErr == nil {
		pc.ops.Enqueue(func() {
			if err := pc.dtlsTransport.updateCryptexModes(
				pc.dtlsTransport.getLocalCryptexMode(), newRemoteCryptexMode,
			); err != nil {
				pc.log.Warnf("Failed to update Cryptex receive mode: %v", err)
			}
		})
	}

	mediaSection, ok := selectCandidateMediaSection(desc.parsed)
	if ok {
		pc.iceGatherer.setMediaStreamIdentification(mediaSection.SDPMid, mediaSection.SDPMLineIndex)
	}

	pc.iceGatherer.flushCandidates()

	if pc.iceGatherer.State() == ICEGathererStateNew {
		return pc.iceGatherer.Gather()
	}

	return nil
}

// LocalDescription returns PendingLocalDescription if it is not null and
// otherwise it returns CurrentLocalDescription. This property is used to
// determine if SetLocalDescription has already been called.
// https://www.w3.org/TR/webrtc/#dom-rtcpeerconnection-localdescription
func (pc *PeerConnection) LocalDescription() *SessionDescription {
	if pendingLocalDescription := pc.PendingLocalDescription(); pendingLocalDescription != nil {
		return pendingLocalDescription
	}

	return pc.CurrentLocalDescription()
}

//nolint:cyclop // Validate independent SDP constraints before changing signaling state.
func (pc *PeerConnection) validateRemoteDescription(desc *SessionDescription) error {
	mediaTypes := make(map[string]string, len(desc.parsed.MediaDescriptions))
	for _, media := range desc.parsed.MediaDescriptions {
		mid := getMidValue(media)
		if _, exists := mediaTypes[mid]; mid != "" && exists {
			return fmt.Errorf("%w: %q", errPeerConnRemoteDescriptionDuplicateMid, mid)
		}
		mediaTypes[mid] = media.MediaName.Media
	}

	if desc.Type == SDPTypeOffer {
		pc.mu.RLock()
		defer pc.mu.RUnlock()
		for _, current := range []*SessionDescription{pc.currentLocalDescription, pc.currentRemoteDescription} {
			if current == nil {
				continue
			}
			for _, media := range current.parsed.MediaDescriptions {
				mid := getMidValue(media)
				if kind, exists := mediaTypes[mid]; mid != "" && exists && kind != media.MediaName.Media {
					return &rtcerr.InvalidAccessError{Err: fmt.Errorf("%w: mid %q from %s to %s",
						errPeerConnRemoteMediaTypeChanged, mid, media.MediaName.Media, kind)}
				}
			}
		}

		return nil
	}
	if desc.Type != SDPTypeAnswer && desc.Type != SDPTypePranswer {
		return nil
	}
	offer := pc.PendingLocalDescription()
	if offer == nil {
		return nil
	}
	if len(desc.parsed.MediaDescriptions) != len(offer.parsed.MediaDescriptions) {
		return &rtcerr.OperationError{Err: errSDPDoesNotMatchOffer}
	}
	for i, media := range desc.parsed.MediaDescriptions {
		offered := offer.parsed.MediaDescriptions[i]
		if media.MediaName.Media != offered.MediaName.Media || getMidValue(media) != getMidValue(offered) {
			return &rtcerr.OperationError{Err: errSDPDoesNotMatchOffer}
		}
		_, bundleOnly := media.Attribute("bundle-only")
		if media.MediaName.Media == mediaSectionApplication || (media.MediaName.Port.Value == 0 && !bundleOnly) {
			continue
		}
		offerDirection := getPeerDirection(offered, offer.parsed)
		answerDirection := getPeerDirection(media, desc.parsed)
		if offerDirection != RTPTransceiverDirectionSendrecv &&
			answerDirection != RTPTransceiverDirectionInactive && answerDirection != offerDirection.Revers() {
			return &rtcerr.OperationError{Err: fmt.Errorf("%w: incompatible direction for mid %q",
				errSDPDoesNotMatchOffer, getMidValue(media))}
		}
	}
	if err := checkAnswerRids(offer.parsed, desc.parsed); err != nil {
		return &rtcerr.InvalidAccessError{Err: err}
	}

	return nil
}

// SetRemoteDescription sets the SessionDescription of the remote peer.
//
//nolint:cyclop
func (pc *PeerConnection) SetRemoteDescription(desc SessionDescription) (err error) {
	if pc.trace != nil {
		if pc.trace.OnSetRemoteDescription != nil {
			pc.trace.OnSetRemoteDescription(&desc)
		}
		defer func() {
			if err != nil && pc.trace.OnSetRemoteDescriptionFailure != nil {
				pc.trace.OnSetRemoteDescriptionFailure(err)
			} else if err == nil && pc.trace.OnSetRemoteDescriptionSuccess != nil {
				pc.trace.OnSetRemoteDescriptionSuccess()
			}
		}()
	}
	if pc.isClosed.Load() {
		return &rtcerr.InvalidStateError{Err: ErrConnectionClosed}
	}

	if pc.configuration.PeerIdentity != "" {
		return &rtcerr.NotSupportedError{Err: errIdentityProviderNotImplemented}
	}

	parsed, unmarshalErr := desc.Unmarshal()
	if unmarshalErr != nil {
		return unmarshalErr
	}
	desc.parsed = parsed

	if err = pc.validateRemoteDescription(&desc); err != nil {
		return err
	}

	// Validate the Cryptex mode before committing any signaling state, so that a rejected
	// description leaves the PeerConnection in its pre-call state (RFC 9429 Section 5.10).
	pc.mu.Lock()
	localCryptexMode, remoteCryptexMode, cryptexErr := pc.getCryptexModes(desc.parsed)
	pc.mu.Unlock()
	if cryptexErr != nil {
		return cryptexErr
	}

	iceDetails, err := extractICEDetails(desc.parsed, pc.log)
	allRejected := !slices.ContainsFunc(desc.parsed.MediaDescriptions, func(media *sdp.MediaDescription) bool {
		return !isRejectedMediaSection(media)
	})
	if errors.Is(err, ErrSessionDescriptionMissingIceUfrag) && allRejected && pc.CurrentRemoteDescription() != nil {
		iceDetails, err = &sdpICEDetails{}, nil
	}
	if err != nil {
		return err
	}

	fingerprint, fingerprintHash, err := extractFingerprint(desc.parsed)
	if err != nil {
		return err
	}

	pc.mu.RLock()
	isRenegotiation := pc.currentRemoteDescription != nil
	restartDTLS := remoteDTLSRestart(pc.currentRemoteDescription, pc.currentLocalDescription, &desc) ||
		(desc.Type == SDPTypeAnswer && pc.pendingLocalCertificate != nil)
	var restartErr error
	if restartDTLS {
		restartErr = pc.validateDTLSRestart(&desc)
	}
	pc.mu.RUnlock()
	if restartErr != nil {
		return &rtcerr.OperationError{Err: restartErr}
	}
	if dtlsRole := pc.api.settingEngine.answeringDTLSRole; desc.Type == SDPTypeOffer &&
		(!isRenegotiation || restartDTLS) && dtlsRole == dtlsRoleFromSDP(desc.parsed) {
		return &rtcerr.InvalidAccessError{Err: errPeerConnRemoteOfferDTLSRoleConflict}
	}

	if err = pc.setDescription(&desc, stateChangeOpSetRemote); err != nil {
		return err
	}

	if err = pc.api.mediaEngine.updateFromRemoteDescription(*desc.parsed); err != nil {
		return err
	}

	pc.simulcastExtensions.Store(pc.api.mediaEngine.simulcastExtensionIDs())

	canTrickle := hasICETrickleOption(desc.parsed)
	pc.mu.Lock()
	switch desc.Type {
	case SDPTypeOffer, SDPTypeAnswer, SDPTypePranswer:
		if canTrickle {
			pc.canTrickleICECandidates = ICETrickleCapabilitySupported
		} else {
			pc.canTrickleICECandidates = ICETrickleCapabilityUnsupported
		}
	default:
		pc.canTrickleICECandidates = ICETrickleCapabilityUnknown
	}
	pc.mu.Unlock()

	// Disable RTX/FEC on RTPSenders if the remote didn't support it
	for _, sender := range pc.GetSenders() {
		sender.configureRTXAndFEC()
	}

	var transceiver *RTPTransceiver
	localTransceivers := append([]*RTPTransceiver{}, pc.GetTransceivers()...)

	weOffer := desc.Type == SDPTypeAnswer

	if !weOffer { //nolint:nestif
		for _, media := range pc.RemoteDescription().parsed.MediaDescriptions {
			midValue := getMidValue(media)
			if midValue == "" {
				return errPeerConnRemoteDescriptionWithoutMidValue
			}

			if media.MediaName.Media == mediaSectionApplication {
				continue
			}

			kind := NewRTPCodecType(media.MediaName.Media)
			direction := getPeerDirection(media, pc.RemoteDescription().parsed)
			if kind == 0 {
				continue
			}

			transceiver, localTransceivers = findByMid(midValue, localTransceivers)
			switch {
			case transceiver == nil:
				transceiver, localTransceivers = satisfyTypeAndDirection(kind, direction, localTransceivers)
			case isRejectedMediaSection(media):
				if err = transceiver.Stop(); err != nil {
					return err
				}
			case direction == RTPTransceiverDirectionInactive:
				if err = transceiver.deactivate(); err != nil {
					return err
				}
			}
			if transceiver != nil {
				transceiver.setCurrentRemoteDirection(direction)
				if err = transceiver.updateCodecPreferencesFromRemoteDescription(media); err != nil {
					return err
				}
			}

			switch {
			case transceiver == nil:
				receiver, receiverErr := pc.api.NewRTPReceiver(kind, pc.dtlsTransport)
				if receiverErr != nil {
					return receiverErr
				}

				localDirection := RTPTransceiverDirectionRecvonly
				if direction == RTPTransceiverDirectionRecvonly {
					localDirection = RTPTransceiverDirectionSendonly
				} else if direction == RTPTransceiverDirectionInactive {
					localDirection = RTPTransceiverDirectionInactive
				}

				transceiver = newRTPTransceiver(receiver, nil, localDirection, kind, pc.api)
				transceiver.setCurrentRemoteDirection(direction)
				if err = transceiver.setCodecPreferencesFromRemoteDescription(media); err != nil {
					return err
				}
				pc.mu.Lock()
				pc.addRTPTransceiver(transceiver)
				pc.mu.Unlock()

			case transceiver.stopped.Load():
				continue
			case direction == RTPTransceiverDirectionRecvonly:
				if transceiver.Direction() == RTPTransceiverDirectionSendrecv {
					transceiver.setDirection(RTPTransceiverDirectionSendonly)
				} else if transceiver.Direction() == RTPTransceiverDirectionRecvonly {
					transceiver.setDirection(RTPTransceiverDirectionInactive)
				}
			case direction == RTPTransceiverDirectionSendrecv:
				if transceiver.Direction() == RTPTransceiverDirectionSendonly {
					transceiver.setDirection(RTPTransceiverDirectionSendrecv)
				} else if transceiver.Direction() == RTPTransceiverDirectionInactive {
					transceiver.setDirection(RTPTransceiverDirectionRecvonly)
				}
			case direction == RTPTransceiverDirectionSendonly:
				if transceiver.Direction() == RTPTransceiverDirectionInactive {
					transceiver.setDirection(RTPTransceiverDirectionRecvonly)
				}
			}

			if transceiver.Mid() == "" {
				if err = transceiver.SetMid(midValue); err != nil {
					return err
				}
			}
		}
	}

	if isRenegotiation && iceDetails.Ufrag != "" &&
		pc.iceTransport.haveRemoteCredentialsChange(iceDetails.Ufrag, iceDetails.Password) {
		// An ICE Restart only happens implicitly for a SetRemoteDescription of type offer
		if !weOffer {
			if err = pc.iceTransport.restart(); err != nil {
				return err
			}
		}

		if err = pc.iceTransport.setRemoteCredentials(iceDetails.Ufrag, iceDetails.Password); err != nil {
			return err
		}
	}

	for i := range iceDetails.Candidates {
		if err = pc.iceTransport.AddRemoteCandidate(&iceDetails.Candidates[i]); err != nil {
			return err
		}
	}

	currentTransceivers := append([]*RTPTransceiver{}, pc.GetTransceivers()...)
	pc.setRemotePayloadTypes(currentTransceivers)

	if isRenegotiation { //nolint:nestif
		if weOffer {
			_ = setRTPTransceiverCurrentDirection(&desc, currentTransceivers, true)
			if err = pc.startRTPSenders(currentTransceivers); err != nil {
				return err
			}
			pc.configureRTPReceivers(true, &desc, currentTransceivers)
			pc.ops.Enqueue(func() {
				if restartDTLS {
					pc.restartDTLS(&desc, pc.CurrentLocalDescription())
				}
				pc.startRTP(&desc, currentTransceivers)
			})
		}

		// Only apply the negotiated Cryptex modes now that the renegotiation is guaranteed to
		// succeed, and only via the ops queue so this is ordered against the initial
		// negotiation's startTransports call (which sets these same fields) instead of racing it.
		pc.ops.Enqueue(func() {
			if updateErr := pc.dtlsTransport.updateCryptexModes(localCryptexMode, remoteCryptexMode); updateErr != nil {
				pc.log.Warnf("Failed to update Cryptex mode during renegotiation: %v", updateErr)
			}
		})

		return nil
	}

	remoteIsLite := isIceLiteSet(desc.parsed)

	iceRole := ICERoleControlled
	// If one of the agents is lite and the other one is not, the lite agent must be the controlled agent.
	// If both or neither agents are lite the offering agent is controlling.
	// RFC 8445 S6.1.1
	if (weOffer && remoteIsLite == pc.api.settingEngine.candidates.ICELite) ||
		(remoteIsLite && !pc.api.settingEngine.candidates.ICELite) {
		iceRole = ICERoleControlling
	}

	// Start the networking in a new routine since it will block until
	// the connection is actually established.
	if weOffer {
		_ = setRTPTransceiverCurrentDirection(&desc, currentTransceivers, true)
		if err := pc.startRTPSenders(currentTransceivers); err != nil {
			return err
		}

		pc.configureRTPReceivers(false, &desc, currentTransceivers)
	}

	pc.ops.Enqueue(func() {
		pc.startTransports(
			iceRole,
			dtlsRoleFromSDP(desc.parsed),
			remoteIsLite,
			iceDetails.Ufrag,
			iceDetails.Password,
			fingerprint,
			fingerprintHash,
			localCryptexMode,
			remoteCryptexMode,
		)
		if weOffer {
			pc.startRTP(&desc, currentTransceivers)
		}
	})

	return nil
}

// setRemotePayloadTypes uses the current description for negotiated MIDs and the
// pending description for MIDs that are being negotiated for the first time.
func (pc *PeerConnection) setRemotePayloadTypes(transceivers []*RTPTransceiver) {
	pc.mu.RLock()
	defer pc.mu.RUnlock()

	mediaByMID := make(map[string]*sdp.MediaDescription)
	for _, desc := range []*SessionDescription{pc.pendingRemoteDescription, pc.currentRemoteDescription} {
		if desc == nil || desc.parsed == nil {
			continue
		}
		for _, media := range desc.parsed.MediaDescriptions {
			if mid := getMidValue(media); mid != "" {
				mediaByMID[mid] = media
			}
		}
	}

	for _, transceiver := range transceivers {
		transceiver.setRemotePayloadTypes(mediaByMID[transceiver.Mid()], pc.pendingRemoteDescription != nil)
	}
}

// bundleGroupMids returns the full list of mids in a=group:BUNDLE, in order. The first entry is the
// BUNDLE tag mid, whose media section carries TRANSPORT-category attributes (RFC 9143 Section 7.1.3)
// shared by every section in the group, whether or not that section repeats the attribute itself.
func bundleGroupMids(desc *sdp.SessionDescription) []string {
	groupAttribute, ok := desc.Attribute(sdp.AttrKeyGroup)
	if !ok || !strings.Contains(groupAttribute, "BUNDLE") {
		return nil
	}

	fields := strings.Split(groupAttribute, " ")
	if len(fields) < 2 {
		return nil
	}

	return fields[1:]
}

// bundleTagMediaDescription returns the media section identified as the BUNDLE group's tag mid
// (the first mid in a=group:BUNDLE), which carries attributes shared by every bundled section.
func bundleTagMediaDescription(desc *sdp.SessionDescription) *sdp.MediaDescription {
	tagMid := extractBundleID(desc)
	if tagMid == "" {
		return nil
	}

	for _, media := range desc.MediaDescriptions {
		if getMidValue(media) == tagMid {
			return media
		}
	}

	return nil
}

// mediaSectionCryptexState reports whether media counts as active for negotiation purposes, whether
// it carries RTP (as opposed to data channel) traffic, and whether Cryptex applies to it.
//
// RFC 9335 assigns a=cryptex to the TRANSPORT attribute category when BUNDLE is used, and RFC 9143
// Section 7.1.3 defines TRANSPORT attributes as being carried only on the BUNDLE tag section in
// answers and subsequent offers (and omitted from bundle-only sections even in an initial offer),
// applying to every section in the group regardless of which section physically carries it -- this
// holds even if the tag section itself isn't an RTP section (RFC 9143 gives the analogous example of
// a=rtcp-mux appearing on a non-RTP tag). So a section without its own copy still inherits Cryptex
// from the BUNDLE tag rather than being treated as lacking support.
func mediaSectionCryptexState(
	media, bundleTagMedia *sdp.MediaDescription, bundleMids []string,
) (active, isRTP, hasCryptex bool) {
	// RFC 9143 Section 6/7.2: a zero-port m-line with a=bundle-only is requesting
	// inclusion in the BUNDLE group, not rejecting the media section.
	_, bundleOnly := media.Attribute("bundle-only")
	if media.MediaName.Port.Value == 0 && !bundleOnly {
		return false, false, false
	}

	if media.MediaName.Media == mediaSectionApplication {
		return true, false, false
	}

	hasCryptex = isCryptexSet(media)
	if !hasCryptex && bundleTagMedia != nil && slices.Contains(bundleMids, getMidValue(media)) {
		hasCryptex = isCryptexSet(bundleTagMedia)
	}

	return true, true, hasCryptex
}

func cryptexNegotiatedInSDP(desc *sdp.SessionDescription) (negotiatedForAnyMedia, negotiatedForAllMedia bool) {
	negotiatedForAnyMedia = false
	negotiatedForAllMedia = true
	haveAnyMedia := false
	haveRTPMedia := false

	if _, hasCryptex := desc.Attribute(sdp.AttrKeyCryptex); hasCryptex {
		return true, true
	}

	bundleTagMedia := bundleTagMediaDescription(desc)
	bundleMids := bundleGroupMids(desc)

	for _, media := range desc.MediaDescriptions {
		active, isRTP, hasCryptex := mediaSectionCryptexState(media, bundleTagMedia, bundleMids)
		if !active {
			continue
		}
		haveAnyMedia = true
		if !isRTP {
			continue
		}
		haveRTPMedia = true

		negotiatedForAnyMedia = negotiatedForAnyMedia || hasCryptex
		negotiatedForAllMedia = negotiatedForAllMedia && hasCryptex
	}

	if !haveAnyMedia {
		return false, false
	}
	if !haveRTPMedia {
		// If the SDP contains only non-RTP media sections (for example, m=application
		// for data channels), Cryptex is not applicable. Treat "negotiated for all RTP
		// media" as true (vacuously) so RTPHeaderEncryptionPolicyRequire doesn't reject
		// data-only SDP.
		return false, true
	}

	return negotiatedForAnyMedia, negotiatedForAllMedia
}

// getCryptexModes computes the outbound (send) and inbound (receive) Cryptex modes to configure
// for the SRTP session. Per RFC 9335 Section 4, a=cryptex declares the advertising endpoint's own
// receive support: remoteParsed (the peer's SDP) determines what we should encrypt with when
// sending, while our own most recently generated local SDP determines what we should still accept
// when receiving, independent of what the remote decided to declare for itself.
//
// requires the caller holds pc.mu.
func (pc *PeerConnection) getCryptexModes(
	remoteParsed *sdp.SessionDescription,
) (localCryptexMode, remoteCryptexMode srtp.CryptexMode, err error) {
	localCryptexMode, err = pc.cryptexModeFromSDP(remoteParsed)
	if err != nil {
		return srtp.CryptexModeDisabled, srtp.CryptexModeDisabled, err
	}

	localDesc := pc.currentLocalDescription
	if pc.pendingLocalDescription != nil {
		localDesc = pc.pendingLocalDescription
	}
	if localDesc == nil || localDesc.parsed == nil {
		// We haven't generated our own SDP yet (for example, when answering the very first
		// offer of a negotiation). Our upcoming answer mirrors the remote's declared Cryptex
		// support, so localCryptexMode already reflects what we will declare for receiving.
		return localCryptexMode, localCryptexMode, nil
	}

	remoteCryptexMode, err = pc.cryptexModeFromSDP(localDesc.parsed)
	if err != nil {
		// Our own previously-accepted SDP should never fail this check; fall back to
		// localCryptexMode rather than surfacing a spurious error caused by our own prior description.
		pc.log.Warnf("Unexpected error computing local Cryptex mode from previously accepted SDP: %v", err)

		return localCryptexMode, localCryptexMode, nil //nolint:nilerr
	}

	return localCryptexMode, remoteCryptexMode, nil
}

// cryptexModeFromSDP requires the caller holds pc.mu.
//
// nolint:cyclop
func (pc *PeerConnection) cryptexModeFromSDP(parsed *sdp.SessionDescription) (srtp.CryptexMode, error) {
	negotiatedForAnyMedia, negotiatedForAllMedia := cryptexNegotiatedInSDP(parsed)
	var mode srtp.CryptexMode

	// We can't support mixed Cryptex negotiation across RTP m-lines.
	// Accept only: (a) session-level Cryptex, or (b) media-level Cryptex on all RTP m-lines.
	if pc.configuration.RTPHeaderEncryptionPolicy != RTPHeaderEncryptionPolicyDisable &&
		negotiatedForAnyMedia && !negotiatedForAllMedia {
		return srtp.CryptexModeDisabled, &rtcerr.InvalidAccessError{Err: ErrRTPHeaderEncryptionMixedModeNotSupported}
	}

	switch pc.configuration.RTPHeaderEncryptionPolicy {
	case RTPHeaderEncryptionPolicyDisable:
		mode = srtp.CryptexModeDisabled
	case RTPHeaderEncryptionPolicyUnknown, RTPHeaderEncryptionPolicyNegotiate:
		if negotiatedForAnyMedia {
			mode = srtp.CryptexModeEnabled
		} else {
			mode = srtp.CryptexModeDisabled
		}
	case RTPHeaderEncryptionPolicyRequire:
		if !negotiatedForAllMedia {
			return srtp.CryptexModeDisabled, &rtcerr.InvalidAccessError{Err: ErrRTPHeaderEncryptionRequired}
		}
		// An SDP with no active RTP m-line (for example, data-only SDP) is accepted without Cryptex,
		// but must not relax the SRTP session: which m-lines are active is decided by the peer, and
		// senders and receivers aren't stopped by a rejected or missing m-line.
		mode = srtp.CryptexModeRequired
	}

	return mode, nil
}

func (pc *PeerConnection) configureReceiver(incoming trackDetails, receiver *RTPReceiver) {
	// A receiver is started for a single trackDetails (see startReceiver), tracks
	// added by configuring it a second time (e.g. for another a=ssrc in the same
	// media section) would never get their streams and reading them would panic.
	if len(receiver.Tracks()) != 0 {
		return
	}

	receiver.configureReceive(trackDetailsToRTPReceiveParameters(&incoming))

	// set track id and label early so they can be set as new track information
	// is received from the SDP.
	for i := range receiver.tracks {
		receiver.tracks[i].track.mu.Lock()
		receiver.tracks[i].track.id = incoming.id
		receiver.tracks[i].track.streamID = incoming.streamID
		receiver.tracks[i].track.mu.Unlock()
	}
}

func (pc *PeerConnection) startReceiver(incoming trackDetails, receiver *RTPReceiver) {
	if err := receiver.startReceive(trackDetailsToRTPReceiveParameters(&incoming)); err != nil {
		pc.log.Warnf("RTPReceiver Receive failed %s", err)

		return
	}

	for _, track := range receiver.Tracks() {
		pc.onTrack(track, receiver)
	}
}

//nolint:cyclop
func setRTPTransceiverCurrentDirection(
	answer *SessionDescription,
	currentTransceivers []*RTPTransceiver,
	weOffer bool,
) error {
	currentTransceivers = append([]*RTPTransceiver{}, currentTransceivers...)
	_, sessionLevelCryptex := answer.parsed.Attribute(sdp.AttrKeyCryptex)
	bundleTagMedia := bundleTagMediaDescription(answer.parsed)
	bundleMids := bundleGroupMids(answer.parsed)
	for _, media := range answer.parsed.MediaDescriptions {
		midValue := getMidValue(media)
		if midValue == "" {
			return errPeerConnRemoteDescriptionWithoutMidValue
		}

		if media.MediaName.Media == mediaSectionApplication {
			continue
		}

		var transceiver *RTPTransceiver
		transceiver, currentTransceivers = findByMid(midValue, currentTransceivers)

		// Unsupported media is rejected without creating a transceiver.
		if transceiver == nil && isRejectedMediaSection(media) {
			continue
		}
		if transceiver == nil {
			return fmt.Errorf("%w: %q", errPeerConnTranscieverMidNil, midValue)
		}

		_, _, hasCryptex := mediaSectionCryptexState(media, bundleTagMedia, bundleMids)
		transceiver.setRTPHeaderEncryptionNegotiated(sessionLevelCryptex || hasCryptex)

		if isRejectedMediaSection(media) {
			transceiver.setCurrentDirection(RTPTransceiverDirectionInactive)

			continue
		}

		direction := getPeerDirection(media, answer.parsed)

		// reverse direction if it was a remote answer
		if weOffer {
			switch direction {
			case RTPTransceiverDirectionSendonly:
				direction = RTPTransceiverDirectionRecvonly
			case RTPTransceiverDirectionRecvonly:
				direction = RTPTransceiverDirectionSendonly
			default:
			}
		}

		// If a transceiver is created by applying a remote description that has recvonly transceiver,
		// it will have no sender. In this case, the transceiver's current direction is set to inactive so
		// that the transceiver can be reused by next AddTrack.
		if !weOffer && direction == RTPTransceiverDirectionSendonly && transceiver.Sender() == nil {
			direction = RTPTransceiverDirectionInactive
		}

		transceiver.setCurrentDirection(direction)
	}

	return nil
}

func runIfNewReceiver(
	incomingTrack trackDetails,
	transceivers []*RTPTransceiver,
	callbackFunc func(incomingTrack trackDetails, receiver *RTPReceiver),
) {
	for _, t := range transceivers {
		if t.Mid() != incomingTrack.mid {
			continue
		}

		receiver := t.Receiver()
		if (incomingTrack.kind != t.Kind()) ||
			(t.Direction() != RTPTransceiverDirectionRecvonly && t.Direction() != RTPTransceiverDirectionSendrecv) ||
			receiver == nil ||
			(receiver.haveReceived()) {
			continue
		}

		callbackFunc(incomingTrack, receiver)

		return
	}
}

func (pc *PeerConnection) incomingTrackDetails(remoteDesc *SessionDescription) []trackDetails {
	// the remote offer can contain tracks rejected by our local answer.
	pc.mu.RLock()
	rejectedMids := map[string]struct{}{}
	if local := pc.currentLocalDescription; local != nil && local.Type == SDPTypeAnswer {
		for _, media := range local.parsed.MediaDescriptions {
			if isRejectedMediaSection(media) {
				rejectedMids[getMidValue(media)] = struct{}{}
			}
		}
	}
	pc.mu.RUnlock()

	tracks := trackDetailsFromSDP(pc.log, remoteDesc.parsed)

	return slices.DeleteFunc(tracks, func(track trackDetails) bool {
		_, rejected := rejectedMids[track.mid]

		return rejected
	})
}

// configureRTPReceivers opens knows inbound SRTP streams from the RemoteDescription.
//
//nolint:cyclop
func (pc *PeerConnection) configureRTPReceivers(
	isRenegotiation bool,
	remoteDesc *SessionDescription,
	currentTransceivers []*RTPTransceiver,
) {
	incomingTracks := pc.incomingTrackDetails(remoteDesc)

	if isRenegotiation { //nolint:nestif
		for _, transceiver := range currentTransceivers {
			if transceiver.stopped.Load() {
				continue
			}
			receiver := transceiver.Receiver()
			if receiver == nil {
				continue
			}

			tracks := transceiver.Receiver().Tracks()
			if len(tracks) == 0 {
				continue
			}

			mid := transceiver.Mid()
			receiverNeedsStopped := false
			for _, trackRemote := range tracks {
				func(track *TrackRemote) {
					track.mu.Lock()
					defer track.mu.Unlock()

					if track.rid != "" {
						if details := trackDetailsForRID(incomingTracks, mid, track.rid); details != nil {
							track.id = details.id
							track.streamID = details.streamID

							return
						}
					} else if track.ssrc != 0 {
						if details := trackDetailsForSSRC(incomingTracks, track.ssrc); details != nil {
							track.id = details.id
							track.streamID = details.streamID
							if len(details.ssrcs) != len(tracks) {
								receiverNeedsStopped = true
							}

							return
						}
					}

					receiverNeedsStopped = true
				}(trackRemote)
			}

			if !receiverNeedsStopped {
				continue
			}

			if err := receiver.Stop(); err != nil {
				pc.log.Warnf("Failed to stop RtpReceiver: %s", err)

				continue
			}

			receiver, err := pc.api.NewRTPReceiver(receiver.kind, pc.dtlsTransport)
			if err != nil {
				pc.log.Warnf("Failed to create new RtpReceiver: %s", err)

				continue
			}
			transceiver.setReceiver(receiver)
		}
	}

	localTransceivers := append([]*RTPTransceiver{}, currentTransceivers...)

	// Ensure we haven't already started a transceiver for this ssrc
	filteredTracks := append([]trackDetails{}, incomingTracks...)
	for _, incomingTrack := range incomingTracks {
		// If we already have a TrackRemote for a given SSRC don't handle it again
		for _, t := range localTransceivers {
			if receiver := t.Receiver(); receiver != nil {
				for _, track := range receiver.Tracks() {
					for _, ssrc := range incomingTrack.ssrcs {
						if ssrc == track.SSRC() {
							filteredTracks = filterTrackWithSSRC(filteredTracks, track.SSRC())
						}
					}
				}
			}
		}
	}

	for _, incomingTrack := range filteredTracks {
		runIfNewReceiver(incomingTrack, localTransceivers, pc.configureReceiver)
	}
}

// startRTPReceivers opens inbound SRTP streams declared in the remote description.
func (pc *PeerConnection) startRTPReceivers(remoteDesc *SessionDescription, currentTransceivers []*RTPTransceiver) {
	for _, incoming := range pc.incomingTrackDetails(remoteDesc) {
		runIfNewReceiver(incoming, currentTransceivers, pc.startReceiver)
	}
}

// startRTPSenders starts all outbound RTP streams.
func (pc *PeerConnection) startRTPSenders(currentTransceivers []*RTPTransceiver) error {
	for _, transceiver := range currentTransceivers {
		direction := transceiver.getCurrentDirection()
		if direction == RTPTransceiverDirectionInactive || direction == RTPTransceiverDirectionRecvonly {
			continue
		}
		if sender := transceiver.Sender(); sender != nil && sender.isNegotiated() && !sender.hasSent() &&
			!sender.hasStopped() {
			err := sender.Send(sender.GetParameters())
			if err != nil {
				return err
			}
		}
	}

	return nil
}

// Start SCTP subsystem.
func (pc *PeerConnection) startSCTP(maxMessageSize uint32, remoteSctpInit []byte) {
	// Start sctp
	if err := pc.sctpTransport.Start(SCTPCapabilities{
		MaxMessageSize: maxMessageSize,
		sctpInit:       string(remoteSctpInit),
	}); err != nil {
		pc.log.Warnf("Failed to start SCTP: %s", err)
		if err = pc.sctpTransport.Stop(); err != nil {
			pc.log.Warnf("Failed to stop SCTPTransport: %s", err)
		}

		return
	}
}

func (pc *PeerConnection) handleUndeclaredSSRC(
	ssrc SSRC,
	mediaSection *sdp.MediaDescription,
) (handled bool, err error) {
	streamID := ""
	id := ""
	hasRidAttribute := false
	hasSSRCAttribute := false

	for _, a := range mediaSection.Attributes {
		switch a.Key {
		case sdp.AttrKeyMsid:
			if split := strings.Split(a.Value, " "); len(split) == 2 {
				streamID = split[0]
				id = split[1]
			}
		case sdp.AttrKeySSRC:
			hasSSRCAttribute = true
		case sdpAttributeRid:
			hasRidAttribute = true
		}
	}

	if hasRidAttribute {
		return false, nil
	} else if hasSSRCAttribute {
		return false, errMediaSectionHasExplictSSRCAttribute
	}

	incoming := trackDetails{
		ssrcs:    []SSRC{ssrc},
		kind:     RTPCodecTypeVideo,
		streamID: streamID,
		id:       id,
	}
	if mediaSection.MediaName.Media == RTPCodecTypeAudio.String() {
		incoming.kind = RTPCodecTypeAudio
	}

	t, err := pc.AddTransceiverFromKind(incoming.kind, RTPTransceiverInit{
		Direction: RTPTransceiverDirectionSendrecv,
	})
	if err != nil {
		// nolint
		return false, fmt.Errorf("%w: %d: %s", errPeerConnRemoteSSRCAddTransceiver, ssrc, err)
	}

	pc.configureReceiver(incoming, t.Receiver())
	pc.startReceiver(incoming, t.Receiver())

	return true, nil
}

// For legacy clients that didn't support urn:ietf:params:rtp-hdrext:sdes:rtp-stream-id
// or urn:ietf:params:rtp-hdrext:sdes:mid extension, and didn't declare a=ssrc lines.
// Assumes that the payload type is unique across the media section.
func (pc *PeerConnection) findMediaSectionByPayloadType(
	payloadType PayloadType,
	remoteDescription *SessionDescription,
) (selectedMediaSection *sdp.MediaDescription, ok bool) {
	for i := range remoteDescription.parsed.MediaDescriptions {
		descr := remoteDescription.parsed.MediaDescriptions[i]
		media := descr.MediaName.Media
		if !strings.EqualFold(media, "video") && !strings.EqualFold(media, "audio") {
			continue
		}

		formats := descr.MediaName.Formats
		for _, payloadStr := range formats {
			payload, err := strconv.ParseUint(payloadStr, 10, 8)
			if err != nil {
				continue
			}

			// Return the first media section that has the payload type.
			// Assuming that the payload type is unique across the media section.
			if PayloadType(payload) == payloadType {
				return remoteDescription.parsed.MediaDescriptions[i], true
			}
		}
	}

	return nil, false
}

// Chrome sends probing traffic on SSRC 0. This reads the packets to ensure that we properly
// generate TWCC reports for it. Since this isn't actually media we don't pass this to the user.
func (pc *PeerConnection) handleNonMediaBandwidthProbe() {
	nonMediaBandwidthProbe, err := pc.api.NewRTPReceiver(RTPCodecTypeVideo, pc.dtlsTransport)
	if err != nil {
		pc.log.Errorf("handleNonMediaBandwidthProbe failed to create RTPReceiver: %v", err)

		return
	}

	if err = nonMediaBandwidthProbe.Receive(RTPReceiveParameters{
		Encodings: []RTPDecodingParameters{{RTPCodingParameters: RTPCodingParameters{}}},
	}); err != nil {
		pc.log.Errorf("handleNonMediaBandwidthProbe failed to start RTPReceiver: %v", err)

		return
	}

	pc.nonMediaBandwidthProbe.Store(nonMediaBandwidthProbe)
	b := make([]byte, pc.api.settingEngine.getReceiveMTU())
	for {
		if _, _, err = nonMediaBandwidthProbe.readRTP(b, nonMediaBandwidthProbe.Track()); err != nil {
			pc.log.Tracef("handleNonMediaBandwidthProbe read exiting: %v", err)

			return
		}
	}
}

type simulcastProbe struct {
	// The first callback runs before AcceptStream returns.
	ids              *simulcastExtensionIDs
	firstPayloadType PayloadType

	// Only the SRTP read loop writes these fields. Closing done publishes them.
	mid, rid, rsid string
	payloadType    PayloadType
	remaining      int
	done           chan struct{}
}

func (p *simulcastProbe) identified() bool {
	return p.mid != "" && (p.rid != "" || p.rsid != "")
}

func (p *simulcastProbe) observe(header *rtp.Header, payloadLen int, ids *simulcastExtensionIDs) bool {
	if p.ids == nil {
		p.ids, p.firstPayloadType = ids, PayloadType(header.PayloadType)
		if header.SSRC == 0 || ids.mid == 0 || ids.rid == 0 {
			return true
		}
		p.remaining = simulcastProbeCount
	} else if !header.Padding || payloadLen > 0 {
		p.remaining--
	}

	p.mid = cmp.Or(string(header.GetExtension(p.ids.mid)), p.mid)
	p.rid = cmp.Or(string(header.GetExtension(p.ids.rid)), p.rid)
	if p.ids.rsid != 0 {
		p.rsid = cmp.Or(string(header.GetExtension(p.ids.rsid)), p.rsid)
	}
	if p.remaining > 0 && !p.identified() {
		return false
	}

	p.payloadType = PayloadType(header.PayloadType)
	close(p.done)

	return true
}

func (pc *PeerConnection) declaresSSRC(desc *SessionDescription, ssrc SSRC) bool {
	matches := func(s *SSRC) bool { return s != nil && *s == ssrc }
	for _, track := range trackDetailsFromSDP(pc.log, desc.parsed) {
		if slices.Contains(track.ssrcs, ssrc) || slices.ContainsFunc(track.rtxSsrc, matches) || slices.ContainsFunc(track.fecSsrc, matches) {
			return true
		}
	}

	return false
}

func (pc *PeerConnection) handleIncomingSSRC(probe *simulcastProbe, ssrc SSRC) error { //nolint:cyclop
	remoteDescription, changed := pc.remoteDescriptionWithChange()
	if remoteDescription == nil {
		return errPeerConnRemoteDescriptionNil
	}
	if pc.declaresSSRC(remoteDescription, ssrc) {
		return nil
	}

	// For legacy senders, prefer a single media section even if the MID or RID is incorrect.
	allowUndeclared := remoteDescription.Type != SDPTypeAnswer || pc.api.settingEngine.handleUndeclaredSSRCWithoutAnswer
	if media := remoteDescription.parsed.MediaDescriptions; allowUndeclared && len(media) == 1 {
		if handled, err := pc.handleUndeclaredSSRC(ssrc, media[0]); handled || err != nil {
			return err
		}
	}

	params, err := pc.api.mediaEngine.getRTPParametersByPayloadType(probe.firstPayloadType)
	if err != nil {
		return err
	}

	if probe.ids.mid == 0 {
		if !allowUndeclared {
			return errPeerConnEarlyMediaWithoutAnswer
		}

		if media, ok := pc.findMediaSectionByPayloadType(probe.firstPayloadType, remoteDescription); ok {
			if handled, err := pc.handleUndeclaredSSRC(ssrc, media); handled || err != nil {
				return err
			}
		}

		return errPeerConnSimulcastMidRTPExtensionRequired
	}

	if probe.ids.rid == 0 {
		return errPeerConnSimulcastStreamIDRTPExtensionRequired
	}

	// Renegotiation can assign this SSRC to a receiver even if no more RTP arrives.
	for ready := false; !ready; {
		select {
		case <-probe.done:
			ready = true
		case <-changed:
		case <-pc.isCloseDone:
			return nil
		}

		previous := remoteDescription
		remoteDescription, changed = pc.remoteDescriptionWithChange()
		if remoteDescription != previous && (remoteDescription == nil || pc.declaresSSRC(remoteDescription, ssrc)) {
			return nil
		}
	}
	if !probe.identified() {
		return errPeerConnSimulcastIncomingSSRCFailed
	}

	for _, t := range pc.GetTransceivers() {
		receiver := t.Receiver()
		if t.Mid() != probe.mid || receiver == nil {
			continue
		}

		payloads := receiver.remotePayloadTypes()
		if !payloads.accepts(probe.payloadType) {
			return ErrCodecNotFound
		}

		// Repair RIDs can bind RTX omitted from the receiver's codec preferences.
		var receiverParameters RTPParameters
		if probe.rsid == "" {
			receiverParameters = receiver.getParameters(payloads)
			codec := findCodecByPayload(receiverParameters.Codecs, probe.payloadType)
			if codec == nil {
				return ErrCodecNotFound
			}
			receiverParameters.Codecs = []RTPCodecParameters{*codec}
		}

		codec := params.Codecs[0]
		streamInfo := createStreamInfo("", ssrc, 0, 0, codec.PayloadType, 0, 0, codec.RTPCodecCapability, params.HeaderExtensions)
		streamInfo.Repair = probe.rsid != ""
		result, err := pc.dtlsTransport.streamsForSSRC(ssrc, streamInfo)
		if err != nil {
			return err
		}
		if probe.rsid != "" {
			err = receiver.receiveForRtx(0, probe.rsid, streamInfo, result)
		} else {
			_, err = receiver.receiveForRid(probe.rid, receiverParameters, streamInfo, result)
		}
		if err != nil && !receiver.ownsStream(streamInfo) {
			pc.api.interceptor.UnbindRemoteStream(streamInfo)
		}

		return err
	}

	return errPeerConnSimulcastIncomingSSRCFailed
}

// undeclaredMediaProcessor handles RTP/RTCP packets that don't match any a:ssrc lines.
func (pc *PeerConnection) undeclaredMediaProcessor() {
	go pc.undeclaredRTPMediaProcessor()
	go pc.undeclaredRTCPMediaProcessor()
}

func (pc *PeerConnection) undeclaredRTPMediaProcessor() { //nolint:cyclop
	var simulcastRoutineCount atomic.Int32
	for {
		srtpSession, err := pc.dtlsTransport.getSRTPSession()
		if err != nil {
			pc.log.Warnf("undeclaredMediaProcessor failed to open SrtpSession: %v", err)

			return
		}

		srtcpSession, err := pc.dtlsTransport.getSRTCPSession()
		if err != nil {
			pc.log.Warnf("undeclaredMediaProcessor failed to open SrtcpSession: %v", err)

			return
		}

		probe := &simulcastProbe{done: make(chan struct{})}
		srtpReadStream, ssrc, err := srtpSession.AcceptStream(func(header *rtp.Header, payloadLen int) bool {
			// Negotiation may change while AcceptStream waits for a new SSRC.
			return probe.observe(header, payloadLen, pc.simulcastExtensions.Load())
		})
		if err != nil {
			pc.log.Warnf("Failed to accept RTP %v", err)

			return
		}

		// open accompanying srtcp stream
		srtcpReadStream, err := srtcpSession.OpenReadStream(ssrc)
		if err != nil {
			pc.log.Warnf("Failed to open RTCP stream for %d: %v", ssrc, err)

			return
		}

		if pc.isClosed.Load() || !pc.dtlsTransport.storeSimulcastStream(srtpReadStream, srtcpReadStream) {
			if err = srtpReadStream.Close(); err != nil {
				pc.log.Warnf("Failed to close RTP stream %v", err)
			}
			if err = srtcpReadStream.Close(); err != nil {
				pc.log.Warnf("Failed to close RTCP stream %v", err)
			}

			continue
		}

		if ssrc == 0 {
			go pc.handleNonMediaBandwidthProbe()

			continue
		}

		if simulcastRoutineCount.Add(1) >= simulcastMaxProbeRoutines {
			simulcastRoutineCount.Add(-1)
			pc.log.Warn(ErrSimulcastProbeOverflow.Error())

			continue
		}

		go func() {
			if err := pc.handleIncomingSSRC(probe, SSRC(ssrc)); err != nil {
				pc.log.Errorf(incomingUnhandledRTPSsrc, ssrc, err)
			}
			simulcastRoutineCount.Add(-1)
		}()
	}
}

func (pc *PeerConnection) undeclaredRTCPMediaProcessor() {
	var unhandledStreams []*srtp.ReadStreamSRTCP
	defer func() {
		for _, s := range unhandledStreams {
			_ = s.Close()
		}
	}()
	for {
		srtcpSession, err := pc.dtlsTransport.getSRTCPSession()
		if err != nil {
			pc.log.Warnf("undeclaredMediaProcessor failed to open SrtcpSession: %v", err)

			return
		}

		stream, ssrc, err := srtcpSession.AcceptStream()
		if err != nil {
			pc.log.Warnf("Failed to accept RTCP %v", err)

			return
		}
		pc.log.Warnf("Incoming unhandled RTCP ssrc(%d), OnTrack will not be fired", ssrc)
		unhandledStreams = append(unhandledStreams, stream)
	}
}

// RemoteDescription returns pendingRemoteDescription if it is not null and
// otherwise it returns currentRemoteDescription. This property is used to
// determine if setRemoteDescription has already been called.
// https://www.w3.org/TR/webrtc/#dom-rtcpeerconnection-remotedescription
func (pc *PeerConnection) RemoteDescription() *SessionDescription {
	desc, _ := pc.remoteDescriptionWithChange()

	return desc
}

// Snapshot both under the same lock so a probe cannot miss a renegotiation.
func (pc *PeerConnection) remoteDescriptionWithChange() (*SessionDescription, <-chan struct{}) {
	pc.mu.RLock()
	defer pc.mu.RUnlock()

	if pc.pendingRemoteDescription != nil {
		return pc.pendingRemoteDescription, pc.remoteDescriptionChanged
	}

	return pc.currentRemoteDescription, pc.remoteDescriptionChanged
}

// AddICECandidate accepts an ICE candidate string and adds it
// to the existing set of candidates.
func (pc *PeerConnection) AddICECandidate(candidate ICECandidateInit) (err error) { //nolint:cyclop
	if pc.trace != nil {
		if pc.trace.OnAddICECandidate != nil {
			pc.trace.OnAddICECandidate(candidate)
		}
		defer func() {
			if err != nil && pc.trace.OnAddICECandidateFailure != nil {
				pc.trace.OnAddICECandidateFailure(err)
			} else if err == nil && pc.trace.OnAddICECandidateSuccess != nil {
				pc.trace.OnAddICECandidateSuccess()
			}
		}()
	}
	pc.mu.Lock()
	defer pc.mu.Unlock()

	if pc.isClosed.Load() {
		return &rtcerr.InvalidStateError{Err: ErrConnectionClosed}
	}

	remoteDesc := pc.currentRemoteDescription
	if pc.pendingRemoteDescription != nil {
		remoteDesc = pc.pendingRemoteDescription
	}

	if remoteDesc == nil {
		return &rtcerr.InvalidStateError{Err: ErrNoRemoteDescription}
	}
	if strings.ContainsAny(candidate.Candidate, "\r\n") {
		return errICECandidateInvalid
	}

	candidateValue := strings.TrimPrefix(candidate.Candidate, "candidate:")
	if candidateValue == "" {
		return pc.iceTransport.AddRemoteCandidate(nil)
	}

	cand, err := ice.UnmarshalCandidate(candidateValue)
	if errors.Is(err, ice.ErrUnknownCandidateTyp) || errors.Is(err, ice.ErrDetermineNetworkType) {
		pc.log.Warnf("Discarding remote candidate: %s", err)

		return nil
	}
	if err != nil {
		return err
	}
	if ufrag, ok := cand.GetExtension("ufrag"); ok && candidate.UsernameFragment == nil {
		candidate.UsernameFragment = &ufrag.Value
	}

	if candidate.UsernameFragment == nil {
		details, extractErr := extractICEDetails(remoteDesc.parsed, pc.log)
		if extractErr != nil {
			return extractErr
		}
		candidate.UsernameFragment = &details.Ufrag
	}
	// Reject candidates from old generations.
	// If candidate.usernameFragment is not null,
	// and is not equal to any username fragment present in the corresponding media
	//  description of an applied remote description,
	// return a promise rejected with a newly created OperationError.
	// https://w3c.github.io/webrtc-pc/#dom-peerconnection-addicecandidate
	if !pc.descriptionContainsUfrag(remoteDesc.parsed, *candidate.UsernameFragment) {
		pc.log.Errorf("dropping candidate with ufrag %s because it doesn't match the current ufrags", *candidate.UsernameFragment)

		return nil
	}

	c, err := newICECandidateFromICE(cand, "", 0)
	if err != nil {
		return err
	}
	if err := pc.iceTransport.AddRemoteCandidate(&c); err != nil {
		return err
	}

	for _, description := range []**SessionDescription{&pc.pendingRemoteDescription, &pc.currentRemoteDescription} {
		if *description == nil || !pc.descriptionContainsUfrag((*description).parsed, *candidate.UsernameFragment) {
			continue
		}
		// Publish a copy so descriptions already returned to callers stay immutable.
		updated := **description
		if err := updated.updateWithCandidate(candidate); err != nil {
			return err
		}
		*description = &updated
	}

	return nil
}

// Return true if the sdp contains a specific ufrag.
func (pc *PeerConnection) descriptionContainsUfrag(sdp *sdp.SessionDescription, matchUfrag string) bool {
	ufrag, ok := sdp.Attribute("ice-ufrag")
	if ok && ufrag == matchUfrag {
		return true
	}

	for _, media := range sdp.MediaDescriptions {
		ufrag, ok := media.Attribute("ice-ufrag")
		if ok && ufrag == matchUfrag {
			return true
		}
	}

	return false
}

// ICEConnectionState returns the ICE connection state of the
// PeerConnection instance.
func (pc *PeerConnection) ICEConnectionState() ICEConnectionState {
	if state, ok := pc.iceConnectionState.Load().(ICEConnectionState); ok {
		return state
	}

	return ICEConnectionState(0)
}

// GetSenders returns the RTPSender that are currently attached to this PeerConnection.
func (pc *PeerConnection) GetSenders() (result []*RTPSender) {
	pc.mu.Lock()
	defer pc.mu.Unlock()

	for _, transceiver := range pc.rtpTransceivers {
		if sender := transceiver.Sender(); sender != nil {
			result = append(result, sender)
		}
	}

	return result
}

// GetReceivers returns the RTPReceivers that are currently attached to this PeerConnection.
func (pc *PeerConnection) GetReceivers() (receivers []*RTPReceiver) {
	pc.mu.Lock()
	defer pc.mu.Unlock()

	for _, transceiver := range pc.rtpTransceivers {
		if receiver := transceiver.Receiver(); receiver != nil {
			receivers = append(receivers, receiver)
		}
	}

	return
}

// GetTransceivers returns the RtpTransceiver that are currently attached to this PeerConnection.
func (pc *PeerConnection) GetTransceivers() []*RTPTransceiver {
	pc.mu.Lock()
	defer pc.mu.Unlock()

	return pc.rtpTransceivers
}

// AddTrack adds a Track to the PeerConnection.
//
//nolint:cyclop
func (pc *PeerConnection) AddTrack(track TrackLocal) (sender *RTPSender, err error) {
	if pc.trace != nil && pc.trace.OnAddTrack != nil {
		defer func() {
			if err == nil {
				pc.trace.OnAddTrack(track)
			}
		}()
	}
	if pc.isClosed.Load() {
		return nil, &rtcerr.InvalidStateError{Err: ErrConnectionClosed}
	}

	pc.mu.Lock()
	defer pc.mu.Unlock()
	answer := pc.currentRemoteDescription
	if pc.currentLocalDescription != nil && pc.currentLocalDescription.Type == SDPTypeAnswer {
		answer = pc.currentLocalDescription
	}
	for _, transceiver := range pc.rtpTransceivers {
		if !transceiver.isSendAllowed(track.Kind()) {
			continue
		}
		if answer != nil && isRejectedMediaSection(getByMid(transceiver.Mid(), answer)) {
			continue
		}

		sender, err = pc.api.NewRTPSender(track, pc.dtlsTransport)
		if err == nil {
			err = transceiver.SetSender(sender, track)
			if err != nil {
				_ = sender.Stop()
				transceiver.setSender(nil)
			}
		}
		if err != nil {
			return nil, err
		}
		pc.onNegotiationNeeded()

		return sender, nil
	}

	transceiver, err := pc.newTransceiverFromTrack(RTPTransceiverDirectionSendrecv, track)
	if err != nil {
		return nil, err
	}
	pc.addRTPTransceiver(transceiver)

	return transceiver.Sender(), nil
}

// RemoveTrack removes a Track from the PeerConnection.
func (pc *PeerConnection) RemoveTrack(sender *RTPSender) error {
	if pc.isClosed.Load() {
		return &rtcerr.InvalidStateError{Err: ErrConnectionClosed}
	}

	var transceiver *RTPTransceiver
	pc.mu.RLock()
	for _, t := range pc.rtpTransceivers {
		if t.Sender() == sender {
			transceiver = t

			break
		}
	}
	pc.mu.RUnlock()
	if transceiver == nil {
		return &rtcerr.InvalidAccessError{Err: ErrSenderNotCreatedByConnection}
	}

	// Closing a stream can wait for a BufferFactory that calls GetSenders.
	if err := sender.Stop(); err != nil {
		return err
	}

	pc.mu.Lock()
	defer pc.mu.Unlock()
	if pc.isClosed.Load() || transceiver.Sender() != sender {
		return nil
	}
	if err := transceiver.setSendingTrack(nil); err != nil {
		return err
	}
	pc.onNegotiationNeeded()

	return nil
}

//nolint:cyclop
func (pc *PeerConnection) newTransceiverFromTrack(
	direction RTPTransceiverDirection,
	track TrackLocal,
	init ...RTPTransceiverInit,
) (t *RTPTransceiver, err error) {
	var (
		receiver *RTPReceiver
		sender   *RTPSender
	)
	switch direction {
	case RTPTransceiverDirectionSendrecv:
		receiver, err = pc.api.NewRTPReceiver(track.Kind(), pc.dtlsTransport)
		if err != nil {
			return t, err
		}
		sender, err = pc.api.NewRTPSender(track, pc.dtlsTransport)
	case RTPTransceiverDirectionSendonly:
		sender, err = pc.api.NewRTPSender(track, pc.dtlsTransport)
	default:
		err = errPeerConnAddTransceiverFromTrackSupport
	}
	if err != nil {
		return t, err
	}

	// Allow RTPTransceiverInit to override SSRC
	if sender != nil && len(sender.trackEncodings) == 1 &&
		len(init) == 1 && len(init[0].SendEncodings) == 1 && init[0].SendEncodings[0].SSRC != 0 {
		sender.trackEncodings[0].ssrc = init[0].SendEncodings[0].SSRC
	}

	return newRTPTransceiver(receiver, sender, direction, track.Kind(), pc.api), nil
}

// AddTransceiverFromKind Create a new RtpTransceiver and adds it to the set of transceivers.
//
//nolint:cyclop
func (pc *PeerConnection) AddTransceiverFromKind(
	kind RTPCodecType,
	init ...RTPTransceiverInit,
) (t *RTPTransceiver, err error) {
	if pc.isClosed.Load() {
		return nil, &rtcerr.InvalidStateError{Err: ErrConnectionClosed}
	}

	direction := RTPTransceiverDirectionSendrecv
	if len(init) > 1 {
		return nil, errPeerConnAddTransceiverFromKindOnlyAcceptsOne
	} else if len(init) == 1 {
		direction = init[0].Direction
	}
	switch direction {
	case RTPTransceiverDirectionSendonly, RTPTransceiverDirectionSendrecv:
		codecs := pc.api.mediaEngine.getCodecsByKind(kind)
		if len(codecs) == 0 {
			return nil, ErrNoCodecsAvailable
		}
		track, err := NewTrackLocalStaticSample(codecs[0].RTPCodecCapability, util.MathRandAlpha(16), util.MathRandAlpha(16))
		if err != nil {
			return nil, err
		}
		t, err = pc.newTransceiverFromTrack(direction, track, init...)
		if err != nil {
			return nil, err
		}
	case RTPTransceiverDirectionRecvonly:
		receiver, err := pc.api.NewRTPReceiver(kind, pc.dtlsTransport)
		if err != nil {
			return nil, err
		}
		t = newRTPTransceiver(receiver, nil, RTPTransceiverDirectionRecvonly, kind, pc.api)
	default:
		return nil, errPeerConnAddTransceiverFromKindSupport
	}
	pc.mu.Lock()
	pc.addRTPTransceiver(t)
	pc.mu.Unlock()
	if pc.trace != nil && pc.trace.OnAddTransceiver != nil {
		pc.trace.OnAddTransceiver(kind, nil, init...)
	}

	return t, nil
}

// AddTransceiverFromTrack Create a new RtpTransceiver(SendRecv or SendOnly) and add it to the set of transceivers.
func (pc *PeerConnection) AddTransceiverFromTrack(
	track TrackLocal,
	init ...RTPTransceiverInit,
) (t *RTPTransceiver, err error) {
	if pc.isClosed.Load() {
		return nil, &rtcerr.InvalidStateError{Err: ErrConnectionClosed}
	}

	direction := RTPTransceiverDirectionSendrecv
	if len(init) > 1 {
		return nil, errPeerConnAddTransceiverFromTrackOnlyAcceptsOne
	} else if len(init) == 1 {
		direction = init[0].Direction
	}

	t, err = pc.newTransceiverFromTrack(direction, track, init...)
	if err == nil {
		pc.mu.Lock()
		pc.addRTPTransceiver(t)
		pc.mu.Unlock()
		if pc.trace != nil && pc.trace.OnAddTransceiver != nil {
			pc.trace.OnAddTransceiver(track.Kind(), track, init...)
		}
	}

	return
}

// CreateDataChannel creates a new DataChannel object with the given label
// and optional DataChannelInit used to configure properties of the
// underlying channel such as data reliability.
//
//nolint:cyclop
func (pc *PeerConnection) CreateDataChannel(label string, options *DataChannelInit) (*DataChannel, error) {
	// https://w3c.github.io/webrtc-pc/#peer-to-peer-data-api (Step #2)
	if pc.isClosed.Load() {
		return nil, &rtcerr.InvalidStateError{Err: ErrConnectionClosed}
	}

	params := &DataChannelParameters{
		Label:   label,
		Ordered: true,
	}

	// https://w3c.github.io/webrtc-pc/#peer-to-peer-data-api (Step #19)
	if options != nil {
		params.ID = options.ID
	}

	if options != nil { //nolint:nestif
		// Ordered indicates if data is allowed to be delivered out of order. The
		// default value of true, guarantees that data will be delivered in order.
		// https://w3c.github.io/webrtc-pc/#peer-to-peer-data-api (Step #9)
		if options.Ordered != nil {
			params.Ordered = *options.Ordered
		}

		// https://w3c.github.io/webrtc-pc/#peer-to-peer-data-api (Step #7)
		if options.MaxPacketLifeTime != nil {
			params.MaxPacketLifeTime = options.MaxPacketLifeTime
		}

		// https://w3c.github.io/webrtc-pc/#peer-to-peer-data-api (Step #8)
		if options.MaxRetransmits != nil {
			params.MaxRetransmits = options.MaxRetransmits
		}

		// https://w3c.github.io/webrtc-pc/#peer-to-peer-data-api (Step #10)
		if options.Protocol != nil {
			params.Protocol = *options.Protocol
		}

		// https://w3c.github.io/webrtc-pc/#peer-to-peer-data-api (Step #11)
		if len(params.Protocol) > 65535 {
			return nil, &rtcerr.TypeError{Err: ErrProtocolTooLarge}
		}

		// https://w3c.github.io/webrtc-pc/#peer-to-peer-data-api (Step #12)
		if options.Negotiated != nil {
			params.Negotiated = *options.Negotiated
		}
	}

	dataChannel, err := pc.api.newDataChannel(params, nil, pc.log)
	if err != nil {
		return nil, err
	}

	// https://w3c.github.io/webrtc-pc/#peer-to-peer-data-api (Step #16)
	if dataChannel.maxPacketLifeTime != nil && dataChannel.maxRetransmits != nil {
		return nil, &rtcerr.TypeError{Err: ErrRetransmitsOrPacketLifeTime}
	}

	if err = pc.sctpTransport.addDataChannel(dataChannel); err != nil {
		return nil, err
	}

	pc.mu.Lock()
	pc.onNegotiationNeeded()
	pc.mu.Unlock()

	if pc.trace != nil && pc.trace.OnCreateDataChannel != nil {
		pc.trace.OnCreateDataChannel(dataChannel)
	}

	return dataChannel, nil
}

// SetIdentityProvider is used to configure an identity provider to generate identity assertions.
func (pc *PeerConnection) SetIdentityProvider(string) error {
	return errPeerConnSetIdentityProviderNotImplemented
}

// WriteRTCP sends a user provided RTCP packet to the connected peer. If no peer is connected the
// packet is discarded. It also runs any configured interceptors.
func (pc *PeerConnection) WriteRTCP(pkts []rtcp.Packet) error {
	_, err := pc.interceptorRTCPWriter.Write(pkts, make(interceptor.Attributes))

	return err
}

func (pc *PeerConnection) writeRTCP(pkts []rtcp.Packet, _ interceptor.Attributes) (int, error) {
	return pc.dtlsTransport.WriteRTCP(pkts)
}

// Close ends the PeerConnection.
func (pc *PeerConnection) Close() error {
	return pc.close(false /* shouldGracefullyClose */)
}

// GracefulClose ends the PeerConnection. It also waits
// for any goroutines it started to complete. This is only safe to call outside of
// PeerConnection callbacks or if in a callback, in its own goroutine.
func (pc *PeerConnection) GracefulClose() error {
	return pc.close(true /* shouldGracefullyClose */)
}

func (pc *PeerConnection) close(shouldGracefullyClose bool) error { //nolint:cyclop
	// https://www.w3.org/TR/webrtc/#dom-rtcpeerconnection-close (step #1)
	// https://www.w3.org/TR/webrtc/#dom-rtcpeerconnection-close (step #2)

	pc.mu.Lock()
	// A lock in this critical section is needed because pc.isClosed and
	// pc.isGracefullyClosingOrClosed are related to each other in that we
	// want to make graceful and normal closure one time operations in order
	// to avoid any double closure errors from cropping up. However, there are
	// some overlapping close cases when both normal and graceful close are used
	// that should be idempotent, but be cautioned when writing new close behavior
	// to preserve this property.
	isAlreadyClosingOrClosed := pc.isClosed.Swap(true)
	isAlreadyGracefullyClosingOrClosed := pc.isGracefullyClosingOrClosed
	if shouldGracefullyClose && !isAlreadyGracefullyClosingOrClosed {
		pc.isGracefullyClosingOrClosed = true
	}
	pc.mu.Unlock()

	if isAlreadyClosingOrClosed {
		if !shouldGracefullyClose {
			return nil
		}
		// Even if we're already closing, it may not be graceful:
		// If we are not the ones doing the closing, we just wait for the graceful close
		// to happen and then return.
		if isAlreadyGracefullyClosingOrClosed {
			<-pc.isGracefulCloseDone

			return nil
		}
		// Otherwise we need to go through the graceful closure flow once the
		// normal closure is done since there are extra steps to take with a
		// graceful close.
		<-pc.isCloseDone
	} else {
		defer close(pc.isCloseDone)
	}

	if shouldGracefullyClose {
		defer close(pc.isGracefulCloseDone)
	}

	// Try closing everything and collect the errors
	// Shutdown strategy:
	// 1. All Conn close by closing their underlying Conn.
	// 2. A Mux stops this chain. It won't close the underlying
	//    Conn if one of the endpoints is closed down. To
	//    continue the chain the Mux has to be closed.
	closeErrs := make([]error, 0, 4)

	doGracefulCloseOps := func() []error {
		if !shouldGracefullyClose {
			return nil
		}

		// these are all non-canon steps
		var gracefulCloseErrors []error
		if pc.iceTransport != nil {
			gracefulCloseErrors = append(gracefulCloseErrors, pc.iceTransport.GracefulStop())
		}

		pc.ops.GracefulClose()

		pc.sctpTransport.lock.Lock()
		for _, d := range pc.sctpTransport.dataChannels {
			gracefulCloseErrors = append(gracefulCloseErrors, d.GracefulClose())
		}
		pc.sctpTransport.lock.Unlock()

		return gracefulCloseErrors
	}

	if isAlreadyClosingOrClosed {
		return errors.Join(doGracefulCloseOps()...)
	}

	if pc.trace != nil && pc.trace.OnClose != nil {
		pc.trace.OnClose()
	}

	// https://www.w3.org/TR/webrtc/#dom-rtcpeerconnection-close (step #3)
	pc.signalingState.Set(SignalingStateClosed)

	finalStats := pc.GetStats()

	// https://www.w3.org/TR/webrtc/#dom-rtcpeerconnection-close (step #4)
	pc.mu.Lock()
	pc.finalStats = finalStats
	transceivers := slices.Clone(pc.rtpTransceivers)
	pc.mu.Unlock()

	for _, t := range transceivers {
		closeErrs = append(closeErrs, t.Stop())
	}
	if nonMediaBandwidthProbe, ok := pc.nonMediaBandwidthProbe.Load().(*RTPReceiver); ok {
		closeErrs = append(closeErrs, nonMediaBandwidthProbe.Stop())
	}

	// https://www.w3.org/TR/webrtc/#dom-rtcpeerconnection-close (step #5)
	pc.sctpTransport.lock.Lock()
	for _, d := range pc.sctpTransport.dataChannels {
		d.setReadyState(DataChannelStateClosed)
	}
	pc.sctpTransport.lock.Unlock()

	// https://www.w3.org/TR/webrtc/#dom-rtcpeerconnection-close (step #6)
	if pc.sctpTransport != nil {
		pc.retainStats(pc.sctpTransport.collectStats)
		closeErrs = append(closeErrs, pc.sctpTransport.Stop())
	}

	// https://www.w3.org/TR/webrtc/#dom-rtcpeerconnection-close (step #7)
	closeErrs = append(closeErrs, pc.dtlsTransport.Stop())

	if pc.iceGatherer != nil {
		pc.retainStats(func(collector *statsReportCollector) {
			pc.iceGatherer.collectStats(collector, pc.dtlsTransport.statsID)
		})
	}

	// https://www.w3.org/TR/webrtc/#dom-rtcpeerconnection-close (step #8, #9, #10)
	if pc.iceTransport != nil && !shouldGracefullyClose {
		// we will stop gracefully in doGracefulCloseOps
		closeErrs = append(closeErrs, pc.iceTransport.Stop())
	}

	// https://www.w3.org/TR/webrtc/#dom-rtcpeerconnection-close (step #10, #11), without firing events.
	pc.iceConnectionState.Store(ICEConnectionStateClosed)
	pc.connectionState.Store(PeerConnectionStateClosed)

	closeErrs = append(closeErrs, doGracefulCloseOps()...)

	pc.mu.Lock()
	pc.statsGetter = nil
	pc.mu.Unlock()
	cleanupStats(pc.id)

	// Interceptor closes at the end to prevent Bind from being called after interceptor is closed
	closeErrs = append(closeErrs, pc.api.interceptor.Close())

	return errors.Join(closeErrs...)
}

// addRTPTransceiver appends t into rtpTransceivers
// and fires onNegotiationNeeded;
// caller of this method should hold `pc.mu` lock.
func (pc *PeerConnection) addRTPTransceiver(t *RTPTransceiver) {
	pc.rtpTransceivers = append(pc.rtpTransceivers, t)
	pc.onNegotiationNeeded()
}

// CurrentLocalDescription represents the local description that was
// successfully negotiated the last time the PeerConnection transitioned
// into the stable state plus any local candidates that have been generated
// by the ICEAgent since the offer or answer was created.
func (pc *PeerConnection) CurrentLocalDescription() *SessionDescription {
	pc.mu.Lock()
	defer pc.mu.Unlock()

	return populateLocalCandidates(
		pc.currentLocalDescription, pc.currentLocalDescription, pc.currentRemoteDescription,
		pc.iceGatherer, pc.ICEGatheringState(),
	)
}

// PendingLocalDescription represents a local description that is in the
// process of being negotiated plus any local candidates that have been
// generated by the ICEAgent since the offer or answer was created. If the
// PeerConnection is in the stable state, the value is null.
func (pc *PeerConnection) PendingLocalDescription() *SessionDescription {
	pc.mu.Lock()
	defer pc.mu.Unlock()

	return populateLocalCandidates(
		pc.pendingLocalDescription, pc.currentLocalDescription, pc.currentRemoteDescription,
		pc.iceGatherer, pc.ICEGatheringState(),
	)
}

// CurrentRemoteDescription represents the last remote description that was
// successfully negotiated the last time the PeerConnection transitioned
// into the stable state plus any remote candidates that have been supplied
// via AddICECandidate() since the offer or answer was created.
func (pc *PeerConnection) CurrentRemoteDescription() *SessionDescription {
	pc.mu.RLock()
	defer pc.mu.RUnlock()

	return pc.currentRemoteDescription
}

// PendingRemoteDescription represents a remote description that is in the
// process of being negotiated, complete with any remote candidates that
// have been supplied via AddICECandidate() since the offer or answer was
// created. If the PeerConnection is in the stable state, the value is
// null.
func (pc *PeerConnection) PendingRemoteDescription() *SessionDescription {
	pc.mu.RLock()
	defer pc.mu.RUnlock()

	return pc.pendingRemoteDescription
}

// CanTrickleICECandidates reports whether the remote endpoint indicated
// support for receiving trickled ICE candidates.
func (pc *PeerConnection) CanTrickleICECandidates() ICETrickleCapability {
	pc.mu.RLock()
	defer pc.mu.RUnlock()

	return pc.canTrickleICECandidates
}

// SignalingState attribute returns the signaling state of the
// PeerConnection instance.
func (pc *PeerConnection) SignalingState() SignalingState {
	return pc.signalingState.Get()
}

// ICEGatheringState attribute returns the ICE gathering state of the
// PeerConnection instance.
func (pc *PeerConnection) ICEGatheringState() ICEGatheringState {
	if pc.iceGatherer == nil {
		return ICEGatheringStateNew
	}

	switch pc.iceGatherer.State() {
	case ICEGathererStateNew:
		return ICEGatheringStateNew
	case ICEGathererStateGathering:
		return ICEGatheringStateGathering
	default:
		return ICEGatheringStateComplete
	}
}

// ConnectionState attribute returns the connection state of the
// PeerConnection instance.
func (pc *PeerConnection) ConnectionState() PeerConnectionState {
	if state, ok := pc.connectionState.Load().(PeerConnectionState); ok {
		return state
	}

	return PeerConnectionState(0)
}

// GetStats return data providing statistics about the overall connection.
func (pc *PeerConnection) GetStats() StatsReport {
	var (
		dataChannelsAccepted  uint32
		dataChannelsClosed    uint32
		dataChannelsOpened    uint32
		dataChannelsRequested uint32
	)
	statsCollector := newStatsReportCollector()
	statsCollector.Collecting()

	pc.mu.Lock()
	copyStats(statsCollector.report, pc.finalStats)
	if pc.iceGatherer != nil && pc.finalStats == nil {
		pc.iceGatherer.collectStats(statsCollector, pc.dtlsTransport.statsID)
	}
	if pc.dtlsTransport != nil {
		pc.dtlsTransport.collectStats(statsCollector)
	}

	pc.sctpTransport.lock.Lock()
	dataChannels := append([]*DataChannel{}, pc.sctpTransport.dataChannels...)
	dataChannelsAccepted = pc.sctpTransport.dataChannelsAccepted
	dataChannelsOpened = pc.sctpTransport.dataChannelsOpened
	dataChannelsRequested = pc.sctpTransport.dataChannelsRequested
	pc.sctpTransport.lock.Unlock()

	for _, d := range dataChannels {
		state := d.ReadyState()
		if state != DataChannelStateConnecting && state != DataChannelStateOpen {
			dataChannelsClosed++
		}

		d.collectStats(statsCollector)
	}
	if pc.finalStats == nil {
		pc.sctpTransport.collectStats(statsCollector)
	}

	stats := PeerConnectionStats{
		Timestamp:             statsTimestampNow(),
		Type:                  StatsTypePeerConnection,
		ID:                    pc.id,
		DataChannelsAccepted:  dataChannelsAccepted,
		DataChannelsClosed:    dataChannelsClosed,
		DataChannelsOpened:    dataChannelsOpened,
		DataChannelsRequested: dataChannelsRequested,
	}

	statsCollector.Collect(stats.ID, stats)

	statsGetter := pc.statsGetter
	pc.mu.Unlock()

	receivers := pc.GetReceivers()
	for _, receiver := range receivers {
		receiver.collectStats(statsCollector, statsGetter)
	}

	for _, sender := range pc.GetSenders() {
		sender.collectStats(statsCollector, statsGetter)
	}

	return statsCollector.Ready()
}

func (pc *PeerConnection) retainStats(collect func(*statsReportCollector)) {
	collector := newStatsReportCollector()
	collect(collector)
	report := collector.Ready()

	pc.mu.Lock()
	maps.Copy(pc.finalStats, report)
	pc.mu.Unlock()
}

func copyStats(dst, src StatsReport) {
	for id, stats := range src {
		if sctpStats, ok := stats.(SCTPTransportStats); ok && sctpStats.Metadata != nil {
			metadata := *sctpStats.Metadata
			sctpStats.Metadata = &metadata
			stats = sctpStats
		}
		dst[id] = stats
	}
}

// Start all transports. PeerConnection now has enough state.
func (pc *PeerConnection) startTransports(
	iceRole ICERole,
	dtlsRole DTLSRole,
	remoteIsLite bool,
	remoteUfrag, remotePwd, fingerprint, fingerprintHash string,
	localCryptexMode srtp.CryptexMode,
	remoteCryptexMode srtp.CryptexMode,
) {
	// Start the ice transport
	err := pc.iceTransport.Start(
		pc.iceGatherer,
		ICEParameters{
			UsernameFragment: remoteUfrag,
			Password:         remotePwd,
			ICELite:          remoteIsLite,
		},
		&iceRole,
	)
	if err != nil {
		pc.log.Warnf("Failed to start manager: %s", err)

		return
	}

	pc.dtlsTransport.setLocalCryptexMode(localCryptexMode)
	pc.dtlsTransport.setRemoteCryptexMode(remoteCryptexMode)

	// Start the dtls transport
	err = pc.dtlsTransport.Start(DTLSParameters{
		Role:         dtlsRole,
		Fingerprints: []DTLSFingerprint{{Algorithm: fingerprintHash, Value: fingerprint}},
	})
	if err != nil {
		pc.log.Warnf("Failed to start manager: %s", err)

		return
	}
}

func (pc *PeerConnection) startRTP(
	remoteDesc *SessionDescription,
	currentTransceivers []*RTPTransceiver,
) {
	// SRTP and the undeclared media processors serve audio and video only, so
	// a connection with only data channels does without their goroutines.
	if hasMedia(remoteDesc, currentTransceivers) {
		if err := pc.dtlsTransport.wantSRTP(); err != nil {
			pc.log.Warnf("Failed to start SRTP: %s", err)
		}
		if pc.undeclaredStarted.CompareAndSwap(false, true) {
			pc.undeclaredMediaProcessor()
		}
	}

	pc.startRTPReceivers(remoteDesc, currentTransceivers)
	if d := haveDataChannel(remoteDesc); d != nil {
		// RFC 8843 Section 6 permits bundle-only media sections to use port zero.
		if _, bundleOnly := d.Attribute("bundle-only"); d.MediaName.Port.Value != 0 || bundleOnly {
			remoteSctpInit, _ := getSctpInit(d)
			pc.startSCTP(getMaxMessageSize(d), remoteSctpInit)
		}
	}
}

// generateUnmatchedSDP generates an SDP that doesn't take remote state into account.
// This is used for the initial call for CreateOffer.
//
//nolint:cyclop
func (pc *PeerConnection) generateUnmatchedSDP(
	transceivers []*RTPTransceiver,
	useIdentity bool,
	certificate Certificate,
) (*sdp.SessionDescription, error) {
	desc, err := sdp.NewJSEPSessionDescription(useIdentity)
	if err != nil {
		return nil, err
	}
	desc.Attributes = append(desc.Attributes, sdp.Attribute{Key: sdp.AttrKeyMsidSemantic, Value: "WMS *"})

	iceParams, err := pc.iceGatherer.GetLocalParameters()
	if err != nil {
		return nil, err
	}

	candidates, err := pc.iceGatherer.GetLocalCandidates()
	if err != nil {
		return nil, err
	}

	cryptexEnabledByPolicy := pc.configuration.RTPHeaderEncryptionPolicy != RTPHeaderEncryptionPolicyDisable

	mediaSections := []mediaSection{}
	// Needed for pc.sctpTransport.dataChannelsRequested
	pc.sctpTransport.lock.Lock()

	var localSctpInit []byte
	if pc.sctpTransport.dataChannelsRequested != 0 && pc.api.settingEngine.sctp.enableSnap {
		localSctpInit = pc.sctpTransport.GetSctpInit()
	}
	defer pc.sctpTransport.lock.Unlock()

	for _, t := range transceivers {
		if sender := t.Sender(); sender != nil {
			sender.setNegotiated()
		}
		mediaSections = append(mediaSections, mediaSection{
			id:           t.Mid(),
			transceivers: []*RTPTransceiver{t},
			cryptex:      false,
		})
	}

	if pc.configuration.AlwaysNegotiateDataChannels || pc.sctpTransport.dataChannelsRequested != 0 {
		mediaSections = append(mediaSections, mediaSection{
			id:       strconv.Itoa(len(mediaSections)),
			data:     true,
			sctpInit: localSctpInit,
		})
	}

	dtlsFingerprints, err := certificate.GetFingerprints()
	if err != nil {
		return nil, err
	}

	return populateSDP(
		desc,
		true, // Initial offer.
		dtlsFingerprints,
		pc.api.settingEngine.sdpMediaLevelFingerprints,
		pc.api.settingEngine.candidates.ICELite,
		true,
		pc.api.mediaEngine,
		connectionRoleFromDtlsRole(defaultDtlsRoleOffer),
		candidates,
		iceParams,
		mediaSections,
		pc.ICEGatheringState(),
		nil,
		pc.api.settingEngine.getSCTPMaxMessageSize(),
		false,
		cryptexEnabledByPolicy,
	)
}

// generateMatchedSDP generates a SDP and takes the remote state into account.
// This is used everytime we have a RemoteDescription
//
//nolint:cyclop
func (pc *PeerConnection) generateMatchedSDP(
	transceivers []*RTPTransceiver,
	useIdentity, includeUnmatched bool,
	connectionRole sdp.ConnectionRole,
	ignoreRidPauseForRecv bool,
	certificate Certificate,
) (*sdp.SessionDescription, error) {
	desc, err := sdp.NewJSEPSessionDescription(useIdentity)
	if err != nil {
		return nil, err
	}
	desc.Attributes = append(desc.Attributes, sdp.Attribute{Key: sdp.AttrKeyMsidSemantic, Value: "WMS *"})

	iceParams, err := pc.iceGatherer.GetLocalParameters()
	if err != nil {
		return nil, err
	}

	candidates, err := pc.iceGatherer.GetLocalCandidates()
	if err != nil {
		return nil, err
	}

	var transceiver *RTPTransceiver
	remoteDescription := pc.currentRemoteDescription
	if pc.pendingRemoteDescription != nil {
		remoteDescription = pc.pendingRemoteDescription
	}
	// re-offers match the last answer, whichever peer generated it.
	matchedDescription := remoteDescription
	if includeUnmatched && pc.currentLocalDescription != nil && pc.currentLocalDescription.Type == SDPTypeAnswer {
		matchedDescription = pc.currentLocalDescription
	}
	isExtmapAllowMixed := isExtMapAllowMixedSet(remoteDescription.parsed)
	localTransceivers := append([]*RTPTransceiver{}, transceivers...)

	cryptexEnabledByPolicy := pc.configuration.RTPHeaderEncryptionPolicy != RTPHeaderEncryptionPolicyDisable
	cryptexAtSessionLevel := false
	cryptexAtMediaLevel := false
	if cryptexEnabledByPolicy {
		if includeUnmatched {
			// Offers are generated with session-level Cryptex to avoid mixed per-media negotiation.
			cryptexAtSessionLevel = true
		} else {
			// Answers must mirror the attribute level (session vs media) used by the remote offer.
			negotiatedForAnyMedia, _ := cryptexNegotiatedInSDP(remoteDescription.parsed)
			_, offerHasSessionCryptex := remoteDescription.parsed.Attribute(sdp.AttrKeyCryptex)
			cryptexAtSessionLevel = negotiatedForAnyMedia && offerHasSessionCryptex
			cryptexAtMediaLevel = negotiatedForAnyMedia && !offerHasSessionCryptex
		}
	}

	mediaSections := []mediaSection{}
	alreadyHaveApplicationMediaSection := false
	var localSctpInit []byte
	for _, media := range remoteDescription.parsed.MediaDescriptions {
		midValue := getMidValue(media)
		if midValue == "" {
			return nil, errPeerConnRemoteDescriptionWithoutMidValue
		}

		if media.MediaName.Media == mediaSectionApplication {
			init, _ := getSctpInit(media)
			if init != nil && pc.api.settingEngine.sctp.enableSnap {
				pc.sctpTransport.lock.Lock()
				localSctpInit = pc.sctpTransport.GetSctpInit()
				pc.sctpTransport.lock.Unlock()
			}

			mediaSections = append(mediaSections, mediaSection{
				id:       midValue,
				data:     true,
				sctpInit: localSctpInit,
			})
			alreadyHaveApplicationMediaSection = true

			continue
		}

		transceiver, localTransceivers = findByMid(midValue, localTransceivers)
		if NewRTPCodecType(media.MediaName.Media) == 0 {
			// Preserve the m-line and consume any old transceiver with this MID
			// so it isn't appended again on a re-offer.
			// https://www.rfc-editor.org/rfc/rfc3264.html#section-6
			mediaSections = append(mediaSections, mediaSection{id: midValue, unsupported: media})

			continue
		}

		if transceiver == nil {
			return nil, fmt.Errorf("%w: %q", errPeerConnTranscieverMidNil, midValue)
		}
		if sender := transceiver.Sender(); sender != nil {
			sender.setNegotiated()
		}
		mediaTransceivers := []*RTPTransceiver{transceiver}
		var remoteOffer *sdp.MediaDescription
		if !includeUnmatched {
			remoteOffer = media
		}

		extensions, _ := rtpExtensionsFromMediaDescription(media)
		mediaSections = append(
			mediaSections,
			mediaSection{
				id:              midValue,
				remoteOffer:     remoteOffer,
				transceivers:    mediaTransceivers,
				matchExtensions: extensions,
				rids:            getRids(media),
				cryptex:         cryptexAtMediaLevel,
			},
		)
	}

	pc.sctpTransport.lock.Lock()
	defer pc.sctpTransport.lock.Unlock()

	// If we are offering also include unmatched local transceivers
	if includeUnmatched { //nolint:nestif
		for _, t := range localTransceivers {
			if sender := t.Sender(); sender != nil {
				sender.setNegotiated()
			}
			mediaSections = append(mediaSections, mediaSection{
				id:           t.Mid(),
				transceivers: []*RTPTransceiver{t},
				cryptex:      false,
			})
		}

		if (pc.configuration.AlwaysNegotiateDataChannels || pc.sctpTransport.dataChannelsRequested != 0) &&
			!alreadyHaveApplicationMediaSection {
			if localSctpInit == nil && pc.api.settingEngine.sctp.enableSnap {
				localSctpInit = pc.sctpTransport.GetSctpInit()
			}
			mediaSections = append(mediaSections, mediaSection{
				id:       strconv.Itoa(max(len(mediaSections), pc.greaterMid+1)),
				data:     true,
				sctpInit: localSctpInit,
			})
		}
	}

	dtlsFingerprints, err := certificate.GetFingerprints()
	if err != nil {
		return nil, err
	}

	return populateSDP(
		desc,
		includeUnmatched,
		dtlsFingerprints,
		pc.api.settingEngine.sdpMediaLevelFingerprints,
		pc.api.settingEngine.candidates.ICELite,
		isExtmapAllowMixed,
		pc.api.mediaEngine,
		connectionRole,
		candidates,
		iceParams,
		mediaSections,
		pc.ICEGatheringState(),
		matchedDescription.parsed,
		pc.api.settingEngine.getSCTPMaxMessageSize(),
		ignoreRidPauseForRecv,
		cryptexAtSessionLevel,
	)
}

func (pc *PeerConnection) setGatherCompleteHandler(handler func()) {
	pc.iceGatherer.onGatheringCompleteHandler.Store(&handler)
}

// SCTP returns the SCTPTransport for this PeerConnection
//
// The SCTP transport over which SCTP data is sent and received. If SCTP has not been negotiated, the value is nil.
// https://www.w3.org/TR/webrtc/#attributes-15
func (pc *PeerConnection) SCTP() *SCTPTransport {
	return pc.sctpTransport
}

// validateDTLSRestart requires the caller.
// https://www.rfc-editor.org/rfc/rfc8842.html#section-6
// https://www.rfc-editor.org/rfc/rfc9429.html#section-5.11
func (pc *PeerConnection) validateDTLSRestart(remote *SessionDescription) error {
	pairs := [][2]*SessionDescription{{pc.currentRemoteDescription, remote}}
	if remote.Type == SDPTypeAnswer || remote.Type == SDPTypePranswer {
		pairs = append(pairs, [2]*SessionDescription{pc.currentLocalDescription, pc.pendingLocalDescription})
	}
	for _, pair := range pairs {
		if pair[0] == nil || pair[1] == nil {
			return ErrDTLSRestartRequiresICERestart
		}
		previous, err := extractICEDetails(pair[0].parsed, pc.log)
		if err != nil {
			return err
		}
		current, err := extractICEDetails(pair[1].parsed, pc.log)
		if err != nil {
			return err
		}
		if previous.Ufrag == current.Ufrag || previous.Password == current.Password {
			return ErrDTLSRestartRequiresICERestart
		}
	}

	return nil
}

func (pc *PeerConnection) restartDTLS(remote, local *SessionDescription) {
	if pc.isClosed.Load() {
		return
	}

	pc.mu.RLock()
	fingerprint, hash, err := extractFingerprint(remote.parsed)
	role := negotiatedDTLSRole(remote, local)
	pc.mu.RUnlock()
	if err != nil {
		pc.log.Warnf("Failed to restart DTLS: %s", err)

		return
	}
	err = pc.dtlsTransport.start(DTLSParameters{
		Role:         role,
		Fingerprints: []DTLSFingerprint{{Algorithm: hash, Value: fingerprint}},
	}, DTLSTransportStateConnected, pc.api.settingEngine.dtls.connectContextMaker)
	if err != nil {
		pc.log.Warnf("Failed to restart DTLS: %s", err)
	}
}

// hasMedia reports whether a negotiation carries audio or video: a transceiver,
// or a media section other than the data channel's.
func hasMedia(remoteDesc *SessionDescription, transceivers []*RTPTransceiver) bool {
	if len(transceivers) > 0 {
		return true
	}
	if remoteDesc == nil || remoteDesc.parsed == nil {
		return false
	}
	for _, m := range remoteDesc.parsed.MediaDescriptions {
		if m.MediaName.Media != mediaSectionApplication {
			return true
		}
	}

	return false
}
