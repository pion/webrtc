module github.com/pion/webrtc/v5

go 1.24.0

require (
	github.com/pion/bwe v0.0.1
	github.com/pion/datachannel v1.6.4
	github.com/pion/dtls/v4 v4.0.1
	github.com/pion/format v0.0.1
	github.com/pion/ice/v5 v5.0.0-rc.9
	github.com/pion/interceptor v1.0.0-rc.1
	github.com/pion/logging v0.2.4
	github.com/pion/randutil v0.1.0
	github.com/pion/rtcp v1.2.20
	github.com/pion/rtp v1.10.6
	github.com/pion/sctp v1.12.1
	github.com/pion/sdp/v3 v3.0.20
	github.com/pion/srtp/v3 v3.1.3
	github.com/pion/stun/v5 v5.0.0-rc.3
	github.com/pion/transport/v5 v5.1.5
	github.com/pion/turn/v6 v6.0.0-rc.1
	github.com/sclevine/agouti v3.0.0+incompatible
	github.com/stretchr/testify v1.12.1
	golang.org/x/net v0.50.0
)

require (
	github.com/google/uuid v1.6.0 // indirect
	github.com/onsi/ginkgo v1.16.5 // indirect
	github.com/onsi/gomega v1.17.0 // indirect
	github.com/pion/mdns/v2 v2.2.2 // indirect
	github.com/wlynxg/anet v0.0.5 // indirect
	go.yaml.in/yaml/v3 v3.0.5 // indirect
	golang.org/x/crypto v0.48.0 // indirect
	golang.org/x/sys v0.41.0 // indirect
	golang.org/x/time v0.14.0 // indirect
)

replace github.com/pion/interceptor => github.com/pion/interceptor v0.1.52-0.20261130141456-3919e76c83a0

replace github.com/pion/bwe v0.0.1 => github.com/pion/bwe v0.0.0-20261130141513-51d5c2d0b311
