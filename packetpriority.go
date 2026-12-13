// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

//go:build !js

package webrtc

import (
	"encoding/binary"
	"sync"
	"sync/atomic"

	"github.com/pion/webrtc/v4/internal/mux"
)

// packetPriority belongs to one PeerConnection, even when several share the same API.
type packetPriority struct {
	enabled atomic.Bool
	mu      sync.RWMutex
	media   map[SSRC]byte
	data    byte
}

// RFC 8837, Table 1. Use interactive video and the lowest drop precedence in each class.
func (p PriorityType) dscp(kind RTPCodecType) byte {
	// Columns are unspecified, very-low, low, medium and high.
	switch kind {
	case RTPCodecTypeAudio:
		return [...]byte{0, 1, 0, 46, 46}[p] // EF
	case RTPCodecTypeVideo:
		return [...]byte{0, 1, 0, 36, 34}[p] // AF42, AF41
	default:
		return [...]byte{0, 1, 0, 10, 18}[p] // AF11, AF21
	}
}

func (p *packetPriority) setDataChannels(channels []*DataChannel) {
	var highest PriorityType
	for _, channel := range channels {
		if channel.ReadyState() == DataChannelStateConnecting {
			highest = max(highest, channel.Priority())
		}
	}

	p.mu.Lock()
	p.data = highest.dscp(RTPCodecTypeUnknown)
	p.mu.Unlock()
}

func (p *packetPriority) register(sender *RTPSender) {
	if !p.enabled.Load() {
		return
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.media == nil {
		p.media = make(map[SSRC]byte)
	}
	for _, track := range sender.trackEncodings {
		dscp := track.networkPriority.orDefault(sender.priority).dscp(sender.kind)
		p.media[track.ssrc] = dscp
		if track.ssrcRTX != 0 {
			p.media[track.ssrcRTX] = dscp
		}
		if track.ssrcFEC != 0 {
			p.media[track.ssrcFEC] = dscp
		}
	}
}

func (p *packetPriority) unregister(sender *RTPSender) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, track := range sender.trackEncodings {
		delete(p.media, track.ssrc)
		delete(p.media, track.ssrcRTX)
		delete(p.media, track.ssrcFEC)
	}
}

// SRTP and SRTCP leave the sender SSRC in the clear. Keep ICE and DTLS handshakes unmarked.
func (p *packetPriority) lookup(packet []byte) byte {
	if len(packet) < 8 {
		return 0
	}

	p.mu.RLock()
	defer p.mu.RUnlock()

	if mux.MatchSRTCP(packet) {
		return p.media[SSRC(binary.BigEndian.Uint32(packet[4:8]))]
	}
	if len(packet) < 12 {
		return 0
	}
	if mux.MatchSRTP(packet) {
		return p.media[SSRC(binary.BigEndian.Uint32(packet[8:12]))]
	}
	if len(packet) >= 13 && packet[0] == 23 { // DTLS application data
		return p.data
	}

	return 0
}
