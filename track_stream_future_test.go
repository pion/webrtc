// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

//go:build !js

package webrtc

import (
	"context"
	"io"
	"net"
	"testing"
	"time"

	"github.com/pion/logging"
	"github.com/pion/rtp"
	"github.com/pion/srtp/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTSFReadyButNoSessions(t *testing.T) *trackStreamFuture {
	t.Helper()
	ready, cancel := context.WithCancel(t.Context())
	cancel()

	return &trackStreamFuture{transport: &DTLSTransport{}, ready: ready.Done()}
}

func TestTrackStreamFuture_Errors_WhenStopCalled(t *testing.T) {
	stopped, stop := context.WithCancel(t.Context())
	future := &trackStreamFuture{transport: &DTLSTransport{}, stopped: stopped.Done(), stopErr: io.ErrClosedPipe}

	// Writes before SRTP is ready must return without blocking.
	n, err := future.WriteRTP(&rtp.Header{}, []byte("x"))
	assert.Zero(t, n)
	assert.NoError(t, err)

	stop()
	n, err = future.WriteRTP(&rtp.Header{}, []byte("x"))
	assert.Zero(t, n)
	assert.ErrorIs(t, err, io.ErrClosedPipe)

	buf := make([]byte, 1)
	n, err = future.Read(buf)
	assert.Zero(t, n)
	assert.ErrorIs(t, err, io.ErrClosedPipe)

	err = future.SetReadDeadline(time.Now())
	assert.ErrorIs(t, err, io.ErrClosedPipe)
}

func TestTrackStreamFuture_Errors_WhenClosedFlagSet(t *testing.T) {
	future := newTSFReadyButNoSessions(t)
	future.closed = true

	_, err := future.WriteRTP(&rtp.Header{}, nil)
	assert.ErrorIs(t, err, io.ErrClosedPipe)

	_, err = future.Read(make([]byte, 1))
	assert.ErrorIs(t, err, io.ErrClosedPipe)

	err = future.SetReadDeadline(time.Now())
	assert.ErrorIs(t, err, io.ErrClosedPipe)
}

func TestTrackStreamFuture_Errors_WhenSessionsUnavailable(t *testing.T) {
	future := newTSFReadyButNoSessions(t)

	n, err := future.WriteRTP(&rtp.Header{}, nil)
	assert.Zero(t, n)
	require.Error(t, err)

	n, err = future.Read(make([]byte, 1))
	assert.Zero(t, n)
	require.Error(t, err)

	err = future.SetReadDeadline(time.Now())
	require.Error(t, err)
}

func TestTrackStreamFuture_Close_AlreadyClosed(t *testing.T) {
	s := &trackStreamFuture{
		closed: true,
	}
	s.rtcpReadStream.Store(&srtp.ReadStreamSRTCP{})

	err := s.Close()
	assert.NoError(t, err, "Close on an already-closed trackStreamFuture should return nil")
}

func TestTrackStreamFuture_OpensPrimaryWhenRTXAliasTaken(t *testing.T) {
	key, salt := make([]byte, 16), make([]byte, 14)
	local, remote := net.Pipe()
	session, err := srtp.NewSessionSRTCP(local, &srtp.Config{
		Profile: srtp.ProtectionProfileAes128CmHmacSha1_80,
		Keys: srtp.SessionKeys{
			LocalMasterKey: key, LocalMasterSalt: salt, RemoteMasterKey: key, RemoteMasterSalt: salt,
		},
	})
	require.NoError(t, err)
	defer func() {
		assert.NoError(t, remote.Close())
		assert.NoError(t, session.Close())
	}()

	taken, err := session.OpenReadStream(2222)
	require.NoError(t, err)

	future := &trackStreamFuture{
		ssrc:      1111,
		rtxSSRC:   2222,
		transport: &DTLSTransport{log: logging.NewDefaultLoggerFactory().NewLogger("test")},
	}
	stream, err := future.openRTCPReadStream(session)
	require.NoError(t, err)
	assert.Equal(t, uint32(1111), stream.GetSSRC())
	assert.NotSame(t, taken, stream)

	reopened, err := session.OpenReadStream(2222)
	require.NoError(t, err)
	assert.Same(t, taken, reopened)
}
