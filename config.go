package main

import (
	"fmt"
	"sync/atomic"
)

// config is the effective settings: the manifest defaults with the operator's
// config block written over them, delivered on plugin.configure.
type config struct {
	Enabled          bool  `json:"enabled"`
	FrameIntervalSec int   `json:"frame_interval_seconds"`
	VideoFPS         int   `json:"video_fps"`
	VideoCRF         int   `json:"video_crf"`
	KeepPrints       int   `json:"keep_prints"`
	MaxFrameBytes    int64 `json:"max_frame_bytes"`
	// MaxFrames caps the frames of one recording; a longer print is thinned
	// (every other frame dropped, half the rate after) instead of growing.
	MaxFrames int `json:"max_frames"`
	// CameraHosts lists the hosts, comma-separated, an RTSP stream may be
	// on: the egress module.yaml declares. Empty allows none.
	CameraHosts string `json:"camera_hosts"`
	// CameraStreams assigns each printer its RTSP stream: comma-separated
	// <printer-id>=<host>[:554]/<path> entries (feed.go).
	CameraStreams string `json:"camera_streams"`
}

func defaultConfig() config {
	return config{
		Enabled:          true,
		FrameIntervalSec: 10,
		VideoFPS:         24,
		VideoCRF:         23,
		KeepPrints:       5,
		MaxFrameBytes:    8 << 20,
		MaxFrames:        3600,
	}
}

// validate refuses a config the module cannot work with, so a bad operator
// write stops the instance at configure instead of failing per print.
func (c config) validate() error {
	if c.FrameIntervalSec < 1 || c.FrameIntervalSec > 86400 {
		return fmt.Errorf("connect-timelapse: frame_interval_seconds %d is outside [1, 86400]", c.FrameIntervalSec)
	}
	if c.VideoFPS < 1 || c.VideoFPS > 120 {
		return fmt.Errorf("connect-timelapse: video_fps %d is outside [1, 120]", c.VideoFPS)
	}
	if c.VideoCRF < 0 || c.VideoCRF > 51 {
		return fmt.Errorf("connect-timelapse: video_crf %d is outside [0, 51]", c.VideoCRF)
	}
	if c.KeepPrints < 1 || c.KeepPrints > 50 {
		return fmt.Errorf("connect-timelapse: keep_prints %d is outside [1, 50]", c.KeepPrints)
	}
	if c.MaxFrames < 100 || c.MaxFrames > 20000 {
		return fmt.Errorf("connect-timelapse: max_frames %d is outside [100, 20000]", c.MaxFrames)
	}
	if c.MaxFrameBytes < 1024 || c.MaxFrameBytes > 8<<20 {
		return fmt.Errorf("connect-timelapse: max_frame_bytes %d is outside [1024, 8388608]", c.MaxFrameBytes)
	}
	return nil
}

// settingsStore holds the config atomically so routes and the event loop read
// the same value.
type settingsStore struct {
	held atomic.Value // config
}

func (s *settingsStore) load() config {
	if v := s.held.Load(); v != nil {
		return v.(config)
	}
	return defaultConfig()
}
