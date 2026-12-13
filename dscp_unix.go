// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

//go:build linux || darwin

package webrtc

import (
	"encoding/binary"
	"net"

	"github.com/pion/transport/v5"
	"github.com/pion/transport/v5/stdnet"
	"golang.org/x/sys/unix"
)

// Only wrap sockets for explicit marking. ICE's raw UDP fast path (including
// receive-side ECN metadata) requires an unwrapped *net.UDPConn.
type priorityNet struct {
	*stdnet.Net
	priorities *packetPriority
}

func (p *packetPriority) network() (transport.Net, error) {
	network, err := stdnet.NewNet()
	if err != nil {
		return nil, err
	}

	return &priorityNet{Net: network, priorities: p}, nil
}

// ICE refreshes interfaces only for a concrete *stdnet.Net.
func (n *priorityNet) Interfaces() ([]*transport.Interface, error) {
	network, err := stdnet.NewNet()
	if err != nil {
		return nil, err
	}

	return network.Interfaces()
}

func (n *priorityNet) ListenUDP(network string, addr *net.UDPAddr) (transport.UDPConn, error) {
	conn, err := n.Net.ListenUDP(network, addr)
	if err != nil {
		return nil, err
	}

	return &priorityUDPConn{UDPConn: conn, priorities: n.priorities}, nil
}

type priorityUDPConn struct {
	transport.UDPConn
	priorities *packetPriority
}

func (c *priorityUDPConn) WriteTo(packet []byte, addr net.Addr) (int, error) {
	dest, ok := addr.(*net.UDPAddr)
	dscp := c.priorities.lookup(packet)
	if !ok || dscp == 0 {
		return c.UDPConn.WriteTo(packet, addr)
	}

	// A per-message traffic class cannot leak between bundled streams.
	header := unix.Cmsghdr{Level: unix.IPPROTO_IP, Type: unix.IP_TOS}
	if dest.IP.To4() == nil {
		header.Level, header.Type = unix.IPPROTO_IPV6, unix.IPV6_TCLASS
	}
	header.SetLen(unix.CmsgLen(4))
	var control [unix.SizeofCmsghdr + 8]byte
	if _, err := binary.Encode(control[:], binary.NativeEndian, header); err != nil {
		return 0, err
	}
	binary.NativeEndian.PutUint32(control[unix.CmsgLen(0):], uint32(dscp)<<2)
	n, _, err := c.WriteMsgUDP(packet, control[:unix.CmsgSpace(4)], dest)
	if err != nil && n == 0 {
		// Marking is best effort. A socket may reject the control message.
		return c.UDPConn.WriteTo(packet, addr)
	}

	return n, err
}
