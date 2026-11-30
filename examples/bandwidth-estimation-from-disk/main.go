// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

//go:build !js

// bandwidth-estimation-from-disk demonstrates how to use Pion's Bandwidth Estimation APIs.
package main

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/pion/bwe/gcc"
	"github.com/pion/interceptor"
	"github.com/pion/interceptor/pkg/pacing"
	"github.com/pion/interceptor/pkg/rtpfb"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
	"github.com/pion/webrtc/v4/pkg/media/ivfreader"
)

const (
	lowFile    = "low.ivf"
	lowBitrate = 300_000

	medFile    = "med.ivf"
	medBitrate = 1_000_000

	highFile    = "high.ivf"
	highBitrate = 2_500_000

	minBitrate = 100_000
	maxBitrate = 5_000_000

	// pacingFactor lets the pacer send faster than the target bitrate, so that
	// short bursts (e.g. key frames) don't build up a long queue in the pacer.
	pacingFactor = 1.5

	// paddingPacketSize is the number of padding bytes in each packet created by
	// TrackLocalStaticSample.GeneratePadding.
	paddingPacketSize = 255

	ivfHeaderSize = 32
)

func main() { //nolint:gocognit,cyclop,maintidx
	qualityLevels := []struct {
		fileName string
		bitrate  int
	}{
		{lowFile, lowBitrate},
		{medFile, medBitrate},
		{highFile, highBitrate},
	}
	currentQuality := 0

	for _, level := range qualityLevels {
		_, err := os.Stat(level.fileName)
		if os.IsNotExist(err) {
			panic(fmt.Sprintf("File %s was not found", level.fileName))
		}
	}

	interceptorRegistry := &interceptor.Registry{}
	mediaEngine := &webrtc.MediaEngine{}
	if err := mediaEngine.RegisterDefaultCodecs(); err != nil {
		panic(err)
	}

	// Create the RTP feedback interceptor. It records every outgoing RTP packet and
	// matches it against incoming congestion control feedback (TWCC or RFC 8888 CCFB).
	// For every feedback packet it attaches an rtpfb.Report to the RTCP attributes,
	// which we read below and feed into the bandwidth estimator.
	//
	// It must be registered before the TWCC header extension interceptor, so that the
	// header extension is already set when outgoing packets reach it.
	rtpfbInterceptor, err := rtpfb.NewInterceptor()
	if err != nil {
		panic(err)
	}
	interceptorRegistry.Add(rtpfbInterceptor)

	if err = webrtc.ConfigureTWCCHeaderExtensionSender(mediaEngine, interceptorRegistry); err != nil {
		panic(err)
	}

	// Create a pacer. It queues outgoing RTP packets and releases them at the
	// pacing rate instead of sending each video frame as a single burst. The rate
	// is updated from the bandwidth estimate below.
	//
	// It is registered after rtpfb and the TWCC header extension, so that transport
	// sequence numbers and departure times are taken when packets leave the pacer,
	// and before the default interceptors, so that NACK retransmissions are paced too.
	pacer := pacing.NewInterceptor(pacing.InitialRate(int(lowBitrate * pacingFactor)))
	interceptorRegistry.Add(pacer)

	if err = webrtc.RegisterDefaultInterceptors(mediaEngine, interceptorRegistry); err != nil {
		panic(err)
	}

	// Create a new RTCPeerConnection
	peerConnection, err := webrtc.NewAPI(
		webrtc.WithInterceptorRegistry(interceptorRegistry), webrtc.WithMediaEngine(mediaEngine),
	).NewPeerConnection(webrtc.Configuration{
		ICEServers: []webrtc.ICEServer{
			{
				URLs: []string{"stun:stun.l.google.com:19302"},
			},
		},
	})
	if err != nil {
		panic(err)
	}
	defer func() {
		if cErr := peerConnection.Close(); cErr != nil {
			fmt.Printf("cannot close peerConnection: %v\n", cErr)
		}
	}()

	// Create a Google Congestion Control (GCC) bandwidth estimator. It turns the
	// feedback reports produced by the rtpfb interceptor into a target bitrate.
	estimator, err := gcc.NewSendSideController(lowBitrate, minBitrate, maxBitrate)
	if err != nil {
		panic(err)
	}

	// The estimator must not be used concurrently, so it is only accessed by the
	// RTCP reading goroutine below. The latest target bitrate is shared with the
	// sending loop through an atomic.
	var estimatedBitrate atomic.Int64
	estimatedBitrate.Store(int64(estimator.TargetRate()))

	// Create a video track
	videoTrack, err := webrtc.NewTrackLocalStaticSample(
		webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8}, "video", "pion",
	)
	if err != nil {
		panic(err)
	}

	rtpSender, err := peerConnection.AddTrack(videoTrack)
	if err != nil {
		panic(err)
	}

	// Read incoming RTCP packets
	// Before these packets are returned they are processed by interceptors. For things
	// like NACK this needs to be called. The rtpfb interceptor attaches a Report to the
	// attributes of every congestion control feedback packet, which we pass on to the
	// bandwidth estimator.
	go func() {
		rtcpBuf := make([]byte, 1500)
		for {
			_, attr, rtcpErr := rtpSender.Read(rtcpBuf)
			if rtcpErr != nil {
				return
			}

			report, ok := attr.Get(rtpfb.CCFBAttributesKey).(rtpfb.Report)
			if !ok {
				continue
			}

			acked, lost := 0, 0
			for _, packetReport := range report.PacketReports {
				if packetReport.Arrived {
					acked++
					estimator.OnAck(
						packetReport.SequenceNumber,
						packetReport.Size,
						packetReport.Departure,
						packetReport.Arrival,
					)
				} else {
					lost++
					estimator.OnLoss()
				}
			}
			target := estimator.OnFeedback(report.Arrival, report.RTT)
			estimatedBitrate.Store(int64(target))
			pacer.SetRate(peerConnection.ID(), int(float64(target)*pacingFactor))

			fmt.Printf(
				"BWE update: target=%.3f Mbit/s, rtt=%v, acked=%d, lost=%d\n",
				float64(target)/1_000_000, report.RTT, acked, lost,
			)
		}
	}()

	// Set the handler for ICE connection state
	// This will notify you when the peer has connected/disconnected
	peerConnection.OnICEConnectionStateChange(func(connectionState webrtc.ICEConnectionState) {
		fmt.Printf("Connection State has changed %s \n", connectionState.String())
	})

	// Set the handler for Peer connection state
	// This will notify you when the peer has connected/disconnected
	peerConnection.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		fmt.Printf("Peer Connection State has changed: %s\n", state.String())
	})

	// Wait for the offer to be pasted
	offer := webrtc.SessionDescription{}
	decode(readUntilNewline(), &offer)

	// Set the remote SessionDescription
	if err = peerConnection.SetRemoteDescription(offer); err != nil {
		panic(err)
	}

	// Create answer
	answer, err := peerConnection.CreateAnswer(nil)
	if err != nil {
		panic(err)
	}

	// Create channel that is blocked until ICE Gathering is complete
	gatherComplete := webrtc.GatheringCompletePromise(peerConnection)

	// Sets the LocalDescription, and starts our UDP listeners
	if err = peerConnection.SetLocalDescription(answer); err != nil {
		panic(err)
	}

	// Block until ICE Gathering is complete, disabling trickle ICE
	// we do this because we only can exchange one signaling message
	// in a production application you should exchange ICE Candidates via OnICECandidate
	<-gatherComplete

	// Output the answer in base64 so we can paste it in browser
	fmt.Println(encode(peerConnection.LocalDescription()))

	// Open a IVF file and start reading using our IVFReader
	file, err := os.Open(qualityLevels[currentQuality].fileName)
	if err != nil {
		panic(err)
	}

	ivf, header, err := ivfreader.NewWith(file)
	if err != nil {
		panic(err)
	}

	// Send our video file frame at a time. Pace our sending so we send it at the same speed it should be played back as.
	// This isn't required since the video is timestamped, but we will such much higher loss if we send all at once.
	//
	// It is important to use a time.Ticker instead of time.Sleep because
	// * avoids accumulating skew, just calling time.Sleep didn't compensate for the time spent parsing the data
	// * works around latency issues with Sleep (see https://github.com/golang/go/issues/44343)
	tickInterval := time.Millisecond * time.Duration(
		(float32(header.TimebaseNumerator)/float32(header.TimebaseDenominator))*1000,
	)
	ticker := time.NewTicker(tickInterval)
	defer ticker.Stop()
	frame := []byte{}
	frameHeader := &ivfreader.IVFFrameHeader{}
	currentTimestamp := uint64(0)
	probe := &prober{}

	switchQualityLevel := func(newQualityLevel int) {
		fmt.Printf(
			"Switching from %s to %s \n",
			qualityLevels[currentQuality].fileName,
			qualityLevels[newQualityLevel].fileName,
		)

		currentQuality = newQualityLevel
		ivf.ResetReader(setReaderFile(qualityLevels[currentQuality].fileName))
		for {
			if frame, frameHeader, err = ivf.ParseNextFrame(); err != nil {
				break
			} else if frameHeader.Timestamp >= currentTimestamp && frame[0]&0x1 == 0 {
				break
			}
		}
	}

	for ; true; <-ticker.C {
		targetBitrate := int(estimatedBitrate.Load())
		switch {
		// If current quality level is below target bitrate drop to level below
		case currentQuality != 0 && targetBitrate < qualityLevels[currentQuality].bitrate:
			switchQualityLevel(currentQuality - 1)

			// If next quality level is above target bitrate move to next level
		case len(qualityLevels) > (currentQuality+1) && targetBitrate > qualityLevels[currentQuality+1].bitrate:
			switchQualityLevel(currentQuality + 1)

		// Adjust outbound bandwidth for probing
		default:
			frame, frameHeader, err = ivf.ParseNextFrame()
		}

		switch {
		// If we have reached the end of the file start again
		case errors.Is(err, io.EOF):
			ivf.ResetReader(setReaderFile(qualityLevels[currentQuality].fileName))

		// No error write the video frame
		case err == nil:
			currentTimestamp = frameHeader.Timestamp
			if err = videoTrack.WriteSample(media.Sample{Data: frame, Duration: time.Second}); err != nil {
				panic(err)
			}

			// Probe for the next quality level by filling the gap between the
			// current level and the target bitrate with padding. GeneratePadding is
			// called from the same goroutine as WriteSample because both use the
			// track's packetizer.
			nextBitrate := 0
			if currentQuality+1 < len(qualityLevels) {
				nextBitrate = qualityLevels[currentQuality+1].bitrate
			}
			packets := probe.paddingPackets(targetBitrate, qualityLevels[currentQuality].bitrate, nextBitrate, tickInterval)
			if packets > 0 {
				if err = videoTrack.GeneratePadding(packets); err != nil {
					panic(err)
				}
			}
		// Error besides io.EOF that we dont know how to handle
		default:
			panic(err)
		}
	}
}

// prober decides how much padding to send to probe for the next quality level.
//
// The bandwidth estimator only increases its estimate up to 1.5 times the
// rate that was actually delivered. When the current quality level sends less
// than that, the estimate can never grow past the next quality level. To
// avoid this, we send padding to fill the gap between the media bitrate and
// the target bitrate, capped at the bitrate of the next quality level.
type prober struct {
	// carry holds the padding bytes that were not sent in the previous
	// interval because they didn't fill a complete padding packet.
	carry float64

	// loggedRate is the padding rate that was last printed.
	loggedRate int
}

// paddingPackets returns the number of padding packets to send in the next
// interval. nextBitrate is zero if there is no higher quality level.
func (p *prober) paddingPackets(targetBitrate, mediaBitrate, nextBitrate int, interval time.Duration) uint32 {
	paddingRate := 0
	if nextBitrate > 0 {
		paddingRate = max(0, min(targetBitrate, nextBitrate)-mediaBitrate)
	}
	p.logRate(paddingRate)

	if paddingRate == 0 {
		p.carry = 0

		return 0
	}

	p.carry += float64(paddingRate) * interval.Seconds() / 8
	packets := uint32(p.carry / paddingPacketSize)
	p.carry -= float64(packets) * paddingPacketSize

	return packets
}

// logRate prints the padding rate when probing starts, stops, or the rate
// changed by more than 10% since it was last printed.
func (p *prober) logRate(paddingRate int) {
	switch {
	case paddingRate == p.loggedRate:
		return
	case paddingRate == 0:
		fmt.Println("Probing stopped")
	case p.loggedRate == 0:
		fmt.Printf("Probing started: padding=%.3f Mbit/s\n", float64(paddingRate)/1_000_000)
	case math.Abs(float64(paddingRate-p.loggedRate)) <= 0.1*float64(p.loggedRate):
		return
	default:
		fmt.Printf("Probing: padding=%.3f Mbit/s\n", float64(paddingRate)/1_000_000)
	}
	p.loggedRate = paddingRate
}

func setReaderFile(filename string) func(_ int64) io.Reader {
	return func(_ int64) io.Reader {
		file, err := os.Open(filename) // nolint
		if err != nil {
			panic(err)
		}
		if _, err = file.Seek(ivfHeaderSize, io.SeekStart); err != nil {
			panic(err)
		}

		return file
	}
}

// Read from stdin until we get a newline.
func readUntilNewline() (in string) {
	var err error

	r := bufio.NewReader(os.Stdin)
	for {
		in, err = r.ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			panic(err)
		}

		if in = strings.TrimSpace(in); len(in) > 0 {
			break
		}
	}

	fmt.Println("")

	return
}

// JSON encode + base64 a SessionDescription.
func encode(obj *webrtc.SessionDescription) string {
	b, err := json.Marshal(obj)
	if err != nil {
		panic(err)
	}

	return base64.StdEncoding.EncodeToString(b)
}

// Decode a base64 and unmarshal JSON into a SessionDescription.
func decode(in string, obj *webrtc.SessionDescription) {
	b, err := base64.StdEncoding.DecodeString(in)
	if err != nil {
		panic(err)
	}

	if err = json.Unmarshal(b, obj); err != nil {
		panic(err)
	}
}
