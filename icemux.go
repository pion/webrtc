// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

package webrtc

import (
	"io"
	"net"
	"time"

	"github.com/pion/ice/v5"
	"github.com/pion/logging"
	"github.com/pion/stun/v5"
)

// ICETCPMux multiplexes ICE connections over a shared TCP listener.
type ICETCPMux interface {
	io.Closer
	GetConnByUfrag(ufrag string, isIPv6 bool, local net.IP) (net.PacketConn, error)
	RemoveConnByUfrag(ufrag string)
}

// ICEUDPMux multiplexes ICE connections over shared UDP sockets.
type ICEUDPMux interface {
	io.Closer
	GetConn(ufrag string, addr net.Addr) (net.PacketConn, error)
	RemoveConnByUfrag(ufrag string)
	GetListenAddresses() []net.Addr
}

// ICEUniversalUDPMux multiplexes ICE connections and the STUN/TURN traffic used
// to gather server reflexive and relay candidates over shared UDP sockets.
type ICEUniversalUDPMux interface {
	ICEUDPMux
	GetXORMappedAddr(stunAddr net.Addr, deadline time.Duration) (*stun.XORMappedAddress, error)
	GetRelayedAddr(turnAddr net.Addr, deadline time.Duration) (*net.Addr, error)
	GetConnForURL(ufrag string, url string, addr net.Addr) (net.PacketConn, error)
}

// NewICETCPMux creates a new instance of ice.TCPMuxDefault. It enables use of
// passive ICE TCP candidates.
func NewICETCPMux(logger logging.LeveledLogger, listener net.Listener, readBufferSize int) (ICETCPMux, error) {
	return ice.NewTCPMuxDefault(ice.TCPMuxParams{
		Listener:        listener,
		Logger:          logger,
		ReadBufferSize:  readBufferSize,
		WriteBufferSize: 4 * 1024 * 1024, // 4 MB recommended by pion/ice.
	})
}

// NewICEUDPMux creates a new instance of ice.UDPMuxDefault. It allows many PeerConnections to be served
// by a single UDP Port.
func NewICEUDPMux(logger logging.LeveledLogger, udpConn net.PacketConn) (ICEUDPMux, error) {
	return ice.NewUDPMuxDefault(ice.UDPMuxParams{
		UDPConn: udpConn,
		Logger:  logger,
	})
}

// NewICEUniversalUDPMux creates a new instance of ice.UniversalUDPMuxDefault. It allows many PeerConnections
// with host and server reflexive candidates to be served by a single UDP port. Pass the
// returned mux to both SettingEngine.SetICEUDPMux and SettingEngine.SetICEUDPMuxSrflx to also
// multiplex the STUN traffic used for server reflexive candidate gathering.
//
// xorMappedAddrCacheTTL controls how long a discovered server reflexive (XOR-mapped) address is
// cached before another STUN binding request is issued.
func NewICEUniversalUDPMux(
	logger logging.LeveledLogger,
	udpConn net.PacketConn,
	xorMappedAddrCacheTTL time.Duration,
) (ICEUniversalUDPMux, error) {
	return ice.NewUniversalUDPMuxDefault(ice.UniversalUDPMuxParams{
		Logger:                logger,
		UDPConn:               udpConn,
		XORMappedAddrCacheTTL: xorMappedAddrCacheTTL,
	})
}
