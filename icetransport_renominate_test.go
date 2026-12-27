// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

//go:build !js

package webrtc

import (
	"testing"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/logging"
	"github.com/pion/transport/v5/vnet"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSettingEngineManualRenomination(t *testing.T) {
	t.Run("DefaultRemainsAutomatic", func(t *testing.T) {
		s := SettingEngine{}
		require.NoError(t, s.SetICERenomination())

		assert.True(t, s.renomination.enabled)
		assert.True(t, s.renomination.automatic)
		assert.False(t, s.renomination.manual)
	})

	t.Run("ManualDisablesAutomatic", func(t *testing.T) {
		s := SettingEngine{}
		require.NoError(t, s.SetICERenomination(WithManualRenomination()))

		assert.True(t, s.renomination.enabled)
		assert.True(t, s.renomination.manual)
		assert.False(t, s.renomination.automatic)
		require.NotNil(t, s.renomination.generator)
	})

	t.Run("ManualStillValidatesInterval", func(t *testing.T) {
		s := SettingEngine{}
		assert.ErrorIs(t,
			s.SetICERenomination(WithManualRenomination(), WithRenominationInterval(0)),
			errInvalidRenominationInterval,
		)
	})
}

// TestICETransportRenominateCandidatePair covers the public manual renomination
// path: the controlling agent nominates a second working pair and the remote
// agent follows that nomination instead of waiting for its own checks to fail.
func TestICETransportRenominateCandidatePair(t *testing.T) { //nolint:cyclop
	router, err := vnet.NewRouter(&vnet.RouterConfig{CIDR: "192.0.2.0/24", LoggerFactory: logging.NewDefaultLoggerFactory()})
	require.NoError(t, err)
	offerNet, err := vnet.NewNet(&vnet.NetConfig{StaticIPs: []string{"192.0.2.2", "192.0.2.4"}})
	require.NoError(t, err)
	require.NoError(t, router.AddNet(offerNet))
	answerNet, err := vnet.NewNet(&vnet.NetConfig{StaticIPs: []string{"192.0.2.3"}})
	require.NoError(t, err)
	require.NoError(t, router.AddNet(answerNet))
	require.NoError(t, router.Start())

	settings := func(n *vnet.Net) SettingEngine {
		se := SettingEngine{}
		se.SetNet(n)
		se.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
		se.SetNetworkTypes([]NetworkType{NetworkTypeUDP4})
		assert.NoError(t, se.SetICERenomination(WithManualRenomination()))

		return se
	}
	offerSE, answerSE := settings(offerNet), settings(answerNet)
	assert.False(t, offerSE.renomination.automatic, "manual renomination must not be automatic")

	offerPC, err := NewAPI(WithSettingEngine(offerSE)).NewPeerConnection(Configuration{})
	require.NoError(t, err)
	answerPC, err := NewAPI(WithSettingEngine(answerSE)).NewPeerConnection(Configuration{})
	require.NoError(t, err)
	defer func() {
		closePairNow(t, offerPC, answerPC)
		assert.NoError(t, router.Stop())
	}()

	assert.ErrorIs(t, offerPC.iceTransport.RenominateCandidatePair(nil), errICECandidatePairNil)

	connectAndWaitForICE(t, offerPC, answerPC)
	offerAgent, answerAgent := getAgent(t, offerPC), getAgent(t, answerPC)

	answerSelected, err := answerAgent.GetSelectedCandidatePair()
	require.NoError(t, err)
	require.NotNil(t, answerSelected)

	var targetLocal, targetRemote ice.Candidate
	assert.Eventually(t, func() bool {
		targetLocal, targetRemote = otherSucceededPair(offerAgent, answerSelected)

		return targetLocal != nil
	}, 10*time.Second, 50*time.Millisecond, "no second working pair became available")
	require.NotNil(t, targetLocal)

	// The target must differ from the controlled side's current pair; otherwise
	// the final assertion would pass without any nomination taking place.
	before, err := answerAgent.GetSelectedCandidatePair()
	require.NoError(t, err)
	require.NotNil(t, before)
	require.NotEqual(t, before.Remote.Address(), targetLocal.Address(), "target is already selected on the controlled side")
	require.NotEqual(t, before.Remote.Port(), targetLocal.Port(), "target is already selected on the controlled side")

	local, err := newICECandidateFromICE(targetLocal, "", 0)
	require.NoError(t, err)
	remote, err := newICECandidateFromICE(targetRemote, "", 0)
	require.NoError(t, err)

	// The controlled side cannot renominate; only the controlling agent may.
	assert.Error(t, answerPC.iceTransport.RenominateCandidatePair(NewICECandidatePair(&remote, &local)),
		"the controlled side must not be able to renominate")
	require.NoError(t, offerPC.iceTransport.RenominateCandidatePair(NewICECandidatePair(&local, &remote)))

	assert.Eventually(t, func() bool {
		pair, pairErr := answerAgent.GetSelectedCandidatePair()

		return pairErr == nil && pair != nil && pair.Remote.Address() == targetLocal.Address() &&
			pair.Remote.Port() == targetLocal.Port()
	}, 3*time.Second, 20*time.Millisecond, "the controlled side did not move to the renominated pair")

	unknown := ICECandidate{Address: "198.51.100.9", Port: 9, Protocol: ICEProtocolUDP, Typ: ICECandidateTypeHost}
	assert.ErrorIs(t, offerPC.iceTransport.RenominateCandidatePair(NewICECandidatePair(&unknown, &remote)),
		ice.ErrCandidatePairNotFound)
}

// otherSucceededPair returns a succeeded pair of agent whose local candidate is
// different from the remote candidate currently selected by the peer. This
// guarantees that a nomination has to move the peer off its current pair.
func otherSucceededPair(agent *ice.Agent, peerSelected *ice.CandidatePair) (ice.Candidate, ice.Candidate) {
	if peerSelected == nil {
		return nil, nil
	}
	locals, _ := agent.GetLocalCandidates()
	remotes, _ := agent.GetRemoteCandidates()
	byID := make(map[string]ice.Candidate, len(locals)+len(remotes))
	for _, c := range append(locals, remotes...) {
		byID[c.ID()] = c
	}
	for _, stats := range agent.GetCandidatePairsStats() {
		if stats.State != ice.CandidatePairStateSucceeded {
			continue
		}
		local, remote := byID[stats.LocalCandidateID], byID[stats.RemoteCandidateID]
		if local == nil || remote == nil {
			continue
		}
		if local.Address() == peerSelected.Remote.Address() && local.Port() == peerSelected.Remote.Port() {
			continue
		}

		return local, remote
	}

	return nil, nil
}
