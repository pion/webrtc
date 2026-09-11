// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

//go:build !js

package webrtc

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"sync"
	"time"
	"weak"

	"github.com/pion/datachannel"
	"github.com/pion/logging"
	"github.com/pion/sctp"
	"github.com/pion/webrtc/v5/pkg/rtcerr"
)

const sctpMaxChannels = uint16(65535)

// defaultSCTPDataChannelOpenTimeout bounds how long an accepted SCTP stream may
// wait for its DCEP DATA_CHANNEL_OPEN before the stream is closed.
const defaultSCTPDataChannelOpenTimeout = 10 * time.Second

// Bound OPEN workers, including those waiting to deliver callbacks.
const maxPendingDataChannelOpens = 64

var errDataChannelIDInUse = errors.New("data channel ID is in use")

type dataChannelStreamOwner struct {
	reservedBy *DataChannel
	// Once bound, ownership follows the SCTP stream, including detached channels.
	// Keep reset streams eligible for collection even while the ID remains used.
	stream weak.Pointer[sctp.Stream]
}

func (owner dataChannelStreamOwner) reserved() bool {
	return owner.reservedBy != nil && owner.reservedBy.ReadyState() == DataChannelStateConnecting
}

func newSCTPTransportMetadata(metadata sctp.AssociationMetadata) SCTPTransportMetadata {
	partialReliabilityMode := SCTPTransportPartialReliabilityModeNone
	switch metadata.PartialReliabilityMode {
	case sctp.PartialReliabilityModeForwardTSN:
		partialReliabilityMode = SCTPTransportPartialReliabilityModeForwardTSN
	case sctp.PartialReliabilityModeIForwardTSN:
		partialReliabilityMode = SCTPTransportPartialReliabilityModeIForwardTSN
	case sctp.PartialReliabilityModeNone:
		partialReliabilityMode = SCTPTransportPartialReliabilityModeNone
	}

	return SCTPTransportMetadata{
		MessageInterleavingEnabled:   metadata.MessageInterleavingEnabled,
		PartialReliabilityMode:       partialReliabilityMode,
		ZeroChecksumSendingEnabled:   metadata.ZeroChecksumSendingEnabled,
		ZeroChecksumReceivingEnabled: metadata.ZeroChecksumReceivingEnabled,
	}
}

// SCTPTransport provides details about the SCTP transport.
type SCTPTransport struct {
	lock                sync.RWMutex
	dataChannelAcceptMu sync.Mutex

	dtlsTransport *DTLSTransport

	// State represents the current state of the SCTP transport.
	state SCTPTransportState

	// SCTPTransportState doesn't have an enum to distinguish between New/Connecting
	// so we need a dedicated field
	isStarted bool

	// MaxChannels represents the maximum amount of DataChannel's that can
	// be used simultaneously.
	maxChannels *uint16

	// OnStateChange  func()

	onErrorHandler func(error)
	onCloseHandler func(error)

	sctpAssociation            *sctp.Association
	onDataChannelHandler       func(*DataChannel)
	onDataChannelOpenedHandler func(*DataChannel)

	// DataChannels
	dataChannels          []*DataChannel
	dataChannelIDsUsed    map[uint16]dataChannelStreamOwner
	dataChannelsOpened    uint32
	dataChannelsRequested uint32
	dataChannelsAccepted  uint32

	localSctpInit []byte

	api *API
	log logging.LeveledLogger
}

// NewSCTPTransport creates a new SCTPTransport.
// This constructor is part of the ORTC API. It is not
// meant to be used together with the basic WebRTC API.
func (api *API) NewSCTPTransport(dtls *DTLSTransport) *SCTPTransport {
	res := &SCTPTransport{
		dtlsTransport:      dtls,
		state:              SCTPTransportStateConnecting,
		api:                api,
		log:                api.settingEngine.LoggerFactory.NewLogger("ortc"),
		dataChannelIDsUsed: make(map[uint16]dataChannelStreamOwner),
	}

	res.updateMaxChannels()

	return res
}

// Transport returns the DTLSTransport instance the SCTPTransport is sending over.
func (r *SCTPTransport) Transport() *DTLSTransport {
	r.lock.RLock()
	defer r.lock.RUnlock()

	return r.dtlsTransport
}

// GetCapabilities returns the SCTPCapabilities of the SCTPTransport.
func (r *SCTPTransport) GetCapabilities() SCTPCapabilities {
	var maxMessageSize uint32
	if a := r.association(); a != nil {
		maxMessageSize = a.MaxMessageSize()
	}

	return SCTPCapabilities{
		MaxMessageSize: maxMessageSize,
	}
}

// Start the SCTPTransport. Since both local and remote parties must mutually
// create an SCTPTransport, SCTP SO (Simultaneous Open) is used to establish
// a connection over SCTP.
func (r *SCTPTransport) Start(capabilities SCTPCapabilities) error {
	return r.StartContext(context.Background(), capabilities)
}

// StartContext starts the SCTP transport using the remote capabilities.
// The context controls SCTP association establishment only. Canceling it after
// establishment does not close the association. Cancellation returns the context
// error. If an association is being established, its underlying DTLS connection is
// closed in the background. A failed association setup leaves the transport closed.
// An already-canceled context leaves the transport and DTLS connection unchanged.
//
//nolint:cyclop
func (r *SCTPTransport) StartContext(ctx context.Context, capabilities SCTPCapabilities) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	if r.isStarted {
		return nil
	}
	r.isStarted = true

	maxMessageSize := capabilities.MaxMessageSize
	if maxMessageSize == 0 {
		maxMessageSize = sctpMaxMessageSizeUnsetValue
	}
	remoteSctpInit := []byte(capabilities.sctpInit)

	dtlsTransport := r.Transport()
	if dtlsTransport == nil || dtlsTransport.conn == nil {
		return errSCTPTransportDTLS
	}
	opts := r.sctpClientOptions(dtlsTransport.conn, maxMessageSize)
	if len(r.localSctpInit) > 0 && len(remoteSctpInit) > 0 {
		opts = append(
			opts,
			sctp.WithSNAP(r.localSctpInit, remoteSctpInit),
		)
	}
	sctpAssociation, err := sctp.ClientContext(ctx, opts...)
	if err != nil {
		r.lock.Lock()
		r.state = SCTPTransportStateClosed
		r.lock.Unlock()

		return err
	}

	r.lock.Lock()
	r.sctpAssociation = sctpAssociation
	r.state = SCTPTransportStateConnected
	dataChannels := append([]*DataChannel{}, r.dataChannels...)
	r.lock.Unlock()

	var openedDCCount uint32
	for _, d := range dataChannels {
		if d.ReadyState() == DataChannelStateConnecting {
			err := d.open(r)
			if err != nil {
				r.log.Warnf("failed to open data channel: %s", err)

				continue
			}
			openedDCCount++
		}
	}

	r.lock.Lock()
	r.dataChannelsOpened += openedDCCount
	r.lock.Unlock()

	go r.acceptDataChannels(sctpAssociation)

	return nil
}

func (r *SCTPTransport) sctpClientOptions(netConn net.Conn, maxMessageSize uint32) []sctp.ClientOption {
	opts := []sctp.ClientOption{
		sctp.WithNetConn(netConn),
		sctp.WithLoggerFactory(r.api.settingEngine.LoggerFactory),
		sctp.WithMTU(sctpOutboundMTU),
		sctp.WithMaxMessageSize(maxMessageSize),
		sctp.WithEnableZeroChecksum(true),
	}

	return append(opts, r.optionalSCTPClientOptions()...)
}

func (r *SCTPTransport) optionalSCTPClientOptions() []sctp.ClientOption {
	opts := make([]sctp.ClientOption, 0, 7)

	if r.api.settingEngine.sctp.maxReceiveBufferSize != 0 {
		opts = append(opts, sctp.WithMaxReceiveBufferSize(r.api.settingEngine.sctp.maxReceiveBufferSize))
	}

	if r.api.settingEngine.dataChannelBlockWrite {
		opts = append(opts, sctp.WithBlockWrite(true))
	}

	if r.api.settingEngine.sctp.rtoMax > 0 {
		opts = append(
			opts,
			sctp.WithRTOMax(float64(r.api.settingEngine.sctp.rtoMax)/float64(time.Millisecond)),
		)
	}

	if r.api.settingEngine.sctp.rtoMin > 0 {
		opts = append(
			opts,
			sctp.WithRTOMin(float64(r.api.settingEngine.sctp.rtoMin)/float64(time.Millisecond)),
		)
	}

	if r.api.settingEngine.sctp.minCwnd != 0 {
		opts = append(opts, sctp.WithMinCwnd(r.api.settingEngine.sctp.minCwnd))
	}

	if r.api.settingEngine.sctp.fastRtxWnd != 0 {
		opts = append(opts, sctp.WithFastRtxWnd(r.api.settingEngine.sctp.fastRtxWnd))
	}

	if r.api.settingEngine.sctp.cwndCAStep != 0 {
		opts = append(opts, sctp.WithCwndCAStep(r.api.settingEngine.sctp.cwndCAStep))
	}

	return opts
}

// Stop stops the SCTPTransport.
func (r *SCTPTransport) Stop() error {
	r.lock.Lock()
	defer r.lock.Unlock()
	if r.sctpAssociation == nil {
		return nil
	}

	r.sctpAssociation.Abort("")

	r.sctpAssociation = nil
	clear(r.dataChannelIDsUsed)
	r.state = SCTPTransportStateClosed

	return nil
}

func (r *SCTPTransport) addDataChannel(channel *DataChannel) error {
	id := channel.ID()
	r.lock.Lock()
	if id != nil {
		owner := r.dataChannelIDsUsed[*id]
		if owner.reserved() {
			r.lock.Unlock()

			return fmt.Errorf("%w: %d", errDataChannelIDInUse, *id)
		}
		owner.reservedBy = channel
		r.dataChannelIDsUsed[*id] = owner
	}
	r.dataChannels = append(r.dataChannels, channel)
	r.dataChannelsRequested++
	connected := r.state == SCTPTransportStateConnected
	r.lock.Unlock()

	if connected {
		if err := channel.open(r); err != nil {
			r.lock.Lock()
			r.dataChannels = slices.DeleteFunc(r.dataChannels, func(registered *DataChannel) bool {
				return registered == channel
			})
			r.dataChannelsRequested--
			r.lock.Unlock()

			return err
		}
	}

	return nil
}

func (r *SCTPTransport) openDataChannelStream(
	channel *DataChannel,
	id *uint16,
	dtlsRole DTLSRole,
) (*sctp.Stream, error) {
	r.lock.Lock()
	defer r.lock.Unlock()

	if id == nil {
		generatedID, err := r.nextDataChannelID(dtlsRole)
		if err != nil {
			return nil, err
		}
		id = &generatedID
	}
	owner := r.dataChannelIDsUsed[*id]
	if owner.reservedBy != channel && owner.reserved() {
		return nil, fmt.Errorf("%w: %d", errDataChannelIDInUse, *id)
	}
	if owner.reservedBy == channel {
		owner.reservedBy = nil
		r.dataChannelIDsUsed[*id] = owner
	}
	if r.sctpAssociation == nil {
		return nil, errSCTPNotEstablished
	}
	stream, err := r.sctpAssociation.OpenStream(*id, sctp.PayloadTypeWebRTCBinary)
	if err != nil {
		return nil, err
	}
	if owner.stream.Value() == stream || stream.State() != sctp.StreamStateOpen {
		return nil, fmt.Errorf("%w: %d", errDataChannelIDInUse, *id)
	}
	r.dataChannelIDsUsed[*id] = dataChannelStreamOwner{stream: weak.Make(stream)}

	return stream, nil
}

func (r *SCTPTransport) claimIncomingDataChannelStream(assoc *sctp.Association, stream *sctp.Stream) bool {
	r.lock.Lock()
	defer r.lock.Unlock()

	id := stream.StreamIdentifier()
	owner := r.dataChannelIDsUsed[id]
	if r.sctpAssociation != assoc || owner.reserved() || owner.stream.Value() == stream ||
		stream.State() != sctp.StreamStateOpen {
		return false
	}
	r.dataChannelIDsUsed[id] = dataChannelStreamOwner{stream: weak.Make(stream)}

	return true
}

// acceptDataChannels accepts incoming SCTP streams and opens a DataChannel
// for each of them. It only returns when the association stops producing
// streams; a failure on a single stream never ends the loop.
func (r *SCTPTransport) acceptDataChannels(assoc *sctp.Association) {
	pendingOpens := make(chan struct{}, maxPendingDataChannelOpens)
	for r.association() == assoc {
		stream, err := assoc.AcceptStream()
		if err != nil {
			break
		}
		// Check the ownership of this stream before reading DCEP or sending an ACK.
		if !r.claimIncomingDataChannelStream(assoc, stream) {
			continue
		}
		stream.SetDefaultPayloadType(sctp.PayloadTypeWebRTCBinary)

		// Wait for the DCEP OPEN off the accept loop, so a stream whose OPEN is
		// delayed or lost cannot block every stream accepted after it.
		select {
		case pendingOpens <- struct{}{}:
			go func() {
				defer func() { <-pendingOpens }()
				r.openAcceptedDataChannel(assoc, stream)
			}()
		default:
			// Waiting for capacity here would block every later stream again.
			closeErr := stream.Close()
			r.log.Debugf("Closing excess incoming stream %d: %v", stream.StreamIdentifier(), closeErr)
		}
	}

	r.onClose(nil)
}

// openAcceptedDataChannel waits, bounded by the DataChannel open timeout, for
// the DCEP OPEN on an accepted stream and then announces the DataChannel.
// Any failure closes just this stream.
//
//nolint:cyclop
func (r *SCTPTransport) openAcceptedDataChannel(assoc *sctp.Association, stream *sctp.Stream) {
	sid := stream.StreamIdentifier()

	timeout := r.api.settingEngine.sctp.dataChannelOpenTimeout
	if timeout <= 0 {
		timeout = defaultSCTPDataChannelOpenTimeout
	}

	dc, err := func() (*datachannel.DataChannel, error) {
		if err := stream.SetReadDeadline(time.Now().Add(timeout)); err != nil {
			return nil, err
		}

		dc, err := datachannel.Server(stream, &datachannel.Config{
			LoggerFactory: r.api.settingEngine.LoggerFactory,
		})
		// Cancel the timer even when parsing OPEN or sending ACK failed.
		deadlineErr := stream.SetReadDeadline(time.Time{})
		if err != nil {
			return nil, err
		}

		return dc, deadlineErr
	}()
	if err != nil {
		r.log.Warnf("Failed to open incoming data channel on stream %d: %v", sid, err)
		if closeErr := stream.Close(); closeErr != nil {
			r.log.Debugf("Failed to close stream %d: %v", sid, closeErr)
		}

		return
	}

	// Only the OPEN reads run concurrently; application callbacks remain serial.
	r.dataChannelAcceptMu.Lock()
	defer r.dataChannelAcceptMu.Unlock()

	if r.association() != assoc {
		_ = dc.Close()

		return
	}

	var (
		maxRetransmits    *uint16
		maxPacketLifeTime *uint16
	)
	val := uint16(dc.Config.ReliabilityParameter) //nolint:gosec //G115
	ordered := true

	switch dc.Config.ChannelType {
	case datachannel.ChannelTypeReliable:
		ordered = true
	case datachannel.ChannelTypeReliableUnordered:
		ordered = false
	case datachannel.ChannelTypePartialReliableRexmit:
		ordered = true
		maxRetransmits = &val
	case datachannel.ChannelTypePartialReliableRexmitUnordered:
		ordered = false
		maxRetransmits = &val
	case datachannel.ChannelTypePartialReliableTimed:
		ordered = true
		maxPacketLifeTime = &val
	case datachannel.ChannelTypePartialReliableTimedUnordered:
		ordered = false
		maxPacketLifeTime = &val
	default:
	}

	rtcDC, err := r.api.newDataChannel(&DataChannelParameters{
		ID:                &sid,
		Label:             dc.Config.Label,
		Protocol:          dc.Config.Protocol,
		Negotiated:        dc.Config.Negotiated,
		Ordered:           ordered,
		MaxPacketLifeTime: maxPacketLifeTime,
		MaxRetransmits:    maxRetransmits,
	}, r, r.api.settingEngine.LoggerFactory.NewLogger("ortc"))
	if err != nil {
		// This data channel is invalid. Close it and log an error.
		if err1 := dc.Close(); err1 != nil {
			r.log.Errorf("Failed to close invalid data channel: %v", err1)
		}
		r.log.Errorf("Failed to accept data channel: %v", err)
		r.onError(err)

		return
	}

	<-r.onDataChannel(rtcDC)
	rtcDC.handleOpen(dc, true, dc.Config.Negotiated)

	r.lock.Lock()
	r.dataChannelsOpened++
	handler := r.onDataChannelOpenedHandler
	r.lock.Unlock()

	if handler != nil {
		handler(rtcDC)
	}
}

// OnError sets an event handler which is invoked when the SCTP Association errors.
func (r *SCTPTransport) OnError(f func(err error)) {
	r.lock.Lock()
	defer r.lock.Unlock()
	r.onErrorHandler = f
}

func (r *SCTPTransport) onError(err error) {
	r.lock.RLock()
	handler := r.onErrorHandler
	r.lock.RUnlock()

	if handler != nil {
		go handler(err)
	}
}

// OnClose sets an event handler which is invoked when the SCTP Association closes.
func (r *SCTPTransport) OnClose(f func(err error)) {
	r.lock.Lock()
	defer r.lock.Unlock()
	r.onCloseHandler = f
}

func (r *SCTPTransport) onClose(err error) {
	r.lock.RLock()
	handler := r.onCloseHandler
	r.lock.RUnlock()

	if handler != nil {
		go handler(err)
	}
}

// OnDataChannel sets an event handler which is invoked when a data
// channel message arrives from a remote peer.
func (r *SCTPTransport) OnDataChannel(f func(*DataChannel)) {
	r.lock.Lock()
	defer r.lock.Unlock()
	r.onDataChannelHandler = f
}

// OnDataChannelOpened sets an event handler which is invoked when a data
// channel is opened.
func (r *SCTPTransport) OnDataChannelOpened(f func(*DataChannel)) {
	r.lock.Lock()
	defer r.lock.Unlock()
	r.onDataChannelOpenedHandler = f
}

func (r *SCTPTransport) onDataChannel(dc *DataChannel) (done chan struct{}) {
	r.lock.Lock()
	r.dataChannels = append(r.dataChannels, dc)
	r.dataChannelsAccepted++
	handler := r.onDataChannelHandler
	r.lock.Unlock()

	done = make(chan struct{})
	if handler == nil || dc == nil {
		close(done)

		return
	}

	// Run this synchronously to allow setup done in onDataChannelFn()
	// to complete before datachannel event handlers might be called.
	go func() {
		handler(dc)
		close(done)
	}()

	return
}

func (r *SCTPTransport) updateMaxChannels() {
	val := sctpMaxChannels
	r.maxChannels = &val
}

// MaxChannels is the maximum number of RTCDataChannels that can be open simultaneously.
func (r *SCTPTransport) MaxChannels() uint16 {
	r.lock.Lock()
	defer r.lock.Unlock()

	if r.maxChannels == nil {
		return sctpMaxChannels
	}

	return *r.maxChannels
}

// State returns the current state of the SCTPTransport.
func (r *SCTPTransport) State() SCTPTransportState {
	r.lock.RLock()
	defer r.lock.RUnlock()

	return r.state
}

// Metadata returns negotiated SCTP association metadata. The ok return value is
// false until the SCTP association has been established.
func (r *SCTPTransport) Metadata() (SCTPTransportMetadata, bool) {
	association := r.association()
	if association == nil {
		return SCTPTransportMetadata{}, false
	}

	metadata, ok := association.Metadata()
	if !ok {
		return SCTPTransportMetadata{}, false
	}

	return newSCTPTransportMetadata(metadata), true
}

// Stats reports the current statistics of the SCTPTransport.
func (r *SCTPTransport) Stats() SCTPTransportStats {
	stats := SCTPTransportStats{
		Timestamp:   statsTimestampFrom(time.Now()),
		Type:        StatsTypeSCTPTransport,
		ID:          "sctpTransport",
		TransportID: r.Transport().statsID,
	}

	association := r.association()
	if association != nil {
		stats.BytesSent = association.BytesSent()
		stats.BytesReceived = association.BytesReceived()
		stats.SmoothedRoundTripTime = association.SRTT() * 0.001 // convert milliseconds to seconds
		stats.CongestionWindow = association.CWND()
		stats.ReceiverWindow = association.RWND()
		stats.MTU = association.MTU()
		if metadata, ok := association.Metadata(); ok {
			transportMetadata := newSCTPTransportMetadata(metadata)
			stats.Metadata = &transportMetadata
		}
	}

	return stats
}

func (r *SCTPTransport) collectStats(collector *statsReportCollector) {
	collector.Collecting()
	stats := r.Stats()
	collector.Collect(stats.ID, stats)
}

// nextDataChannelID requires the caller to hold r.lock.
func (r *SCTPTransport) nextDataChannelID(dtlsRole DTLSRole) (uint16, error) {
	var id uint16
	if dtlsRole != DTLSRoleClient {
		id++
	}

	maxVal := sctpMaxChannels
	if r.maxChannels != nil {
		maxVal = *r.maxChannels
	}
	for ; id < maxVal-1; id += 2 {
		if _, ok := r.dataChannelIDsUsed[id]; ok {
			continue
		}

		return id, nil
	}

	return 0, &rtcerr.OperationError{Err: ErrMaxDataChannelID}
}

func (r *SCTPTransport) association() *sctp.Association {
	if r == nil {
		return nil
	}
	r.lock.RLock()
	association := r.sctpAssociation
	r.lock.RUnlock()

	return association
}

// BufferedAmount returns total amount (in bytes) of currently buffered user data.
func (r *SCTPTransport) BufferedAmount() int {
	r.lock.Lock()
	defer r.lock.Unlock()
	if r.sctpAssociation == nil {
		return 0
	}

	return r.sctpAssociation.BufferedAmount()
}

// GetSctpInit returns the current sctp-init attribute and caches the last created.
// The caller should hold the lock.
func (r *SCTPTransport) GetSctpInit() []byte {
	if len(r.localSctpInit) == 0 {
		var err error
		r.localSctpInit, err = sctp.GenerateOutOfBandToken(sctp.Config{
			MaxReceiveBufferSize: r.api.settingEngine.sctp.maxReceiveBufferSize,
			EnableZeroChecksum:   true,
		})
		if err != nil {
			r.log.Warnf("Failed to create sctp-init: %v", err)
		}
	}

	return r.localSctpInit
}
