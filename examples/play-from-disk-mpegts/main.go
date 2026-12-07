// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

//go:build !js

// play-from-disk-mpegts demonstrates how to send video to your browser from a MPEG-TS file saved to disk.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/pion/format/mpegts"
	"github.com/pion/webrtc/v5"
	"github.com/pion/webrtc/v5/pkg/media"
)

const (
	videoFileName   = "output.ts"
	mpegtsClockRate = 90000
)

func main() { //nolint:cyclop
	// Open a MPEG-TS file and start reading using our MPEG-TS Reader
	file, err := os.Open(videoFileName)
	if err != nil {
		panic(err)
	}

	ts, err := mpegts.NewReader(file)
	if err != nil {
		panic(err)
	}

	if len(ts.Tracks()) == 0 {
		panic("Could not find a H264 or H265 track in `" + videoFileName + "`")
	}

	// Determine video codec
	var trackCodec string
	switch codec := ts.Tracks()[0].Codec; codec {
	case mpegts.CodecH264:
		trackCodec = webrtc.MimeTypeH264
	case mpegts.CodecH265:
		trackCodec = webrtc.MimeTypeH265
	default:
		panic(fmt.Sprintf("Unable to handle codec %s", codec))
	}

	// Create a new RTCPeerConnection
	peerConnection, err := webrtc.NewPeerConnection(webrtc.Configuration{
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

	connectedCtx, connectedCtxCancel := context.WithCancel(context.Background())

	// Create a video track
	videoTrack, err := webrtc.NewTrackLocalStaticSample(
		webrtc.RTPCodecCapability{MimeType: trackCodec}, "video", "pion",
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
	// like NACK this needs to be called.
	go func() {
		rtcpBuf := make([]byte, 1500)
		for {
			if _, _, rtcpErr := rtpSender.Read(rtcpBuf); rtcpErr != nil {
				return
			}
		}
	}()

	go func() {
		// Wait for connection established
		<-connectedCtx.Done()

		// Send our video file frame at a time. Pace our sending so we send it at the same speed it should be played back as.
		// This isn't required since the video is timestamped, but we will such much higher loss if we send all at once.
		//
		// The duration of a frame is the difference between its timestamp and the next one.
		var duration time.Duration
		nextFrame := time.Now()

		accessUnit, tsErr := ts.NextAccessUnit()
		for tsErr == nil {
			// The data is only valid until the next call to NextAccessUnit
			frame, dts := bytes.Clone(accessUnit.Data), accessUnit.DTS

			if accessUnit, tsErr = ts.NextAccessUnit(); tsErr == nil {
				duration = time.Duration(accessUnit.DTS-dts) * time.Second / mpegtsClockRate
			}

			if writeErr := videoTrack.WriteSample(media.Sample{Data: frame, Duration: duration}); writeErr != nil {
				panic(writeErr)
			}

			nextFrame = nextFrame.Add(duration)
			time.Sleep(time.Until(nextFrame))
		}

		if !errors.Is(tsErr, io.EOF) {
			panic(tsErr)
		}

		fmt.Printf("All video frames parsed and sent")
		os.Exit(0)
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

		if state == webrtc.PeerConnectionStateConnected {
			connectedCtxCancel()
		}

		if state == webrtc.PeerConnectionStateFailed {
			// Wait until PeerConnection has had no network activity for 30 seconds or another failure.
			// It may be reconnected using an ICE Restart.
			// Use webrtc.PeerConnectionStateDisconnected if you are interested in detecting faster timeout.
			// Note that the PeerConnection may come back from PeerConnectionStateDisconnected.
			fmt.Println("Peer Connection has gone to failed exiting")
			os.Exit(0)
		}

		if state == webrtc.PeerConnectionStateClosed {
			// PeerConnection was explicitly closed. This usually happens from a DTLS CloseNotify
			fmt.Println("Peer Connection has gone to closed exiting")
			os.Exit(0)
		}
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

	// Block forever
	select {}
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
