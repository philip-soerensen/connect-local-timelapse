module github.com/philip-soerensen/connect-local-timelapse

go 1.26.11

require (
	github.com/bluenviron/gortsplib/v5 v5.7.1
	github.com/bluenviron/mediacommon/v2 v2.10.1
	github.com/pion/rtp v1.10.6
	github.com/prusa3d/prusa-connect/sdk v0.0.0
	gopkg.in/yaml.v3 v3.0.1
)

require (
	github.com/google/uuid v1.6.0 // indirect
	github.com/gorilla/websocket v1.5.3 // indirect
	github.com/pion/logging v0.2.4 // indirect
	github.com/pion/randutil v0.1.0 // indirect
	github.com/pion/rtcp v1.2.20 // indirect
	github.com/pion/sdp/v3 v3.0.20 // indirect
	github.com/pion/srtp/v3 v3.1.3 // indirect
	github.com/pion/transport/v5 v5.1.1 // indirect
	golang.org/x/net v0.63.0 // indirect
	golang.org/x/sys v0.50.0 // indirect
)

replace github.com/prusa3d/prusa-connect/sdk => ./.core/sdk
