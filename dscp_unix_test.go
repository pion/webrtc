// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

//go:build linux || darwin

package webrtc

import (
	"encoding/binary"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestPriorityUDP(t *testing.T) {
	for _, local := range []string{"127.0.0.1", "::1"} {
		t.Run(local, func(t *testing.T) {
			addr := &net.UDPAddr{IP: net.ParseIP(local)}
			receiver, err := net.ListenUDP("udp", addr)
			if err != nil && local == "::1" {
				t.Skipf("IPv6 unavailable: %v", err)
			}
			require.NoError(t, err)
			defer func() { require.NoError(t, receiver.Close()) }()

			raw, err := receiver.SyscallConn()
			require.NoError(t, err)
			level, option := unix.IPPROTO_IP, unix.IP_RECVTOS
			if addr.IP.To4() == nil {
				level, option = unix.IPPROTO_IPV6, unix.IPV6_RECVTCLASS
			}
			var sockErr error
			require.NoError(t, raw.Control(func(fd uintptr) {
				sockErr = unix.SetsockoptInt(int(fd), level, option, 1) //nolint:gosec // Socket descriptor.
			}))
			require.NoError(t, sockErr)

			priority := &packetPriority{media: map[SSRC]byte{1: 46, 2: 34}}
			network, err := priority.network()
			require.NoError(t, err)
			sender, err := network.ListenUDP("udp", addr)
			require.NoError(t, err)
			defer func() { require.NoError(t, sender.Close()) }()

			require.NoError(t, receiver.SetReadDeadline(time.Now().Add(3*time.Second)))
			for i, want := range []byte{46, 34, 0} {
				packet := []byte{0x80, 96, 0, 0, 0, 0, 0, 0, 0, 0, 0, byte(i + 1)}
				_, err = sender.WriteTo(packet, receiver.LocalAddr())
				require.NoError(t, err)

				var buf, control [128]byte
				_, size, _, _, err := receiver.ReadMsgUDP(buf[:], control[:])
				require.NoError(t, err)
				header, data, _, err := unix.ParseOneSocketControlMessage(control[:size])
				require.NoError(t, err)
				require.Equal(t, int32(level), header.Level)
				if level == unix.IPPROTO_IP {
					require.Equal(t, want, data[0]>>2)
				} else {
					require.Equal(t, uint32(want), binary.NativeEndian.Uint32(data)>>2)
				}
			}
		})
	}
}
