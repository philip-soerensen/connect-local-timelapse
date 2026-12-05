package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	jpegpkg "image/jpeg"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prusa3d/prusa-connect/sdk/accessapi"
	"github.com/prusa3d/prusa-connect/sdk/busapi"
	"github.com/prusa3d/prusa-connect/sdk/deviceapi"
	"github.com/prusa3d/prusa-connect/sdk/event"
	"github.com/prusa3d/prusa-connect/sdk/storageapi"
	"github.com/prusa3d/prusa-connect/sdk/wirerpc"
)

// app is the module's state: settings, the on-disk store, the active
// recording sessions and the clients the host's wire gives.
type app struct {
	settings settingsStore

	// cfgMu guards store and dataDir, which configure writes on the wire
	// handler goroutine while watch and routes read them.
	cfgMu   sync.RWMutex
	store   *store
	dataDir string

	conn   *wirerpc.Conn
	access *accessapi.Client

	mu       sync.Mutex
	active   map[string]*activeSession // printer id -> recording session
	settleMu sync.Mutex                // serializes video assemblies
	// lastSnap is when a snapshot event of each camera last arrived, so the
	// tab can say a camera produces no pictures. Guarded by mu.
	lastSnap map[string]time.Time
	// lastPath is the stored snapshot last taken for each printer. Connect
	// announces the same stored picture again while its camera sends no new
	// one; saving it again would fill a timelapse with one frozen frame.
	// Guarded by mu.
	lastPath map[string]string

	// videoGrantMiB is the limit the operator approved for the staged route
	// that keeps a video (video.go), 0 when it is not approved.
	videoGrantMiB atomic.Int64

	// frameRouteHook runs in the frames route between the first access
	// decision and looking for the file. It is nil except in the test that
	// saves a frame of another camera at that moment.
	frameRouteHook func()
}

// activeSession is one in-flight recording: the store row plus the runtime
// bits (last frame time).
type activeSession struct {
	sess      session
	lastFrame time.Time
}

func newApp() *app {
	return &app{
		active:   map[string]*activeSession{},
		lastSnap: map[string]time.Time{},
		lastPath: map[string]string{},
	}
}

// lastSnapshotOf answers when a snapshot of the camera last arrived.
func (a *app) lastSnapshotOf(camera string) (time.Time, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	t, ok := a.lastSnap[camera]
	return t, ok
}

func (a *app) getStore() *store {
	a.cfgMu.RLock()
	defer a.cfgMu.RUnlock()
	return a.store
}

func (a *app) getDataDir() string {
	a.cfgMu.RLock()
	defer a.cfgMu.RUnlock()
	return a.dataDir
}

// heldSettings is plugin.configure's params: every field is a pointer, so a
// key the host did not send stays nil and an explicit zero (video_crf: 0 is
// the best quality) is told apart from an absent one.
type heldSettings struct {
	Enabled       *bool  `json:"enabled"`
	VideoCRF      *int   `json:"video_crf"`
	KeepPrints    *int   `json:"keep_prints"`
	MaxFrameBytes *int64 `json:"max_frame_bytes"`
	MaxFrames     *int   `json:"max_frames"`
}

// configure answers plugin.configure. The host sends the manifest's defaults
// with the operator's config block merged over them.
func (a *app) configure(ctx context.Context, held heldSettings, grants wirerpc.Grants) error {
	dataDir := grants.Data
	cfg := defaultConfig()
	if held.Enabled != nil {
		cfg.Enabled = *held.Enabled
	}
	if held.VideoCRF != nil {
		cfg.VideoCRF = *held.VideoCRF
	}
	if held.KeepPrints != nil {
		cfg.KeepPrints = *held.KeepPrints
	}
	if held.MaxFrameBytes != nil {
		cfg.MaxFrameBytes = *held.MaxFrameBytes
	}
	if held.MaxFrames != nil {
		cfg.MaxFrames = *held.MaxFrames
	}
	if err := cfg.validate(); err != nil {
		return err
	}
	a.settings.held.Store(cfg)
	// A reconfigure keeps the store of the same data directory: a new one
	// would drop which recordings are closing for assembly.
	a.cfgMu.RLock()
	store := a.store
	same := store != nil && a.dataDir == dataDir
	a.cfgMu.RUnlock()
	if !same {
		store = newStore(dataDir)
	}
	store.setMaxFrames(cfg.MaxFrames)
	a.cfgMu.Lock()
	a.dataDir = dataDir
	a.store = store
	a.cfgMu.Unlock()
	// Keeping the videos browsers make needs the staged route approved.
	// (The .tmp beside the 0.4.x logins file is deleted with it below.)
	mib, _ := grants.StagedMiB(http.MethodPut, videoRoutePattern)
	a.videoGrantMiB.Store(int64(mib))
	// The RTSP picture source of 0.4.x kept each printer's camera login in
	// plain text here. Nothing reads it any more, so it is deleted (the
	// store read it once to tell its recordings apart, legacyRTSPPrinters).
	if dataDir != "" {
		for _, name := range []string{legacyRTSPFile, legacyRTSPFile + ".tmp"} {
			if err := os.Remove(filepath.Join(dataDir, name)); err == nil {
				slog.InfoContext(ctx, "deleted the camera logins the RTSP picture source of 0.4.x kept", "file", name)
			}
		}
	}
	slog.InfoContext(ctx, "configured", "data_dir", dataDir, "keep_videos_mib", mib,
		"video_crf", cfg.VideoCRF, "keep_prints", cfg.KeepPrints,
		"default frame_interval_seconds", cfg.FrameIntervalSec, "default video_fps", cfg.VideoFPS)
	return nil
}

// watch waits for configure (the store), adopts prints that are already
// running, then subscribes to the event stream and dispatches events,
// retrying a refused or broken subscription after a second.
func (a *app) watch(ctx context.Context, conn *wirerpc.Conn) {
	a.conn = conn
	bus := busapi.NewClient(conn)
	files := storageapi.NewClient(conn)
	devices := deviceapi.NewClient(conn)

	// watch() starts before the host sends plugin.configure, so the store
	// may not exist yet; wait for it instead of never seeding.
	for a.getStore() == nil {
		select {
		case <-ctx.Done():
			return
		case <-time.After(500 * time.Millisecond):
		}
	}
	a.seedRunningPrints(ctx, devices)

	params := busapi.SubscribeParams{Types: []string{
		event.TypeCameraSnapshotCaptured,
		event.TypeDeviceJobStarted,
		event.TypeDeviceJobSettled,
	}}

	for ctx.Err() == nil {
		err := busapi.Subscribe(ctx, conn, params, func(window busapi.Window) error {
			for _, raw := range window.Events {
				a.handleEvent(ctx, bus, files, devices, raw)
			}
			return nil
		})
		if err != nil && ctx.Err() == nil {
			slog.WarnContext(ctx, "subscribe ended", "error", err)
		}
		select {
		case <-time.After(time.Second):
		case <-ctx.Done():
		}
	}
}

// seedRunningPrints opens a session for every printer whose job is running,
// for the case where the module (or the server) restarted mid-print and no
// job.started event will arrive. Sessions left "recording" on disk whose
// printer is no longer printing are settled with outcome "unknown" — always,
// even when the module is switched off, so no recording row is stranded.
func (a *app) seedRunningPrints(ctx context.Context, devices *deviceapi.Client) {
	store := a.getStore()
	if store == nil {
		return
	}
	cfg := a.settings.load()
	running := map[string]*deviceapi.Job{}
	// unknown are the printers whose jobs could not be read: their
	// recordings are left as they are, never closed on a guess.
	unknown := map[string]bool{}
	offset := 0
	for {
		page, err := devices.List(ctx, deviceapi.ListParams{Limit: deviceapi.MaxPageLimit, Offset: offset})
		if err != nil {
			slog.WarnContext(ctx, "the device list could not be read; in-flight prints are not adopted", "error", err)
			return
		}
		for _, dev := range page.Items {
			jobs, err := devices.Jobs(ctx, deviceapi.JobsParams{ID: dev.ID})
			if err != nil {
				slog.WarnContext(ctx, "the printer's jobs could not be read", "printer", dev.ID, "error", err)
				unknown[dev.ID] = true
				continue
			}
			if jobs.Current != nil && jobs.Current.Ended == nil {
				running[dev.ID] = jobs.Current
			}
		}
		offset += len(page.Items)
		if len(page.Items) == 0 || offset >= page.Total {
			break
		}
	}
	// Stale recordings are settled synchronously here on purpose: no
	// subscription is open yet, so this delays only the first subscribe. A
	// recording is stale when its printer prints nothing now, or prints
	// another job (the job it recorded ended, and another started, while
	// the module was down).
	for _, sess := range store.recordingSessions() {
		if unknown[sess.Printer] {
			a.attachActive(sess)
			continue
		}
		if job, isRunning := running[sess.Printer]; !isRunning || job.ID != sess.JobID {
			slog.InfoContext(ctx, "settling a recording left over from a restart", "printer", sess.Printer, "session", sess.ID)
			a.mu.Lock()
			if cur, ok := a.active[sess.Printer]; ok && cur.sess.ID == sess.ID {
				delete(a.active, sess.Printer)
			}
			a.mu.Unlock()
			a.assembleAndFinish(ctx, sess, event.JobUnknown, time.Now())
		} else {
			a.attachActive(sess)
		}
	}
	if cfg.Enabled {
		for printer, job := range running {
			if cur, ok := store.activeSession(printer); !ok || cur.JobID != job.ID {
				a.startSession(ctx, printer, job.ID, job.DisplayName, job.Path, job.Started)
			}
		}
	}
}

// handleEvent decodes one envelope and dispatches on its type.
func (a *app) handleEvent(ctx context.Context, bus *busapi.Client, files *storageapi.Client, devices *deviceapi.Client, raw json.RawMessage) {
	var env event.Envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		slog.WarnContext(ctx, "an event could not be parsed", "error", err)
		return
	}
	switch env.Type {
	case event.TypeDeviceJobStarted:
		var job event.JobStarted
		if err := json.Unmarshal(env.Data, &job); err != nil {
			slog.WarnContext(ctx, "a job.started event could not be parsed", "error", err)
			return
		}
		device := strings.TrimPrefix(env.Subject, "device:")
		a.startSession(ctx, device, job.JobID, job.DisplayName, job.Path, job.Started)
	case event.TypeDeviceJobSettled:
		var job event.JobSettled
		if err := json.Unmarshal(env.Data, &job); err != nil {
			slog.WarnContext(ctx, "a job.settled event could not be parsed", "error", err)
			return
		}
		device := strings.TrimPrefix(env.Subject, "device:")
		// Settling assembles a video, which can take minutes; run it off the
		// event loop so other printers' events are not delayed behind it.
		go a.settleEvent(ctx, device, job.JobID, job.Outcome, job.Ended)
	case event.TypeCameraSnapshotCaptured:
		var snap snapshotEvent
		if err := json.Unmarshal(env.Data, &snap); err != nil {
			slog.WarnContext(ctx, "a snapshot event could not be parsed", "error", err)
			return
		}
		go a.onSnapshot(ctx, files, snap)
	}
}

// snapshotEvent is the data member of com.prusa.connect.camera.snapshot.captured.
type snapshotEvent struct {
	Camera  string    `json:"camera"`
	Printer string    `json:"printer,omitempty"`
	Storage string    `json:"storage"`
	Path    string    `json:"path"`
	Bytes   int64     `json:"bytes"`
	Taken   time.Time `json:"taken"`
}

// startSession opens a recording session for one print; frames arrive from
// the camera snapshot events while it records.
func (a *app) startSession(ctx context.Context, printer, jobID, displayName, path string, started time.Time) {
	store := a.getStore()
	if store == nil {
		return
	}
	cfg := a.settings.load()
	if !cfg.Enabled {
		return
	}
	a.mu.Lock()
	if old, ok := a.active[printer]; ok {
		if old.sess.JobID == jobID {
			a.mu.Unlock()
			return // duplicate started for the print already recording
		}
		// A new print preempts the recording one: stop its capture now and
		// finish the old session in the background.
		delete(a.active, printer)
		a.mu.Unlock()
		slog.WarnContext(ctx, "a print started while another was recording; settling the old one", "printer", printer, "session", old.sess.ID)
		go a.assembleAndFinish(ctx, old.sess, event.JobUnknown, started)
		a.mu.Lock()
	}
	sess, err := store.addSession(printer, jobID, displayName, path, started)
	if err != nil {
		a.mu.Unlock()
		slog.WarnContext(ctx, "a session could not be opened", "printer", printer, "error", err)
		return
	}
	a.active[printer] = &activeSession{sess: sess}
	a.mu.Unlock()
	slog.InfoContext(ctx, "recording started", "printer", printer, "job", jobID, "session", sess.ID, "name", displayName)
}

// attachActive registers an already-on-disk recording session as active (used
// when resuming after a restart).
func (a *app) attachActive(sess session) {
	a.mu.Lock()
	a.active[sess.Printer] = &activeSession{sess: sess}
	a.mu.Unlock()
}

// settleEvent handles a job.settled: it stops capture for the matching
// active session and finishes its record. A settled event for a job that is
// not the one recording is ignored without touching the active recording.
func (a *app) settleEvent(ctx context.Context, printer, jobID, outcome string, ended time.Time) {
	a.mu.Lock()
	act, ok := a.active[printer]
	if !ok || act.sess.JobID != jobID {
		a.mu.Unlock()
		return // a stale settle for a job we never recorded
	}
	delete(a.active, printer)
	a.mu.Unlock()
	a.assembleAndFinish(ctx, act.sess, outcome, ended)
}

// assembleAndFinish closes one recording: it renumbers and counts its
// frames, marks the record done (or empty), emits the ready event and prunes
// old records. The video is made from the frames afterwards, in the browser
// of a person who opens the Timelapse tab (video.go): nothing on the server
// decodes or encodes video. It never touches the active map, so it is safe to
// run in the background while the next print on the same printer records.
func (a *app) assembleAndFinish(ctx context.Context, sess session, outcome string, ended time.Time) {
	store := a.getStore()
	if store == nil {
		return
	}
	// This runs on background goroutines: a panic here must mark the session
	// failed, not take the whole module process down.
	defer func() {
		if r := recover(); r != nil {
			slog.ErrorContext(ctx, "finishing a recording panicked", "session", sess.ID, "panic", r)
			sess.State = "failed"
			sess.Error = truncate(fmt.Sprintf("internal panic: %v", r), 500)
			if st := a.getStore(); st != nil {
				_ = st.updateSession(sess)
			}
		}
	}()
	// No frame still on its way may land in the directory from here on.
	store.closeForAssembly(sess.ID)
	a.settleMu.Lock()
	defer a.settleMu.Unlock()
	sess.Outcome = outcome
	sess.Ended = ended
	// Renumber the frames 1..n: a thinned recording has gaps, and the
	// browser that makes the video asks for 000000001.jpg to n in turn. Then
	// count what is on disk, so the record matches the files; fall back to
	// the stored counter if the directory cannot be read.
	framesDir := filepath.Join(a.getDataDir(), sessionsDir, sess.ID, framesDir)
	if _, err := compactFrames(framesDir); err != nil && !os.IsNotExist(err) {
		slog.WarnContext(ctx, "the frames could not be renumbered", "session", sess.ID, "error", err)
	}
	frames, err := countFrames(framesDir)
	if err != nil {
		slog.WarnContext(ctx, "the frames directory could not be read; using the stored count", "session", sess.ID, "error", err)
		frames = sess.Frames
	}
	sess.Frames = frames
	if sess.Frames == 0 {
		sess.State = "empty"
		// If the operator picked a camera and nothing ever matched it, say
		// so instead of a bare "empty".
		if src, ok := store.sourceOf(sess.Printer); ok && src.Camera != "" && !src.CameraChecked {
			sess.Error = "no snapshot from the printer's camera arrived during the print. If the camera sends its snapshots without a printer, save this printer's camera again on the Timelapse tab: a source saved by an earlier version takes only snapshots that name this printer"
		} else if ok && src.Camera != "" {
			sess.Error = "no snapshot from the printer's camera arrived during the print: Connect records a camera's pictures only when its settings carry snapshot every (set it on the Timelapse tab), and a Buddy3D camera sends its pictures only once the Buddy3D camera extension has paired it"
		}
		slog.InfoContext(ctx, "recording ended with no frames", "printer", sess.Printer, "session", sess.ID)
	} else {
		sess.State = "done"
		slog.InfoContext(ctx, "recording ended", "printer", sess.Printer, "session", sess.ID,
			"frames", sess.Frames, "outcome", outcome)
	}
	if err := store.updateSession(sess); err != nil {
		slog.WarnContext(ctx, "the session record could not be saved", "session", sess.ID, "error", err)
	}
	if sess.State == "done" {
		// The host delivers a module's events to every viewer of the
		// module, whatever printers they may see, so the event names no
		// printer, print, recording or time: it only says that a timelapse
		// is ready. Which one is read from GET /timelapses, which checks the
		// caller.
		payload := map[string]any{"ready": "timelapse"}
		if a.conn != nil {
			if err := busapi.NewClient(a.conn).Emit(ctx, "ready", "", payload); err != nil {
				slog.WarnContext(ctx, "the ready event could not be published", "error", err)
			}
		}
	}
	cfg := a.settings.load()
	store.prune(cfg.KeepPrints)
}

// minFrameInterval is the shortest capture interval a printer may have, so
// one printer's operator cannot fill the disk with frames every second.
const minFrameInterval = 5

// intervalFor is the capture interval of one printer: the per-printer value
// saved from the Timelapse tab, or the built-in default when it has none,
// and never under minFrameInterval.
func (a *app) intervalFor(printer string) time.Duration {
	n := a.settings.load().FrameIntervalSec
	if s := a.getStore(); s != nil {
		if src, ok := s.sourceOf(printer); ok && src.FrameIntervalSec > 0 {
			n = src.FrameIntervalSec
		}
	}
	return time.Duration(max(n, minFrameInterval)) * time.Second
}

// fpsFor is the assembled video's frame rate for one printer, same fallback.
func (a *app) fpsFor(printer string) int {
	n := a.settings.load().VideoFPS
	if s := a.getStore(); s != nil {
		if src, ok := s.sourceOf(printer); ok && src.VideoFPS > 0 {
			n = src.VideoFPS
		}
	}
	return n
}

// snapReads bounds the in-flight snapshot reads: each allocates up to
// max_frame_bytes and holds the slot through the decode and re-encode
// (keepFrame), which for a 4K picture takes up to about 130 MiB, so one
// goroutine per snapshot event could otherwise pass the memory budget on
// many-printer installs.
var snapReads = make(chan struct{}, 2)

// takeSlot reports whether a frame may be taken now for this printer's
// session, and if so records the time. One check-and-set under mu, so two
// concurrent captures cannot both pass the interval.
func (a *app) takeSlot(printer string, interval time.Duration) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	act, ok := a.active[printer]
	if !ok {
		return false
	}
	if time.Since(act.lastFrame) < interval {
		return false
	}
	act.lastFrame = time.Now()
	return true
}

// onSnapshot saves one frame out of a stored camera snapshot while the
// printer records; when a camera is picked for the printer, only that
// camera's snapshots are saved.
func (a *app) onSnapshot(ctx context.Context, files *storageapi.Client, snap snapshotEvent) {
	defer func() {
		if r := recover(); r != nil {
			slog.ErrorContext(ctx, "snapshot handling panicked", "panic", r)
		}
	}()
	// Only a new stored picture counts as the camera's last snapshot: one
	// announced again is the camera sending nothing new.
	a.mu.Lock()
	if snap.Path == "" || a.lastPath["camera:"+snap.Camera] != snap.Path {
		a.lastSnap[snap.Camera] = time.Now()
		a.lastPath["camera:"+snap.Camera] = snap.Path
	}
	a.mu.Unlock()
	store := a.getStore()
	if store == nil {
		return
	}
	cfg := a.settings.load()
	if !cfg.Enabled {
		return
	}
	printers := printersOfSnapshot(store, snap)
	if len(printers) == 0 {
		return // cannot attribute the camera to a printer
	}
	for _, printer := range printers {
		a.snapshotFor(ctx, files, store, cfg, printer, snap)
	}
}

// snapshotFor saves one stored snapshot into one printer's recording.
func (a *app) snapshotFor(ctx context.Context, files *storageapi.Client, store *store, cfg config, printer string, snap snapshotEvent) {
	a.mu.Lock()
	repeated := snap.Path != "" && a.lastPath[printer] == snap.Path
	if !repeated {
		a.lastPath[printer] = snap.Path
	}
	a.mu.Unlock()
	if repeated {
		slog.DebugContext(ctx, "the same stored snapshot was announced again; skipping", "printer", printer, "path", snap.Path)
		return
	}
	if src, ok := store.sourceOf(printer); ok {
		if src.Camera != "" && src.Camera != snap.Camera {
			return // another camera of this printer; the operator picked one
		}
	}
	// A snapshot this module would not read does not use up the slot.
	if snap.Bytes <= 0 || snap.Bytes > cfg.MaxFrameBytes {
		return
	}
	if !a.takeSlot(printer, a.intervalFor(printer)) {
		return
	}
	select {
	case snapReads <- struct{}{}:
		defer func() { <-snapReads }()
	case <-ctx.Done():
		return
	}
	f, err := files.Open(ctx, storageapi.Target{Storage: snap.Storage, Path: snap.Path})
	if err != nil {
		slog.WarnContext(ctx, "a snapshot could not be opened", "storage", snap.Storage, "path", snap.Path, "error", err)
		return
	}
	if f.Size() > cfg.MaxFrameBytes {
		return
	}
	buf := make([]byte, f.Size())
	if _, err := f.ReadAt(buf, 0); err != nil && err != io.EOF {
		slog.WarnContext(ctx, "a snapshot could not be read", "path", snap.Path, "error", err)
		return
	}
	a.keepFrame(ctx, printer, buf, snap.Camera)
}

// publicError is err as the routes show it: without the server's data path.
func (a *app) publicError(err error) string {
	msg := err.Error()
	if dir := a.getDataDir(); dir != "" {
		msg = strings.ReplaceAll(msg, dir, "<data>")
	}
	return msg
}

// printersOfSnapshot are the printers a snapshot belongs to: the one the
// event names, or, for a camera that announces snapshots without a printer,
// every printer whose source names that camera. Only a source saved by a
// caller who was allowed to observe the camera takes its snapshots (POST
// /sources checks it); one saved before that check, or with none, takes
// nothing. Every such printer gets the frames, so saving a camera on one
// printer never takes it away from another; who may see them is decided
// when they are read (maySeeSession).
func printersOfSnapshot(store *store, snap snapshotEvent) []string {
	if snap.Printer != "" {
		return []string{snap.Printer}
	}
	var out []string
	for p, src := range store.allSources() {
		if src.Camera == snap.Camera && src.CameraChecked {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

// keepFrame saves one frame into the printer's recording, if it records.
// from names the camera it came from.
func (a *app) keepFrame(ctx context.Context, printer string, jpeg []byte, from string) {
	store := a.getStore()
	if store == nil || len(jpeg) < 3 || int64(len(jpeg)) > a.settings.load().MaxFrameBytes {
		return
	}
	if jpeg[0] != 0xFF || jpeg[1] != 0xD8 {
		slog.WarnContext(ctx, "a frame is not a JPEG; not saved", "printer", printer, "from", from)
		return
	}
	a.mu.Lock()
	act, ok := a.active[printer]
	a.mu.Unlock()
	if !ok {
		return
	}
	clean, err := reencodeFrame(jpeg)
	if err != nil {
		slog.WarnContext(ctx, "a frame is not a JPEG of a size this module keeps; not saved", "printer", printer, "from", from)
		return
	}
	name, err := store.saveFrame(act.sess, clean, from)
	if err != nil {
		slog.WarnContext(ctx, "a frame could not be saved", "printer", printer, "error", err)
		return
	}
	if name == "" {
		slog.DebugContext(ctx, "frame skipped: the recording is thinned to stay under max_frames", "printer", printer, "session", act.sess.ID)
		return
	}
	slog.DebugContext(ctx, "frame saved", "printer", printer, "from", from, "session", act.sess.ID)
}

// setSource validates and persists the camera input for one printer. A
// source with no camera and default settings clears it.
func (a *app) setSource(ctx context.Context, printer string, src source) error {
	store := a.getStore()
	if store == nil {
		return fmt.Errorf("connect-timelapse: no data directory granted")
	}
	return store.setSource(printer, src)
}

// countFrames counts the frame files in one frames directory.
func countFrames(dir string) (int, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, e := range entries {
		if !e.IsDir() && frameNameOK.MatchString(e.Name()) {
			n++
		}
	}
	return n, nil
}

// truncate shortens s to at most n runes, rune-safe.
func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// reencodeFrame decodes one frame and encodes it again, so what is saved is
// one JPEG this process made, of a size checked before decoding: whatever
// else the camera's file held (a second image after the first, which a
// browser's decoder might read, or data after the end) is gone. A small file may declare a
// huge picture, which the decoder would try to hold: it is refused first.
func reencodeFrame(raw []byte) ([]byte, error) {
	conf, err := jpegpkg.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	if err := checkSize(conf.Width, conf.Height); err != nil {
		return nil, err
	}
	img, err := jpegpkg.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	b := img.Bounds()
	if checkSize(b.Dx(), b.Dy()) != nil {
		return nil, errTooLarge
	}
	var out bytes.Buffer
	if err := jpegpkg.Encode(&out, img, &jpegpkg.Options{Quality: 90}); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}
