// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

//go:build !js

package webrtc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pion/ice/v5"
	"github.com/pion/logging"
	"github.com/pion/transport/v5/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestICETransport_StartContextClosesOnCancel(t *testing.T) {
	lim := test.TimeOut(time.Second * 30)
	defer lim.Stop()

	api := NewAPI()
	gatherer, err := api.NewICEGatherer(ICEGatherOptions{})
	assert.NoError(t, err)

	remoteGatherer, err := api.NewICEGatherer(ICEGatherOptions{})
	assert.NoError(t, err)

	params, err := remoteGatherer.GetLocalParameters()
	assert.NoError(t, err)
	defer func() {
		assert.NoError(t, remoteGatherer.Close())
	}()

	transport := api.NewICETransport(gatherer)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	controlling := ICERoleControlling
	err = transport.StartContext(ctx, nil, params, &controlling)
	assert.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, ICEGathererStateClosed, gatherer.State())
	assert.Nil(t, gatherer.getAgent())
}

func TestICETransport_StartContextClearsCancelOnRoleError(t *testing.T) {
	lim := test.TimeOut(time.Second * 30)
	defer lim.Stop()

	api := NewAPI()
	gatherer, err := api.NewICEGatherer(ICEGatherOptions{})
	assert.NoError(t, err)
	defer func() {
		assert.NoError(t, gatherer.Close())
	}()

	remoteGatherer, err := api.NewICEGatherer(ICEGatherOptions{})
	assert.NoError(t, err)
	defer func() {
		assert.NoError(t, remoteGatherer.Close())
	}()

	params, err := remoteGatherer.GetLocalParameters()
	assert.NoError(t, err)

	transport := api.NewICETransport(gatherer)
	role := ICERoleUnknown
	err = transport.StartContext(context.Background(), nil, params, &role)
	assert.ErrorIs(t, err, errICERoleUnknown)
	assert.Nil(t, transport.ctxCancel)
	assert.NotEqual(t, ICEGathererStateClosed, gatherer.State())
	assert.NotNil(t, gatherer.getAgent())
}

func TestICETransport_StartContextStopDoesNotReportCallerCancel(t *testing.T) {
	lim := test.TimeOut(time.Second * 30)
	defer lim.Stop()

	api := NewAPI()
	gatherer, err := api.NewICEGatherer(ICEGatherOptions{})
	assert.NoError(t, err)

	remoteGatherer, err := api.NewICEGatherer(ICEGatherOptions{})
	assert.NoError(t, err)
	defer func() {
		assert.NoError(t, remoteGatherer.Close())
	}()

	params, err := remoteGatherer.GetLocalParameters()
	assert.NoError(t, err)

	transport := api.NewICETransport(gatherer)
	controlling := ICERoleControlling
	errCh := make(chan error, 1)
	go func() {
		errCh <- transport.StartContext(context.Background(), nil, params, &controlling)
	}()

	if !assert.Eventually(t, func() bool {
		transport.lock.RLock()
		defer transport.lock.RUnlock()

		return transport.ctxCancel != nil
	}, time.Second, time.Millisecond) {
		return
	}

	assert.NoError(t, transport.Stop())

	select {
	case err = <-errCh:
		assert.Error(t, err)
		assert.NotErrorIs(t, err, context.Canceled)
		assert.True(t, errors.Is(err, ice.ErrCanceledByCaller) || errors.Is(err, ice.ErrClosed), "expected ICE shutdown error, got %v", err)
	case <-time.After(time.Second):
		assert.FailNow(t, "StartContext did not return after Stop")
	}
}

func TestICETransport_StopDuringStart(t *testing.T) {
	for _, roles := range [][2]ICERole{
		{ICERoleControlling, ICERoleControlled},
		{ICERoleControlled, ICERoleControlling},
	} {
		t.Run(roles[0].String(), func(t *testing.T) {
			lim := test.TimeOut(30 * time.Second)
			defer lim.Stop()
			report := test.CheckRoutines(t)

			settings := SettingEngine{}
			settings.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
			settings.SetNetworkTypes([]NetworkType{NetworkTypeUDP4})
			api := NewAPI(WithSettingEngine(settings))

			var (
				transports [2]*ICETransport
				candidates [2][]ICECandidate
				parameters [2]ICEParameters
			)
			for i := range transports {
				gatherer, err := api.NewICEGatherer(ICEGatherOptions{})
				require.NoError(t, err)
				transports[i] = api.NewICETransport(gatherer)
				t.Cleanup(func() { assert.NoError(t, transports[i].Stop()) })
				gatherer.OnStateChange(func(state ICEGathererState) {
					if state == ICEGathererStateClosed {
						assert.Error(t, transports[i].Start(nil, ICEParameters{}, nil))
					}
				})

				gathered := make(chan struct{})
				gatherer.OnLocalCandidate(func(candidate *ICECandidate) {
					if candidate == nil {
						close(gathered)
					}
				})
				require.NoError(t, gatherer.Gather())
				<-gathered
				candidates[i], err = gatherer.GetLocalCandidates()
				require.NoError(t, err)
				require.NotEmpty(t, candidates[i])
				parameters[i], err = gatherer.GetLocalParameters()
				require.NoError(t, err)
			}
			require.NoError(t, transports[0].SetRemoteCandidates(candidates[1]))
			require.NoError(t, transports[1].SetRemoteCandidates(candidates[0]))

			stopped := make(chan error, 1)
			transports[0].OnConnectionStateChange(func(state ICETransportState) {
				if state == ICETransportStateConnected {
					stopped <- transports[0].Stop()
				}
			})

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			localResult, remoteResult := make(chan error, 1), make(chan error, 1)
			go func() { localResult <- transports[0].StartContext(ctx, nil, parameters[1], &roles[0]) }()
			go func() { remoteResult <- transports[1].StartContext(ctx, nil, parameters[0], &roles[1]) }()

			select {
			case err := <-stopped:
				require.NoError(t, err)
			case <-ctx.Done():
				require.FailNow(t, "Stop did not return from the Connected callback")
			}
			require.NoError(t, transports[1].Stop())
			for _, result := range []chan error{localResult, remoteResult} {
				assert.Contains(t, []error{nil, errICETransportClosed, ice.ErrClosed, ice.ErrCanceledByCaller}, <-result)
			}

			// Check sockets and goroutines before the fallback cleanup can close them.
			config := net.ListenConfig{}
			for _, candidate := range candidates[0] {
				conn, err := config.ListenPacket(ctx, "udp4", net.JoinHostPort(candidate.Address, strconv.Itoa(int(candidate.Port))))
				require.NoError(t, err, "Stop left a candidate socket open")
				assert.NoError(t, conn.Close())
			}
			report()
			assert.Equal(t, ICETransportStateClosed, transports[0].State())
			assert.Equal(t, ICETransportStateClosed, transports[1].State())
		})
	}
}

func TestICETransport_OnConnectionStateChange(t *testing.T) {
	report := test.CheckRoutines(t)
	defer report()

	lim := test.TimeOut(time.Second * 30)
	defer lim.Stop()

	pcOffer, pcAnswer, err := newPair()
	assert.NoError(t, err)

	var (
		iceComplete             sync.WaitGroup
		peerConnectionConnected sync.WaitGroup
	)
	iceComplete.Add(2)
	peerConnectionConnected.Add(2)

	onIceComplete := func(s ICETransportState) {
		if s == ICETransportStateConnected {
			iceComplete.Done()
		}
	}
	pcOffer.SCTP().Transport().ICETransport().OnConnectionStateChange(onIceComplete)
	pcAnswer.SCTP().Transport().ICETransport().OnConnectionStateChange(onIceComplete)

	onConnected := func(s PeerConnectionState) {
		if s == PeerConnectionStateConnected {
			peerConnectionConnected.Done()
		}
	}
	pcOffer.OnConnectionStateChange(onConnected)
	pcAnswer.OnConnectionStateChange(onConnected)

	assert.NoError(t, signalPair(pcOffer, pcAnswer))
	iceComplete.Wait()
	peerConnectionConnected.Wait()

	closePairNow(t, pcOffer, pcAnswer)
}

func TestICETransport_OnSelectedCandidatePairChange(t *testing.T) {
	report := test.CheckRoutines(t)
	defer report()

	lim := test.TimeOut(time.Second * 30)
	defer lim.Stop()

	pcOffer, pcAnswer, err := newPair()
	assert.NoError(t, err)

	candidateChanged := make(chan struct{})
	var once sync.Once
	pcOffer.SCTP().Transport().ICETransport().OnSelectedCandidatePairChange(func(*ICECandidatePair) {
		once.Do(func() { close(candidateChanged) })
	})

	assert.NoError(t, signalPair(pcOffer, pcAnswer))

	select {
	case <-candidateChanged:
	case <-time.After(10 * time.Second):
		assert.Fail(t, "Sender ICETransport OnSelectedCandidateChange was never called")
	}

	closePairNow(t, pcOffer, pcAnswer)
}

func TestICETransport_NilHandlers(t *testing.T) {
	transport := NewAPI().NewICETransport(nil)
	transport.OnConnectionStateChange(nil)
	transport.OnSelectedCandidatePairChange(nil)

	assert.NotPanics(t, func() {
		transport.onConnectionStateChange(ICETransportStateConnected)
		transport.onSelectedCandidatePairChange(nil)
	})
}

func TestICETransport_GetSelectedCandidatePair(t *testing.T) {
	offerer, answerer, err := newPair()
	assert.NoError(t, err)

	peerConnectionConnected := untilConnectionState(PeerConnectionStateConnected, offerer, answerer)

	offererSelectedPair, err := offerer.SCTP().Transport().ICETransport().GetSelectedCandidatePair()
	assert.NoError(t, err)
	assert.Nil(t, offererSelectedPair)
	_, statsAvailable := offerer.SCTP().Transport().ICETransport().GetSelectedCandidatePairStats()
	assert.False(t, statsAvailable)

	answererSelectedPair, err := answerer.SCTP().Transport().ICETransport().GetSelectedCandidatePair()
	assert.NoError(t, err)
	assert.Nil(t, answererSelectedPair)
	_, statsAvailable = answerer.SCTP().Transport().ICETransport().GetSelectedCandidatePairStats()
	assert.False(t, statsAvailable)

	assert.NoError(t, signalPair(offerer, answerer))
	<-peerConnectionConnected

	offererSelectedPair, err = offerer.SCTP().Transport().ICETransport().GetSelectedCandidatePair()
	assert.NoError(t, err)
	assert.NotNil(t, offererSelectedPair)
	_, statsAvailable = offerer.SCTP().Transport().ICETransport().GetSelectedCandidatePairStats()
	assert.True(t, statsAvailable)

	answererSelectedPair, err = answerer.SCTP().Transport().ICETransport().GetSelectedCandidatePair()
	assert.NoError(t, err)
	assert.NotNil(t, answererSelectedPair)
	_, statsAvailable = answerer.SCTP().Transport().ICETransport().GetSelectedCandidatePairStats()
	assert.True(t, statsAvailable)

	closePairNow(t, offerer, answerer)
}

func TestICETransport_GetLocalAndRemoteParameters(t *testing.T) {
	offerer, answerer, err := newPair()
	assert.NoError(t, err)

	_, err = offerer.SCTP().Transport().ICETransport().GetRemoteParameters()
	assert.Error(t, err, errICEAgentNotExist)

	peerConnectionConnected := untilConnectionState(PeerConnectionStateConnected, offerer, answerer)

	assert.NoError(t, signalPair(offerer, answerer))
	<-peerConnectionConnected

	offerLocalParameters, err := offerer.SCTP().Transport().ICETransport().GetLocalParameters()
	assert.NoError(t, err)

	offerRemoteParameters, err := offerer.SCTP().Transport().ICETransport().GetRemoteParameters()
	assert.NoError(t, err)

	answerLocalParameters, err := answerer.SCTP().Transport().ICETransport().GetLocalParameters()
	assert.NoError(t, err)

	answerRemoteParameters, err := answerer.SCTP().Transport().ICETransport().GetRemoteParameters()
	assert.NoError(t, err)

	assert.Equal(t, offerLocalParameters.UsernameFragment, answerRemoteParameters.UsernameFragment)
	assert.Equal(t, offerLocalParameters.Password, answerRemoteParameters.Password)
	assert.Equal(t, answerLocalParameters.UsernameFragment, offerRemoteParameters.UsernameFragment)
	assert.Equal(t, answerLocalParameters.Password, offerRemoteParameters.Password)

	closePairNow(t, offerer, answerer)
}

func TestICETransport_RelayPolicyIgnoresRemoteMDNSCandidates(t *testing.T) {
	const mDNSDisabled = "mDNS is disabled"

	for _, tt := range []struct {
		policy  ICETransportPolicy
		lite    bool
		ignored bool
	}{
		{ICETransportPolicyAll, false, false},
		{ICETransportPolicyNoHost, false, false},
		{ICETransportPolicyRelay, false, true},
		{ICETransportPolicyRelay, true, false},
	} {
		t.Run(fmt.Sprintf("%s lite=%t", tt.policy, tt.lite), func(t *testing.T) {
			logs := &bytes.Buffer{}
			loggerFactory := logging.NewDefaultLoggerFactory()
			loggerFactory.Writer = logs
			loggerFactory.DefaultLogLevel = logging.LogLevelWarn

			// With mDNS disabled the agent logs every mDNS candidate it is given.
			se := SettingEngine{LoggerFactory: loggerFactory}
			se.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
			se.SetLite(tt.lite)
			api := NewAPI(WithSettingEngine(se))

			gatherer, err := api.NewICEGatherer(ICEGatherOptions{ICEGatherPolicy: tt.policy})
			require.NoError(t, err)
			transport := api.NewICETransport(gatherer)
			candidate := ICECandidate{
				Typ: ICECandidateTypeHost, Protocol: ICEProtocolUDP, Address: "test.local", Port: 1234, Component: 1,
			}

			require.NoError(t, transport.AddRemoteCandidate(&candidate))
			assert.Equal(t, !tt.ignored, strings.Contains(logs.String(), mDNSDisabled))

			logs.Reset()
			require.NoError(t, transport.SetRemoteCandidates([]ICECandidate{candidate}))
			assert.Equal(t, !tt.ignored, strings.Contains(logs.String(), mDNSDisabled))

			logs.Reset()
			require.NoError(t, gatherer.updateServers(nil, ICETransportPolicyAll))
			require.NoError(t, transport.AddRemoteCandidate(&candidate))
			assert.Contains(t, logs.String(), mDNSDisabled)

			require.NoError(t, transport.Stop())
		})
	}
}
