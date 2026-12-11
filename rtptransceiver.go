// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

//go:build !js

package webrtc

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/pion/rtp"
	"github.com/pion/sdp/v3"
	"github.com/pion/webrtc/v5/internal/fmtp"
)

type remoteRTPPayloadTypes struct {
	media   *sdp.MediaDescription
	formats [256]bool
	codecs  []RTPCodecParameters
}

func (p *remoteRTPPayloadTypes) accepts(payloadType PayloadType) bool {
	return p == nil || p.formats[payloadType]
}

// RTPTransceiver represents a combination of an RTPSender and an RTPReceiver that share a common mid.
type RTPTransceiver struct {
	mid                    atomic.Value // string
	sender                 atomic.Value // *RTPSender
	receiver               atomic.Value // *RTPReceiver
	direction              atomic.Value // RTPTransceiverDirection
	currentDirection       atomic.Value // RTPTransceiverDirection
	currentRemoteDirection atomic.Value // RTPTransceiverDirection
	remotePayloadTypes     atomic.Pointer[remoteRTPPayloadTypes]

	codecs                     []RTPCodecParameters
	codecPreferencesFromRemote bool

	kind RTPCodecType

	// rtpHeaderEncryptionNegotiated tracks whether Cryptex was present in the SDP that most
	// recently negotiated this transceiver's mid. It stays false until this transceiver has
	// participated in a completed offer/answer exchange.
	rtpHeaderEncryptionNegotiated atomic.Bool
	stopped                       atomic.Bool

	api *API
	mu  sync.RWMutex
}

func newRTPTransceiver(
	receiver *RTPReceiver,
	sender *RTPSender,
	direction RTPTransceiverDirection,
	kind RTPCodecType,
	api *API,
) *RTPTransceiver {
	t := &RTPTransceiver{kind: kind, api: api}
	t.setReceiver(receiver)
	t.setSender(sender)
	t.setDirection(direction)
	t.setCurrentDirection(RTPTransceiverDirectionUnknown)

	return t
}

func (t *RTPTransceiver) setRemotePayloadTypes(media *sdp.MediaDescription, offerPending bool) {
	if media == nil {
		return
	}

	// The pending offer may already have refreshed the transceiver's codec preferences.
	if current := t.remotePayloadTypes.Load(); offerPending && current != nil && current.media == media {
		return
	}

	payloads := &remoteRTPPayloadTypes{media: media}
	if t.Kind() == NewRTPCodecType(media.MediaName.Media) {
		for _, format := range media.MediaName.Formats {
			if payloadType, err := strconv.ParseUint(format, 10, 8); err == nil {
				payloads.formats[payloadType] = true
			}
		}
		payloads.codecs = t.getCodecs()
	}
	t.remotePayloadTypes.Store(payloads)
}

// SetCodecPreferences sets preferred list of supported codecs
// if codecs is empty or nil we reset to default from MediaEngine.
func (t *RTPTransceiver) SetCodecPreferences(codecs []RTPCodecParameters) error {
	return t.setCodecPreferences(codecs, false, false)
}

func (t *RTPTransceiver) setCodecPreferences(
	codecs []RTPCodecParameters,
	fromRemoteDescription bool,
	requireExistingRemotePreferences bool,
) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if requireExistingRemotePreferences && !t.codecPreferencesFromRemote {
		return nil
	}

	mediaEngineCodecs, mediaEngineFmtp := t.api.mediaEngine.getCodecsAndFMTPsByKind(t.kind)
	for _, codec := range codecs {
		if _, matchType := codecParametersFuzzySearchParsed(
			codec, mediaEngineCodecs, mediaEngineFmtp,
		); matchType == codecMatchNone {
			return fmt.Errorf("%w %s", errRTPTransceiverCodecUnsupported, codec.MimeType)
		}
	}

	t.codecs = filterUnattachedRED(filterUnattachedRTX(slices.Clone(codecs)))
	t.codecPreferencesFromRemote = fromRemoteDescription

	return nil
}

// getCodecs returns list of supported codecs.
func (t *RTPTransceiver) getCodecs() []RTPCodecParameters {
	t.mu.RLock()
	defer t.mu.RUnlock()

	mediaEngineCodecs, mediaEngineFmtp := t.api.mediaEngine.getCodecsAndFMTPsByKind(t.kind)
	if len(t.codecs) == 0 {
		return filterUnattachedRED(filterUnattachedRTXParsed(mediaEngineCodecs, mediaEngineFmtp))
	}

	filteredCodecs := []RTPCodecParameters{}
	for _, codec := range t.codecs {
		if c, matchType := codecParametersFuzzySearchParsed(
			codec, mediaEngineCodecs, mediaEngineFmtp,
		); matchType != codecMatchNone {
			if codec.PayloadType == 0 {
				codec.PayloadType = c.PayloadType
			}
			codec.RTCPFeedback = rtcpFeedbackIntersection(codec.RTCPFeedback, c.RTCPFeedback)
			filteredCodecs = append(filteredCodecs, codec)
		}
	}

	return filterUnattachedRED(filterUnattachedRTX(filteredCodecs))
}

func codecIndexByPayloadType(codecs []RTPCodecParameters, payloadType PayloadType) int {
	for i, codec := range codecs {
		if codec.PayloadType == payloadType {
			return i
		}
	}

	return -1
}

func insertCodec(codecs []RTPCodecParameters, codec RTPCodecParameters, index int) []RTPCodecParameters {
	codecs = append(codecs, RTPCodecParameters{})
	copy(codecs[index+1:], codecs[index:])
	codecs[index] = codec

	return codecs
}

func addREDCodecsInRemoteOrder(
	filteredCodecs []RTPCodecParameters,
	payloadMapping map[PayloadType]PayloadType,
	remoteCodecs, mediaEngineCodecs []RTPCodecParameters,
) []RTPCodecParameters {
	for remotePayloadType, mediaEnginePayloadType := range payloadMapping {
		remoteRED := findREDPayloadType(remotePayloadType, remoteCodecs)
		mediaEngineRED := findREDPayloadType(mediaEnginePayloadType, mediaEngineCodecs)
		if remoteRED == PayloadType(0) || mediaEngineRED == PayloadType(0) {
			continue
		}

		redCodec := findCodecByPayload(mediaEngineCodecs, mediaEngineRED)
		opusIndex := codecIndexByPayloadType(filteredCodecs, mediaEnginePayloadType)
		if redCodec == nil || opusIndex == -1 {
			continue
		}

		remoteREDIndex := codecIndexByPayloadType(remoteCodecs, remoteRED)
		remoteOpusIndex := codecIndexByPayloadType(remoteCodecs, remotePayloadType)
		insertIndex := opusIndex
		if remoteREDIndex > remoteOpusIndex {
			insertIndex++
		}
		filteredCodecs = insertCodec(filteredCodecs, *redCodec, insertIndex)
	}

	return filteredCodecs
}

// setCodecPreferencesFromRemoteDescription keeps the remote codec order for a new transceiver.
func (t *RTPTransceiver) setCodecPreferencesFromRemoteDescription(media *sdp.MediaDescription) error {
	return t.setCodecPreferencesFromRemoteDescriptionIfNeeded(media, false)
}

// updateCodecPreferencesFromRemoteDescription preserves application-provided preferences.
func (t *RTPTransceiver) updateCodecPreferencesFromRemoteDescription(media *sdp.MediaDescription) error {
	return t.setCodecPreferencesFromRemoteDescriptionIfNeeded(media, true)
}

//nolint:cyclop
func (t *RTPTransceiver) setCodecPreferencesFromRemoteDescriptionIfNeeded(
	media *sdp.MediaDescription,
	requireExistingRemotePreferences bool,
) error {
	if _, bundleOnly := media.Attribute("bundle-only"); media.MediaName.Port.Value == 0 && !bundleOnly {
		return nil
	}

	remoteCodecs, err := codecsFromMediaDescription(media)
	if err != nil {
		return err
	}
	offeredPayloads := make(map[PayloadType]bool, len(remoteCodecs))
	for _, codec := range remoteCodecs {
		offeredPayloads[codec.PayloadType] = true
	}
	allRemoteCodecs := append([]RTPCodecParameters{}, remoteCodecs...)

	// make a copy as these slices are modified, leftFmtp is kept in step with leftCodecs
	mediaEngineCodecs, mediaEngineFmtp := t.api.mediaEngine.getCodecsAndFMTPsByKind(t.kind)
	leftCodecs := append([]RTPCodecParameters{}, mediaEngineCodecs...)
	leftFmtp := append([]fmtp.FMTP{}, mediaEngineFmtp...)

	// find codec matches between what is in remote description and
	// the transceivers codecs and use payload type registered to
	// media engine.
	payloadMapping := make(map[PayloadType]PayloadType) // for RTX re-mapping later
	filterByMatchType := func(matchFilter codecMatchType) []RTPCodecParameters {
		filteredCodecs := []RTPCodecParameters{}
		for remoteCodecIdx := len(remoteCodecs) - 1; remoteCodecIdx >= 0; remoteCodecIdx-- {
			remoteCodec := remoteCodecs[remoteCodecIdx]
			if strings.EqualFold(remoteCodec.RTPCodecCapability.MimeType, MimeTypeRTX) ||
				strings.EqualFold(remoteCodec.RTPCodecCapability.MimeType, MimeTypeRED) {
				continue
			}

			matchCodec, matchType := matchCodecWithPayloadIdentity(
				remoteCodec,
				leftCodecs,
				leftFmtp,
				offeredPayloads,
			)
			if matchType == matchFilter {
				payloadMapping[remoteCodec.PayloadType] = matchCodec.PayloadType

				remoteCodec.PayloadType = matchCodec.PayloadType
				filteredCodecs = append([]RTPCodecParameters{remoteCodec}, filteredCodecs...)

				// removed matched codec for next round
				remoteCodecs = append(remoteCodecs[:remoteCodecIdx], remoteCodecs[remoteCodecIdx+1:]...)

				// Remove the codec we selected, not a different equivalent format.
				for leftCodecIdx, codec := range leftCodecs {
					if codec.PayloadType == matchCodec.PayloadType {
						leftCodecs = append(leftCodecs[:leftCodecIdx], leftCodecs[leftCodecIdx+1:]...)
						leftFmtp = append(leftFmtp[:leftCodecIdx], leftFmtp[leftCodecIdx+1:]...)

						break
					}
				}
			}
		}

		return filteredCodecs
	}

	filteredCodecs := filterByMatchType(codecMatchExact)
	filteredCodecs = append(filteredCodecs, filterByMatchType(codecMatchPartial)...)

	extensions, _ := rtpExtensionsFromMediaDescription(media)
	_, repairRID := extensions[sdp.SDESRepairRTPStreamIDURI]
	preferRepairRID := repairRID && len(getRids(media)) > 0

	// RED is a dependent format and can only be placed after its Opus payload
	// type has been mapped.
	filteredCodecs = addREDCodecsInRemoteOrder(filteredCodecs, payloadMapping, allRemoteCodecs, mediaEngineCodecs)

	// find RTX associations and add those
	for remotePayloadType, mediaEnginePayloadType := range payloadMapping {
		if preferRepairRID {
			break
		}

		remoteRTX := findRTXPayloadType(remotePayloadType, remoteCodecs)
		if remoteRTX == PayloadType(0) {
			continue
		}

		mediaEngineRTX := findRTXPayloadType(mediaEnginePayloadType, leftCodecs)
		if mediaEngineRTX == PayloadType(0) {
			continue
		}

		for _, rtxCodec := range leftCodecs {
			if rtxCodec.PayloadType == mediaEngineRTX {
				filteredCodecs = append(filteredCodecs, rtxCodec)

				break
			}
		}
	}

	return t.setCodecPreferences(filteredCodecs, true, requireExistingRemotePreferences)
}

// When equivalent payloads are offered together (for example H265 levels),
// preserve their identities. If the canonical payload is absent from this media
// section, retain the existing remapping to codecs negotiated by earlier sections.
func matchCodecWithPayloadIdentity(
	remoteCodec RTPCodecParameters,
	localCodecs []RTPCodecParameters,
	localFmtp []fmtp.FMTP,
	offeredPayloads map[PayloadType]bool,
) (RTPCodecParameters, codecMatchType) {
	matchCodec, matchType := codecParametersFuzzySearchParsed(remoteCodec, localCodecs, localFmtp)
	if matchType != codecMatchExact || matchCodec.PayloadType == remoteCodec.PayloadType ||
		!offeredPayloads[matchCodec.PayloadType] {
		return matchCodec, matchType
	}

	for i, codec := range localCodecs {
		if codec.PayloadType != remoteCodec.PayloadType {
			continue
		}
		_, identityMatch := codecParametersFuzzySearchParsed(remoteCodec, localCodecs[i:i+1], localFmtp[i:i+1])
		if identityMatch == codecMatchExact {
			return codec, codecMatchExact
		}

		break
	}

	return matchCodec, matchType
}

// Sender returns the RTPTransceiver's RTPSender if it has one.
func (t *RTPTransceiver) Sender() *RTPSender {
	if v, ok := t.sender.Load().(*RTPSender); ok {
		return v
	}

	return nil
}

// SetSender sets the RTPSender and Track to current transceiver.
func (t *RTPTransceiver) SetSender(s *RTPSender, track TrackLocal) error {
	t.setSender(s)

	return t.setSendingTrack(track)
}

func (t *RTPTransceiver) setSender(s *RTPSender) {
	if s != nil {
		s.setRTPTransceiver(t)
	}

	if prevSender := t.Sender(); prevSender != nil {
		prevSender.setRTPTransceiver(nil)
	}

	t.sender.Store(s)
}

// Receiver returns the RTPTransceiver's RTPReceiver if it has one.
func (t *RTPTransceiver) Receiver() *RTPReceiver {
	if v, ok := t.receiver.Load().(*RTPReceiver); ok {
		return v
	}

	return nil
}

// SetMid sets the RTPTransceiver's mid. If it was already set, will return an error.
func (t *RTPTransceiver) SetMid(mid string) error {
	if currentMid := t.Mid(); currentMid != "" {
		return fmt.Errorf("%w: %s to %s", errRTPTransceiverCannotChangeMid, currentMid, mid)
	}
	t.mid.Store(mid)

	return nil
}

// Mid gets the Transceiver's mid value. When not already set, this value will be set in CreateOffer or CreateAnswer.
func (t *RTPTransceiver) Mid() string {
	if v, ok := t.mid.Load().(string); ok {
		return v
	}

	return ""
}

// Kind returns RTPTransceiver's kind.
func (t *RTPTransceiver) Kind() RTPCodecType {
	return t.kind
}

// Direction returns the RTPTransceiver's current direction.
func (t *RTPTransceiver) Direction() RTPTransceiverDirection {
	if direction, ok := t.direction.Load().(RTPTransceiverDirection); ok {
		return direction
	}

	return RTPTransceiverDirection(0)
}

// RTPHeaderEncryptionNegotiated reports if RFC 9335 RTP Header Extension Encryption ("Cryptex")
// has been negotiated and is enabled for this transceiver. It returns false until this transceiver
// has participated in a completed offer/answer exchange, even if Cryptex is active on other
// transceivers sharing the same transport.
func (t *RTPTransceiver) RTPHeaderEncryptionNegotiated() bool {
	if !t.rtpHeaderEncryptionNegotiated.Load() {
		return false
	}

	var dtlsTransport *DTLSTransport
	if sender := t.Sender(); sender != nil {
		dtlsTransport = sender.Transport()
	}
	if dtlsTransport == nil {
		if receiver := t.Receiver(); receiver != nil {
			dtlsTransport = receiver.Transport()
		}
	}
	if dtlsTransport == nil {
		return false
	}

	return dtlsTransport.rtpHeaderEncryptionNegotiated()
}

// setRTPHeaderEncryptionNegotiated records whether Cryptex was present in the SDP that most
// recently negotiated this transceiver's mid.
func (t *RTPTransceiver) setRTPHeaderEncryptionNegotiated(negotiated bool) {
	t.rtpHeaderEncryptionNegotiated.Store(negotiated)
}

// Stop irreversibly stops the RTPTransceiver.
func (t *RTPTransceiver) Stop() error {
	t.stopped.Store(true)

	return t.deactivate()
}

func (t *RTPTransceiver) deactivate() error {
	if sender := t.Sender(); sender != nil {
		if err := sender.Stop(); err != nil {
			return err
		}
	}
	if receiver := t.Receiver(); receiver != nil {
		if err := receiver.Stop(); err != nil {
			return err
		}
	}

	t.setDirection(RTPTransceiverDirectionInactive)
	t.setCurrentDirection(RTPTransceiverDirectionInactive)

	return nil
}

func (t *RTPTransceiver) setReceiver(r *RTPReceiver) {
	if r != nil {
		r.setRTPTransceiver(t)
	}

	if prevReceiver := t.Receiver(); prevReceiver != nil {
		prevReceiver.setRTPTransceiver(nil)
	}

	t.receiver.Store(r)
}

func (t *RTPTransceiver) setDirection(d RTPTransceiverDirection) {
	if t.stopped.Load() {
		d = RTPTransceiverDirectionInactive
	}
	t.direction.Store(d)
}

func (t *RTPTransceiver) setCurrentDirection(d RTPTransceiverDirection) {
	if t.stopped.Load() {
		d = RTPTransceiverDirectionInactive
	}
	t.currentDirection.Store(d)
}

func (t *RTPTransceiver) getCurrentDirection() RTPTransceiverDirection {
	if v, ok := t.currentDirection.Load().(RTPTransceiverDirection); ok {
		return v
	}

	return RTPTransceiverDirectionUnknown
}

func (t *RTPTransceiver) setCurrentRemoteDirection(d RTPTransceiverDirection) {
	t.currentRemoteDirection.Store(d)
}

func (t *RTPTransceiver) getCurrentRemoteDirection() RTPTransceiverDirection {
	if v, ok := t.currentRemoteDirection.Load().(RTPTransceiverDirection); ok {
		return v
	}

	return RTPTransceiverDirectionUnknown
}

func (t *RTPTransceiver) setSendingTrack(track TrackLocal) error { //nolint:cyclop
	if err := t.Sender().ReplaceTrack(track); err != nil {
		return err
	}
	if track == nil {
		t.setSender(nil)
	}

	switch {
	case track != nil && t.Direction() == RTPTransceiverDirectionRecvonly:
		t.setDirection(RTPTransceiverDirectionSendrecv)
	case track != nil && t.Direction() == RTPTransceiverDirectionInactive:
		t.setDirection(RTPTransceiverDirectionSendonly)
	case track == nil && t.Direction() == RTPTransceiverDirectionSendrecv:
		t.setDirection(RTPTransceiverDirectionRecvonly)
	case track != nil && t.Direction() == RTPTransceiverDirectionSendonly:
		// Handle the case where a sendonly transceiver was added by a negotiation
		// initiated by remote peer. For example a remote peer added a transceiver
		// with direction recvonly.
	case track != nil && t.Direction() == RTPTransceiverDirectionSendrecv:
		// Similar to above, but for sendrecv transceiver.
	case track == nil && t.Direction() == RTPTransceiverDirectionSendonly:
		t.setDirection(RTPTransceiverDirectionInactive)
	default:
		return errRTPTransceiverSetSendingInvalidState
	}

	return nil
}

func (t *RTPTransceiver) isSendAllowed(kind RTPCodecType) bool {
	if t.stopped.Load() || t.kind != kind || t.Sender() != nil {
		return false
	}

	// According to https://www.w3.org/TR/webrtc/#dom-rtcpeerconnection-addtrack, if the
	// transceiver can be reused only if its currentDirection was never sendrecv or sendonly.
	// But that will cause sdp to inflate. So we only check currentDirection's current value,
	// that's worked for all browsers.
	currentDirection := t.getCurrentDirection()
	if currentDirection == RTPTransceiverDirectionSendrecv ||
		currentDirection == RTPTransceiverDirectionSendonly {
		return false
	}

	// `currentRemoteDirection` should be checked before using the transceiver for send.
	// Remote directions could be
	//   - `sendrecv` or `recvonly` - can send, remote direction will transition from
	//     `sendrecv` -> `recvonly` if a remote track was removed.
	//   - `sendonly` or `inactive` - cannot send, remote direction will transitions from
	//     `sendonly` -> `inactive` if a remote track was removed.
	//   - `unknown` - can send - we are the offering side and remote direction is unknown
	currentRemoteDirection := t.getCurrentRemoteDirection()
	if currentRemoteDirection == RTPTransceiverDirectionSendonly ||
		currentRemoteDirection == RTPTransceiverDirectionInactive {
		return false
	}

	return true
}

func findByMid(mid string, localTransceivers []*RTPTransceiver) (*RTPTransceiver, []*RTPTransceiver) {
	for i, t := range localTransceivers {
		if t.Mid() == mid {
			return t, append(localTransceivers[:i], localTransceivers[i+1:]...)
		}
	}

	return nil, localTransceivers
}

// Given a direction+type pluck a transceiver from the passed list
// if no entry satisfies the requested type+direction return a inactive Transceiver.
func satisfyTypeAndDirection(
	remoteKind RTPCodecType,
	remoteDirection RTPTransceiverDirection,
	localTransceivers []*RTPTransceiver,
) (*RTPTransceiver, []*RTPTransceiver) {
	// Get direction order from most preferred to least
	getPreferredDirections := func() []RTPTransceiverDirection {
		switch remoteDirection {
		case RTPTransceiverDirectionSendrecv:
			return []RTPTransceiverDirection{
				RTPTransceiverDirectionRecvonly,
				RTPTransceiverDirectionSendrecv,
				RTPTransceiverDirectionSendonly,
			}
		case RTPTransceiverDirectionSendonly:
			return []RTPTransceiverDirection{RTPTransceiverDirectionRecvonly}
		case RTPTransceiverDirectionRecvonly:
			return []RTPTransceiverDirection{RTPTransceiverDirectionSendonly, RTPTransceiverDirectionSendrecv}
		default:
			return []RTPTransceiverDirection{}
		}
	}

	for _, possibleDirection := range getPreferredDirections() {
		for i := range localTransceivers {
			t := localTransceivers[i]
			if t.Mid() == "" && t.kind == remoteKind && possibleDirection == t.Direction() {
				return t, append(localTransceivers[:i], localTransceivers[i+1:]...)
			}
		}
	}

	return nil, localTransceivers
}

// handleUnknownRTPPacket consumes a single RTP Packet and returns information that is helpful
// for demuxing and handling an unknown SSRC (usually for Simulcast).
func handleUnknownRTPPacket(
	buf []byte,
	midExtensionID,
	streamIDExtensionID,
	repairStreamIDExtensionID uint8,
) (mid, rid, rsid string, paddingOnly bool, err error) {
	rp := &rtp.Packet{}
	if err = rp.Unmarshal(buf); err != nil {
		return mid, rid, rsid, false, err
	}

	isPaddingOnlyPacket := rp.Padding && len(rp.Payload) == 0

	if !rp.Header.Extension {
		return mid, rid, rsid, isPaddingOnlyPacket, nil
	}

	if payload := rp.GetExtension(midExtensionID); payload != nil {
		mid = string(payload)
	}

	if payload := rp.GetExtension(streamIDExtensionID); payload != nil {
		rid = string(payload)
	}

	if payload := rp.GetExtension(repairStreamIDExtensionID); payload != nil {
		rsid = string(payload)
	}

	return mid, rid, rsid, isPaddingOnlyPacket, nil
}
