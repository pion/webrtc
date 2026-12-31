// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

//go:build !js

package webrtc

import (
	"cmp"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/dtls/v4"
	"github.com/pion/dtls/v4/pkg/crypto/fingerprint"
	"github.com/pion/dtls/v4/pkg/protocol"
	"github.com/pion/interceptor"
	"github.com/pion/logging"
	"github.com/pion/rtcp"
	"github.com/pion/srtp/v4"
	"github.com/pion/webrtc/v5/internal/detacheddtls"
	"github.com/pion/webrtc/v5/internal/netconn"
	"github.com/pion/webrtc/v5/pkg/rtcerr"
)

// DTLSTransport allows an application access to information about the DTLS
// transport over which RTP and RTCP packets are sent and received by
// RTPSender and RTPReceiver, as well other data such as SCTP packets sent
// and received by data channels.
type DTLSTransport struct {
	lock sync.RWMutex

	statsID               string
	iceTransport          *ICETransport
	certificates          []Certificate
	remoteParameters      DTLSParameters
	remoteCertificate     []byte
	remoteCertificates    [][]byte
	state                 DTLSTransportState
	srtpProtectionProfile srtp.ProtectionProfile
	tlsVersion            string
	tlsGroup              uint16
	dtlsCipher            string
	srtpCipher            string
	localCryptexMode      srtp.CryptexMode // outbound (send) Cryptex mode
	remoteCryptexMode     srtp.CryptexMode // inbound (receive) Cryptex mode

	localCertificateStats  CertificateStats
	remoteCertificateStats []CertificateStats

	onStateChangeHandler         func(DTLSTransportState)
	internalOnStateChangeHandler func(DTLSTransportState)

	conn     *detacheddtls.Conn
	dtlsConn *dtls.DetachedConn

	srtpSession, srtcpSession   atomic.Value
	srtpEndpoint, srtcpEndpoint *netconn.Conn
	simulcastStreams            []simulcastStreamPair
	pendingRTCPAliases          map[*trackStreamFuture]struct{}
	srtpReady                   chan struct{}
	rtpScheduler                rtpScheduler
	srtpWanted                  bool // media was negotiated, guarded by lock
	srtpCanStart                bool // DTLS is connected, guarded by lock

	api *API
	log logging.LeveledLogger
}

type simulcastStreamPair struct {
	srtp  *srtp.ReadStreamSRTP
	srtcp *srtp.ReadStreamSRTCP
}

// Install pending aliases before SRTCP routes the next datagram.
type srtcpConn struct {
	net.Conn
	transport *DTLSTransport
}

func (c *srtcpConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if err != nil {
		return n, err
	}

	t := c.transport
	t.lock.Lock()
	pending := t.pendingRTCPAliases
	t.pendingRTCPAliases = nil
	t.lock.Unlock()

	// OpenReadStream can call the application's BufferFactory.
	for stream := range pending {
		if openErr := stream.open(); openErr != nil && !errors.Is(openErr, io.ErrClosedPipe) {
			t.log.Warnf("Failed to open RTCP stream for SSRC %d: %v", stream.ssrc, openErr)
		}
	}

	return n, nil
}

type streamsForSSRCResult struct {
	rtpInterceptor  interceptor.RTPReader
	rtcpReadStream  *srtp.ReadStreamSRTCP
	rtcpInterceptor interceptor.RTCPReader
}

// srtpRTPReader dispatches merged SRTP packets through their original SSRC's processor.
type srtpRTPReader struct {
	readStream *srtp.ReadStreamSRTP
	processor  interceptor.RTPProcessor
	repair     atomic.Pointer[srtpRTPReader]

	// TrackRemote.readMu serializes reads and recovery across both streams.
	input   interceptor.Attributes // Reused only by the default interceptors.
	pending []processedRTP
	next    int
}

type processedRTP struct {
	packet     []byte
	attributes interceptor.Attributes
}

// Process queues each output immediately. The processor may reuse both the
// packet and its attributes, or return an error after forwarding a packet.
func (r *srtpRTPReader) Process(packet []byte, attributes interceptor.Attributes) error {
	i := len(r.pending)
	r.pending = slices.Grow(r.pending, 1)[:i+1]
	r.pending[i].packet = append(r.pending[i].packet[:0], packet...)
	r.pending[i].attributes = maps.Clone(attributes)

	return nil
}

func (r *srtpRTPReader) processRecovered(packet []byte, attributes interceptor.Attributes) error {
	if recovery, ok := r.processor.(interceptor.RTPRecoveryProcessor); ok {
		return recovery.ProcessRecovered(packet, attributes)
	}

	return r.processor.Process(packet, attributes)
}

func (r *srtpRTPReader) processorForSSRC(ssrc uint32) interceptor.RTPProcessor {
	if repair := r.repair.Load(); repair != nil && ssrc == repair.readStream.GetSSRC() {
		return repair.processor
	}

	return r.processor
}

func (r *srtpRTPReader) Read(in []byte, attributes interceptor.Attributes) (int, interceptor.Attributes, error) {
	for {
		// Drain recovered media before decapsulating the next repair packet.
		if len(r.pending) != 0 {
			return r.dequeue(in)
		}
		if repair := r.repair.Load(); repair != nil && len(repair.pending) != 0 {
			return repair.dequeue(in)
		}
		n, err := r.readStream.Read(in)
		if err != nil {
			if errors.Is(err, io.EOF) {
				// Other tracks may have opened the same closed SSRC.
				_ = r.readStream.SetReadDeadline(time.Now())
			}

			return n, attributes, err
		}
		if n < 12 {
			continue
		}
		processor := r.processorForSSRC(binary.BigEndian.Uint32(in[8:12]))
		input := attributes
		if input == nil {
			clear(r.input)
			input = r.input
		}
		if err = processor.Process(in[:n], input); err != nil {
			return 0, nil, err
		}
	}
}

func (r *srtpRTPReader) dequeue(in []byte) (int, interceptor.Attributes, error) {
	packet := r.pending[r.next]
	r.pending[r.next].attributes = nil
	r.next++
	if r.next == len(r.pending) {
		r.pending = r.pending[:0]
		r.next = 0
	}
	n := copy(in, packet.packet)
	if n < len(packet.packet) {
		return n, packet.attributes, io.ErrShortBuffer
	}

	return n, packet.attributes, nil
}

// NewDTLSTransport creates a new DTLSTransport.
// This constructor is part of the ORTC API. It is not
// meant to be used together with the basic WebRTC API.
func (api *API) NewDTLSTransport(transport *ICETransport, certificates []Certificate) (*DTLSTransport, error) {
	trans := &DTLSTransport{
		statsID:      "DTLSTransport-" + rand.Text(),
		iceTransport: transport,
		api:          api,
		state:        DTLSTransportStateNew,
		srtpReady:    make(chan struct{}),
		log:          api.settingEngine.LoggerFactory.NewLogger("DTLSTransport"),
	}

	if len(certificates) > 0 {
		now := time.Now()
		for _, x509Cert := range certificates {
			if !x509Cert.Expires().IsZero() && now.After(x509Cert.Expires()) {
				return nil, &rtcerr.InvalidAccessError{Err: ErrCertificateExpired}
			}
			trans.certificates = append(trans.certificates, x509Cert)
		}
	} else {
		sk, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return nil, &rtcerr.UnknownError{Err: err}
		}
		certificate, err := GenerateCertificate(sk)
		if err != nil {
			return nil, err
		}
		trans.certificates = []Certificate{*certificate}
	}

	return trans, nil
}

// ICETransport returns the currently-configured *ICETransport or nil
// if one has not been configured.
func (t *DTLSTransport) ICETransport() *ICETransport {
	t.lock.RLock()
	defer t.lock.RUnlock()

	return t.iceTransport
}

// onStateChange notifies handlers after the state has been published.
func (t *DTLSTransport) onStateChange(state DTLSTransportState) {
	t.lock.RLock()
	current := t.state
	handler, internalHandler := t.onStateChangeHandler, t.internalOnStateChangeHandler
	t.lock.RUnlock()

	if current != state {
		return
	}
	if handler != nil {
		handler(state)
	}
	if internalHandler != nil && t.State() == state {
		internalHandler(state)
	}
}

// OnStateChange sets a handler that is fired when the DTLS
// connection state changes.
func (t *DTLSTransport) OnStateChange(f func(DTLSTransportState)) {
	t.lock.Lock()
	defer t.lock.Unlock()
	t.onStateChangeHandler = f
}

// State returns the current dtls transport state.
func (t *DTLSTransport) State() DTLSTransportState {
	t.lock.RLock()
	defer t.lock.RUnlock()

	return t.state
}

// WriteRTCP sends a user provided RTCP packet to the connected peer. If no peer is connected the
// packet is discarded.
func (t *DTLSTransport) WriteRTCP(pkts []rtcp.Packet) (int, error) {
	if err := t.wantSRTP(); err != nil {
		return 0, err
	}
	raw, err := rtcp.Marshal(pkts)
	if err != nil {
		return 0, err
	}

	srtcpSession, err := t.getSRTCPSession()
	if err != nil {
		return 0, err
	}

	writeStream, err := srtcpSession.OpenWriteStream()
	if err != nil {
		// nolint
		return 0, fmt.Errorf("%w: %v", errPeerConnWriteRTCPOpenWriteStream, err)
	}

	return writeStream.Write(raw)
}

// GetLocalParameters returns the DTLS parameters of the local DTLSTransport upon construction.
func (t *DTLSTransport) GetLocalParameters() (DTLSParameters, error) {
	t.lock.RLock()
	defer t.lock.RUnlock()

	fingerprints := []DTLSFingerprint{}

	for _, c := range t.certificates {
		prints, err := c.GetFingerprints()
		if err != nil {
			return DTLSParameters{}, err
		}

		fingerprints = append(fingerprints, prints...)
	}

	return DTLSParameters{
		Role:         DTLSRoleAuto, // always returns the default role
		Fingerprints: fingerprints,
	}, nil
}

// GetRemoteCertificate returns the certificate chain in use by the remote side
// returns an empty list prior to selection of the remote certificate.
func (t *DTLSTransport) GetRemoteCertificate() []byte {
	t.lock.RLock()
	defer t.lock.RUnlock()

	return t.remoteCertificate
}

func (t *DTLSTransport) queueRTCPAlias(stream *trackStreamFuture) {
	t.lock.Lock()
	defer t.lock.Unlock()

	if t.pendingRTCPAliases == nil {
		t.pendingRTCPAliases = make(map[*trackStreamFuture]struct{})
	}
	t.pendingRTCPAliases[stream] = struct{}{}
}

func (t *DTLSTransport) removePendingRTCPAlias(stream *trackStreamFuture) {
	t.lock.Lock()
	defer t.lock.Unlock()
	delete(t.pendingRTCPAliases, stream)
}

// wantSRTP starts SRTP now or when DTLS connects.
func (t *DTLSTransport) wantSRTP() error {
	t.lock.Lock()
	defer t.lock.Unlock()
	t.srtpWanted = true
	if !t.srtpCanStart || t.srtpSession.Load() != nil {
		return nil
	}

	if t.dtlsConn == nil {
		return io.ErrClosedPipe
	}
	connState, ok := t.dtlsConn.ConnectionState()
	if !ok {
		return fmt.Errorf("%w: Failed to get DTLS ConnectionState", errDtlsKeyExtractionFailed)
	}

	return t.startSRTP(&connState)
}

// startSRTP requires the caller holds the lock.
func (t *DTLSTransport) startSRTP(connState *dtls.State) error { //nolint:cyclop
	srtpConfig := &srtp.Config{
		Profile:       t.srtpProtectionProfile,
		BufferFactory: t.api.settingEngine.BufferFactory,
		LoggerFactory: t.api.settingEngine.LoggerFactory,
	}

	// RFC 9335 Section 4: a=cryptex declares the advertising endpoint's own receive support, so the
	// outbound (local, what we send) and inbound (remote, what we accept receiving) modes may differ
	// when the offer/answer exchange was asymmetric.
	if t.localCryptexMode == srtp.CryptexModeEnabled || t.localCryptexMode == srtp.CryptexModeRequired {
		srtpConfig.LocalOptions = append(srtpConfig.LocalOptions, srtp.Cryptex(t.localCryptexMode))
	}
	if t.remoteCryptexMode == srtp.CryptexModeEnabled || t.remoteCryptexMode == srtp.CryptexModeRequired {
		srtpConfig.RemoteOptions = append(srtpConfig.RemoteOptions, srtp.Cryptex(t.remoteCryptexMode))
	}

	if t.api.settingEngine.replayProtection.SRTP != nil {
		srtpConfig.RemoteOptions = append(
			srtpConfig.RemoteOptions,
			srtp.SRTPReplayProtection(*t.api.settingEngine.replayProtection.SRTP),
		)
	}

	if t.api.settingEngine.disableSRTPReplayProtection {
		srtpConfig.RemoteOptions = append(
			srtpConfig.RemoteOptions,
			srtp.SRTPNoReplayProtection(),
		)
	}

	if t.api.settingEngine.replayProtection.SRTCP != nil {
		srtpConfig.RemoteOptions = append(
			srtpConfig.RemoteOptions,
			srtp.SRTCPReplayProtection(*t.api.settingEngine.replayProtection.SRTCP),
		)
	}

	if t.api.settingEngine.disableSRTCPReplayProtection {
		srtpConfig.RemoteOptions = append(
			srtpConfig.RemoteOptions,
			srtp.SRTCPNoReplayProtection(),
		)
	}

	err := srtpConfig.ExtractSessionKeysFromDTLS(connState, t.roleLocked() == DTLSRoleClient)
	if err != nil {
		// nolint
		return fmt.Errorf("%w: %v", errDtlsKeyExtractionFailed, err)
	}

	srtpSession, _ := t.getSRTPSession()
	if srtpSession == nil {
		srtpSession, err = srtp.NewSessionSRTP(t.srtpEndpoint, srtpConfig)
	} else {
		err = srtpSession.UpdateKey(srtpConfig.Keys, srtpConfig.Profile)
	}
	if err != nil {
		return fmt.Errorf("%w: %w", errFailedToStartSRTP, err)
	}
	srtcpSession, _ := t.getSRTCPSession()
	if srtcpSession == nil {
		conn := &srtcpConn{Conn: t.srtcpEndpoint, transport: t}
		srtcpSession, err = srtp.NewSessionSRTCP(conn, srtpConfig)
	} else {
		err = srtcpSession.UpdateKey(srtpConfig.Keys, srtpConfig.Profile)
	}
	if err != nil {
		// nolint
		return fmt.Errorf("%w: %w", errFailedToStartSRTCP, err)
	}

	t.srtpSession.Store(srtpSession)
	t.srtcpSession.Store(srtcpSession)
	select {
	case <-t.srtpReady:
	default:
		close(t.srtpReady)
	}

	return nil
}

func (t *DTLSTransport) getSRTPSession() (*srtp.SessionSRTP, error) {
	if value, ok := t.srtpSession.Load().(*srtp.SessionSRTP); ok {
		return value, nil
	}

	return nil, errDtlsTransportNotStarted
}

func (t *DTLSTransport) getSRTCPSession() (*srtp.SessionSRTCP, error) {
	if value, ok := t.srtcpSession.Load().(*srtp.SessionSRTCP); ok {
		return value, nil
	}

	return nil, errDtlsTransportNotStarted
}

func (t *DTLSTransport) role() DTLSRole {
	t.lock.RLock()
	defer t.lock.RUnlock()

	return t.roleLocked()
}

// roleLocked requires the caller to hold t.lock.
func (t *DTLSTransport) roleLocked() DTLSRole {
	// If remote has an explicit role use the inverse
	switch t.remoteParameters.Role {
	case DTLSRoleClient:
		return DTLSRoleServer
	case DTLSRoleServer:
		return DTLSRoleClient
	default:
	}

	// If SettingEngine has an explicit role
	switch t.api.settingEngine.answeringDTLSRole {
	case DTLSRoleServer:
		return DTLSRoleServer
	case DTLSRoleClient:
		return DTLSRoleClient
	default:
	}

	// Remote was auto and no explicit role was configured via SettingEngine
	if t.iceTransport.Role() == ICERoleControlling {
		return DTLSRoleServer
	}

	return defaultDtlsRoleAnswer
}

// Start DTLS transport negotiation with the parameters of the remote DTLS transport.
func (t *DTLSTransport) Start(remoteParameters DTLSParameters) error {
	return t.start(remoteParameters, DTLSTransportStateNew, t.api.settingEngine.dtls.connectContextMaker)
}

// StartContext starts DTLS negotiation. Canceling ctx interrupts the handshake.
//
//nolint:contextcheck
func (t *DTLSTransport) StartContext(ctx context.Context, remoteParameters DTLSParameters) error {
	return t.start(remoteParameters, DTLSTransportStateNew, func() (context.Context, func()) { return ctx, nil })
}

//nolint:cyclop
func (t *DTLSTransport) start(
	remoteParameters DTLSParameters, previousState DTLSTransportState, newContext func() (context.Context, func()),
) error {
	t.lock.Lock()
	if err := t.ensureICEConn(); err != nil {
		t.lock.Unlock()

		return err
	}
	if t.state != previousState {
		state := t.state
		t.lock.Unlock()

		return &rtcerr.InvalidStateError{Err: fmt.Errorf("%w: %s", errInvalidDTLSStart, state)}
	}
	if t.srtpEndpoint == nil {
		t.srtpEndpoint = t.iceTransport.newEndpoint(iceEndpointSRTP)
		t.srtcpEndpoint = t.iceTransport.newEndpoint(iceEndpointSRTCP)
	}
	t.remoteParameters, t.remoteCertificate, t.remoteCertificates = remoteParameters, nil, nil
	t.remoteCertificateStats = nil
	t.setLocalCertificateStats()
	conn, cert, role := t.conn, t.certificates[0], t.roleLocked()
	t.state = DTLSTransportStateConnecting
	t.lock.Unlock()

	t.onStateChange(DTLSTransportStateConnecting)
	if t.State() != DTLSTransportStateConnecting {
		return io.ErrClosedPipe
	}

	ctx := context.Background()
	if newContext != nil {
		var cancel func()
		ctx, cancel = newContext()
		if cancel != nil {
			defer cancel()
		}
	}
	if conn != nil {
		if err := conn.Pause(); err != nil {
			return t.failStart(err)
		}
	}
	dtlsConn, err := t.connectDTLS(ctx, role, t.dtlsSharedOptions(tls.Certificate{
		Certificate: [][]byte{cert.x509Cert.Raw}, PrivateKey: cert.privateKey,
	}))
	if err != nil {
		return t.failStart(err)
	}

	t.lock.Lock()
	if t.state != DTLSTransportStateConnecting {
		state := t.state
		t.lock.Unlock()
		_ = dtlsConn.Close()

		return &rtcerr.InvalidStateError{Err: fmt.Errorf("%w: %s", errInvalidDTLSStart, state)}
	}
	if conn == nil {
		startFinished, cancel := context.WithCancel(context.WithoutCancel(ctx))
		defer cancel()
		conn = detacheddtls.New(detacheddtls.Config{
			WriteDatagram:      t.iceTransport.write,
			SetDatagramHandler: t.iceTransport.setDTLSHandler,
			TransportClosed:    t.iceTransport.readLoopFinished(),
			NetConn: netconn.Config{
				LocalAddr:        t.iceTransport.localAddr,
				RemoteAddr:       t.iceTransport.remoteAddr,
				SetWriteDeadline: t.iceTransport.setWriteDeadline,
			},
			OnClose: func(err error) {
				go func() {
					<-startFinished.Done()
					t.lock.Lock()
					if t.state != DTLSTransportStateConnected || t.conn != conn {
						t.lock.Unlock()

						return
					}
					state := DTLSTransportStateClosed
					if err != nil && !errors.Is(err, dtls.ErrConnClosed) && !errors.Is(err, io.EOF) {
						state = DTLSTransportStateFailed
					}
					t.state = state
					t.lock.Unlock()

					t.onStateChange(state)
				}()
			},
		})
		t.conn = conn
	}
	t.dtlsConn = dtlsConn
	t.lock.Unlock()

	err = conn.Start(ctx, dtlsConn)
	if err == nil {
		err = t.completeStart(dtlsConn)
	}
	if err != nil {
		return t.failStart(err)
	}

	return nil
}

func (t *DTLSTransport) dtlsSharedOptions(certificate tls.Certificate) []dtls.Option {
	retransmissionInterval := t.api.settingEngine.dtls.retransmissionInterval
	if retransmissionInterval <= 0 {
		// RFC 9147 recommends 400 ms for DTLS-SRTP: https://www.rfc-editor.org/rfc/rfc9147.html#section-5.8.2
		retransmissionInterval = 400 * time.Millisecond
	}

	sharedOpts := []dtls.Option{
		dtls.WithFlightInterval(retransmissionInterval),
		dtls.WithMinVersion(cmp.Or(t.api.settingEngine.dtls.minVersion, protocol.Version1_2)),
		dtls.WithMaxVersion(cmp.Or(t.api.settingEngine.dtls.maxVersion, protocol.Version1_3)),
		dtls.WithCertificates(certificate),
		dtls.WithSRTPProtectionProfiles(t.srtpProtectionProfiles()...),
		dtls.WithExtendedMasterSecret(t.api.settingEngine.dtls.extendedMasterSecret),
		dtls.WithInsecureSkipVerify(!t.api.settingEngine.dtls.disableInsecureSkipVerify),
		dtls.WithLoggerFactory(t.api.settingEngine.LoggerFactory),
		dtls.WithVerifyPeerCertificate(t.verifyPeerCertificateFunc()),
	}

	if t.api.settingEngine.dtls.customCipherSuites != nil {
		sharedOpts = append(
			sharedOpts,
			dtls.WithCustomCipherSuites(t.api.settingEngine.dtls.customCipherSuites),
		)
	}

	if t.api.settingEngine.replayProtection.DTLS != nil {
		sharedOpts = append(
			sharedOpts,
			dtls.WithReplayProtectionWindow(int(*t.api.settingEngine.replayProtection.DTLS)), //nolint:gosec // G115
		)
	}

	if t.api.settingEngine.dtls.cipherSuites != nil {
		sharedOpts = append(
			sharedOpts,
			dtls.WithCipherSuites(t.api.settingEngine.dtls.cipherSuites...),
		)
	}

	if len(t.api.settingEngine.dtls.ellipticCurves) > 0 {
		sharedOpts = append(
			sharedOpts,
			dtls.WithEllipticCurves(t.api.settingEngine.dtls.ellipticCurves...),
		)
	}

	if t.api.settingEngine.dtls.rootCAs != nil {
		sharedOpts = append(sharedOpts, dtls.WithRootCAs(t.api.settingEngine.dtls.rootCAs))
	}

	if t.api.settingEngine.dtls.keyLogWriter != nil {
		sharedOpts = append(sharedOpts, dtls.WithKeyLogWriter(t.api.settingEngine.dtls.keyLogWriter))
	}

	if len(t.api.settingEngine.dtls.supportedProtocols) > 0 {
		sharedOpts = append(
			sharedOpts,
			dtls.WithSupportedProtocols(t.api.settingEngine.dtls.supportedProtocols...),
		)
	}

	return sharedOpts
}

func (t *DTLSTransport) srtpProtectionProfiles() []dtls.SRTPProtectionProfile {
	if len(t.api.settingEngine.srtpProtectionProfiles) > 0 {
		return t.api.settingEngine.srtpProtectionProfiles
	}

	return defaultSrtpProtectionProfiles()
}

func (t *DTLSTransport) verifyPeerCertificateFunc() func([][]byte, [][]*x509.Certificate) error {
	return func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
		if len(rawCerts) == 0 {
			return errNoRemoteCertificate
		}

		t.lock.Lock()
		defer t.lock.Unlock()

		if t.api.settingEngine.disableCertificateFingerprintVerification {
			t.remoteCertificate, t.remoteCertificates = rawCerts[0], rawCerts

			return nil
		}

		parsedRemoteCert, err := x509.ParseCertificate(rawCerts[0])
		if err != nil {
			return err
		}
		if err = t.validateFingerPrint(parsedRemoteCert); err != nil {
			return err
		}
		t.remoteCertificate, t.remoteCertificates = rawCerts[0], rawCerts

		return nil
	}
}

func (t *DTLSTransport) connectDTLS(
	ctx context.Context, role DTLSRole, opts []dtls.Option,
) (*dtls.DetachedConn, error) {
	for {
		if t.State() == DTLSTransportStateClosed || t.iceTransport.State() == ICETransportStateClosed ||
			t.iceTransport.State() == ICETransportStateFailed {
			return nil, io.ErrClosedPipe
		}
		if addr := t.iceTransport.remoteAddr(); addr != nil {
			if role == DTLSRoleClient {
				return dtls.DetachedClient(addr, t.toDTLSClientOptions(opts)...)
			}

			return dtls.DetachedServer(addr, t.toDTLSServerOptions(opts)...)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-t.iceTransport.connectionChanged:
		}
	}
}

func (t *DTLSTransport) toDTLSServerOptions(sharedOpts []dtls.Option) []dtls.ServerOption {
	serverOpts := make([]dtls.ServerOption, 0, len(sharedOpts)+5)
	for _, opt := range sharedOpts {
		serverOpts = append(serverOpts, opt)
	}

	clientAuth := dtls.RequireAnyClientCert
	if t.api.settingEngine.dtls.clientAuth != nil {
		clientAuth = *t.api.settingEngine.dtls.clientAuth
	}

	// The HelloVerifyRequest cookie exchange only validates the remote
	// address, which the ICE connectivity checks have already done when
	// using a full ICE agent, so it is skipped by default in that case.
	skipHelloVerify := !t.api.settingEngine.candidates.ICELite
	if skip := t.api.settingEngine.dtls.insecureSkipHelloVerify; skip != nil {
		skipHelloVerify = *skip
	}

	serverOpts = append(serverOpts,
		dtls.WithClientAuth(clientAuth),
		dtls.WithClientCAs(t.api.settingEngine.dtls.clientCAs),
		dtls.WithInsecureSkipVerifyHello(skipHelloVerify),
	)

	if t.api.settingEngine.dtls.serverHelloMessageHook != nil {
		serverOpts = append(
			serverOpts,
			dtls.WithServerHelloMessageHook(t.api.settingEngine.dtls.serverHelloMessageHook),
		)
	}

	if t.api.settingEngine.dtls.certificateRequestMessageHook != nil {
		serverOpts = append(
			serverOpts,
			dtls.WithCertificateRequestMessageHook(t.api.settingEngine.dtls.certificateRequestMessageHook),
		)
	}

	return serverOpts
}

func (t *DTLSTransport) toDTLSClientOptions(sharedOpts []dtls.Option) []dtls.ClientOption {
	clientOpts := make([]dtls.ClientOption, 0, len(sharedOpts)+1)
	for _, opt := range sharedOpts {
		clientOpts = append(clientOpts, opt)
	}

	if t.api.settingEngine.dtls.clientHelloMessageHook != nil {
		clientOpts = append(
			clientOpts,
			dtls.WithClientHelloMessageHook(t.api.settingEngine.dtls.clientHelloMessageHook),
		)
	}

	return clientOpts
}

func (t *DTLSTransport) completeStart(dtlsConn *dtls.DetachedConn) error {
	srtpProtectionProfile, err := srtpProtectionProfileFromDTLSConn(dtlsConn)

	t.lock.Lock()
	if t.state != DTLSTransportStateConnecting {
		t.lock.Unlock()

		return io.ErrClosedPipe
	}
	connState, ok := dtlsConn.ConnectionState()
	if !ok { // never fire in practice.
		t.lock.Unlock()

		return fmt.Errorf("%w: Failed to get DTLS ConnectionState", errDtlsKeyExtractionFailed)
	}
	t.tlsVersion = fmt.Sprintf("%04X", connState.NegotiatedVersion())
	t.tlsGroup = uint16(connState.NegotiatedGroup())
	t.dtlsCipher = connState.CipherSuiteID.String()
	t.srtpCipher = ""
	if err == nil && len(t.remoteCertificate) == 0 {
		err = errNoRemoteCertificate
	}
	if err != nil {
		t.lock.Unlock()

		return err
	}
	t.srtpProtectionProfile = srtpProtectionProfile
	t.srtpCipher = srtpProtectionProfile.String()
	// Start media sessions only when needed, and refresh their keys on DTLS restart.
	t.srtpCanStart = true
	if t.srtpWanted {
		if err = t.startSRTP(&connState); err != nil {
			t.lock.Unlock()

			return err
		}
	}
	t.setRemoteCertificateStats()
	t.state = DTLSTransportStateConnected
	t.lock.Unlock()
	t.onStateChange(DTLSTransportStateConnected)

	return nil
}

// setLocalCertificateStats requires the caller holds the lock.
func (t *DTLSTransport) setLocalCertificateStats() {
	t.localCertificateStats, _ = newCertificateStats(t.certificates[0].x509Cert)
}

// setRemoteCertificateStats requires the caller holds the lock.
func (t *DTLSTransport) setRemoteCertificateStats() {
	issuerID := ""
	for _, der := range slices.Backward(t.remoteCertificates) {
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			continue
		}
		remoteStats, err := newCertificateStats(cert)
		if err != nil {
			continue
		}
		remoteStats.IssuerCertificateID = issuerID
		issuerID = remoteStats.ID
		t.remoteCertificateStats = append(t.remoteCertificateStats, remoteStats)
	}
	slices.Reverse(t.remoteCertificateStats)
}

func (t *DTLSTransport) failStart(err error) error {
	t.lock.Lock()
	conn := t.conn
	t.conn, t.dtlsConn = nil, nil
	notify := t.state != DTLSTransportStateClosed
	if notify {
		t.state = DTLSTransportStateFailed
	}
	t.lock.Unlock()
	if notify {
		t.onStateChange(DTLSTransportStateFailed)
	}
	if conn != nil {
		_ = conn.Close()
	}

	return err
}

func srtpProtectionProfileFromDTLSConn(dtlsConn *dtls.DetachedConn) (srtp.ProtectionProfile, error) {
	srtpProfile, ok := dtlsConn.SelectedSRTPProtectionProfile()
	if !ok {
		return 0, ErrNoSRTPProtectionProfile
	}

	return srtpProtectionProfileFromDTLS(srtpProfile)
}

func srtpProtectionProfileFromDTLS(srtpProfile dtls.SRTPProtectionProfile) (srtp.ProtectionProfile, error) {
	switch srtpProfile {
	case dtls.SRTP_AEAD_AES_128_GCM:
		return srtp.ProtectionProfileAeadAes128Gcm, nil
	case dtls.SRTP_AEAD_AES_256_GCM:
		return srtp.ProtectionProfileAeadAes256Gcm, nil
	case dtls.SRTP_AES128_CM_HMAC_SHA1_80:
		return srtp.ProtectionProfileAes128CmHmacSha1_80, nil
	case dtls.SRTP_NULL_HMAC_SHA1_80:
		return srtp.ProtectionProfileNullHmacSha1_80, nil
	default:
		return 0, ErrNoSRTPProtectionProfile
	}
}

// Stop stops and closes the DTLSTransport object.
func (t *DTLSTransport) Stop() error {
	t.lock.Lock()
	conn := t.conn
	simulcastStreams := t.simulcastStreams
	t.simulcastStreams = nil
	t.pendingRTCPAliases = nil
	notify := t.state != DTLSTransportStateClosed
	t.state = DTLSTransportStateClosed
	t.lock.Unlock()
	if t.iceTransport != nil {
		t.iceTransport.notifyConnectionChanged()
	}

	// Try closing everything and collect the errors
	var closeErrs []error

	if srtpSession, err := t.getSRTPSession(); err == nil && srtpSession != nil {
		closeErrs = append(closeErrs, srtpSession.Close())
	}

	if srtcpSession, err := t.getSRTCPSession(); err == nil && srtcpSession != nil {
		closeErrs = append(closeErrs, srtcpSession.Close())
	}

	for i := range simulcastStreams {
		closeErrs = append(closeErrs, simulcastStreams[i].srtp.Close())
		closeErrs = append(closeErrs, simulcastStreams[i].srtcp.Close())
	}

	if conn != nil {
		// dtls connection may be closed on sctp close.
		if err := conn.Close(); !errors.Is(err, dtls.ErrConnClosed) {
			closeErrs = append(closeErrs, err)
		}
	}
	if notify {
		t.onStateChange(DTLSTransportStateClosed)
	}

	return errors.Join(closeErrs...)
}

func (t *DTLSTransport) validateFingerPrint(remoteCert *x509.Certificate) error {
	for _, fp := range t.remoteParameters.Fingerprints {
		hashAlgo, err := fingerprint.HashFromString(fp.Algorithm)
		if err != nil {
			return err
		}

		remoteValue, err := fingerprint.Fingerprint(remoteCert, hashAlgo)
		if err != nil {
			return err
		}

		if strings.EqualFold(remoteValue, fp.Value) {
			return nil
		}
	}

	return errNoMatchingCertificateFingerprint
}

func (t *DTLSTransport) ensureICEConn() error {
	if t.iceTransport == nil {
		return errICEConnectionNotStarted
	}

	return nil
}

// storeSimulcastStream keeps the streams so that Stop can close them.
// It returns false if the transport has already stopped.
func (t *DTLSTransport) storeSimulcastStream(
	srtpReadStream *srtp.ReadStreamSRTP,
	srtcpReadStream *srtp.ReadStreamSRTCP,
) bool {
	t.lock.Lock()
	defer t.lock.Unlock()

	if t.state == DTLSTransportStateClosed {
		return false
	}

	t.simulcastStreams = append(t.simulcastStreams, simulcastStreamPair{srtpReadStream, srtcpReadStream})

	return true
}

// removeSimulcastStream forgets the streams after the RTPReceiver that used them has closed them.
func (t *DTLSTransport) removeSimulcastStream(srtpReadStream *srtp.ReadStreamSRTP) {
	t.lock.Lock()
	defer t.lock.Unlock()

	t.simulcastStreams = slices.DeleteFunc(t.simulcastStreams, func(pair simulcastStreamPair) bool {
		return pair.srtp == srtpReadStream
	})
}

func (t *DTLSTransport) streamsForSSRC(
	ssrc SSRC,
	streamInfo *interceptor.StreamInfo,
) (*streamsForSSRCResult, error) {
	if err := t.wantSRTP(); err != nil {
		return nil, err
	}
	srtpSession, err := t.getSRTPSession()
	if err != nil {
		return nil, err
	}

	rtpReadStream, err := srtpSession.OpenReadStream(uint32(ssrc))
	if err != nil {
		return nil, err
	}

	srtcpSession, err := t.getSRTCPSession()
	if err != nil {
		return nil, err
	}

	rtcpReadStream, err := srtcpSession.OpenReadStream(uint32(ssrc))
	if err != nil {
		return nil, err
	}

	rtpReader := &srtpRTPReader{readStream: rtpReadStream}
	rtpReader.processor = t.api.interceptor.BindRemoteStream(streamInfo, rtpReader)
	// The default interceptors use the input map only during Process.
	// Keep nil input for custom registries and unwrapped ORTC readers.
	if t.api.defaultInterceptors && !streamInfo.Repair && rtpReader.processor != rtpReader {
		rtpReader.input = make(interceptor.Attributes)
	}

	rtcpInterceptor := t.api.interceptor.BindRTCPReader(interceptor.RTCPReaderFunc(
		func(in []byte, a interceptor.Attributes) (n int, attributes interceptor.Attributes, err error) {
			n, err = rtcpReadStream.Read(in)

			return n, a, err
		}),
	)

	return &streamsForSSRCResult{
		rtpInterceptor:  rtpReader,
		rtcpReadStream:  rtcpReadStream,
		rtcpInterceptor: rtcpInterceptor,
	}, nil
}

func (t *DTLSTransport) getLocalCryptexMode() srtp.CryptexMode {
	t.lock.RLock()
	defer t.lock.RUnlock()

	return t.localCryptexMode
}

func (t *DTLSTransport) setLocalCryptexMode(mode srtp.CryptexMode) {
	t.lock.Lock()
	defer t.lock.Unlock()

	t.localCryptexMode = mode
}

func (t *DTLSTransport) getRemoteCryptexMode() srtp.CryptexMode {
	t.lock.RLock()
	defer t.lock.RUnlock()

	return t.remoteCryptexMode
}

func (t *DTLSTransport) setRemoteCryptexMode(mode srtp.CryptexMode) {
	t.lock.Lock()
	defer t.lock.Unlock()

	t.remoteCryptexMode = mode
}

// updateCryptexModes applies localMode/remoteMode to the respective direction of the
// already-started SRTP session, if any, and updates the bookkeeping used by
// getLocalCryptexMode/getRemoteCryptexMode. SRTCP is unaffected by Cryptex mode and is not updated.
func (t *DTLSTransport) updateCryptexModes(localMode, remoteMode srtp.CryptexMode) error {
	t.lock.Lock()
	defer t.lock.Unlock()

	srtpSession, err := t.getSRTPSession()
	sessionStarted := err == nil && srtpSession != nil

	if localMode != t.localCryptexMode {
		if sessionStarted {
			if err := srtpSession.UpdateLocalOptions(srtp.Cryptex(localMode)); err != nil {
				return err
			}
		}
		t.localCryptexMode = localMode
	}

	if remoteMode != t.remoteCryptexMode {
		if sessionStarted {
			if err := srtpSession.UpdateRemoteOptions(srtp.Cryptex(remoteMode)); err != nil {
				return err
			}
		}
		t.remoteCryptexMode = remoteMode
	}

	return nil
}

// rtpHeaderEncryptionNegotiated reports if RFC 9335 RTP Header Extension Encryption ("Cryptex")
// has been negotiated and is enabled for this transceiver.
func (t *DTLSTransport) rtpHeaderEncryptionNegotiated() bool {
	t.lock.RLock()
	defer t.lock.RUnlock()

	return t.localCryptexMode == srtp.CryptexModeEnabled || t.localCryptexMode == srtp.CryptexModeRequired
}

// Stats reports statistics for the DTLSTransport and its underlying ICETransport.
func (t *DTLSTransport) Stats() TransportStats {
	stats, _ := t.stats()

	return stats
}

func (t *DTLSTransport) stats() (TransportStats, []CertificateStats) {
	t.lock.RLock()
	stats := TransportStats{
		Timestamp:  statsTimestampNow(),
		Type:       StatsTypeTransport,
		ID:         t.statsID,
		DTLSState:  t.state,
		TLSVersion: t.tlsVersion,
		TLSGroup:   t.tlsGroup,
		DTLSCipher: t.dtlsCipher,
		SRTPCipher: t.srtpCipher,
	}
	var certificateStats []CertificateStats
	if t.localCertificateStats.ID != "" {
		stats.LocalCertificateID = t.localCertificateStats.ID
		certificateStats = append(certificateStats, t.localCertificateStats)
	}
	if len(t.remoteCertificateStats) > 0 {
		stats.RemoteCertificateID = t.remoteCertificateStats[0].ID
		certificateStats = append(certificateStats, t.remoteCertificateStats...)
	}
	iceTransport := t.iceTransport
	t.lock.RUnlock()

	for i := range certificateStats {
		certificateStats[i].Timestamp = stats.Timestamp
	}

	if iceTransport != nil {
		stats.ICERole = iceTransport.Role()
		stats.ICEState = iceTransport.State()
		stats.BytesSent, stats.BytesReceived = iceTransport.byteCounts()
		if pair, err := iceTransport.GetSelectedCandidatePair(); err == nil && pair != nil {
			stats.SelectedCandidatePairID = pair.statsID
		}
	}

	return stats, certificateStats
}

func (t *DTLSTransport) collectStats(collector *statsReportCollector) {
	collector.Collecting()
	stats, certificateStats := t.stats()
	collector.Collect(stats.ID, stats)

	for _, certStats := range certificateStats {
		collector.Collecting()
		collector.Collect(certStats.ID, certStats)
	}
}
