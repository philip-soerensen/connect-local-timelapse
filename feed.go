package main

// feed.go is shared, byte for byte, by failure-detector and connect-timelapse.
// Edit it in one module and copy it to the other.
//
// It is a printer's RTSP picture source: the module pulls one JPEG per
// interval from an RTSP stream with the server's ffmpeg and uses it itself.
// Connect makes no pictures out of an RTSP stream (a camera's stream_url only
// feeds the live view), so a camera that only streams RTSP, such as the
// Buddy3D camera, has no stills for a module to read; this is how the module
// gets its frames anyway. Pure Go has no H.264 decoder and marketplace builds
// are CGO_ENABLED=0, hence ffmpeg.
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
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/prusa3d/prusa-connect/sdk/accessapi"
	"github.com/prusa3d/prusa-connect/sdk/routesapi"
)

const (
	// rtspFile holds the sources in the module's data directory.
	rtspFile = "rtsp-sources.json"
	// maskedSecret is what a password is shown as. The server masks camera
	// credentials with the same word.
	maskedSecret = "xxxxx"
	// idlePoll is how often a source asks whether the module wants frames
	// while it does not.
	idlePoll = 5 * time.Second
	// minPull bounds the interval from below, whatever the module asks.
	minPull = 2 * time.Second
	// maxPullBackoff is the longest wait after failures: a camera that
	// refuses logins is not hammered (some lock the account).
	maxPullBackoff = 5 * time.Minute
	// maxRTSPURL bounds the address a person may store.
	maxRTSPURL = 2048
)

// rtspConf is one printer's RTSP source, as stored.
type rtspConf struct {
	Printer string `json:"printer"`
	RTSPURL string `json:"rtsp_url"`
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

// publicRTSP is a source as the routes answer it: the password masked.
type publicRTSP struct {
	Printer     string `json:"printer"`
	RTSPURL     string `json:"rtsp_url"`
	Host        string `json:"host"`
	HasPassword bool   `json:"has_password"`
	LastFrame   string `json:"last_frame,omitempty"`
	LastError   string `json:"last_error,omitempty"`
	Stopped     bool   `json:"stopped,omitempty"`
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
	// hosts answers the operator's camera_hosts allowlist; empty allows any.
	hosts func() []string
}

// rtspSources runs one goroutine per printer with an RTSP source.
type rtspSources struct {
	mu      sync.Mutex
	dir     string
	confs   map[string]rtspConf
	state   map[string]*rtspState
	cancels map[string]context.CancelFunc
	ctx     context.Context
	hooks   rtspHooks
}

func newRTSPSources(hooks rtspHooks) *rtspSources {
	return &rtspSources{
		confs:   map[string]rtspConf{},
		state:   map[string]*rtspState{},
		cancels: map[string]context.CancelFunc{},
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
	for _, c := range stored {
		if c.Printer != "" && c.RTSPURL != "" {
			s.confs[c.Printer] = c
		}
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
	for printer, c := range s.confs {
		if _, running := s.cancels[printer]; !running {
			s.startLocked(c)
		}
	}
}

// startLocked (re)starts one source. s.mu is held.
func (s *rtspSources) startLocked(c rtspConf) {
	if cancel, ok := s.cancels[c.Printer]; ok {
		cancel()
		delete(s.cancels, c.Printer)
	}
	s.state[c.Printer] = &rtspState{}
	if s.ctx == nil {
		return
	}
	ctx, cancel := context.WithCancel(s.ctx)
	s.cancels[c.Printer] = cancel
	go s.loop(ctx, c)
}

// set validates, stores and (re)starts one printer's source. A password sent
// back as the mask keeps the stored one.
func (s *rtspSources) set(c rtspConf) (rtspConf, error) {
	c.Printer = strings.TrimSpace(c.Printer)
	c.RTSPURL = strings.TrimSpace(c.RTSPURL)
	if c.Printer == "" {
		return c, errors.New("the source names no printer")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if old, ok := s.confs[c.Printer]; ok {
		c.RTSPURL = keepMaskedPassword(c.RTSPURL, old.RTSPURL)
	}
	if err := checkRTSPURL(c.RTSPURL, s.hooks.hosts()); err != nil {
		return c, err
	}
	s.confs[c.Printer] = c
	if err := s.saveLocked(); err != nil {
		return c, err
	}
	s.startLocked(c)
	return c, nil
}

// remove stops and forgets one printer's source.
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
		return err
	}
	return os.Rename(tmp, filepath.Join(s.dir, rtspFile))
}

// public is one printer's source as the routes answer it.
func (s *rtspSources) public(printer string) (publicRTSP, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.confs[printer]
	if !ok {
		return publicRTSP{}, false
	}
	out := publicRTSP{Printer: c.Printer, RTSPURL: maskURL(c.RTSPURL)}
	if u, err := url.Parse(c.RTSPURL); err == nil {
		out.Host = u.Hostname()
		_, out.HasPassword = u.User.Password()
	}
	if st := s.state[printer]; st != nil {
		if !st.LastFrame.IsZero() {
			out.LastFrame = st.LastFrame.UTC().Format(time.RFC3339)
		}
		out.LastError = st.LastError
		out.Stopped = st.Stopped
	}
	return out, true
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

// loop takes a picture per interval while the module wants one, until ctx
// ends. Failures back off, and a refused login stops the source until it is
// set again.
func (s *rtspSources) loop(ctx context.Context, c rtspConf) {
	for ctx.Err() == nil {
		if !s.hooks.want(ctx, c.Printer) {
			if !sleepCtx(ctx, idlePoll) {
				return
			}
			continue
		}
		interval := max(s.hooks.interval(c.Printer), minPull)
		jpeg, err := ffmpegGrab(ctx, c.RTSPURL)
		if ctx.Err() != nil {
			return
		}
		wait := interval
		s.mu.Lock()
		st := s.state[c.Printer]
		if st == nil {
			st = &rtspState{}
			s.state[c.Printer] = st
		}
		if err == nil {
			st.LastFrame, st.LastError, st.Failures = time.Now(), "", 0
		} else {
			st.Failures++
			st.LastError = redact(err.Error(), c.RTSPURL)
			if authRefused(err) {
				st.Stopped = true
			}
			wait = backoff(interval, st.Failures)
		}
		stopped, failures := st.Stopped, st.Failures
		s.mu.Unlock()
		if err == nil {
			s.hooks.frame(ctx, c.Printer, jpeg)
		} else {
			slog.WarnContext(ctx, "an RTSP picture could not be taken", "printer", c.Printer,
				"url", maskURL(c.RTSPURL), "failures", failures, "stopped", stopped, "error", redact(err.Error(), c.RTSPURL))
		}
		if stopped {
			// Only a new set() restarts it: retrying a refused password is
			// what locks some cameras' accounts.
			<-ctx.Done()
			return
		}
		if !sleepCtx(ctx, wait) {
			return
		}
	}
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

// authRefused reports whether ffmpeg said the camera refused the login.
func authRefused(err error) bool {
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "401 unauthorized") || strings.Contains(s, "403 forbidden")
}

// ffmpegGrab pulls one JPEG frame from an RTSP stream with the server's
// ffmpeg. It waits for a keyframe, so it can take a few seconds. Only rtsp://
// and rtsps:// are accepted, and the protocol whitelist keeps ffmpeg from
// reading file:, http:, concat: and friends.
func ffmpegGrab(ctx context.Context, rtspURL string) ([]byte, error) {
	if err := checkRTSPURL(rtspURL, nil); err != nil {
		return nil, err
	}
	grabCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(grabCtx, "ffmpeg",
		"-hide_banner", "-loglevel", "error",
		"-protocol_whitelist", "rtsp,rtp,tcp,udp,tls",
		"-rtsp_transport", "tcp", "-i", rtspURL,
		"-frames:v", "1", "-q:v", "4", "-f", "mjpeg", "pipe:1",
	)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("ffmpeg: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	if len(out) < 3 || out[0] != 0xFF || out[1] != 0xD8 {
		return nil, fmt.Errorf("ffmpeg produced no JPEG (%d bytes)", len(out))
	}
	return out, nil
}

// checkRTSPURL accepts an rtsp:// or rtsps:// address with a host, and, when
// the operator listed camera hosts, only a host on that list.
func checkRTSPURL(raw string, allowed []string) error {
	if len(raw) > maxRTSPURL || strings.ContainsAny(raw, " \t\r\n") {
		return errors.New("the RTSP address is too long or holds whitespace")
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "rtsp" && u.Scheme != "rtsps") || u.Hostname() == "" {
		return fmt.Errorf("%q is not an rtsp:// or rtsps:// address", maskURL(raw))
	}
	if p, ok := u.User.Password(); ok && p == maskedSecret {
		return errors.New("the RTSP address carries the masked password: type the camera's password")
	}
	if len(allowed) > 0 {
		host := strings.ToLower(u.Hostname())
		for _, h := range allowed {
			if strings.ToLower(strings.TrimSpace(h)) == host {
				return nil
			}
		}
		return fmt.Errorf("camera host %q is not in this module's camera_hosts setting", u.Hostname())
	}
	return nil
}

// maskURL is raw with its password replaced by the mask.
func maskURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.User == nil {
		return raw
	}
	if _, ok := u.User.Password(); ok {
		u.User = url.UserPassword(u.User.Username(), maskedSecret)
	}
	return u.String()
}

// keepMaskedPassword answers next with the password of prev when next carries
// the mask for the same user on the same host: a person who edits nothing
// else does not have to type the password again.
func keepMaskedPassword(next, prev string) string {
	n, err1 := url.Parse(next)
	p, err2 := url.Parse(prev)
	if err1 != nil || err2 != nil || n.User == nil || p.User == nil {
		return next
	}
	pw, ok := n.User.Password()
	if !ok || pw != maskedSecret || n.Host != p.Host || n.User.Username() != p.User.Username() {
		return next
	}
	// Splice the stored credentials in as they were typed: re-encoding them
	// through url.URL would escape characters ffmpeg may not unescape.
	nextInfo, okN := rawUserinfo(next)
	prevInfo, okP := rawUserinfo(prev)
	if !okN || !okP {
		return next
	}
	return strings.Replace(next, "://"+nextInfo+"@", "://"+prevInfo+"@", 1)
}

// rawUserinfo is the user:password part of raw exactly as written.
func rawUserinfo(raw string) (string, bool) {
	_, rest, ok := strings.Cut(raw, "://")
	if !ok {
		return "", false
	}
	if end := strings.IndexAny(rest, "/?#"); end >= 0 {
		rest = rest[:end]
	}
	at := strings.LastIndex(rest, "@")
	if at < 0 {
		return "", false
	}
	return rest[:at], true
}

// redact takes the password of rawURL out of s, in its plain and its
// URL-escaped form, so no log or answer carries it.
func redact(s, rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.User == nil {
		return s
	}
	pw, ok := u.User.Password()
	if !ok || pw == "" {
		return s
	}
	masked := u.User.Username() + ":" + maskedSecret
	if info, ok := rawUserinfo(rawURL); ok {
		s = strings.ReplaceAll(s, info+"@", masked+"@")
	}
	s = strings.ReplaceAll(s, url.UserPassword(u.User.Username(), pw).String()+"@", masked+"@")
	if len(pw) < 4 {
		// A password this short would replace ordinary words of the message;
		// the userinfo form above is the one ffmpeg prints.
		return s
	}
	if escaped := url.QueryEscape(pw); escaped != pw {
		s = strings.ReplaceAll(s, escaped, maskedSecret)
	}
	return strings.ReplaceAll(s, pw, maskedSecret)
}

// rtspRoutes mounts the RTSP source routes. They ask access.check about the
// caller on the printer the source belongs to, never about the module:
//
//	GET    /rtsp-sources            the sources of the printers the caller may observe
//	GET    /rtsp-sources/{printer}  one source, 404 when the caller may not observe it
//	POST   /rtsp-sources/{printer}  set it: {rtsp_url}; the caller must operate the printer
//	DELETE /rtsp-sources/{printer}  stop and forget it; the caller must operate the printer
//
// access answers the module's access client, nil before the wire is up; any
// error and no client are a no.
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
			if pub, ok := s.public(p); ok {
				out = append(out, pub)
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"items": out, "asked_by": routesapi.PrincipalOf(r)})
	})

	mux.HandleFunc("GET /rtsp-sources/{printer}", func(w http.ResponseWriter, r *http.Request) {
		p := r.PathValue("printer")
		pub, ok := s.public(p)
		if !ok || !allowed(r, "observe", p) {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "no RTSP source for this printer"})
			return
		}
		writeJSON(w, http.StatusOK, pub)
	})

	mux.HandleFunc("POST /rtsp-sources/{printer}", func(w http.ResponseWriter, r *http.Request) {
		p := r.PathValue("printer")
		var body struct {
			RTSPURL string `json:"rtsp_url"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "bad json"})
			return
		}
		if !allowed(r, "operate", p) {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "the caller may not operate this printer"})
			return
		}
		if _, err := s.set(rtspConf{Printer: p, RTSPURL: body.RTSPURL}); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": redact(err.Error(), body.RTSPURL)})
			return
		}
		pub, _ := s.public(p)
		writeJSON(w, http.StatusOK, pub)
	})

	mux.HandleFunc("DELETE /rtsp-sources/{printer}", func(w http.ResponseWriter, r *http.Request) {
		p := r.PathValue("printer")
		if !allowed(r, "operate", p) {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "the caller may not operate this printer"})
			return
		}
		if err := s.remove(p); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "printer": p})
	})
}
