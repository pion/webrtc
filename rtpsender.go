// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

//go:build !js

package webrtc

import (
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/interceptor"
	"github.com/pion/interceptor/pkg/stats"
	"github.com/pion/randutil"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/sdp/v3"
	"github.com/pion/webrtc/v5/internal/util"
)

type trackEncoding struct {
	track TrackLocal

	srtpStream *trackStreamFuture

	rtcpInterceptor interceptor.RTCPReader
	streamInfo      interceptor.StreamInfo

	context *baseTrackLocalContext

	ssrc, ssrcRTX, ssrcFEC SSRC

	rtxWriter    interceptor.RTXWriter
	rtxSequencer rtp.Sequencer
	rtxTypes     map[PayloadType]PayloadType
	rtxRID       atomic.Value // string
	tr           *RTPTransceiver
}

// RTPSender allows an application to control how a given Track is encoded and transmitted to a remote peer.
type RTPSender struct {
	trackEncodings []*trackEncoding

	transport *DTLSTransport

	payloadType PayloadType
	kind        RTPCodecType

	// nolint:godox
	// TODO(sgotti) remove this when in future we'll avoid replacing
	// a transceiver sender since we can just check the
	// transceiver negotiation status
	negotiated bool

	// A reference to the associated api object
	api *API
	id  string

	rtpTransceiver *RTPTransceiver

	mu                     sync.RWMutex
	sendCalled, stopCalled chan struct{}
}

// NewRTPSender constructs a new RTPSender.
func (api *API) NewRTPSender(track TrackLocal, transport *DTLSTransport) (*RTPSender, error) {
	if track == nil {
		return nil, errRTPSenderTrackNil
	} else if transport == nil {
		return nil, errRTPSenderDTLSTransportNil
	}

	id, err := randutil.GenerateCryptoRandomString(32, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ")
	if err != nil {
		return nil, err
	}

	r := &RTPSender{
		transport:  transport,
		api:        api,
		sendCalled: make(chan struct{}),
		stopCalled: make(chan struct{}),
		id:         id,
		kind:       track.Kind(),
	}

	r.addEncoding(track)

	return r, nil
}

func (r *RTPSender) isNegotiated() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()

	return r.negotiated
}

func (r *RTPSender) setNegotiated() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.negotiated = true
}

func (r *RTPSender) setRTPTransceiver(rtpTransceiver *RTPTransceiver) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rtpTransceiver = rtpTransceiver
}

// Transport returns the currently-configured *DTLSTransport or nil
// if one has not yet been configured.
func (r *RTPSender) Transport() *DTLSTransport {
	r.mu.RLock()
	defer r.mu.RUnlock()

	return r.transport
}

// GetParameters describes the current configuration for the encoding and
// transmission of media on the sender's track.
func (r *RTPSender) GetParameters() RTPSendParameters {
	r.mu.RLock()
	defer r.mu.RUnlock()

	var encodings []RTPEncodingParameters
	for _, trackEncoding := range r.trackEncodings {
		var rid string
		if trackEncoding.track != nil {
			rid = trackEncoding.track.RID()
		}
		encodings = append(encodings, RTPEncodingParameters{
			RTPCodingParameters: RTPCodingParameters{
				RID:         rid,
				SSRC:        trackEncoding.ssrc,
				RTX:         RTPRtxParameters{SSRC: trackEncoding.ssrcRTX},
				FEC:         RTPFecParameters{SSRC: trackEncoding.ssrcFEC},
				PayloadType: r.payloadType,
			},
		})
	}
	sendParameters := RTPSendParameters{
		RTPParameters: r.api.mediaEngine.getRTPParametersByKind(
			r.kind,
			[]RTPTransceiverDirection{RTPTransceiverDirectionSendonly},
		),
		Encodings: encodings,
	}
	if r.rtpTransceiver != nil {
		sendParameters.Codecs = r.rtpTransceiver.getCodecs()
	} else {
		sendParameters.Codecs = r.api.mediaEngine.getCodecsByKind(r.kind)
	}

	return sendParameters
}

// AddEncoding adds an encoding to RTPSender. Used by simulcast senders.
func (r *RTPSender) AddEncoding(track TrackLocal) error { //nolint:cyclop
	r.mu.Lock()
	defer r.mu.Unlock()

	if track == nil {
		return errRTPSenderTrackNil
	}

	if track.RID() == "" {
		return errRTPSenderRidNil
	}

	if r.hasStopped() {
		return errRTPSenderStopped
	}

	if r.hasSent() {
		return errRTPSenderSendAlreadyCalled
	}

	var refTrack TrackLocal
	if len(r.trackEncodings) != 0 {
		refTrack = r.trackEncodings[0].track
	}
	if refTrack == nil || refTrack.RID() == "" {
		return errRTPSenderNoBaseEncoding
	}

	if refTrack.ID() != track.ID() || refTrack.StreamID() != track.StreamID() || refTrack.Kind() != track.Kind() {
		return errRTPSenderBaseEncodingMismatch
	}

	for _, encoding := range r.trackEncodings {
		if encoding.track == nil {
			continue
		}

		if encoding.track.RID() == track.RID() {
			return errRTPSenderRIDCollision
		}
	}

	r.addEncoding(track)

	return nil
}

func (r *RTPSender) addEncoding(track TrackLocal) {
	trackEncoding := &trackEncoding{
		track: track,
		ssrc:  SSRC(util.RandUint32()),
	}

	if r.api.mediaEngine.isRTXEnabled(r.kind, []RTPTransceiverDirection{RTPTransceiverDirectionSendonly}) {
		trackEncoding.ssrcRTX = SSRC(util.RandUint32())
	}

	if r.api.mediaEngine.isFECEnabled(r.kind, []RTPTransceiverDirection{RTPTransceiverDirectionSendonly}) {
		trackEncoding.ssrcFEC = SSRC(util.RandUint32())
	}

	r.trackEncodings = append(r.trackEncodings, trackEncoding)
}

// Track returns the RTCRtpTransceiver track, or nil.
func (r *RTPSender) Track() TrackLocal {
	r.mu.RLock()
	defer r.mu.RUnlock()

	if len(r.trackEncodings) == 0 {
		return nil
	}

	return r.trackEncodings[0].track
}

// ReplaceTrack replaces the track currently being used as the sender's source with a new TrackLocal.
// The new track must be of the same media kind (audio, video, etc) and switching the track should not
// require negotiation.
func (r *RTPSender) ReplaceTrack(track TrackLocal) error { //nolint:cyclop
	r.mu.Lock()
	defer r.mu.Unlock()

	if track != nil && r.kind != track.Kind() {
		return ErrRTPSenderNewTrackHasIncorrectKind
	}

	// cannot replace simulcast envelope
	if track != nil && len(r.trackEncodings) > 1 {
		return ErrRTPSenderNewTrackHasIncorrectEnvelope
	}

	// Stop only unbinds once, a track bound after it would never be released
	if track != nil && r.hasStopped() {
		return errRTPSenderStopped
	}

	var replacedTrack TrackLocal
	var context *baseTrackLocalContext
	for _, e := range r.trackEncodings {
		replacedTrack = e.track
		context = e.context

		if r.hasSent() && replacedTrack != nil {
			if err := replacedTrack.Unbind(context); err != nil {
				return err
			}
		}

		if !r.hasSent() || track == nil {
			e.track = track
		}
	}

	if !r.hasSent() || track == nil {
		return nil
	}

	params := r.api.mediaEngine.getRTPParametersByKind(
		track.Kind(),
		[]RTPTransceiverDirection{RTPTransceiverDirectionSendonly},
	)

	// If we reach this point in the routine, there is only 1 track encoding
	codec, err := track.Bind(&baseTrackLocalContext{
		id:              context.ID(),
		params:          params,
		ssrc:            context.SSRC(),
		ssrcRTX:         context.SSRCRetransmission(),
		ssrcFEC:         context.SSRCForwardErrorCorrection(),
		writeStream:     context.WriteStream(),
		rtcpInterceptor: context.RTCPReader(),
	})
	if err != nil {
		if replacedTrack != nil {
			if _, reBindErr := replacedTrack.Bind(context); reBindErr != nil {
				return reBindErr
			}
		}

		return err
	}

	context.params.Codecs = []RTPCodecParameters{codec}
	r.trackEncodings[0].track = track
	r.trackEncodings[0].rtxRID.Store(track.RID())

	return nil
}

// prepareStream returns any SRTCP cleanup to run after releasing the sender lock.
func (r *RTPSender) prepareStream(encoding *trackEncoding, ssrc, rtx SSRC) func() {
	previous := encoding.srtpStream
	if previous != nil && previous.ssrc == ssrc {
		if previous.rtxSSRC == rtx {
			return nil
		}
		if rtx == 0 {
			// Keep the primary stream and its queued feedback.
			return previous.disableRTX()
		}
	}

	encoding.srtpStream = &trackStreamFuture{
		ssrc:      ssrc,
		rtxSSRC:   rtx,
		transport: r.transport,
		ready:     r.transport.srtpReady,
		stopped:   r.stopCalled,
		stopErr:   io.ErrClosedPipe,
	}
	if rtx != 0 {
		r.transport.queueRTCPAlias(encoding.srtpStream)
	}

	if previous == nil {
		return nil
	}

	return func() { _ = previous.Close() }
}

func (r *RTPSender) reserveRTCPAliases() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.negotiated || r.hasSent() || r.hasStopped() {
		return
	}

	for _, encoding := range r.trackEncodings {
		if encoding.ssrcRTX != 0 && encoding.srtpStream == nil {
			r.prepareStream(encoding, encoding.ssrc, encoding.ssrcRTX)
		}
	}
}

func (r *RTPSender) prepareSendStreams(parameters RTPSendParameters) ([]func(), error) {
	if len(parameters.Codecs) == 0 {
		parameters.Codecs = r.api.mediaEngine.getCodecsByKind(r.kind)
	}
	types := rtxPayloadTypes(parameters.Codecs, nil)

	var cleanup []func()
	hasRTX := false
	for idx, trackEncoding := range r.trackEncodings {
		encoding := parameters.Encodings[idx]
		if release := r.prepareStream(trackEncoding, encoding.SSRC, encoding.RTX.SSRC); release != nil {
			cleanup = append(cleanup, release)
		}
		trackEncoding.rtxTypes, trackEncoding.tr = types, r.rtpTransceiver
		hasRTX = hasRTX || encoding.RTX.SSRC != 0
	}
	if hasRTX {
		return cleanup, r.transport.wantSRTP()
	}

	return cleanup, nil
}

// Send sets the parameters controlling the sending of media.
func (r *RTPSender) Send(parameters RTPSendParameters) error {
	r.mu.Lock()
	var cleanup []func()
	defer func() {
		r.mu.Unlock()
		// Both Close and RemoveAlias can wait for a BufferFactory calling GetParameters.
		for _, release := range cleanup {
			release()
		}
	}()

	switch {
	case r.hasSent():
		return errRTPSenderSendAlreadyCalled
	case r.trackEncodings[0].track == nil:
		return errRTPSenderTrackRemoved
	case r.hasStopped():
		// Stop only unbinds once, a track bound after it would never be released
		return errRTPSenderStopped
	}

	cleanup, err := r.prepareSendStreams(parameters)
	if err != nil {
		return err
	}

	for idx, trackEncoding := range r.trackEncodings {
		encoding := parameters.Encodings[idx]
		srtpStream := trackEncoding.srtpStream
		writeStream := &interceptorToTrackLocalWriter{}
		rtpParameters := r.api.mediaEngine.getRTPParametersByKind(
			trackEncoding.track.Kind(),
			[]RTPTransceiverDirection{RTPTransceiverDirectionSendonly},
		)

		trackEncoding.ssrc = encoding.SSRC
		trackEncoding.ssrcRTX = encoding.RTX.SSRC
		trackEncoding.ssrcFEC = encoding.FEC.SSRC
		trackEncoding.rtcpInterceptor = r.api.interceptor.BindRTCPReader(
			interceptor.RTCPReaderFunc(
				func(in []byte, a interceptor.Attributes) (n int, attributes interceptor.Attributes, err error) {
					n, err = srtpStream.Read(in)

					return n, a, err
				},
			),
		)
		trackEncoding.context = &baseTrackLocalContext{
			id:              r.id,
			params:          rtpParameters,
			ssrc:            encoding.SSRC,
			ssrcFEC:         encoding.FEC.SSRC,
			ssrcRTX:         encoding.RTX.SSRC,
			writeStream:     writeStream,
			rtcpInterceptor: trackEncoding.rtcpInterceptor,
		}

		codec, err := trackEncoding.track.Bind(trackEncoding.context)
		if err != nil {
			return err
		}
		trackEncoding.context.params.Codecs = []RTPCodecParameters{codec}

		trackEncoding.streamInfo = *createStreamInfo(
			r.id,
			encoding.SSRC,
			encoding.RTX.SSRC,
			encoding.FEC.SSRC,
			codec.PayloadType,
			trackEncoding.rtxTypes[codec.PayloadType],
			findFECPayloadType(rtpParameters.Codecs),
			codec.RTPCodecCapability,
			parameters.HeaderExtensions,
		)

		if encoding.RTX.SSRC != 0 {
			trackEncoding.rtxSequencer = rtp.NewRandomSequencer()
			trackEncoding.rtxRID.Store(trackEncoding.track.RID())
		}
		media := r.api.interceptor.BindLocalStream(&trackEncoding.streamInfo, trackEncoding)
		trackEncoding.rtxWriter, _ = media.(interceptor.RTXWriter)
		writeStream.interceptor.Store(media)
	}

	close(r.sendCalled)

	return nil
}

// Stop irreversibly stops the RTPSender.
func (r *RTPSender) Stop() error {
	r.mu.Lock()

	if stopped := r.hasStopped(); stopped {
		r.mu.Unlock()

		return nil
	}

	close(r.stopCalled)
	sent := r.hasSent()
	r.mu.Unlock()

	if sent {
		if err := r.ReplaceTrack(nil); err != nil {
			return err
		}
	}

	errs := []error{}
	for _, trackEncoding := range r.trackEncodings {
		if sent {
			r.api.interceptor.UnbindLocalStream(&trackEncoding.streamInfo)
		}
		if trackEncoding.srtpStream != nil {
			errs = append(errs, trackEncoding.srtpStream.Close())
		}
	}

	return errors.Join(errs...)
}

// WriteRTX retransmits packet on the first encoding or the one selected by RID.
// It leaves packet unchanged and shares RTX sequencing with the NACK responder.
// Discard cached packets when ReplaceTrack changes the codec.
func (r *RTPSender) WriteRTX(packet *rtp.Packet, rid ...string) error {
	switch {
	case packet == nil:
		return errRTPSenderPacketNil
	case r.hasStopped():
		return errRTPSenderStopped
	case !r.hasSent():
		return errRTPSenderSendNotCalled
	case len(rid) > 1:
		return errRTPSenderMultipleRIDs
	}

	header := packet.Header
	writer, err := r.prepareRTX(&header, rid)
	if err != nil {
		return err
	}
	header.PaddingSize = cmp.Or(header.PaddingSize, packet.PaddingSize)
	_, err = writer.WriteRTX(&header, packet.Payload, nil)
	if errors.Is(err, interceptor.ErrNoRTXPayloadType) {
		return errRTXNotNegotiated
	}

	return err
}

// Apply the subscriber's media binding before the chain encodes the retransmission.
func (r *RTPSender) prepareRTX(header *rtp.Header, rid []string) (interceptor.RTXWriter, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	for _, encoding := range r.trackEncodings {
		if encoding.track == nil {
			return nil, errRTPSenderTrackRemoved
		}
		if len(rid) == 1 && encoding.track.RID() != rid[0] {
			continue
		}
		if encoding.ssrcRTX == 0 || encoding.rtxWriter == nil {
			return nil, errRTXNotNegotiated
		}
		header.PayloadType = uint8(encoding.context.params.Codecs[0].PayloadType)
		header.SSRC = uint32(encoding.ssrc)

		return encoding.rtxWriter, nil
	}

	return nil, fmt.Errorf("%w: %s", errRTPSenderNoTrackForRID, rid[0])
}

func (e *trackEncoding) rtxPayloadType(primary PayloadType) (PayloadType, bool) {
	if e.tr != nil {
		if remote := e.tr.remotePayloadTypes.Load(); remote != nil {
			return remote.rtx[primary], remote.accepts(primary)
		}
	}

	return e.rtxTypes[primary], true
}

func (e *trackEncoding) Write(header *rtp.Header, payload []byte, _ interceptor.Attributes) (int, error) {
	return e.srtpStream.WriteRTP(header, payload)
}

func (e *trackEncoding) EncodeRTX(header *rtp.Header, payload []byte) ([]byte, error) {
	pt, negotiated := e.rtxPayloadType(PayloadType(header.PayloadType))
	if !negotiated || e.streamInfo.SSRCRetransmission == 0 {
		return nil, errRTXNotNegotiated
	}
	if pt == 0 {
		return nil, interceptor.ErrNoRTXPayloadType
	}
	// Legacy packets carry padding in the payload instead of PaddingSize.
	if header.Padding && header.PaddingSize == 0 {
		if len(payload) == 0 || payload[len(payload)-1] == 0 || int(payload[len(payload)-1]) > len(payload) {
			return nil, errRTPSenderInvalidPadding
		}
		payload = payload[:len(payload)-int(payload[len(payload)-1])]
	}
	header.Padding, header.PaddingSize = false, 0
	if err := e.setRTXExtensions(header); err != nil {
		return nil, err
	}

	rtx := make([]byte, 2+len(payload))
	binary.BigEndian.PutUint16(rtx, header.SequenceNumber)
	copy(rtx[2:], payload)
	header.SSRC, header.PayloadType = e.streamInfo.SSRCRetransmission, uint8(pt)
	header.SequenceNumber = e.rtxSequencer.NextSequenceNumber()

	return rtx, nil
}

func (e *trackEncoding) setRTXExtensions(header *rtp.Header) error {
	rid, _ := e.rtxRID.Load().(string)
	for _, ext := range e.streamInfo.RTPHeaderExtensions {
		id := uint8(ext.ID) //nolint:gosec // G115
		var err error
		switch {
		case ext.URI == sdp.SDESRTPStreamIDURI && header.GetExtension(id) != nil:
			err = header.DelExtension(id)
		case ext.URI == sdp.SDESRepairRTPStreamIDURI && rid != "":
			err = setRTXExtension(header, id, rid)
		case ext.URI == sdp.SDESMidURI && e.tr != nil && e.tr.Mid() != "":
			err = setRTXExtension(header, id, e.tr.Mid())
		}
		if err != nil {
			return err
		}
	}

	return nil
}

func setRTXExtension(header *rtp.Header, id uint8, value string) error {
	// SetExtension chooses the initial profile by length alone.
	if id > 14 || len(value) > 16 {
		header.Extension, header.ExtensionProfile = true, rtp.ExtensionProfileTwoByte
	}

	return header.SetExtension(id, []byte(value))
}

// Read reads incoming RTCP for this RTPSender.
func (r *RTPSender) Read(b []byte) (n int, a interceptor.Attributes, err error) {
	select {
	case <-r.sendCalled:
		return r.trackEncodings[0].rtcpInterceptor.Read(b, a)
	case <-r.stopCalled:
		return 0, nil, io.ErrClosedPipe
	}
}

// ReadRTCP is a convenience method that wraps Read and unmarshals for you.
func (r *RTPSender) ReadRTCP() ([]rtcp.Packet, interceptor.Attributes, error) {
	return readRTCP(r.Read, r.api.settingEngine.getReceiveMTU())
}

// ReadSimulcast reads incoming RTCP for this RTPSender for given rid.
func (r *RTPSender) ReadSimulcast(b []byte, rid string) (n int, a interceptor.Attributes, err error) {
	select {
	case <-r.sendCalled:
		r.mu.Lock()
		for _, t := range r.trackEncodings {
			if t.track != nil && t.track.RID() == rid {
				reader := t.rtcpInterceptor
				r.mu.Unlock()

				return reader.Read(b, a)
			}
		}
		r.mu.Unlock()

		return 0, nil, fmt.Errorf("%w: %s", errRTPSenderNoTrackForRID, rid)
	case <-r.stopCalled:
		return 0, nil, io.ErrClosedPipe
	}
}

// ReadSimulcastRTCP is a convenience method that wraps ReadSimulcast and unmarshal for you.
func (r *RTPSender) ReadSimulcastRTCP(rid string) ([]rtcp.Packet, interceptor.Attributes, error) {
	return readRTCP(func(b []byte) (int, interceptor.Attributes, error) {
		return r.ReadSimulcast(b, rid)
	}, r.api.settingEngine.getReceiveMTU())
}

// SetReadDeadline sets the deadline for the Read operation.
// Setting to zero means no deadline.
func (r *RTPSender) SetReadDeadline(t time.Time) error {
	r.mu.RLock()
	stream := r.trackEncodings[0].srtpStream
	r.mu.RUnlock()
	if stream == nil || !r.hasSent() {
		return errRTPSenderSendNotCalled
	}

	return stream.SetReadDeadline(t)
}

// SetReadDeadlineSimulcast sets the max amount of time the RTCP stream for a given rid
// will block before returning. 0 is forever.
func (r *RTPSender) SetReadDeadlineSimulcast(deadline time.Time, rid string) error {
	r.mu.RLock()
	for _, t := range r.trackEncodings {
		if t.track != nil && t.track.RID() == rid {
			stream := t.srtpStream
			r.mu.RUnlock()

			if stream == nil || !r.hasSent() {
				return errRTPSenderSendNotCalled
			}

			return stream.SetReadDeadline(deadline)
		}
	}
	r.mu.RUnlock()

	return fmt.Errorf("%w: %s", errRTPSenderNoTrackForRID, rid)
}

func (r *RTPSender) collectStats(collector *statsReportCollector, statsGetter stats.Getter) {
	if statsGetter == nil || !r.hasSent() || r.hasStopped() {
		return
	}

	r.mu.RLock()
	defer r.mu.RUnlock()

	mid := ""
	if r.rtpTransceiver != nil {
		mid = r.rtpTransceiver.Mid()
	}
	now := statsTimestampNow()
	for _, trackEncoding := range r.trackEncodings {
		if trackEncoding.track == nil || trackEncoding.context == nil {
			continue
		}

		collector.Collecting()

		outboundStats := OutboundRTPStreamStats{
			SentRTPStreamStats: SentRTPStreamStats{
				RTPStreamStats: RTPStreamStats{
					Timestamp:   now,
					Type:        StatsTypeOutboundRTP,
					ID:          fmt.Sprintf("outbound-rtp-%d", uint32(trackEncoding.ssrc)),
					SSRC:        trackEncoding.ssrc,
					Kind:        r.kind.String(),
					TransportID: r.transport.statsID,
				},
			},
			Mid: mid,
			Rid: trackEncoding.track.RID(),
		}
		if codecs := trackEncoding.context.params.Codecs; len(codecs) > 0 {
			outboundStats.CodecID = fmt.Sprintf("OutboundCodec%d", codecs[0].PayloadType)
			codecs[0].collectStats(collector, outboundStats.CodecID, now, r.transport.statsID)
		}
		stats := statsGetter.Get(uint32(trackEncoding.ssrc))
		populateOutboundStats(&outboundStats, stats)

		if remoteStats, ok := newRemoteInboundRTPStreamStats(outboundStats, stats); ok {
			outboundStats.RemoteID = remoteStats.ID
			collector.Collecting()
			collector.Collect(remoteStats.ID, remoteStats)
		}

		collector.Collect(outboundStats.ID, outboundStats)
	}
}

func populateOutboundStats(outboundStats *OutboundRTPStreamStats, stats *stats.Stats) {
	if stats == nil {
		return
	}

	outboundStats.PacketsSent = stats.OutboundRTPStreamStats.PacketsSent
	outboundStats.BytesSent = stats.OutboundRTPStreamStats.BytesSent
	outboundStats.HeaderBytesSent = stats.OutboundRTPStreamStats.HeaderBytesSent
	outboundStats.NACKCount = stats.OutboundRTPStreamStats.NACKCount
	outboundStats.FIRCount = stats.OutboundRTPStreamStats.FIRCount
	outboundStats.PLICount = stats.OutboundRTPStreamStats.PLICount
}

func newRemoteInboundRTPStreamStats(
	outboundStats OutboundRTPStreamStats, stats *stats.Stats,
) (RemoteInboundRTPStreamStats, bool) {
	if stats == nil {
		return RemoteInboundRTPStreamStats{}, false
	}
	remote := stats.RemoteInboundRTPStreamStats
	if remote.PacketsReceived == 0 && remote.RoundTripTimeMeasurements == 0 {
		return RemoteInboundRTPStreamStats{}, false
	}

	return RemoteInboundRTPStreamStats{
		ReceivedRTPStreamStats: ReceivedRTPStreamStats{
			RTPStreamStats: RTPStreamStats{
				Timestamp:   outboundStats.Timestamp,
				Type:        StatsTypeRemoteInboundRTP,
				ID:          fmt.Sprintf("remote-inbound-rtp-%d", uint32(outboundStats.SSRC)),
				SSRC:        outboundStats.SSRC,
				Kind:        outboundStats.Kind,
				TransportID: outboundStats.TransportID,
				CodecID:     outboundStats.CodecID,
			},
			PacketsReceived: remote.PacketsReceived,
			PacketsLost:     remote.PacketsLost,
			Jitter:          remote.Jitter,
		},
		LocalID:                   outboundStats.ID,
		RoundTripTime:             remote.RoundTripTime.Seconds(),
		TotalRoundTripTime:        remote.TotalRoundTripTime.Seconds(),
		FractionLost:              remote.FractionLost,
		RoundTripTimeMeasurements: remote.RoundTripTimeMeasurements,
	}, true
}

// hasSent tells if data has been ever sent for this instance.
func (r *RTPSender) hasSent() bool {
	select {
	case <-r.sendCalled:
		return true
	default:
		return false
	}
}

// hasStopped tells if stop has been called.
func (r *RTPSender) hasStopped() bool {
	select {
	case <-r.stopCalled:
		return true
	default:
		return false
	}
}

// Set a SSRC for FEC and RTX if MediaEngine has them enabled
// If the remote doesn't support FEC or RTX we disable locally.
func (r *RTPSender) configureRTXAndFEC() {
	r.mu.Lock()
	defer r.mu.Unlock()

	for _, trackEncoding := range r.trackEncodings {
		if !r.api.mediaEngine.isRTXEnabled(r.kind, []RTPTransceiverDirection{RTPTransceiverDirectionSendonly}) {
			trackEncoding.ssrcRTX = SSRC(0)
		}

		if !r.api.mediaEngine.isFECEnabled(r.kind, []RTPTransceiverDirection{RTPTransceiverDirectionSendonly}) {
			trackEncoding.ssrcFEC = SSRC(0)
		}
	}
}
