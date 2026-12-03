package main

// feed.go is shared, byte for byte, by failure-detector and connect-timelapse.
// Edit it in one module and copy it to the other.
//
// It is a printer's RTSP picture source: the module pulls one JPEG per
// interval from an RTSP stream and uses it itself. Connect makes no pictures
// out of an RTSP stream (a camera's stream_url only feeds the live view), so a
// camera that only streams RTSP, such as the Buddy3D camera, has no stills for
// a module to read; this is how the module gets its frames anyway. Pure Go has
// no H.264 decoder and marketplace builds are CGO_ENABLED=0, hence ffmpeg for
// the one decode.
//
// Which stream a printer's frames come from is the administrator's choice
// alone: the camera_streams option assigns one stream to each printer, and
// its host must be in camera_hosts, the option module.yaml declares as egress.
// A person who may operate the printer only turns the source on and types the
// camera's user name and password; nobody picks a host or a path on a tab.
//
// The pictures stay in the module: nothing is handed to Connect, so taking
// them needs no permission on the printer or the camera. The source pulls
// only while the module wants frames (want), at the module's interval.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/auth"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/bluenviron/gortsplib/v5/pkg/liberrors"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h265"
	"github.com/pion/rtp"
	"github.com/prusa3d/prusa-connect/sdk/accessapi"
	"github.com/prusa3d/prusa-connect/sdk/routesapi"
)

const (
	// maxGrabBytes bounds one frame ffmpeg may hand back: the host's own
	// cap on a camera frame.
	maxGrabBytes = 8 << 20
	// rtspFile holds the sources in the module's data directory.
	rtspFile = "rtsp-sources.json"
	// maskedSecret is what a user name or password is shown as. The server
	// masks camera credentials with the same word.
	maskedSecret = "xxxxx"
	// idlePoll is how often a source asks whether the module wants frames
	// while it does not.
	idlePoll = 5 * time.Second
	// minPull bounds the interval from below, whatever the module asks.
	minPull = 5 * time.Second
	// maxPullBackoff is the longest wait after failures.
	maxPullBackoff = 5 * time.Minute
	// authPause is the least time between a login the camera refused and
	// the next one, whatever is saved in between: a camera is never asked to
	// check passwords faster than this (some lock the account).
	authPause = 5 * time.Minute
	// maxRTSPURL bounds a stream address.
	maxRTSPURL = 2048
	// maxCredential bounds a user name or password.
	maxCredential = 256
)

// rtspConf is one printer's RTSP source, as stored: the credentials of the
// camera assigned to the printer in camera_streams. The stream itself is not
// stored; it is read from the option before every pull.
type rtspConf struct {
	Printer  string `json:"printer"`
	User     string `json:"user,omitempty"`
	Password string `json:"password,omitempty"`
	// RTSPURL is the whole address an earlier version stored. load keeps its
	// user name and password and drops it.
	RTSPURL string `json:"rtsp_url,omitempty"`
}

// rtspState is how one source is doing, kept in memory.
type rtspState struct {
	LastFrame time.Time
	LastError string
	Failures  int
	// Stopped is set when the camera refused the credentials: the source
	// waits for new ones instead of retrying a login that fails.
	Stopped bool
}

// publicRTSP is one printer's source as the routes answer it. The user name
// and password are only ever answered as the mask, and the stream with
// everything after its host masked.
type publicRTSP struct {
	Printer string `json:"printer"`
	// Saved is whether the printer takes its frames from RTSP.
	Saved bool `json:"saved"`
	// Assigned is whether camera_streams assigns the printer a usable stream.
	Assigned bool `json:"assigned"`
	// Problem says why the assignment is not usable, when it is not.
	Problem   string `json:"problem,omitempty"`
	Stream    string `json:"stream,omitempty"`
	Host      string `json:"host,omitempty"`
	User      string `json:"user"`
	Password  string `json:"password"`
	LastFrame string `json:"last_frame,omitempty"`
	LastError string `json:"last_error,omitempty"`
	Stopped   bool   `json:"stopped,omitempty"`
	// NextLogin is when the camera is asked again after it refused a login.
	NextLogin string `json:"next_login,omitempty"`
}

// rtspHooks is what the module tells the sources.
type rtspHooks struct {
	// want reports whether the module wants a frame of the printer now, such
	// as while it prints. A source that is not wanted pulls nothing.
	want func(ctx context.Context, printer string) bool
	// interval is how long to wait between two frames of the printer.
	interval func(printer string) time.Duration
	// frame hands one JPEG to the module.
	frame func(ctx context.Context, printer string, jpeg []byte)
	// hosts answers the camera_hosts option: the hosts a stream may be on.
	hosts func() []string
	// streams answers the camera_streams option: <printer-id>=<stream>.
	streams func() []string
}

// rtspSources runs one goroutine per printer with an RTSP source.
type rtspSources struct {
	mu      sync.Mutex
	dir     string
	confs   map[string]rtspConf
	state   map[string]*rtspState
	cancels map[string]context.CancelFunc
	// refused is when each printer's camera last refused a login. It
	// outlives set and remove, so saving or removing a source again does not
	// buy another login sooner.
	refused map[string]time.Time
	ctx     context.Context
	hooks   rtspHooks
}

func newRTSPSources(hooks rtspHooks) *rtspSources {
	return &rtspSources{
		confs:   map[string]rtspConf{},
		state:   map[string]*rtspState{},
		cancels: map[string]context.CancelFunc{},
		refused: map[string]time.Time{},
		hooks:   hooks,
	}
}

// load reads the stored sources from dir. It is called from
// plugin.configure, which may come again; the same dir changes nothing.
func (s *rtspSources) load(dir string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if dir == "" || dir == s.dir {
		return
	}
	// Another data directory: the sources of the old one are not carried
	// into it.
	for p, cancel := range s.cancels {
		cancel()
		delete(s.cancels, p)
	}
	s.confs, s.state = map[string]rtspConf{}, map[string]*rtspState{}
	s.dir = dir
	raw, err := os.ReadFile(filepath.Join(dir, rtspFile))
	if err != nil {
		return
	}
	var stored []rtspConf
	if err := json.Unmarshal(raw, &stored); err != nil {
		slog.Warn("the stored RTSP sources could not be read", "error", err)
		return
	}
	converted := false
	for _, c := range stored {
		if c.Printer == "" {
			continue
		}
		if c.RTSPURL != "" {
			// An earlier version stored the whole address. Its user name
			// and password are kept; the stream now comes from
			// camera_streams.
			if u, err := url.Parse(c.RTSPURL); err == nil && u.User != nil && c.User == "" && c.Password == "" {
				c.User = u.User.Username()
				c.Password, _ = u.User.Password()
			}
			c.RTSPURL = ""
			converted = true
		}
		s.confs[c.Printer] = c
	}
	if converted {
		if err := s.saveLocked(); err != nil {
			slog.Warn("the stored RTSP sources could not be rewritten", "error", err)
		}
		slog.Info("RTSP sources now take their stream from the camera_streams setting; their user names and passwords were kept", "printers", len(s.confs))
	}
	s.startAllLocked()
}

// run starts the sources and keeps them until ctx ends.
func (s *rtspSources) run(ctx context.Context) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		slog.WarnContext(ctx, "ffmpeg is not installed on the server: RTSP picture sources take no pictures until it is")
	}
	s.mu.Lock()
	s.ctx = ctx
	s.startAllLocked()
	n := len(s.confs)
	s.mu.Unlock()
	slog.InfoContext(ctx, "RTSP picture sources started", "printers", n)
	<-ctx.Done()
}

// has reports whether the printer has an RTSP source. A module ignores
// Connect's snapshots of such a printer, so no frame is used twice.
func (s *rtspSources) has(printer string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.confs[printer]
	return ok
}

// startAllLocked starts every stored source that is not running. s.mu is held.
func (s *rtspSources) startAllLocked() {
	if s.ctx == nil {
		return
	}
	for printer := range s.confs {
		if _, running := s.cancels[printer]; !running {
			s.startLocked(printer)
		}
	}
}

// startLocked (re)starts one source. s.mu is held.
func (s *rtspSources) startLocked(printer string) {
	if cancel, ok := s.cancels[printer]; ok {
		cancel()
		delete(s.cancels, printer)
	}
	s.state[printer] = &rtspState{}
	if s.ctx == nil {
		return
	}
	ctx, cancel := context.WithCancel(s.ctx)
	s.cancels[printer] = cancel
	go s.loop(ctx, printer)
}

// stream answers the checked stream camera_streams assigns to printer.
func (s *rtspSources) stream(printer string) (string, error) {
	return assignedStream(s.hooks.streams(), s.hooks.hosts(), printer)
}

// set turns on one printer's source with the camera's credentials. A user
// name or password sent back as the mask keeps the stored one. Saving what
// is stored already changes nothing: a source stopped by a refused login
// stays stopped until other credentials are saved.
func (s *rtspSources) set(printer, user, password string) error {
	if printer == "" {
		return &badSource{errors.New("the source names no printer")}
	}
	for _, v := range []string{user, password} {
		if err := checkCredential(v); err != nil {
			return &badSource{err}
		}
	}
	if _, err := s.stream(printer); err != nil {
		return &badSource{err}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	old, had := s.confs[printer]
	if user == maskedSecret {
		if !had || old.User == "" {
			return &badSource{errors.New("type the camera's user name: none is saved")}
		}
		user = old.User
	}
	if password == maskedSecret {
		if !had || old.Password == "" {
			return &badSource{errors.New("type the camera's password: none is saved")}
		}
		password = old.Password
	}
	c := rtspConf{Printer: printer, User: user, Password: password}
	if had && old == c {
		return nil
	}
	s.confs[printer] = c
	if err := s.saveLocked(); err != nil {
		return err
	}
	s.startLocked(printer)
	return nil
}

// checkCredential refuses a user name or password that is too long or holds
// control characters.
func checkCredential(v string) error {
	if len(v) > maxCredential {
		return errors.New("the user name or password is too long")
	}
	for _, r := range v {
		if unicode.IsControl(r) {
			return errors.New("the user name or password holds a control character")
		}
	}
	return nil
}

// remove stops and forgets one printer's source. When the camera last
// refused a login is kept.
func (s *rtspSources) remove(printer string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cancel, ok := s.cancels[printer]; ok {
		cancel()
		delete(s.cancels, printer)
	}
	delete(s.confs, printer)
	delete(s.state, printer)
	return s.saveLocked()
}

// saveLocked writes the sources atomically. s.mu is held.
func (s *rtspSources) saveLocked() error {
	if s.dir == "" {
		return errors.New("the module was granted no data directory")
	}
	list := make([]rtspConf, 0, len(s.confs))
	for _, c := range s.confs {
		list = append(list, c)
	}
	raw, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(s.dir, rtspFile+".tmp")
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, filepath.Join(s.dir, rtspFile)); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// public is one printer's source as the routes answer it, saved or not: the
// tab shows the stream an administrator assigned before anything is saved.
func (s *rtspSources) public(printer string) publicRTSP {
	out := publicRTSP{Printer: printer}
	if stream, err := s.stream(printer); err == nil {
		out.Assigned = true
		out.Stream = publicAddress(stream)
		if u, err := url.Parse(stream); err == nil {
			out.Host = u.Hostname()
		}
	} else {
		out.Problem = err.Error() // a fixed sentence: never the address
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if c, ok := s.confs[printer]; ok {
		out.Saved = true
		if c.User != "" {
			out.User = maskedSecret
		}
		if c.Password != "" {
			out.Password = maskedSecret
		}
	}
	if st := s.state[printer]; st != nil && out.Saved {
		if !st.LastFrame.IsZero() {
			out.LastFrame = st.LastFrame.UTC().Format(time.RFC3339)
		}
		out.LastError = st.LastError
		out.Stopped = st.Stopped
	}
	if at, ok := s.refused[printer]; ok && out.Saved && time.Since(at) < authPause {
		out.NextLogin = at.Add(authPause).UTC().Format(time.RFC3339)
	}
	return out
}

// printers lists the printers with a source.
func (s *rtspSources) printers() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.confs))
	for p := range s.confs {
		out = append(out, p)
	}
	return out
}

// loginWait answers how long the printer's camera must not be asked to log
// in yet, after it refused a login.
func (s *rtspSources) loginWait(printer string) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	if at, ok := s.refused[printer]; ok {
		if wait := authPause - time.Since(at); wait > 0 {
			return wait
		}
	}
	return 0
}

// loop takes a picture per interval while the module wants one, until ctx
// ends. Failures back off, and a refused login stops the source until other
// credentials are saved, and holds the next login back for authPause.
func (s *rtspSources) loop(ctx context.Context, printer string) {
	for ctx.Err() == nil {
		if !s.hooks.want(ctx, printer) {
			if !sleepCtx(ctx, idlePoll) {
				return
			}
			continue
		}
		if wait := s.loginWait(printer); wait > 0 {
			if !sleepCtx(ctx, min(wait, idlePoll)) {
				return
			}
			continue
		}
		interval := max(s.hooks.interval(printer), minPull)
		stream, jpeg, err := s.pull(ctx, printer)
		if ctx.Err() != nil {
			return
		}
		wait := interval
		s.mu.Lock()
		st := s.state[printer]
		if st == nil {
			st = &rtspState{}
			s.state[printer] = st
		}
		if err == nil {
			st.LastFrame, st.LastError, st.Failures = time.Now(), "", 0
			delete(s.refused, printer)
		} else {
			st.Failures++
			st.LastError = err.Error() // a fixed summary: never what the camera or ffmpeg said
			if authRefused(err) {
				st.Stopped = true
				s.refused[printer] = time.Now()
			}
			wait = backoff(interval, st.Failures)
		}
		stopped, failures := st.Stopped, st.Failures
		s.mu.Unlock()
		if err == nil {
			s.hooks.frame(ctx, printer, jpeg)
		} else {
			slog.WarnContext(ctx, "an RTSP picture could not be taken", "printer", printer,
				"stream", publicAddress(stream), "failures", failures, "stopped", stopped, "error", err.Error())
		}
		if stopped {
			// Only other credentials restart it: retrying a refused password
			// is what locks some cameras' accounts.
			<-ctx.Done()
			return
		}
		if !sleepCtx(ctx, wait) {
			return
		}
	}
}

// pull takes one picture of the printer's assigned stream. The assignment is
// read again for every pull, so a stream the administrator changed or
// removed is never pulled from again. A panic while reading what a camera
// sent is one failed pull, not the end of the module.
func (s *rtspSources) pull(ctx context.Context, printer string) (stream string, jpeg []byte, err error) {
	defer func() {
		if r := recover(); r != nil {
			slog.ErrorContext(ctx, "taking an RTSP picture panicked", "printer", printer, "panic", fmt.Sprint(r))
			jpeg, err = nil, errors.New("the camera's picture could not be taken")
		}
	}()
	s.mu.Lock()
	c, ok := s.confs[printer]
	s.mu.Unlock()
	if !ok {
		return "", nil, errors.New("the source was removed")
	}
	stream, err = s.stream(printer)
	if err != nil {
		return "", nil, err
	}
	jpeg, err = ffmpegGrab(ctx, stream, c.User, c.Password, maxGrabBytes)
	return stream, jpeg, err
}

// sleepCtx waits d, and reports false when ctx ended first.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// backoff doubles the wait per consecutive failure, up to maxPullBackoff.
func backoff(interval time.Duration, failures int) time.Duration {
	wait := interval
	for i := 1; i < failures && wait < maxPullBackoff; i++ {
		wait *= 2
	}
	return min(wait, maxPullBackoff)
}

// grabSlots bounds the grabs this module runs at once, whatever the number of
// printers with an RTSP source: each holds an RTSP session and, briefly, an
// ffmpeg process, which count against the module's memory budget.
var grabSlots = make(chan struct{}, 2)

// grabTimeout bounds one grab: connect, describe, set up, play, wait for a
// keyframe, decode it. A camera slower than this counts as a failure (and
// backs off), so a slow camera cannot hold a slot for long.
const grabTimeout = 20 * time.Second

// maxStderr bounds what is kept of ffmpeg's error output; it is never shown.
const maxStderr = 16 << 10

// Bounds on the picture a frame may declare: 4096 pixels a side and 4096 by
// 2160 in all (4K). Decoding an ordinary 4K keyframe takes ffmpeg about
// 110 to 200 MB, depending on its chroma format and bit depth.
const (
	maxFrameSide   = 4096
	maxFramePixels = 4096 * 2160
	// maxCodedPixels bounds the picture a decoder holds for a frame within
	// those bounds: decoders round each side up to whole 16-pixel blocks
	// (4096 by 2160 is coded as 4096 by 2176).
	maxCodedPixels = maxFramePixels + 16*(maxFrameSide+2160) + 256
)

var (
	// errCameraAuth is the summary of a camera that refused the login.
	errCameraAuth = errors.New("the camera refused the user name or password")
	// errCameraUnreachable is one sentence for every reason a camera is not
	// reached (refused, timed out, not allowed), so it says nothing about
	// which internal hosts answer.
	errCameraUnreachable = errors.New("the camera could not be reached on port 554")
	// errRTSPRedirect is the answer to a camera that redirects elsewhere.
	errRTSPRedirect = errors.New("the camera answered with a redirect to another address, which this extension does not follow: use the address it redirects to")
	// errNoVideo is the answer to a stream with no H.264 or H.265 video.
	errNoVideo = errors.New("the camera's stream has no H.264 or H.265 video")
	// errBasicOnly is the answer to a camera that offers no Digest login.
	errBasicOnly = errors.New("the camera offers only a login that sends the password readable (Basic), which this extension does not use: turn on Digest login on the camera")
	// errStreamCredentials refuses a stream address that carries a login.
	errStreamCredentials = errors.New("a camera_streams entry holds no user name or password: the printer's operator types them on the tab")
	// errTooLarge is the answer to a stream declaring a huge picture.
	errTooLarge = errors.New("the camera's picture is larger than 4096 pixels a side or 4096 by 2160 in all")
)

// ffmpegGrab takes one JPEG frame from an RTSP camera: stream is the
// checked address, without credentials; user and password are the camera's
// login, if it has one.
//
// This process speaks RTSP itself (gortsplib), over TCP only, and connects
// only to the checked host on port 554 (dialCamera): a redirect to another
// host or port cannot connect, so none is followed, and the credentials go
// nowhere else. It logs in with Digest only, which never sends the password
// itself. It takes the first complete keyframe of the H.264 or H.265 video,
// checks the picture size the stream declares, and hands only those bytes to
// ffmpeg on its stdin. ffmpeg opens no network connection at all (its
// protocol whitelist is "pipe"), and neither the address nor any credential
// is on its command line.
//
// The errors it answers are fixed sentences: what a camera or ffmpeg says
// never reaches an answer or a log line.
func ffmpegGrab(ctx context.Context, stream, user, password string, maxBytes int64) ([]byte, error) {
	if err := checkRTSPURL(stream, nil); err != nil {
		return nil, err
	}
	if hasUserinfo(stream) {
		return nil, errStreamCredentials
	}
	select {
	case grabSlots <- struct{}{}:
		defer func() { <-grabSlots }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	grabCtx, cancel := context.WithTimeout(ctx, grabTimeout)
	defer cancel()
	frame, codec, err := keyframe(grabCtx, stream, user, password, maxBytes)
	if err != nil {
		return nil, err
	}
	return decodeKeyframe(grabCtx, frame, codec, maxBytes)
}

// keyframe fetches the first complete keyframe of the camera's video, as an
// Annex-B elementary stream with its parameter sets, and names its codec
// ("h264" or "hevc", as ffmpeg's demuxers are named).
func keyframe(ctx context.Context, stream, user, password string, maxBytes int64) ([]byte, string, error) {
	u, err := base.ParseURL(stream)
	if err != nil {
		return nil, "", errors.New("the address is not an rtsp:// address")
	}
	if user != "" || password != "" {
		u.User = url.UserPassword(user, password)
	}
	// The one address a grab may connect to. checkRTSPURL has already held
	// the port to 554 (or none, which is 554); tests reach a fake camera on
	// another port through keyframe directly.
	port := u.Port()
	if port == "" {
		port = "554"
	}
	target := net.JoinHostPort(u.Hostname(), port)
	tcp := gortsplib.ProtocolTCP
	var redirected atomic.Bool
	// One connection per grab: the RTSP client dials again only to follow a
	// redirect (to this host or another), and none is followed.
	var dials atomic.Int32
	c := gortsplib.Client{
		Scheme:       "rtsp",
		Host:         u.Host,
		Protocol:     &tcp,
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 10 * time.Second,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			if dials.Add(1) > 1 {
				return nil, errRTSPRedirect
			}
			return dialCamera(ctx, network, address, target)
		},
		ListenPacket: func(string, string) (net.PacketConn, error) {
			return nil, errors.New("this extension uses RTSP over TCP only")
		},
		// Digest only: Basic would send the password itself, readable by
		// anyone on the network path.
		AllowedAuthMethods: []auth.Method{auth.MethodDigestMD5, auth.MethodDigestSHA256},
		OnResponse: func(res *base.Response) {
			if res.StatusCode >= 300 && res.StatusCode < 400 {
				redirected.Store(true)
			}
		},
		// What a camera sends never reaches a log line: the client's own
		// defaults log every decode error and lost packet, without limit.
		OnDecodeError:     func(error) {},
		OnPacketsLost:     func(uint64) {},
		OnTransportSwitch: func(error) {},
	}
	if err := c.Start(); err != nil {
		return nil, "", errCameraUnreachable
	}
	defer c.Close()
	stop := context.AfterFunc(ctx, c.Close)
	defer stop()

	desc, _, err := c.Describe(u)
	if err != nil {
		return nil, "", summarizeRTSP(err, redirected.Load())
	}
	var (
		h264f *format.H264
		h265f *format.H265
	)
	medi := desc.FindFormat(&h264f)
	codec := "h264"
	if medi == nil {
		if medi = desc.FindFormat(&h265f); medi == nil {
			return nil, "", errNoVideo
		}
		codec = "hevc"
	}
	if _, err := c.Setup(desc.BaseURL, medi, 0, 0); err != nil {
		return nil, "", summarizeRTSP(err, redirected.Load())
	}

	done := make(chan []byte, 1)
	var failed error
	var mu sync.Mutex
	finish := func(b []byte, err error) {
		mu.Lock()
		defer mu.Unlock()
		if failed == nil && err != nil {
			failed = err
		}
		select {
		case done <- b:
		default:
		}
	}
	if h264f != nil {
		dec, err := h264f.CreateDecoder()
		if err != nil {
			return nil, "", errNoVideo
		}
		c.OnPacketRTP(medi, h264f, func(pkt *rtp.Packet) {
			defer recoverPacket(finish)
			au, err := dec.Decode(pkt)
			if err != nil || !h264.IsRandomAccess(au) {
				return
			}
			nalus := append([][]byte{}, au...)
			if h264f.PPS != nil {
				nalus = append([][]byte{h264f.PPS}, nalus...)
			}
			if h264f.SPS != nil {
				nalus = append([][]byte{h264f.SPS}, nalus...)
			}
			if err := checkH264Size(nalus); err != nil {
				finish(nil, err)
				return
			}
			b, err := h264.AnnexB(nalus).Marshal()
			if err != nil || int64(len(b)) > maxBytes {
				finish(nil, errors.New("the camera's keyframe could not be taken"))
				return
			}
			finish(b, nil)
		})
	} else {
		dec, err := h265f.CreateDecoder()
		if err != nil {
			return nil, "", errNoVideo
		}
		c.OnPacketRTP(medi, h265f, func(pkt *rtp.Packet) {
			defer recoverPacket(finish)
			au, err := dec.Decode(pkt)
			if err != nil || !h265.IsRandomAccess(au) {
				return
			}
			var nalus [][]byte
			for _, ps := range [][]byte{h265f.VPS, h265f.SPS, h265f.PPS} {
				if ps != nil {
					nalus = append(nalus, ps)
				}
			}
			nalus = append(nalus, au...)
			if err := checkH265Size(nalus); err != nil {
				finish(nil, err)
				return
			}
			b, err := h264.AnnexB(nalus).Marshal() // Annex B is the same for H.265
			if err != nil || int64(len(b)) > maxBytes {
				finish(nil, errors.New("the camera's keyframe could not be taken"))
				return
			}
			finish(b, nil)
		})
	}
	if _, err := c.Play(nil); err != nil {
		return nil, "", summarizeRTSP(err, redirected.Load())
	}
	select {
	case b := <-done:
		mu.Lock()
		err := failed
		mu.Unlock()
		if err != nil {
			return nil, "", err
		}
		return b, codec, nil
	case <-ctx.Done():
		return nil, "", errors.New("the camera sent no keyframe in time")
	}
}

// recoverPacket ends a grab whose packet callback panicked: what a camera
// sent is never the end of the module.
func recoverPacket(finish func([]byte, error)) {
	if r := recover(); r != nil {
		slog.Error("reading an RTSP packet panicked", "panic", fmt.Sprint(r))
		finish(nil, errors.New("the camera's keyframe could not be taken"))
	}
}

// dialCamera opens the one TCP connection a grab makes: to the checked host
// on port 554, and only to an address dialAllowed accepts (checked after DNS,
// so a name cannot be pointed at this server between check and connect).
// Any other address, such as the target of a redirect, is refused.
func dialCamera(ctx context.Context, network, address, target string) (net.Conn, error) {
	if network != "tcp" || !strings.EqualFold(address, target) {
		return nil, errRTSPRedirect
	}
	d := net.Dialer{Timeout: 10 * time.Second, Control: relayControl}
	conn, err := d.DialContext(ctx, "tcp", address)
	if err != nil {
		return nil, errCameraUnreachable
	}
	return conn, nil
}

// checkH264Size refuses an SPS that declares a picture beyond the bounds.
// Every SPS is checked, the one from the stream description and any sent in
// the keyframe itself, since the decoder uses the last. The size checked is
// the coded one, in the whole macroblocks the decoder allocates: the cropped
// size an SPS also declares may be small for a huge coded picture.
func checkH264Size(nalus [][]byte) error {
	seen := false
	for _, n := range nalus {
		if len(n) > 0 && h264.NALUType(n[0]&0x1f) == h264.NALUTypeSPS {
			var sps h264.SPS
			if err := sps.Unmarshal(n); err != nil {
				return errors.New("the camera's video parameters could not be read")
			}
			// A field-coded picture holds two map units per macroblock
			// row (H.264 7.4.2.1.1).
			rows := int64(2)
			if sps.FrameMbsOnlyFlag {
				rows = 1
			}
			w := (int64(sps.PicWidthInMbsMinus1) + 1) * 16
			h := rows * (int64(sps.PicHeightInMapUnitsMinus1) + 1) * 16
			if err := checkCodedSize(w, h); err != nil {
				return err
			}
			seen = true
		}
	}
	if !seen {
		return errors.New("the camera's video parameters could not be read")
	}
	return nil
}

// checkH265Size refuses an SPS that declares a picture beyond the bounds:
// its coded size, before the conformance window crops it.
func checkH265Size(nalus [][]byte) error {
	seen := false
	for _, n := range nalus {
		if len(n) > 1 && h265.NALUType((n[0]>>1)&0x3f) == h265.NALUType_SPS_NUT {
			var sps h265.SPS
			if err := sps.Unmarshal(n); err != nil {
				return errors.New("the camera's video parameters could not be read")
			}
			if err := checkCodedSize(int64(sps.PicWidthInLumaSamples), int64(sps.PicHeightInLumaSamples)); err != nil {
				return err
			}
			seen = true
		}
	}
	if !seen {
		return errors.New("the camera's video parameters could not be read")
	}
	return nil
}

// checkSize refuses a picture beyond the bounds.
func checkSize(w, h int) error {
	if w <= 0 || h <= 0 || w > maxFrameSide || h > maxFrameSide || w*h > maxFramePixels {
		return errTooLarge
	}
	return nil
}

// checkCodedSize refuses a coded picture (whole blocks, before cropping)
// beyond the bounds.
func checkCodedSize(w, h int64) error {
	if w <= 0 || h <= 0 || w > maxFrameSide || h > maxFrameSide || w*h > maxCodedPixels {
		return errTooLarge
	}
	return nil
}

// decodeKeyframe turns one keyframe into a JPEG with ffmpeg, which reads it
// from stdin and may open nothing but its pipes. One decoder thread: each
// thread holds frames of its own; an ordinary 4K keyframe then takes ffmpeg
// about 110 to 200 MB.
func decodeKeyframe(ctx context.Context, stream []byte, codec string, maxBytes int64) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "ffmpeg",
		"-hide_banner", "-loglevel", "error",
		"-threads", "1",
		"-protocol_whitelist", "pipe",
		"-max_pixels", strconv.Itoa(maxCodedPixels),
		"-f", codec, "-i", "pipe:0",
		"-frames:v", "1", "-q:v", "4", "-f", "mjpeg", "pipe:1",
	)
	cmd.Stdin = bytes.NewReader(stream)
	stdout := &cappedBuffer{limit: maxBytes}
	stderr := &cappedBuffer{limit: maxStderr}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	if err := cmd.Run(); err != nil || stdout.over {
		return nil, errors.New("ffmpeg could not decode the camera's keyframe")
	}
	out := stdout.Bytes()
	if len(out) < 3 || out[0] != 0xFF || out[1] != 0xD8 {
		return nil, errors.New("ffmpeg produced no JPEG")
	}
	return out, nil
}

// summarizeRTSP turns an RTSP client error into one fixed sentence.
func summarizeRTSP(err error, redirected bool) error {
	if redirected || errors.Is(err, errRTSPRedirect) {
		return errRTSPRedirect
	}
	var authSetup liberrors.ErrClientAuthSetup
	if errors.As(err, &authSetup) {
		return errBasicOnly
	}
	var status liberrors.ErrClientBadStatusCode
	if errors.As(err, &status) {
		switch status.Code {
		case base.StatusUnauthorized, base.StatusForbidden:
			return errCameraAuth
		case base.StatusNotFound:
			return errors.New("the camera has no stream at this address")
		}
		return errors.New("the camera refused the request")
	}
	return errCameraUnreachable
}

// authRefused reports whether the camera refused the login.
func authRefused(err error) bool { return errors.Is(err, errCameraAuth) }

// cappedBuffer keeps at most limit bytes and remembers that more came.
type cappedBuffer struct {
	bytes.Buffer
	limit int64
	over  bool
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	room := c.limit - int64(c.Len())
	if int64(len(p)) > room {
		c.over = true
		if room > 0 {
			c.Buffer.Write(p[:room])
		}
		return len(p), nil
	}
	return c.Buffer.Write(p)
}

// relayControl is the connect-time check of every camera connection. Tests
// that run a fake camera on 127.0.0.1 replace it; nothing else does.
var relayControl = dialAllowed

// dialAllowed refuses, at connect time and so after DNS, every address that
// is no camera on the network: loopback, unspecified, 0.0.0.0/8,
// link-local (which holds cloud metadata services), multicast, and the NAT64
// and cloud-metadata IPv6 ranges. A name resolving to one is refused like
// the literal.
func dialAllowed(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	ip := net.ParseIP(host)
	if ip == nil || !ipAllowed(ip) {
		return errCameraUnreachable
	}
	return nil
}

// blockedNets are IPv6 ranges no camera is in: NAT64 (which reaches IPv4
// addresses this check would otherwise refuse) and the cloud metadata
// address fd00:ec2::254.
var blockedNets = func() []*net.IPNet {
	var out []*net.IPNet
	for _, cidr := range []string{
		"64:ff9b::/96", "64:ff9b:1::/48", // NAT64
		"::/96",                  // IPv4-compatible IPv6
		"2002::/16", "2001::/32", // 6to4, Teredo
		"fd00:ec2::254/128", "100.100.100.200/32", "192.0.0.192/32", // cloud metadata
	} {
		_, n, _ := net.ParseCIDR(cidr)
		out = append(out, n)
	}
	return out
}()

// ipAllowed reports whether a camera may be at ip.
func ipAllowed(ip net.IP) bool {
	if v4 := ip.To4(); v4 != nil {
		ip = v4
		if v4[0] == 0 {
			return false
		}
	}
	for _, n := range blockedNets {
		if n.Contains(ip) {
			return false
		}
	}
	return !(ip.IsLoopback() || ip.IsUnspecified() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsInterfaceLocalMulticast() || ip.IsMulticast())
}

// rtspHostPort is a host[:port] as an RTSP address may name it: a DNS name or
// IPv4 address with at most one colon, or a bracketed IPv6 address. Anything
// else, such as host:8080:554, is refused, because ffmpeg and Go's URL
// parser would read the port of it differently.
var (
	rtspHostPort = regexp.MustCompile(`^[A-Za-z0-9.-]+(:[0-9]{1,5})?$`)
	rtspIPv6Port = regexp.MustCompile(`^\[([0-9A-Fa-f:.]+)\](:[0-9]{1,5})?$`)
)

// authorityOf cuts raw (scheme://authority/rest) into its userinfo and its
// host[:port], as written.
func authorityOf(raw string) (userinfo, hostport string, ok bool) {
	_, rest, ok := strings.Cut(raw, "://")
	if !ok {
		return "", "", false
	}
	if end := strings.IndexAny(rest, "/?#"); end >= 0 {
		rest = rest[:end]
	}
	if strings.Count(rest, "@") > 1 {
		return "", "", false
	}
	if at := strings.LastIndex(rest, "@"); at >= 0 {
		return rest[:at], rest[at+1:], true
	}
	return "", rest, true
}

// badSource is a source refused for what was asked, not for a failure of
// the server: its message is fit for the caller and holds no address.
type badSource struct{ err error }

func (b *badSource) Error() string { return b.err.Error() }
func (b *badSource) Unwrap() error { return b.err }

var (
	// errNoCameraHost refuses a stream whose host is not in camera_hosts,
	// the hosts module.yaml declares as egress.
	errNoCameraHost = errors.New("the stream's host is not in this extension's camera_hosts setting: an administrator adds it there (Settings, Extensions)")
	// errNoStream answers a printer camera_streams assigns no stream to.
	errNoStream = errors.New("no RTSP stream is assigned to this printer: an administrator adds <printer-id>=<stream> for it to this extension's camera_streams setting, and the stream's host to camera_hosts (Settings, Extensions)")
)

// assignedStream answers the stream camera_streams assigns to printer, as an
// rtsp:// address without credentials, checked against camera_hosts. An
// entry is <printer-id>=<host>[:554]/<path>[?<query>], with or without the
// rtsp:// scheme. A printer assigned none, or more than one, has no stream:
// nobody but the administrator picks which camera a printer's frames come
// from, and none comes from a host camera_hosts does not list.
func assignedStream(entries, hosts []string, printer string) (string, error) {
	var found []string
	for _, e := range entries {
		p, stream, ok := strings.Cut(strings.TrimSpace(e), "=")
		if ok && printer != "" && strings.TrimSpace(p) == printer && strings.TrimSpace(stream) != "" {
			found = append(found, strings.TrimSpace(stream))
		}
	}
	switch len(found) {
	case 0:
		return "", errNoStream
	case 1:
	default:
		return "", errors.New("camera_streams assigns this printer more than one stream: an administrator keeps one")
	}
	stream := found[0]
	if !strings.Contains(stream, "://") {
		stream = "rtsp://" + stream
	}
	if len(hosts) == 0 {
		return "", errNoCameraHost
	}
	if hasUserinfo(stream) {
		return "", errStreamCredentials
	}
	if err := checkRTSPURL(stream, hosts); err != nil {
		return "", err
	}
	return stream, nil
}

// normHost is a host as camera_hosts and a stream are compared: lower case,
// and an IP address in its one canonical form.
func normHost(h string) string {
	h = strings.ToLower(strings.TrimSpace(h))
	h = strings.TrimSuffix(strings.TrimPrefix(h, "["), "]")
	if ip := net.ParseIP(h); ip != nil {
		return ip.String()
	}
	return h
}

// checkRTSPURL accepts an rtsp:// address whose host is a plain DNS name, an
// IPv4 address or a bracketed IPv6 address, that is no loopback,
// unspecified, link-local, multicast or metadata address (ipAllowed), on the
// RTSP port module.yaml declares for egress (554, or no port), with no
// fragment, and, when allowed is not empty, only a host on that list. An
// address that holds the mask is refused. Its errors never echo the address.
func checkRTSPURL(raw string, allowed []string) error {
	if len(raw) > maxRTSPURL || strings.ContainsAny(raw, " \t\r\n\\#") {
		return errors.New("the RTSP address is too long, or holds whitespace, a backslash or a fragment (#)")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "rtsp" || u.Hostname() == "" || u.Opaque != "" {
		return errors.New("the address is not an rtsp:// address")
	}
	_, hostport, ok := authorityOf(raw)
	if !ok {
		return errors.New("the address names its host ambiguously")
	}
	if m := rtspIPv6Port.FindStringSubmatch(hostport); m != nil {
		if net.ParseIP(m[1]) == nil {
			return errors.New("the address names its host ambiguously")
		}
	} else if !rtspHostPort.MatchString(hostport) {
		return errors.New("the address names its host ambiguously: use host or host:554")
	}
	if port := u.Port(); port != "" && port != "554" {
		return fmt.Errorf("port %s is not the RTSP port this extension declares: use 554, or no port", port)
	}
	host := normHost(u.Hostname())
	if strings.HasSuffix(host, ".") {
		return errors.New("the address's host ends in a dot: write it without")
	}
	if ip := net.ParseIP(host); (ip != nil && !ipAllowed(ip)) || host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return errors.New("the address names a loopback, link-local or other address no camera is at")
	}
	if strings.Contains(raw, maskedSecret) {
		return errors.New("the RTSP address holds the mask (xxxxx)")
	}
	if len(allowed) > 0 {
		for _, h := range allowed {
			if normHost(h) == host {
				return nil
			}
		}
		return errNoCameraHost
	}
	return nil
}

// publicAddress is an address as the routes and logs show it: the scheme,
// host and port, with any userinfo shown as the mask and anything after the
// host (path, query, fragment) as /<mask>. Credentials can sit in every one
// of those parts, in forms no list of names catches (a token as the user
// name, NVR paths, odd keys), so none of them is shown.
func publicAddress(raw string) string {
	if raw == "" {
		return ""
	}
	userinfo, hostport, ok := authorityOf(raw)
	scheme, rest, okScheme := strings.Cut(raw, "://")
	if !ok || !okScheme || hostport == "" {
		return "(hidden)"
	}
	out := scheme + "://"
	if userinfo != "" {
		out += maskedSecret + "@"
	}
	out += hostport
	if i := strings.IndexAny(rest, "/?#"); i >= 0 && rest[i:] != "/" {
		out += "/" + maskedSecret
	}
	return out
}

// hasUserinfo reports whether raw carries a userinfo.
func hasUserinfo(raw string) bool {
	info, _, ok := authorityOf(raw)
	return ok && info != ""
}

// rtspRoutes mounts the RTSP source routes. They ask access.check about the
// caller on the printer the source belongs to, never about the module:
//
//	GET    /rtsp-sources            the saved sources of the printers the caller may observe
//	GET    /rtsp-sources/{printer}  the printer's source and assigned stream; 404 when the caller may not observe it
//	POST   /rtsp-sources/{printer}  turn it on: {user, password}; the caller must operate the printer
//	DELETE /rtsp-sources/{printer}  turn it off and forget the credentials; the caller must operate the printer
//
// No route takes a host or a path: the stream is the administrator's
// assignment in camera_streams. access answers the module's access client,
// nil before the wire is up; any error and no client are a no.
func (s *rtspSources) rtspRoutes(mux *http.ServeMux, access func() *accessapi.Client) {
	allowed := func(r *http.Request, action, printer string) bool {
		client := access()
		subject := routesapi.PrincipalOf(r)
		// An empty subject is the instance itself, which may see every
		// printer: never ask with it.
		if client == nil || subject == "" || printer == "" {
			return false
		}
		d, err := client.Check(r.Context(), accessapi.CheckParams{
			Subject: subject, Action: action, ObjectType: "device", ObjectID: printer,
		})
		return err == nil && d.Allowed
	}
	writeJSON := func(w http.ResponseWriter, status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}

	mux.HandleFunc("GET /rtsp-sources", func(w http.ResponseWriter, r *http.Request) {
		out := []publicRTSP{}
		for _, p := range s.printers() {
			if !allowed(r, "observe", p) {
				continue
			}
			if pub := s.public(p); pub.Saved {
				out = append(out, pub)
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"items": out})
	})

	mux.HandleFunc("GET /rtsp-sources/{printer}", func(w http.ResponseWriter, r *http.Request) {
		p := r.PathValue("printer")
		if !allowed(r, "observe", p) {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "no RTSP source for this printer"})
			return
		}
		writeJSON(w, http.StatusOK, s.public(p))
	})

	mux.HandleFunc("POST /rtsp-sources/{printer}", func(w http.ResponseWriter, r *http.Request) {
		p := r.PathValue("printer")
		if p == "" || strings.TrimSpace(p) != p {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "bad printer id"})
			return
		}
		var body struct {
			User     string `json:"user"`
			Password string `json:"password"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "bad json: send {\"user\", \"password\"}"})
			return
		}
		if !allowed(r, "operate", p) {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "the caller may not operate this printer"})
			return
		}
		if err := s.set(p, body.User, body.Password); err != nil {
			var bad *badSource
			if errors.As(err, &bad) {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()}) // a fixed sentence
				return
			}
			slog.WarnContext(r.Context(), "an RTSP source could not be saved", "printer", p, "error", err)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "the source could not be saved"})
			return
		}
		writeJSON(w, http.StatusOK, s.public(p))
	})

	mux.HandleFunc("DELETE /rtsp-sources/{printer}", func(w http.ResponseWriter, r *http.Request) {
		p := r.PathValue("printer")
		if !allowed(r, "operate", p) {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "the caller may not operate this printer"})
			return
		}
		if err := s.remove(p); err != nil {
			slog.WarnContext(r.Context(), "an RTSP source could not be removed", "printer", p, "error", err)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "the source could not be removed"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "printer": p})
	})
}

// callerRequired refuses every request that names no principal, before any
// route sees it, except GET /healthz, which answers "ok" and nothing else.
// The host resolves a principal before it relays a request, so this never
// fires on one that came through it; it keeps a route from ever reading an
// empty subject, which access.check would take for the module itself.
func callerRequired(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if routesapi.PrincipalOf(r) == "" && !(r.Method == http.MethodGet && r.URL.Path == "/healthz") {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":"the request names no caller"}` + "\n"))
			return
		}
		next.ServeHTTP(w, r)
	})
}
