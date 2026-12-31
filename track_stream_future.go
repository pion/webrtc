// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

//go:build !js

package webrtc

import (
	"io"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/srtp/v4"
	"github.com/pion/transport/v5/deadline"
)

// trackStreamFuture waits for a track's streams to become available.
// Senders wait for SRTP; receivers wait for RID binding.
type trackStreamFuture struct {
	ssrc, rtxSSRC  SSRC
	transport      *DTLSTransport
	ready, stopped <-chan struct{}
	stopErr        error
	rtcpReadStream atomic.Pointer[srtp.ReadStreamSRTCP]
	rtpWriteStream atomic.Pointer[srtp.WriteStreamSRTP]
	mu             sync.Mutex
	closed         bool
}

// wait blocks until ready, stopped, or the read deadline expires.
// A nil future is already ready; a nil deadline waits indefinitely.
func (s *trackStreamFuture) wait(readDeadline *deadline.Deadline) error {
	if s == nil {
		return nil
	}

	// Once ready, the underlying stream handles deadlines.
	select {
	case <-s.ready:
	default:
		var expired <-chan struct{}
		if readDeadline != nil {
			expired = readDeadline.Context().Done()
		}
		select {
		case <-s.stopped:
			return s.stopErr
		case <-expired:
			return os.ErrDeadlineExceeded
		case <-s.ready:
		}
	}

	select {
	case <-s.stopped:
		return s.stopErr
	default:
		return nil
	}
}

func (s *trackStreamFuture) init(returnWhenNoSRTP bool) error { //nolint:cyclop
	// Sending needs SRTP even when no SDP negotiation starts it (the ORTC path).
	if err := s.transport.wantSRTP(); err != nil {
		return err
	}
	if returnWhenNoSRTP {
		select {
		case <-s.stopped:
			return io.ErrClosedPipe
		case <-s.ready:
		default:
			return nil
		}
	} else if err := s.wait(nil); err != nil {
		return err
	}

	return s.open()
}

func (s *trackStreamFuture) open() error {
	s.mu.Lock()
	closed, rtx := s.closed, s.rtxSSRC
	s.mu.Unlock()
	if closed {
		return io.ErrClosedPipe
	}
	if s.rtcpReadStream.Load() != nil {
		return nil
	}

	srtpSession, err := s.transport.getSRTPSession()
	if err != nil {
		return err
	}

	rtpWriteStream, err := srtpSession.OpenWriteStream()
	if err != nil {
		return err
	}

	srtcpSession, err := s.transport.getSRTCPSession()
	if err != nil {
		return err
	}

	// OpenReadStream can call BufferFactory, which may remove this sender.
	rtcpReadStream, err := s.openRTCPReadStream(srtcpSession, rtx)
	if err != nil {
		return err
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = rtcpReadStream.Close()

		return io.ErrClosedPipe
	}
	s.rtcpReadStream.Store(rtcpReadStream)
	s.rtpWriteStream.Store(rtpWriteStream)
	declinedRTX := rtx != 0 && s.rtxSSRC == 0
	s.mu.Unlock()

	// The answer may have declined RTX while OpenReadStream was running.
	if declinedRTX {
		rtcpReadStream.RemoveAlias(uint32(rtx))
	}

	return nil
}

func (s *trackStreamFuture) openRTCPReadStream(session *srtp.SessionSRTCP, rtx SSRC) (*srtp.ReadStreamSRTCP, error) {
	primary := uint32(s.ssrc)
	if rtx == 0 {
		return session.OpenReadStream(primary)
	}

	stream, err := session.OpenReadStream(primary, uint32(rtx))
	if err == nil {
		return stream, nil
	}

	// Keep primary feedback if another stream owns the RTX SSRC.
	stream, primaryErr := session.OpenReadStream(primary)
	if primaryErr == nil {
		s.transport.log.Warnf("Could not alias RTX SSRC %d to SSRC %d: %v", rtx, primary, err)
	}

	return stream, primaryErr
}

func (s *trackStreamFuture) disableRTX() func() {
	s.mu.Lock()
	rtx := s.rtxSSRC
	s.rtxSSRC = 0
	stream := s.rtcpReadStream.Load()
	s.mu.Unlock()
	s.transport.removePendingRTCPAlias(s)
	if stream == nil {
		return nil
	}

	return func() { stream.RemoveAlias(uint32(rtx)) }
}

func (s *trackStreamFuture) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()

		return nil
	}
	s.closed = true
	rtx := s.rtxSSRC
	s.mu.Unlock()

	if rtx != 0 {
		s.transport.removePendingRTCPAlias(s)
	}
	if value := s.rtcpReadStream.Load(); value != nil {
		return value.Close()
	}

	return nil
}

func (s *trackStreamFuture) Read(b []byte) (n int, err error) {
	if s.rtcpReadStream.Load() == nil {
		if err := s.init(false); err != nil {
			return 0, err
		}
	}

	return s.rtcpReadStream.Load().Read(b)
}

func (s *trackStreamFuture) SetReadDeadline(t time.Time) error {
	if s.rtcpReadStream.Load() == nil {
		if err := s.init(false); err != nil {
			return err
		}
	}

	return s.rtcpReadStream.Load().SetReadDeadline(t)
}

func (s *trackStreamFuture) WriteRTP(header *rtp.Header, payload []byte) (int, error) {
	if s.rtpWriteStream.Load() == nil {
		if err := s.init(true); err != nil || s.rtpWriteStream.Load() == nil {
			return 0, err
		}
	}

	return s.rtpWriteStream.Load().WriteRTP(header, payload)
}
