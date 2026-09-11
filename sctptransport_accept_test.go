// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

//go:build !js

package webrtc

import (
	"fmt"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/pion/datachannel"
	"github.com/pion/logging"
	"github.com/pion/sctp"
	"github.com/pion/transport/v5/test"
	"github.com/stretchr/testify/require"
)

const acceptReceiveBufferSize = 4096

type acceptTestPeer struct {
	client    *sctp.Association
	transport *SCTPTransport
	stuck     *sctp.Stream
	events    chan string
}

func newAcceptTestPeer(t *testing.T, pendingOpen bool, openTimeout time.Duration) *acceptTestPeer {
	t.Helper()

	clientConn, serverConn := net.Pipe()

	type result struct {
		assoc *sctp.Association
		err   error
	}
	serverRes := make(chan result, 1)
	go func() {
		assoc, err := sctp.ServerWithOptions(
			sctp.WithNetConn(serverConn), sctp.WithMaxReceiveBufferSize(acceptReceiveBufferSize),
		)
		serverRes <- result{assoc, err}
	}()
	client, err := sctp.ClientWithOptions(sctp.WithNetConn(clientConn))
	require.NoError(t, err)
	res := <-serverRes
	require.NoError(t, res.err)

	transport := NewAPI().NewSCTPTransport(nil)
	transport.sctpAssociation = res.assoc
	transport.state = SCTPTransportStateConnected
	t.Cleanup(func() {
		_ = client.Close()
		_ = transport.Stop()
		_ = clientConn.Close()
		_ = serverConn.Close()
	})

	peer := &acceptTestPeer{
		client:    client,
		transport: transport,
		events:    make(chan string, maxPendingDataChannelOpens+2),
	}
	transport.OnDataChannel(func(dc *DataChannel) { peer.events <- dc.Label() })
	transport.OnClose(func(error) { peer.events <- "closed" })
	if pendingOpen {
		// Wait for SCTP to queue stream 1, then consume its only message
		// without dequeuing the stream. AcceptStream will have no OPEN to read.
		stream, err := client.OpenStream(1, sctp.PayloadTypeWebRTCBinary)
		require.NoError(t, err)
		_, err = stream.Write([]byte{1})
		require.NoError(t, err)
		require.Eventually(t, func() bool { return stream.BufferedAmount() == 0 }, time.Second, time.Millisecond)
		incoming, err := res.assoc.OpenStream(1, sctp.PayloadTypeWebRTCBinary)
		require.NoError(t, err)
		require.NoError(t, incoming.SetReadDeadline(time.Now().Add(time.Second)))
		_, err = incoming.Read(make([]byte, 1))
		require.NoError(t, err)
		require.NoError(t, incoming.SetReadDeadline(time.Time{}))
		peer.stuck = stream
	}
	go transport.acceptDataChannels(res.assoc, openTimeout)
	if pendingOpen {
		peer.waitForStream(t, 1)
	}

	return peer
}

func (p *acceptTestPeer) waitForStream(t *testing.T, sid uint16) {
	t.Helper()
	require.Eventually(t, func() bool {
		p.transport.lock.RLock()
		defer p.transport.lock.RUnlock()

		return p.transport.dataChannelIDsUsed[sid].stream.Value() != nil
	}, time.Second, time.Millisecond)
}

func (p *acceptTestPeer) dial(t *testing.T, sid uint16) *sctp.Stream {
	t.Helper()

	stream, err := p.client.OpenStream(sid, sctp.PayloadTypeWebRTCBinary)
	require.NoError(t, err)
	_, err = datachannel.Client(stream, &datachannel.Config{
		ChannelType:   datachannel.ChannelTypeReliable,
		Label:         fmt.Sprintf("dc-%d", sid),
		LoggerFactory: logging.NewDefaultLoggerFactory(),
	})
	require.NoError(t, err)

	return stream
}

func (p *acceptTestPeer) expect(t *testing.T, timeout time.Duration, events ...string) {
	t.Helper()

	got := make([]string, 0, len(events))
	deadline := time.After(timeout)
	for range events {
		select {
		case event := <-p.events:
			got = append(got, event)
		case <-deadline:
			require.FailNowf(t, "missing callbacks", "got %v, want %v", got, events)
		}
	}
	require.ElementsMatch(t, events, got)
}

// waitForReset waits until the server resets the client's stream.
func waitForReset(t *testing.T, stream *sctp.Stream, timeout time.Duration) {
	t.Helper()

	require.NoError(t, stream.SetReadDeadline(time.Now().Add(timeout)))
	_, _, err := stream.ReadSCTP(make([]byte, 2048))
	require.NoError(t, stream.SetReadDeadline(time.Time{}))
	require.ErrorIs(t, err, io.EOF)
}

func TestSCTPTransportAcceptDataChannelsStuckOpen(t *testing.T) {
	const timeout = 2 * time.Second
	start := time.Now()
	peer := newAcceptTestPeer(t, true, timeout)
	peer.dial(t, 3)
	peer.dial(t, 5)
	peer.expect(t, time.Second, "dc-3", "dc-5")
	waitForReset(t, peer.stuck, 5*time.Second)
	require.GreaterOrEqual(t, time.Since(start), timeout)
	peer.dial(t, 7)
	peer.expect(t, time.Second, "dc-7")
}

func TestSCTPTransportAcceptDataChannelsStreamEOF(t *testing.T) {
	peer := newAcceptTestPeer(t, true, time.Minute)
	require.NoError(t, peer.stuck.Close())
	waitForReset(t, peer.stuck, time.Second)
	peer.dial(t, 3)
	peer.expect(t, time.Second, "dc-3")
}

func TestSCTPTransportAcceptDataChannelsInvalidOpenClearsDeadline(t *testing.T) {
	for name, ppi := range map[string]sctp.PayloadProtocolIdentifier{
		"MalformedOPEN":    sctp.PayloadTypeWebRTCDCEP,
		"UnexpectedBinary": sctp.PayloadTypeWebRTCBinary,
	} {
		t.Run(name, func(t *testing.T) {
			t.Cleanup(test.CheckRoutines(t))
			peer := newAcceptTestPeer(t, false, time.Minute)
			stream, err := peer.client.OpenStream(1, ppi)
			require.NoError(t, err)
			_, err = stream.WriteSCTP([]byte{0xff}, ppi)
			require.NoError(t, err)
			waitForReset(t, stream, time.Second)
			peer.dial(t, 3)
			peer.expect(t, time.Second, "dc-3")
		})
	}
}

func TestSCTPTransportAcceptDataChannelsCallbackOrder(t *testing.T) {
	for name, register := range map[string]func(*SCTPTransport, func(*DataChannel)){
		"OnDataChannel":       (*SCTPTransport).OnDataChannel,
		"OnDataChannelOpened": (*SCTPTransport).OnDataChannelOpened,
	} {
		t.Run(name, func(t *testing.T) {
			peer := newAcceptTestPeer(t, false, time.Second)
			peer.transport.OnDataChannel(nil)
			release := peer.pauseCallbacks(t, register)

			peer.dial(t, 1)
			peer.expect(t, time.Second, "dc-1")
			peer.dialAndWaitForAck(t, 3)
			require.NoError(t, peer.client.Close())
			select {
			case event := <-peer.events:
				require.FailNowf(t, "callbacks overlapped", "got %s while dc-1 was blocked", event)
			case <-time.After(200 * time.Millisecond):
			}

			release()
			peer.expect(t, time.Second, "dc-3")
			peer.expect(t, time.Second, "closed")
		})
	}
}

func (p *acceptTestPeer) dialAndWaitForAck(t *testing.T, sid uint16) *sctp.Stream {
	t.Helper()
	stream := p.dial(t, sid)
	require.NoError(t, stream.SetReadDeadline(time.Now().Add(time.Second)))
	ack := make([]byte, 16)
	n, ppi, err := stream.ReadSCTP(ack)
	require.NoError(t, err)
	require.NoError(t, stream.SetReadDeadline(time.Time{}))
	require.Equal(t, sctp.PayloadTypeWebRTCDCEP, ppi)
	require.Positive(t, n)
	require.Equal(t, byte(2), ack[0])

	return stream
}

func (p *acceptTestPeer) pauseCallbacks(t *testing.T, register func(*SCTPTransport, func(*DataChannel))) func() {
	t.Helper()
	resume := make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	t.Cleanup(release)
	register(p.transport, func(dc *DataChannel) {
		p.events <- dc.Label()
		<-resume
	})

	return release
}

func TestSCTPTransportAcceptDataChannelsBurst(t *testing.T) {
	t.Cleanup(test.CheckRoutines(t))
	peer := newAcceptTestPeer(t, false, time.Second)
	release := peer.pauseCallbacks(t, (*SCTPTransport).OnDataChannel)
	labels := make([]string, 0, maxPendingDataChannelOpens+1)
	for i := range uint16(maxPendingDataChannelOpens) {
		peer.dialAndWaitForAck(t, 2*i)
		labels = append(labels, fmt.Sprintf("dc-%d", 2*i))
	}
	// All workers are now waiting to deliver callbacks.
	const excessSID = 2 * maxPendingDataChannelOpens
	excess := peer.dial(t, excessSID)
	require.NoError(t, excess.SetReadDeadline(time.Now().Add(100*time.Millisecond)))
	_, _, err := excess.ReadSCTP(make([]byte, 16))
	require.ErrorIs(t, err, sctp.ErrReadDeadlineExceeded)

	release()
	peer.expect(t, 5*time.Second, append(labels, fmt.Sprintf("dc-%d", excessSID))...)
}

func TestSCTPTransportAcceptDataChannelsACKFailure(t *testing.T) {
	t.Cleanup(test.CheckRoutines(t))
	peer := newAcceptTestPeer(t, false, time.Minute)
	server := peer.transport.association()
	maxSize := server.MaxMessageSize()
	server.SetMaxMessageSize(1) // Too small for the four-byte DCEP ACK.
	waitForReset(t, peer.dial(t, 1), time.Second)
	server.SetMaxMessageSize(maxSize)
	peer.dial(t, 3)
	peer.expect(t, time.Second, "dc-3")
}

func TestSCTPTransportAcceptDataChannelsFullWindow(t *testing.T) {
	peer := newAcceptTestPeer(t, true, sctpDataChannelOpenTimeout)
	release := peer.pauseCallbacks(t, (*SCTPTransport).OnDataChannel)

	// Stream 1 is waiting for OPEN. Fill the window before stream 3 starts reading.
	writer := peer.dialAndWaitForAck(t, 3)
	peer.expect(t, time.Second, "dc-3")
	_, err := writer.Write(make([]byte, acceptReceiveBufferSize))
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		return peer.client.RWND() == 0 && writer.BufferedAmount() == 0
	}, 2*time.Second, time.Millisecond)

	// SCTP queues stream 5 but drops its OPEN until stream 3 drains the window.
	delayed := peer.dial(t, 5)
	peer.waitForStream(t, 5)
	require.Positive(t, delayed.BufferedAmount())
	release()
	peer.expect(t, 5*time.Second, "dc-5")
	peer.dial(t, 1)
	peer.expect(t, time.Second, "dc-1")
}
