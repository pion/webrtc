// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

//go:build !js

package webrtc

import (
	"slices"
	"sync"
	"sync/atomic"
)

// rtpScheduler orders concurrent writes without buffering media or owning a goroutine.
type rtpScheduler struct {
	enabled atomic.Bool
	mu      sync.Mutex
	busy    bool
	clock   uint64
	waiting []rtpWrite
}

type rtpWrite struct {
	finish uint64
	ready  chan struct{}
}

func (s *rtpScheduler) acquire(sender *RTPSender, size int) {
	s.mu.Lock()
	// RFC 8835 Section 4.1 doubles the share of payload bytes at each level.
	cost := uint64(max(size, 1)) << (PriorityTypeHigh - sender.priority)
	sender.finish = max(s.clock, sender.finish) + cost
	if !s.busy {
		s.busy = true
		s.clock = sender.finish
		s.mu.Unlock()

		return
	}

	ready := make(chan struct{})
	s.waiting = append(s.waiting, rtpWrite{finish: sender.finish, ready: ready})
	s.mu.Unlock()
	<-ready
}

func (s *rtpScheduler) release() {
	s.mu.Lock()
	defer s.mu.Unlock()

	if len(s.waiting) == 0 {
		s.busy = false

		return
	}

	next := 0
	for i := range s.waiting {
		if s.waiting[i].finish < s.waiting[next].finish {
			next = i
		}
	}
	s.clock = s.waiting[next].finish
	close(s.waiting[next].ready)
	s.waiting = slices.Delete(s.waiting, next, next+1)
}
