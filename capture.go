package main

import (
	"context"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"time"
)

// ffmpegBin is ffmpeg as configure resolved it; without ffmpeg the module
// records frames but cannot assemble the videos. Guarded by ffmpegMu:
// configure writes it while routes and assemblies read it.
var (
	ffmpegMu  sync.RWMutex
	ffmpegBin = "ffmpeg"
)

// ffmpegPath answers ffmpeg as configure resolved it.
func ffmpegPath() string {
	ffmpegMu.RLock()
	defer ffmpegMu.RUnlock()
	return ffmpegBin
}

// setFFmpegPath records where ffmpeg is.
func setFFmpegPath(p string) {
	ffmpegMu.Lock()
	ffmpegBin = p
	ffmpegMu.Unlock()
}

// resolveFFmpeg looks ffmpeg up on the server's PATH and records it, and
// reports whether it is there. Every lookup of ffmpeg is in this file.
func resolveFFmpeg() bool {
	p, err := exec.LookPath("ffmpeg")
	if err != nil {
		return false
	}
	setFFmpegPath(p)
	return true
}

// ffmpegFound reports whether ffmpeg is where configure found it.
func ffmpegFound() bool {
	_, err := exec.LookPath(ffmpegPath())
	return err == nil
}

// ffmpegAssemble assembles the session's frames into one H.264 MP4. The
// frames are named %09d.jpg, so the image2 demuxer reads them in order.
// yuv420p needs even dimensions, hence the scale filter. The whole run is
// bounded by a timeout: a stuck encoder must not hold a session forever.
func ffmpegAssemble(ctx context.Context, framesDir, outPath string, fps, crf int) error {
	// The timeout grows with the frame count: a stuck encoder must not hold
	// a session forever, but a long print at a 1 s interval is legitimate.
	n, _ := countFrames(framesDir)
	asmCtx, cancel := context.WithTimeout(ctx, 10*time.Minute+time.Duration(n)*time.Second/10)
	defer cancel()
	// Memory: one decoder thread that refuses a picture over the size
	// keepFrame allows, every picture fitted inside 1920 by 1080 (portrait
	// ones too) before the encoder, and a short lookahead keep a 4K
	// recording at about 300 MB (measured), well inside the module's
	// budget. ffmpeg may read only files: its input is the frames directory.
	cmd := exec.CommandContext(asmCtx, ffmpegPath(),
		"-hide_banner", "-loglevel", "error", "-y",
		"-protocol_whitelist", "file",
		"-threads", "1",
		"-max_pixels", strconv.Itoa(maxCodedPixels),
		"-framerate", fmt.Sprintf("%d", fps),
		"-i", filepath.Join(framesDir, "%09d.jpg"),
		"-vf", "scale=w='min(1920,iw)':h='min(1080,ih)':force_original_aspect_ratio=decrease:force_divisible_by=2",
		"-c:v", "libx264", "-pix_fmt", "yuv420p",
		"-crf", fmt.Sprintf("%d", crf),
		// Output-side thread caps: placed after -i they limit the x264
		// encoder, whose frame-thread buffers (one set per core at auto)
		// are what blew the memory budget at 1080p+. rc-lookahead (default
		// 40) buffers that many full-resolution frames; 20 bounds it.
		"-threads", "2", "-filter_threads", "1",
		"-x264-params", "rc-lookahead=10",
		"-movflags", "+faststart",
		outPath,
	)
	// ffmpeg's own output is not shown: it names server paths. The run's
	// exit status is enough to tell the operator it failed.
	cmd.Stderr = io.Discard
	if err := cmd.Run(); err != nil {
		if asmCtx.Err() != nil {
			return fmt.Errorf("ffmpeg did not finish assembling the video in time")
		}
		return fmt.Errorf("ffmpeg could not assemble the video")
	}
	return nil
}
