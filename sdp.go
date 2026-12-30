// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

//go:build !js

package webrtc

import (
	"cmp"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/pion/ice/v5"
	"github.com/pion/logging"
	"github.com/pion/sdp/v3"
	"github.com/pion/webrtc/v5/internal/fmtp"
)

// trackDetails represents any media source that can be represented in a SDP
// This isn't keyed by SSRC because it also needs to support rid based sources.
type trackDetails struct {
	mid      string
	kind     RTPCodecType
	streamID string
	id       string
	ssrcs    []SSRC
	rtxSsrc  []*SSRC
	fecSsrc  []*SSRC
	rids     []string
}

func trackDetailsForSSRC(trackDetails []trackDetails, ssrc SSRC) *trackDetails {
	for i := range trackDetails {
		if slices.Contains(trackDetails[i].ssrcs, ssrc) {
			return &trackDetails[i]
		}
	}

	return nil
}

func trackDetailsForRID(trackDetails []trackDetails, mid, rid string) *trackDetails {
	for i := range trackDetails {
		if trackDetails[i].mid != mid {
			continue
		}

		if slices.Contains(trackDetails[i].rids, rid) {
			return &trackDetails[i]
		}
	}

	return nil
}

func filterTrackWithSSRC(incomingTracks []trackDetails, ssrc SSRC) []trackDetails {
	filtered := []trackDetails{}
	doesTrackHaveSSRC := func(t trackDetails) bool {
		return slices.Contains(t.ssrcs, ssrc)
	}

	for i := range incomingTracks {
		if !doesTrackHaveSSRC(incomingTracks[i]) {
			filtered = append(filtered, incomingTracks[i])
		}
	}

	return filtered
}

// extract all trackDetails from an SDP.
//
//nolint:cyclop,nestif
func trackDetailsFromSDP(
	log logging.LeveledLogger,
	s *sdp.SessionDescription,
) (incomingTracks []trackDetails) {
	for _, media := range s.MediaDescriptions {
		if isRejectedMediaSection(media) {
			continue
		}

		direction := getPeerDirection(media, s)
		if direction == RTPTransceiverDirectionRecvonly || direction == RTPTransceiverDirectionInactive {
			continue
		}

		track := trackDetails{
			mid:  getMidValue(media),
			kind: NewRTPCodecType(media.MediaName.Media),
		}
		if track.mid == "" || track.kind == 0 {
			continue
		}

		// Resolve repair streams before selecting the media SSRC, regardless of attribute order.
		rtxRepairFlows := map[SSRC]SSRC{}
		fecRepairFlows := map[SSRC]SSRC{}
		for _, attr := range media.Attributes {
			if attr.Key != sdp.AttrKeySSRCGroup {
				continue
			}
			fields := strings.Fields(attr.Value)
			if len(fields) > 0 && fields[0] == ssrcGroupSimulcast && len(track.ssrcs) == 0 {
				for _, field := range fields[1:] {
					value, err := strconv.ParseUint(field, 10, 32)
					if err != nil {
						log.Warnf("Failed to parse SSRC: %v", err)

						continue
					}
					track.ssrcs = append(track.ssrcs, SSRC(value))
				}
			}
			if len(fields) != 3 || (fields[0] != sdp.SemanticTokenFlowIdentification &&
				fields[0] != sdp.SemanticTokenForwardErrorCorrectionFramework) {
				continue
			}
			base, err := strconv.ParseUint(fields[1], 10, 32)
			if err != nil {
				log.Warnf("Failed to parse SSRC: %v", err)

				continue
			}
			repair, err := strconv.ParseUint(fields[2], 10, 32)
			if err != nil {
				log.Warnf("Failed to parse SSRC: %v", err)

				continue
			}
			if fields[0] == sdp.SemanticTokenFlowIdentification {
				rtxRepairFlows[SSRC(repair)] = SSRC(base)
			} else {
				fecRepairFlows[SSRC(repair)] = SSRC(base)
			}
		}

		for _, attr := range media.Attributes {
			if attr.Key != sdp.AttrKeySSRC {
				continue
			}
			fields := strings.Fields(attr.Value)
			if len(fields) == 0 {
				continue
			}
			value, err := strconv.ParseUint(fields[0], 10, 32)
			if err != nil {
				log.Warnf("Failed to parse SSRC: %v", err)

				continue
			}
			ssrc := SSRC(value)
			if _, ok := rtxRepairFlows[ssrc]; ok {
				continue
			}
			if _, ok := fecRepairFlows[ssrc]; ok {
				continue
			}
			if len(track.ssrcs) == 0 {
				track.ssrcs = []SSRC{ssrc}
			}
			if track.ssrcs[0] != ssrc {
				continue
			}
			if len(fields) == 3 && strings.HasPrefix(fields[1], "msid:") {
				track.streamID = strings.TrimPrefix(fields[1], "msid:")
				track.id = fields[2]
			}
		}

		if msid, ok := media.Attribute(sdp.AttrKeyMsid); ok {
			if fields := strings.Fields(msid); len(fields) == 2 {
				track.streamID, track.id = fields[0], fields[1]
			}
		}

		if track.id != "" && track.streamID != "" {
			for _, rid := range getRids(media) {
				if rid.direction != sdpRidDirectionRecv {
					track.rids = append(track.rids, rid.id)
				}
			}
		}
		switch {
		case len(track.rids) != 0:
			track.ssrcs = nil
		case len(track.ssrcs) != 0:
			ssrcPositions := make(map[SSRC]int, len(track.ssrcs))
			for pos, ssrc := range slices.Backward(track.ssrcs) {
				ssrcPositions[ssrc] = pos
			}
			for repair, base := range rtxRepairFlows {
				if pos, ok := ssrcPositions[base]; ok {
					if track.rtxSsrc == nil {
						track.rtxSsrc = make([]*SSRC, len(track.ssrcs))
					}
					track.rtxSsrc[pos] = &repair
				}
			}
			for repair, base := range fecRepairFlows {
				if pos, ok := ssrcPositions[base]; ok {
					if track.fecSsrc == nil {
						track.fecSsrc = make([]*SSRC, len(track.ssrcs))
					}
					track.fecSsrc[pos] = &repair
				}
			}
		default:
			continue
		}

		incomingTracks = append(incomingTracks, track)
	}

	return incomingTracks
}

func trackDetailsToRTPReceiveParameters(trackDetails *trackDetails) RTPReceiveParameters {
	encodingSize := max(len(trackDetails.rids), len(trackDetails.ssrcs))

	encodings := make([]RTPDecodingParameters, encodingSize)
	for i := range encodings {
		if len(trackDetails.rids) > i {
			encodings[i].RID = trackDetails.rids[i]
		}
		if len(trackDetails.ssrcs) > i {
			encodings[i].SSRC = trackDetails.ssrcs[i]
		}

		if len(trackDetails.rtxSsrc) > i && trackDetails.rtxSsrc[i] != nil {
			encodings[i].RTX.SSRC = *trackDetails.rtxSsrc[i]
		}

		if len(trackDetails.fecSsrc) > i && trackDetails.fecSsrc[i] != nil {
			encodings[i].FEC.SSRC = *trackDetails.fecSsrc[i]
		}
	}

	return RTPReceiveParameters{Encodings: encodings}
}

func getRids(media *sdp.MediaDescription) []*simulcastRid { //nolint:cyclop
	rids := []*simulcastRid{}
	ridsByID := map[string]*simulcastRid{}
	var simulcastAttr string
	for _, attr := range media.Attributes {
		if attr.Key == sdpAttributeRid {
			split := strings.Split(attr.Value, " ")
			rid := &simulcastRid{id: split[0], attrValue: attr.Value}
			if len(split) > 1 {
				rid.direction = split[1]
			}
			rids = append(rids, rid)
			if _, ok := ridsByID[rid.id]; !ok {
				ridsByID[rid.id] = rid
			}
		} else if attr.Key == sdpAttributeSimulcast {
			simulcastAttr = attr.Value
		}
	}
	// Prefer the send list when both directions are present (RFC 8853).
	fields := strings.Fields(simulcastAttr)
	simulcastAttr = ""
	for i := 0; i+1 < len(fields); i += 2 {
		if fields[i] == "send" || (fields[i] == "recv" && simulcastAttr == "") {
			simulcastAttr = fields[i+1]
		}
	}
	simulcastOrder := map[string]int{}
	for _, scID := range strings.FieldsFunc(simulcastAttr, func(r rune) bool { return r == ';' || r == ',' }) {
		ridID, paused := strings.CutPrefix(scID, "~")
		if rid := ridsByID[ridID]; paused && rid != nil {
			rid.paused = true
		}
		if _, ok := simulcastOrder[ridID]; !ok {
			simulcastOrder[ridID] = len(simulcastOrder)
		}
	}
	orderOf := func(id string) int {
		if idx, ok := simulcastOrder[id]; ok {
			return idx
		}

		return len(simulcastOrder)
	}
	slices.SortStableFunc(rids, func(a, b *simulcastRid) int {
		return cmp.Compare(orderOf(a.id), orderOf(b.id))
	})

	return rids
}

// checkAnswerRids rejects an answer that announces simulcast rids the matching
// media section of our offer did not offer to receive. An answer may only keep
// or drop the rids it was offered, it cannot add any (RFC 8853 Section 5.3.2).
func checkAnswerRids(offer, answer *sdp.SessionDescription) error {
	offeredRids := map[string]map[string]bool{}
	for _, media := range offer.MediaDescriptions {
		midValue := getMidValue(media)
		offeredRids[midValue] = map[string]bool{}
		for _, rid := range getRids(media) {
			if rid.direction == sdpRidDirectionRecv {
				offeredRids[midValue][rid.id] = true
			}
		}
	}

	for _, media := range answer.MediaDescriptions {
		midValue := getMidValue(media)
		for _, rid := range getRids(media) {
			// A rid the remote only wants to receive cannot make us receive anything.
			if rid.direction == sdpRidDirectionRecv {
				continue
			}
			if !offeredRids[midValue][rid.id] {
				return fmt.Errorf("%w: mid %q rid %q", errPeerConnSimulcastRidNotOffered, midValue, rid.id)
			}
		}
	}

	return nil
}

func addCandidatesToMediaDescriptions(
	candidates []ICECandidate,
	mediaDescr *sdp.MediaDescription,
	iceGatheringState ICEGatheringState,
) error {
	appendCandidateIfNew := func(c ice.Candidate, attributes []sdp.Attribute) {
		marshaled := c.Marshal()
		for _, a := range attributes {
			if marshaled == a.Value {
				return
			}
		}

		mediaDescr.WithValueAttribute("candidate", marshaled)
	}

	for _, c := range candidates {
		candidate, err := c.ToICE()
		if err != nil {
			return err
		}

		candidate.SetComponent(1)
		appendCandidateIfNew(candidate, mediaDescr.Attributes)

		candidate.SetComponent(2)
		appendCandidateIfNew(candidate, mediaDescr.Attributes)
	}

	if iceGatheringState != ICEGatheringStateComplete {
		return nil
	}
	for _, a := range mediaDescr.Attributes {
		if a.Key == "end-of-candidates" {
			return nil
		}
	}

	mediaDescr.WithPropertyAttribute("end-of-candidates")

	return nil
}

func addDataMediaSection(
	descr *sdp.SessionDescription,
	dtlsFingerprints []DTLSFingerprint,
	midValue string,
	iceParams ICEParameters,
	dtlsRole sdp.ConnectionRole,
	sctpMaxMessageSize uint32,
	sctpInit []byte,
) {
	media := (&sdp.MediaDescription{
		MediaName: sdp.MediaName{
			Media:   mediaSectionApplication,
			Port:    sdp.RangedPort{Value: 9},
			Protos:  []string{"UDP", "DTLS", "SCTP"},
			Formats: []string{"webrtc-datachannel"},
		},
		ConnectionInformation: &sdp.ConnectionInformation{
			NetworkType: "IN",
			AddressType: "IP4",
			Address: &sdp.Address{
				Address: "0.0.0.0",
			},
		},
	}).
		WithValueAttribute(sdp.AttrKeyConnectionSetup, dtlsRole.String()).
		WithValueAttribute(sdp.AttrKeyMID, midValue).
		WithPropertyAttribute(RTPTransceiverDirectionSendrecv.String()).
		WithPropertyAttribute("sctp-port:5000").
		WithValueAttribute("max-message-size", fmt.Sprintf("%d", sctpMaxMessageSize)).
		WithICECredentials(iceParams.UsernameFragment, iceParams.Password)

	if len(sctpInit) != 0 {
		media = media.WithValueAttribute("sctp-init", base64.StdEncoding.EncodeToString(sctpInit))
	}
	for _, f := range dtlsFingerprints {
		media = media.WithFingerprint(f.Algorithm, strings.ToUpper(f.Value))
	}

	descr.WithMedia(media)
}

// Initial offers need candidates on every non-bundle-only section: the answer
// can reject the proposed BUNDLE tag and select another section. Once BUNDLE is
// negotiated, candidates belong on its tag.
// https://www.rfc-editor.org/rfc/rfc9143.html#section-7.1.3
func populateSDPCandidates(
	description *sdp.SessionDescription,
	candidates []ICECandidate,
	state ICEGatheringState,
	initialOffer bool,
) error {
	for _, section := range candidateMediaSections(description, initialOffer) {
		if err := addCandidatesToMediaDescriptions(candidates, section.MediaDescription, state); err != nil {
			return err
		}
	}

	return nil
}

func candidateMediaSections(description *sdp.SessionDescription, initialOffer bool) []identifiedMediaDescription {
	if description == nil {
		return nil
	}

	if !initialOffer {
		if section, ok := selectCandidateMediaSection(description); ok && section.MediaDescription.MediaName.Port.Value != 0 {
			return []identifiedMediaDescription{*section}
		}

		return nil
	}

	var sections []identifiedMediaDescription
	for index, media := range description.MediaDescriptions {
		_, bundleOnly := media.Attribute("bundle-only")
		if media.MediaName.Port.Value == 0 || bundleOnly {
			continue
		}
		sections = append(sections, identifiedMediaDescription{
			MediaDescription: media,
			SDPMid:           getMidValue(media),
			SDPMLineIndex:    uint16(index), //nolint:gosec // G115
		})
	}

	return sections
}

// localCandidateMediaSections selects where local candidates belong using the
// negotiated answer when available.
func localCandidateMediaSections(
	local, currentLocal, currentRemote *SessionDescription,
) []identifiedMediaDescription {
	if local == nil {
		return nil
	}
	description := localCandidateDescription(local, currentLocal, currentRemote)
	initialOffer := local.Type == SDPTypeOffer && currentRemote == nil

	sections := candidateMediaSections(description, initialOffer)
	for index := range sections {
		media := getByMid(sections[index].SDPMid, local)
		if media == nil {
			return nil
		}
		sections[index].MediaDescription = media
	}

	return sections
}

func localCandidateDescription(local, currentLocal, currentRemote *SessionDescription) *sdp.SessionDescription {
	if local == nil {
		return nil
	}
	// A pending offer must not use the answer from the previous negotiation.
	if local == currentLocal && local.Type == SDPTypeOffer &&
		currentRemote != nil && currentRemote.Type == SDPTypeAnswer {
		return currentRemote.parsed
	}

	return local.parsed
}

func populateLocalCandidates(
	sessionDescription, currentLocal, currentRemote *SessionDescription,
	i *ICEGatherer,
	iceGatheringState ICEGatheringState,
) *SessionDescription {
	if sessionDescription == nil || i == nil {
		return sessionDescription
	}

	candidates, err := i.GetLocalCandidates()
	if err != nil {
		return sessionDescription
	}

	// GetLocalCandidates may change the order of candidates.
	// Sort them so that SDP generation returns same value everytime
	slices.SortFunc(candidates, func(a, b ICECandidate) int {
		return cmp.Compare(a.statsID, b.statsID)
	})

	// Candidate population must not mutate the stored SDP, which can still be
	// read by SetLocalDescription after it releases the PeerConnection lock.
	parsed := *sessionDescription.parsed
	parsed.MediaDescriptions = slices.Clone(parsed.MediaDescriptions)
	for index, media := range parsed.MediaDescriptions {
		cloned := *media
		cloned.Attributes = slices.Clone(media.Attributes)
		parsed.MediaDescriptions[index] = &cloned
	}
	local := *sessionDescription
	local.parsed = &parsed
	if currentLocal == sessionDescription {
		currentLocal = &local
	}
	for _, section := range localCandidateMediaSections(&local, currentLocal, currentRemote) {
		if err = addCandidatesToMediaDescriptions(candidates, section.MediaDescription, iceGatheringState); err != nil {
			return sessionDescription
		}
	}

	sdp, err := parsed.Marshal()
	if err != nil {
		return sessionDescription
	}

	return &SessionDescription{
		SDP:    string(sdp),
		Type:   sessionDescription.Type,
		parsed: &parsed,
	}
}

//nolint:cyclop
func addSenderSDP(
	transceiver *RTPTransceiver,
	media *sdp.MediaDescription,
) {
	sender := transceiver.Sender()
	if sender == nil {
		return
	}

	track := sender.Track()
	if track == nil {
		return
	}

	sendParameters := sender.GetParameters()
	for _, encoding := range sendParameters.Encodings {
		if encoding.RTX.SSRC != 0 {
			media = media.WithValueAttribute(
				"ssrc-group",
				fmt.Sprintf(
					"%s %d %d",
					sdp.SemanticTokenFlowIdentification,
					encoding.SSRC,
					encoding.RTX.SSRC,
				),
			)
		}
		if encoding.FEC.SSRC != 0 {
			media = media.WithValueAttribute(
				"ssrc-group",
				fmt.Sprintf(
					"%s %d %d",
					sdp.SemanticTokenForwardErrorCorrectionFramework,
					encoding.SSRC,
					encoding.FEC.SSRC,
				),
			)
		}

		media = media.WithMediaSource(
			uint32(encoding.SSRC),
			track.StreamID(), /* cname */
			track.StreamID(), /* streamLabel */
			track.ID(),
		)

		if encoding.RTX.SSRC != 0 {
			media = media.WithMediaSource(
				uint32(encoding.RTX.SSRC),
				track.StreamID(), /* cname */
				track.StreamID(), /* streamLabel */
				track.ID(),
			)
		}
		if encoding.FEC.SSRC != 0 {
			media = media.WithMediaSource(
				uint32(encoding.FEC.SSRC),
				track.StreamID(), /* cname */
				track.StreamID(), /* streamLabel */
				track.ID(),
			)
		}

		media = media.WithPropertyAttribute("msid:" + track.StreamID() + " " + track.ID())
	}

	if len(sendParameters.Encodings) > 1 {
		sendRids := make([]string, 0, len(sendParameters.Encodings))

		for _, encoding := range sendParameters.Encodings {
			media.WithValueAttribute(sdpAttributeRid, encoding.RID+" send")
			sendRids = append(sendRids, encoding.RID)
		}
		// Simulcast
		media.WithValueAttribute(sdpAttributeSimulcast, "send "+strings.Join(sendRids, ";"))
	}
}

// hasCommonCodec checks the codecs from one offered media section.
func hasCommonCodec(media *sdp.MediaDescription, codecs []RTPCodecParameters) bool {
	offered, err := codecsFromMediaDescription(media)
	if err != nil {
		return false
	}

	offeredFMTPs := parseCodecFMTPs(offered)
	for _, codec := range codecs {
		if strings.EqualFold(codec.MimeType, MimeTypeRTX) {
			continue
		}
		if _, match := codecParametersFuzzySearchParsed(codec, offered, offeredFMTPs); match != codecMatchNone {
			return true
		}
	}

	return false
}

//nolint:cyclop
func addTransceiverSDP(
	descr *sdp.SessionDescription,
	dtlsFingerprints []DTLSFingerprint,
	mediaEngine *MediaEngine,
	midValue string,
	iceParams ICEParameters,
	dtlsRole sdp.ConnectionRole,
	mediaSection mediaSection,
	ignoreRidPauseForRecv bool,
) (bool, error) {
	transceivers := mediaSection.transceivers
	if len(transceivers) < 1 {
		return false, errSDPZeroTransceivers
	}
	// Use the first transceiver to generate the section attributes
	transceiver := transceivers[0]
	media := sdp.NewJSEPMediaDescription(transceiver.kind.String(), nil)
	codecs := transceiver.getCodecs()
	if mediaSection.remoteOffer != nil && !hasCommonCodec(mediaSection.remoteOffer, codecs) {
		codecs = nil
	}
	if transceiver.stopped.Load() {
		media.MediaName.Port.Value = 0
		media.MediaName.Formats = []string{"0"}
		descr.WithMedia(media.WithValueAttribute(sdp.AttrKeyMID, midValue).
			WithPropertyAttribute(sdp.AttrKeyInactive))

		return false, nil
	}
	if len(codecs) == 0 {
		// A new offer needs codecs for each sender.
		if mediaSection.remoteOffer == nil && transceiver.Sender() != nil {
			return false, ErrSenderWithNoCodecs
		}

		// Keep the connection line supplied by NewJSEPMediaDescription even
		// for rejected sections, Firefox requires it.
		// https://www.rfc-editor.org/rfc/rfc4566.html#section-5.7
		media.MediaName.Port.Value = 0
		media.MediaName.Formats = []string{"0"}
		descr.WithMedia(media.WithValueAttribute(sdp.AttrKeyMID, midValue).
			WithPropertyAttribute(RTPTransceiverDirectionInactive.String()))

		return false, nil
	}

	media.WithValueAttribute(sdp.AttrKeyConnectionSetup, dtlsRole.String()).
		WithValueAttribute(sdp.AttrKeyMID, midValue).
		WithICECredentials(iceParams.UsernameFragment, iceParams.Password).
		WithPropertyAttribute(sdp.AttrKeyRTCPMux).
		WithPropertyAttribute(sdp.AttrKeyRTCPRsize)
	for _, codec := range codecs {
		name := strings.TrimPrefix(codec.MimeType, "audio/")
		name = strings.TrimPrefix(name, "video/")
		media.WithCodec(uint8(codec.PayloadType), name, codec.ClockRate, codec.Channels, codec.SDPFmtpLine)

		for _, feedback := range codec.RTPCodecCapability.RTCPFeedback {
			if feedback.Parameter == "" {
				media.WithValueAttribute("rtcp-fb", fmt.Sprintf("%d %s", codec.PayloadType, feedback.Type))
			} else {
				media.WithValueAttribute("rtcp-fb", fmt.Sprintf("%d %s %s", codec.PayloadType, feedback.Type, feedback.Parameter))
			}
		}
	}

	directions := []RTPTransceiverDirection{}
	if transceiver.Sender() != nil {
		directions = append(directions, RTPTransceiverDirectionSendonly)
	}
	if transceiver.Receiver() != nil {
		directions = append(directions, RTPTransceiverDirectionRecvonly)
	}

	parameters := mediaEngine.getRTPParametersByKind(transceiver.kind, directions)
	for _, rtpExtension := range parameters.HeaderExtensions {
		if mediaSection.matchExtensions != nil {
			// An answer may only echo the extension with the ID the remote media section offered.
			if id, enabled := mediaSection.matchExtensions[rtpExtension.URI]; !enabled || id != rtpExtension.ID {
				continue
			}
		}
		extURL, err := url.Parse(rtpExtension.URI)
		if err != nil {
			return false, err
		}
		media.WithExtMap(sdp.ExtMap{Value: rtpExtension.ID, URI: extURL})
	}

	if len(mediaSection.rids) > 0 {
		recvRids := make([]string, 0, len(mediaSection.rids))

		for _, rid := range mediaSection.rids {
			ridID := rid.id
			media.WithValueAttribute(sdpAttributeRid, ridID+" recv")
			if rid.paused && !ignoreRidPauseForRecv {
				ridID = "~" + ridID
			}
			recvRids = append(recvRids, ridID)
		}
		// Simulcast
		media.WithValueAttribute(sdpAttributeSimulcast, "recv "+strings.Join(recvRids, ";"))
	}

	if mediaSection.cryptex {
		media = media.WithPropertyAttribute(sdp.AttrKeyCryptex)
	}

	addSenderSDP(transceiver, media)

	media = media.WithPropertyAttribute(transceiver.Direction().String())

	for _, fingerprint := range dtlsFingerprints {
		media = media.WithFingerprint(fingerprint.Algorithm, strings.ToUpper(fingerprint.Value))
	}

	descr.WithMedia(media)

	return true, nil
}

type simulcastRid struct {
	id        string
	direction string
	attrValue string
	paused    bool
}

type mediaSection struct {
	unsupported     *sdp.MediaDescription
	remoteOffer     *sdp.MediaDescription
	id              string
	transceivers    []*RTPTransceiver
	data            bool
	sctpInit        []byte
	matchExtensions map[string]int
	rids            []*simulcastRid
	cryptex         bool
}

func isRejectedMediaSection(media *sdp.MediaDescription) bool {
	if media == nil {
		return false
	}
	_, bundleOnly := media.Attribute("bundle-only")

	return media.MediaName.Port.Value == 0 && !bundleOnly
}

func rejectedMediaDescription(previous *sdp.MediaDescription) *sdp.MediaDescription {
	media := sdp.NewJSEPMediaDescription(previous.MediaName.Media, nil)
	media.MediaName = previous.MediaName
	media.MediaName.Port = sdp.RangedPort{}
	for _, attribute := range previous.Attributes {
		switch attribute.Key {
		case "rtpmap", "fmtp", "rtcp-fb":
			media.Attributes = append(media.Attributes, attribute)
		}
	}

	return media.WithValueAttribute(sdp.AttrKeyMID, getMidValue(previous)).
		WithPropertyAttribute(RTPTransceiverDirectionInactive.String())
}

// populateSDP serializes a PeerConnections state into an SDP.
//
//nolint:cyclop
func populateSDP(
	descr *sdp.SessionDescription,
	isOffer bool,
	dtlsFingerprints []DTLSFingerprint,
	mediaDescriptionFingerprint bool,
	isICELite bool,
	isExtmapAllowMixed bool,
	mediaEngine *MediaEngine,
	connectionRole sdp.ConnectionRole,
	candidates []ICECandidate,
	iceParams ICEParameters,
	mediaSections []mediaSection,
	iceGatheringState ICEGatheringState,
	matchedDescription *sdp.SessionDescription,
	sctpMaxMessageSize uint32,
	ignoreRidPauseForRecv bool,
	cryptexAtSessionLevel bool,
) (*sdp.SessionDescription, error) {
	var err error
	mediaDtlsFingerprints := []DTLSFingerprint{}

	if mediaDescriptionFingerprint {
		mediaDtlsFingerprints = dtlsFingerprints
	}

	var bundleMids, matchedMids []string
	var matchedMedia map[string]*sdp.MediaDescription
	if matchedDescription != nil {
		matchedMids = bundleGroupMids(matchedDescription)
		matchedMedia = make(map[string]*sdp.MediaDescription, len(matchedDescription.MediaDescriptions))
		for _, media := range matchedDescription.MediaDescriptions {
			matchedMedia[getMidValue(media)] = media
		}
	}

	haveActiveRTPMedia := false

	for _, section := range mediaSections {
		if section.data && len(section.transceivers) != 0 {
			return nil, errSDPMediaSectionMediaDataChanInvalid
		} else if len(section.transceivers) > 1 {
			return nil, errSDPMediaSectionMultipleTrackInvalid
		}

		if section.unsupported != nil {
			// aiortc validates ICE credentials and the DTLS role even on port-zero sections.
			media := rejectedMediaDescription(section.unsupported).
				WithICECredentials(iceParams.UsernameFragment, iceParams.Password).
				WithValueAttribute(sdp.AttrKeyConnectionSetup, connectionRole.String())
			for _, fingerprint := range mediaDtlsFingerprints {
				media.WithFingerprint(fingerprint.Algorithm, strings.ToUpper(fingerprint.Value))
			}
			descr.WithMedia(media)

			continue
		}

		if previous := matchedMedia[section.id]; isRejectedMediaSection(previous) && (!isOffer || !section.data) {
			descr.WithMedia(rejectedMediaDescription(previous))

			continue
		}

		shouldAddID := true
		if section.data {
			addDataMediaSection(
				descr,
				mediaDtlsFingerprints,
				section.id,
				iceParams,
				connectionRole,
				sctpMaxMessageSize,
				section.sctpInit,
			)
		} else {
			shouldAddID, err = addTransceiverSDP(
				descr,
				mediaDtlsFingerprints,
				mediaEngine,
				section.id,
				iceParams,
				connectionRole,
				section,
				ignoreRidPauseForRecv,
			)
			if err != nil {
				return nil, err
			}
		}

		md := descr.MediaDescriptions[len(descr.MediaDescriptions)-1]
		if !isOffer && matchedDescription != nil && !slices.Contains(matchedMids, section.id) {
			md.MediaName.Port.Value = 0
		} else if shouldAddID {
			bundleMids = append(bundleMids, section.id)
		}

		// Determine if we have any active RTP m-lines.
		// We only add session-level Cryptex if there is at least one RTP m-line with a non-zero port.
		if md.MediaName.Port.Value != 0 && md.MediaName.Media != mediaSectionApplication {
			haveActiveRTPMedia = true
		}
	}

	if !mediaDescriptionFingerprint {
		for _, fingerprint := range dtlsFingerprints {
			descr.WithFingerprint(fingerprint.Algorithm, strings.ToUpper(fingerprint.Value))
		}
	}

	if isICELite {
		// RFC 5245 S15.3
		descr = descr.WithValueAttribute(sdp.AttrKeyICELite, "")
	}

	if isExtmapAllowMixed {
		descr = descr.WithPropertyAttribute(sdp.AttrKeyExtMapAllowMixed)
	}

	if cryptexAtSessionLevel && haveActiveRTPMedia {
		descr = descr.WithPropertyAttribute(sdp.AttrKeyCryptex)
	}

	if matchedDescription != nil {
		bundleMids = orderBundleMids(bundleMids, matchedMids)
	}
	if len(bundleMids) > 0 {
		descr = descr.WithValueAttribute(sdp.AttrKeyGroup, "BUNDLE "+strings.Join(bundleMids, " "))
	}

	if err = populateSDPCandidates(descr, candidates, iceGatheringState, isOffer && matchedDescription == nil); err != nil {
		return nil, err
	}

	return descr, nil
}

// orderBundleMids preserves the negotiated order of retained MIDs and appends new ones.
func orderBundleMids(bundleMids, matchedMids []string) []string {
	matchedMids = slices.DeleteFunc(matchedMids, func(mid string) bool {
		return !slices.Contains(bundleMids, mid)
	})
	for _, mid := range bundleMids {
		if !slices.Contains(matchedMids, mid) {
			matchedMids = append(matchedMids, mid)
		}
	}

	return matchedMids
}

func getMidValue(media *sdp.MediaDescription) string {
	for _, attr := range media.Attributes {
		if attr.Key == sdp.AttrKeyMID {
			return attr.Value
		}
	}

	return ""
}

// getPeerDirection resolves media direction according to
// https://www.rfc-editor.org/rfc/rfc8866.html#section-6.7
func getPeerDirection(media *sdp.MediaDescription, session *sdp.SessionDescription) RTPTransceiverDirection {
	for _, attributes := range [][]sdp.Attribute{media.Attributes, session.Attributes} {
		for _, attribute := range attributes {
			if direction := NewRTPTransceiverDirection(attribute.Key); direction != RTPTransceiverDirectionUnknown {
				return direction
			}
		}
	}

	return RTPTransceiverDirectionSendrecv
}

func extractBundleID(desc *sdp.SessionDescription) string {
	groupAttribute, _ := desc.Attribute(sdp.AttrKeyGroup)

	isBundled := strings.Contains(groupAttribute, "BUNDLE")

	if !isBundled {
		return ""
	}

	bundleIDs := strings.Split(groupAttribute, " ")

	if len(bundleIDs) < 2 {
		return ""
	}

	return bundleIDs[1]
}

func extractFingerprint(desc *sdp.SessionDescription) (string, string, error) { //nolint:cyclop
	fingerprint := ""

	// Fingerprint on session level has highest priority
	if sessionFingerprint, haveFingerprint := desc.Attribute("fingerprint"); haveFingerprint {
		fingerprint = sessionFingerprint
	}

	if fingerprint == "" { //nolint:nestif
		bundleID := extractBundleID(desc)
		if bundleID != "" {
			// Locate the fingerprint of the bundled media section
			for _, mediaDescr := range desc.MediaDescriptions {
				if mid, haveMid := mediaDescr.Attribute(sdp.AttrKeyMID); haveMid {
					if mid == bundleID && fingerprint == "" {
						if mediaFingerprint, haveFingerprint := mediaDescr.Attribute("fingerprint"); haveFingerprint {
							fingerprint = mediaFingerprint
						}
					}
				}
			}
		} else {
			// Take the fingerprint from the first media section which has one.
			// Note: According to Bundle spec each media section would have it's own transport
			//       with it's own cert and fingerprint each, so we would need to return a list.
			for _, mediaDescr := range desc.MediaDescriptions {
				mediaFingerprint, haveFingerprint := mediaDescr.Attribute("fingerprint")
				if haveFingerprint && fingerprint == "" {
					fingerprint = mediaFingerprint
				}
			}
		}
	}

	if fingerprint == "" {
		return "", "", ErrSessionDescriptionNoFingerprint
	}

	parts := strings.Split(fingerprint, " ")
	if len(parts) != 2 {
		return "", "", ErrSessionDescriptionInvalidFingerprint
	}

	return parts[1], parts[0], nil
}

// identifiedMediaDescription contains a MediaDescription with sdpMid and sdpMLineIndex.
type identifiedMediaDescription struct {
	MediaDescription *sdp.MediaDescription
	SDPMid           string
	SDPMLineIndex    uint16
}

func extractICEDetailsFromMedia( //nolint:cyclop
	media *identifiedMediaDescription,
	log logging.LeveledLogger,
) (string, string, []ICECandidate, error) {
	remoteUfrag := ""
	remotePwd := ""
	candidates := []ICECandidate{}
	descr := media.MediaDescription

	if ufrag, haveUfrag := descr.Attribute("ice-ufrag"); haveUfrag {
		remoteUfrag = ufrag
	}
	if pwd, havePwd := descr.Attribute("ice-pwd"); havePwd {
		remotePwd = pwd
	}

	// track the last error we saw while parsing candidates.
	// if we end up with no valid candidates then return prevErr.
	var prevErr error

	for _, attr := range descr.Attributes {
		if !attr.IsICECandidate() {
			continue
		}

		cand, err := ice.UnmarshalCandidate(attr.Value)
		if err != nil {
			// similar to AddICECandidate
			if errors.Is(err, ice.ErrUnknownCandidateTyp) || errors.Is(err, ice.ErrDetermineNetworkType) {
				if log != nil {
					log.Warnf("Discarding remote candidate: %s", err)
				}

				continue
			}

			if log != nil {
				log.Warnf("Failed to parse remote candidate %q: %v", attr.Value, err)
			}

			prevErr = err

			continue
		}

		candidate, err := newICECandidateFromICE(cand, media.SDPMid, media.SDPMLineIndex)
		if err != nil {
			if log != nil {
				log.Warnf("Failed to convert remote candidate %q: %v", attr.Value, err)
			}

			prevErr = err

			continue
		}

		candidates = append(candidates, candidate)
	}

	// if we saw only invalid candidates then  bubble up the last error
	// so SetRemoteDescription fails with prevErr.
	if len(candidates) == 0 && prevErr != nil {
		return "", "", nil, prevErr
	}

	return remoteUfrag, remotePwd, candidates, nil
}

type sdpICEDetails struct {
	Ufrag      string
	Password   string //nolint:gosec // not a secret.
	Candidates []ICECandidate
}

func extractICEDetails(
	desc *sdp.SessionDescription,
	log logging.LeveledLogger,
) (*sdpICEDetails, error) {
	details := &sdpICEDetails{
		Candidates: []ICECandidate{},
	}

	// Ufrag and Pw are allow at session level and thus have highest prio
	if ufrag, haveUfrag := desc.Attribute("ice-ufrag"); haveUfrag {
		details.Ufrag = ufrag
	}
	if pwd, havePwd := desc.Attribute("ice-pwd"); havePwd {
		details.Password = pwd
	}

	mediaDescr, ok := selectCandidateMediaSection(desc)
	if ok {
		ufrag, pwd, candidates, err := extractICEDetailsFromMedia(mediaDescr, log)
		if err != nil {
			return nil, err
		}

		if details.Ufrag == "" && ufrag != "" {
			details.Ufrag = ufrag
			details.Password = pwd
		}

		details.Candidates = candidates
	}

	if details.Ufrag == "" {
		return nil, ErrSessionDescriptionMissingIceUfrag
	} else if details.Password == "" {
		return nil, ErrSessionDescriptionMissingIcePwd
	}

	return details, nil
}

// Select the first media section or the first bundle section
// Currently Pion uses the first media section to gather candidates.
// https://github.com/pion/webrtc/pull/2950
func selectCandidateMediaSection(sessionDescription *sdp.SessionDescription) (
	descr *identifiedMediaDescription,
	ok bool,
) {
	bundleID := extractBundleID(sessionDescription)

	for mLineIndex, mediaDescr := range sessionDescription.MediaDescriptions {
		mid := getMidValue(mediaDescr)
		// If bundled, only take ICE detail from bundle master section
		if bundleID != "" {
			if mid == bundleID {
				return &identifiedMediaDescription{
					MediaDescription: mediaDescr,
					SDPMid:           mid,
					SDPMLineIndex:    uint16(mLineIndex), //nolint:gosec // G115
				}, true
			}
		} else {
			// For not-bundled, take ICE details from the first media section
			return &identifiedMediaDescription{
				MediaDescription: mediaDescr,
				SDPMid:           mid,
				SDPMLineIndex:    uint16(mLineIndex), //nolint:gosec // G115
			}, true
		}
	}

	return nil, false
}

func getByMid(searchMid string, desc *SessionDescription) *sdp.MediaDescription {
	for _, m := range desc.parsed.MediaDescriptions {
		if mid, ok := m.Attribute(sdp.AttrKeyMID); ok && mid == searchMid {
			return m
		}
	}

	return nil
}

// haveDataChannel return MediaDescription with MediaName equal application.
func haveDataChannel(desc *SessionDescription) *sdp.MediaDescription {
	for _, d := range desc.parsed.MediaDescriptions {
		if d.MediaName.Media == mediaSectionApplication {
			return d
		}
	}

	return nil
}

func codecsFromMediaDescription(mediaDescr *sdp.MediaDescription) (out []RTPCodecParameters, err error) {
	s := &sdp.SessionDescription{
		MediaDescriptions: []*sdp.MediaDescription{mediaDescr},
	}
	codecMap := s.GetCodecMap()
	seenPayloadTypes := map[uint8]struct{}{}

	for _, payloadStr := range mediaDescr.MediaName.Formats {
		payloadType, err := strconv.ParseUint(payloadStr, 10, 8)
		if err != nil {
			return nil, err
		}

		// A payload type identifies a single codec no matter how often the m= line repeats it.
		if _, ok := seenPayloadTypes[uint8(payloadType)]; ok {
			continue
		}
		seenPayloadTypes[uint8(payloadType)] = struct{}{}

		codec, ok := codecMap[uint8(payloadType)]
		if !ok {
			if payloadType == 0 {
				continue
			}

			return nil, fmt.Errorf("%w: payload type %d", errSDPPayloadTypeNotFound, payloadType)
		}

		mimeType := mediaDescr.MediaName.Media + "/" + codec.Name

		channels := uint16(0)
		val, err := strconv.ParseUint(codec.EncodingParameters, 10, 16)
		if err == nil {
			channels = uint16(val)
		} else if codec.EncodingParameters == "" {
			channels = fmtp.DefaultChannels(mimeType)
		}

		feedback := []RTCPFeedback{}
		for _, raw := range codec.RTCPFeedback {
			split := strings.Split(raw, " ")
			entry := RTCPFeedback{Type: split[0]}
			if len(split) == 2 {
				entry.Parameter = split[1]
			}

			feedback = append(feedback, entry)
		}

		out = append(out, RTPCodecParameters{
			RTPCodecCapability: RTPCodecCapability{
				mimeType,
				fmtp.ClockRateOrDefault(mimeType, codec.ClockRate),
				channels,
				codec.Fmtp,
				feedback,
			},
			PayloadType: PayloadType(payloadType),
		})
	}

	return out, nil
}

func rtpExtensionsFromMediaDescription(m *sdp.MediaDescription) (map[string]int, error) {
	out := map[string]int{}

	for _, a := range m.Attributes {
		if a.Key == sdp.AttrKeyExtMap {
			e := sdp.ExtMap{}
			if err := e.Unmarshal(a.String()); err != nil {
				return nil, err
			}

			out[e.URI.String()] = e.Value
		}
	}

	return out, nil
}

// updateSDPOrigin saves sdp.Origin in PeerConnection when creating 1st local SDP;
// for subsequent calling, it updates Origin for SessionDescription from saved one
// and increments session version by one.
// https://tools.ietf.org/html/draft-ietf-rtcweb-jsep-25#section-5.2.2
func updateSDPOrigin(origin *sdp.Origin, descr *sdp.SessionDescription) {
	if atomic.CompareAndSwapUint64(&origin.SessionVersion, 0, descr.Origin.SessionVersion) { // store
		atomic.StoreUint64(&origin.SessionID, descr.Origin.SessionID)
	} else { // load
		for { // awaiting for saving session id
			descr.Origin.SessionID = atomic.LoadUint64(&origin.SessionID)
			if descr.Origin.SessionID != 0 {
				break
			}
		}
		descr.Origin.SessionVersion = atomic.AddUint64(&origin.SessionVersion, 1)
	}
}

func isIceLiteSet(desc *sdp.SessionDescription) bool {
	for _, a := range desc.Attributes {
		if strings.TrimSpace(a.Key) == sdp.AttrKeyICELite {
			return true
		}
	}

	return false
}

func isExtMapAllowMixedSet(desc *sdp.SessionDescription) bool {
	for _, a := range desc.Attributes {
		if strings.TrimSpace(a.Key) == sdp.AttrKeyExtMapAllowMixed {
			return true
		}
	}

	return false
}

func isCryptexSet(desc *sdp.MediaDescription) bool {
	for _, a := range desc.Attributes {
		if a.Key == sdp.AttrKeyCryptex {
			return true
		}
	}

	return false
}

func getMaxMessageSize(desc *sdp.MediaDescription) uint32 {
	for _, a := range desc.Attributes {
		if strings.TrimSpace(a.Key) == "max-message-size" {
			if v, err := strconv.ParseUint(a.Value, 10, 32); err == nil {
				return uint32(v)
			}
		}
	}

	return 0
}

func getSctpInit(desc *sdp.MediaDescription) ([]byte, error) {
	protos := strings.Join(desc.MediaName.Protos, "/")
	if (protos != "UDP/DTLS/SCTP" && protos != "TCP/DTLS/SCTP") ||
		!slices.Equal(desc.MediaName.Formats, []string{"webrtc-datachannel"}) {
		return nil, nil
	}
	for _, a := range desc.Attributes {
		if strings.TrimSpace(a.Key) == "sctp-init" {
			decoded, err := base64.StdEncoding.DecodeString(a.Value)
			if err != nil {
				return nil, err
			}

			return decoded, nil
		}
	}

	return nil, nil
}

// remoteDTLSRestart compares the association described by an established
// offer/answer pair with a new remote description.
func remoteDTLSRestart(previousRemote, previousLocal, remote *SessionDescription) bool {
	if previousRemote == nil || previousLocal == nil || remote == nil {
		return false
	}
	role := dtlsRoleFromSDP(remote.parsed)

	return !slices.Equal(remoteDTLSFingerprints(previousRemote.parsed), remoteDTLSFingerprints(remote.parsed)) ||
		remoteTLSID(previousRemote.parsed) != remoteTLSID(remote.parsed) ||
		(role != DTLSRoleAuto && role != negotiatedDTLSRole(previousRemote, previousLocal))
}

func negotiatedDTLSRole(local, remote *SessionDescription) DTLSRole {
	role := dtlsRoleFromSDP(local.parsed)
	if role == DTLSRoleAuto {
		role = oppositeDTLSRole(dtlsRoleFromSDP(remote.parsed))
	}

	return role
}

func oppositeDTLSRole(role DTLSRole) DTLSRole {
	switch role {
	case DTLSRoleClient:
		return DTLSRoleServer
	case DTLSRoleServer:
		return DTLSRoleClient
	default:
		return DTLSRoleAuto
	}
}

func remoteTLSID(desc *sdp.SessionDescription) string {
	if values := transportAttributes(desc, "tls-id"); len(values) != 0 {
		return values[0]
	}

	return ""
}

func addTLSID(desc *sdp.SessionDescription, id string) {
	if id == "" {
		return
	}
	// https://www.rfc-editor.org/rfc/rfc9429.html#section-5.2.1
	group, _ := desc.Attribute(sdp.AttrKeyGroup)
	bundle := strings.Fields(group)
	for _, media := range desc.MediaDescriptions {
		if len(bundle) > 1 && bundle[0] == "BUNDLE" && slices.Contains(bundle[2:], getMidValue(media)) {
			continue
		}
		media.WithValueAttribute("tls-id", id)
	}
}

// transportAttributes selects the bundled transport or the first media section.
func transportAttributes(desc *sdp.SessionDescription, key string) []string {
	values := func(attributes []sdp.Attribute) []string {
		var result []string
		for _, attribute := range attributes {
			if attribute.Key == key && attribute.Value != "" {
				result = append(result, attribute.Value)
			}
		}

		return result
	}
	if key == "fingerprint" {
		if result := values(desc.Attributes); len(result) != 0 {
			return result
		}
	}
	bundleID := extractBundleID(desc)
	for _, media := range desc.MediaDescriptions {
		if bundleID != "" && getMidValue(media) != bundleID {
			continue
		}
		if result := values(media.Attributes); len(result) != 0 {
			return result
		}
	}

	return nil
}

func remoteDTLSFingerprints(desc *sdp.SessionDescription) []string {
	values := transportAttributes(desc, "fingerprint")
	for i, value := range values {
		values[i] = strings.ToLower(strings.Join(strings.Fields(value), " "))
	}
	slices.Sort(values)

	return slices.Compact(values)
}
