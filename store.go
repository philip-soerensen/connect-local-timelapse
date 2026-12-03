package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	sessionsFile = "sessions.json"
	sourcesFile  = "sources.json"
	sessionsDir  = "sessions"
	framesDir    = "frames"
	videoFile    = "video.mp4"
)

// source is the per-printer camera input the module captures from. The camera
// is one the host itself snapshots (HTTP snapshot_url, RTSP stream_url, or
// frames pushed to PUT /cameras/{id}/snapshot): the module saves frames out of the
// camera.snapshot.captured events, or, for a printer with an RTSP picture
// source (feed.go), from the camera assigned to it in camera_hosts.
type source struct {
	Camera string `json:"camera"`
	// Per-printer capture settings, set from the Timelapse tab. Zero means
	// "use the built-in default" (10 s, 24 fps), never an invalid value.
	FrameIntervalSec int `json:"frame_interval_seconds,omitempty"`
	VideoFPS         int `json:"video_fps,omitempty"`
	// CameraChecked records that the caller who saved this source was
	// allowed to observe Camera. Only such a source may claim the snapshots
	// of a camera that announces them without a printer (onSnapshot); it is
	// never taken from a request body.
	CameraChecked bool `json:"camera_checked,omitempty"`
}

// publicSource is what GET /sources may answer with, with the defaults
// filled in so the tab can prefill its inputs with the effective values.
type publicSource struct {
	Camera           string `json:"camera"`
	Mode             string `json:"mode"` // always "snapshots"
	FrameIntervalSec int    `json:"frame_interval_seconds"`
	VideoFPS         int    `json:"video_fps"`
	// LastSnapshotAt is when a snapshot of the camera last arrived since the
	// module started; empty when none has. The routes fill it in.
	LastSnapshotAt string `json:"last_snapshot_at,omitempty"`
}

func (s source) public(def config) publicSource {
	interval, fps := def.FrameIntervalSec, def.VideoFPS
	if s.FrameIntervalSec > 0 {
		interval = s.FrameIntervalSec
	}
	if s.VideoFPS > 0 {
		fps = s.VideoFPS
	}
	return publicSource{Camera: s.Camera, Mode: "snapshots", FrameIntervalSec: interval, VideoFPS: fps}
}

// session is one print's timelapse record. It lives in sessions.json and its
// frames and video in sessions/<id>/.
type session struct {
	ID          string    `json:"id"`
	Seq         int64     `json:"seq"`
	Printer     string    `json:"printer"`
	JobID       string    `json:"job_id"`
	DisplayName string    `json:"display_name,omitempty"`
	Path        string    `json:"path,omitempty"`
	State       string    `json:"state"` // "recording", "done", "empty", "failed"
	Outcome     string    `json:"outcome,omitempty"`
	Started     time.Time `json:"started"`
	Ended       time.Time `json:"ended,omitempty"`
	Frames      int       `json:"frames"`
	// Stride and Offered thin a long recording: once it reaches max_frames,
	// every other frame is dropped and only every Stride-th frame offered
	// after that is kept, so a recording never holds more than max_frames
	// frames and still covers the whole print.
	Stride     int   `json:"stride,omitempty"`
	Offered    int   `json:"offered,omitempty"`
	VideoBytes int64 `json:"video_bytes,omitempty"`
	// AssemblyTries counts the attempts to assemble the video. A recording
	// whose assembly was cut short twice (the process stopped, for example
	// out of memory) is not tried again at every start.
	AssemblyTries int    `json:"assembly_tries,omitempty"`
	Error         string `json:"error,omitempty"`
	// Cameras are the Connect cameras the recording holds frames of
	// (rtspCamera for the printer's RTSP source). A camera is a device of
	// its own: the frames and the video are shown only to a caller who may
	// observe every one of them, besides the printer. Only saveFrame adds
	// to it.
	Cameras []string `json:"cameras"`
}

// rtspCamera names the printer's RTSP source among a recording's cameras.
// Its stream is the one the administrator assigned to the printer, so
// observing the printer covers it.
const rtspCamera = "rtsp"

// unknownCamera stands for the cameras of a recording made before
// recordings kept them: nobody may observe it, so such a recording's frames
// are shown to nobody.
const unknownCamera = "?"

// videoURL is the module-relative path a client plays the video from.
func (s session) videoURL() string {
	if s.VideoBytes <= 0 {
		return ""
	}
	return "/timelapses/" + s.ID + "/video"
}

var sessionIDOK = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
var frameNameOK = regexp.MustCompile(`^[0-9]{9}\.jpg$`)

// store keeps the session index and the per-printer sources in the module's
// data directory, and owns the session directories on disk.
type store struct {
	dir string

	mu       sync.Mutex
	sessions []session
	sources  map[string]source // printer id -> camera input
	seq      int64
	// maxFrames caps the frames of one recording (the max_frames option);
	// 0 is no cap.
	maxFrames int
	// closing holds the recordings whose video is being assembled; they
	// take no more frames (closeForAssembly).
	closing map[string]bool
}

func newStore(dataDir string) *store {
	s := &store{dir: dataDir, sources: map[string]source{}}
	if dataDir != "" {
		s.load()
	}
	return s
}

func (s *store) load() {
	if s.dir == "" {
		return
	}
	if raw, err := os.ReadFile(filepath.Join(s.dir, sessionsFile)); err == nil {
		_ = json.Unmarshal(raw, &s.sessions)
	}
	for i := range s.sessions {
		if s.sessions[i].Seq > s.seq {
			s.seq = s.sessions[i].Seq
		}
		if s.sessions[i].Cameras == nil {
			// Made before recordings kept their cameras: which cameras its
			// frames are of is not known.
			s.sessions[i].Cameras = []string{}
			if s.sessions[i].Frames > 0 || s.sessions[i].State == "recording" {
				s.sessions[i].Cameras = []string{unknownCamera}
			}
		}
	}
	if raw, err := os.ReadFile(filepath.Join(s.dir, sourcesFile)); err == nil {
		_ = json.Unmarshal(raw, &s.sources)
	}
	if s.sources == nil {
		s.sources = map[string]source{}
	}
	// Drop index rows whose directory is gone (pruned by hand, or a lost
	// disk), so the tab does not render dead links.
	kept := s.sessions[:0]
	for _, sess := range s.sessions {
		if _, err := os.Stat(filepath.Join(s.dir, sessionsDir, sess.ID)); err != nil {
			continue
		}
		kept = append(kept, sess)
	}
	s.sessions = kept
}

func (s *store) saveLocked() error {
	if s.dir == "" {
		return nil
	}
	raw, err := json.Marshal(s.sessions)
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(s.dir, sessionsFile), raw)
}

func (s *store) saveSourcesLocked() error {
	if s.dir == "" {
		return nil
	}
	raw, err := json.Marshal(s.sources)
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(s.dir, sourcesFile), raw)
}

// addSession creates the session record and its directory, and returns it.
func (s *store) addSession(printer, jobID, displayName, path string, started time.Time) (session, error) {
	if s.dir == "" {
		return session{}, fmt.Errorf("connect-timelapse: no data directory granted")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	sess := session{
		ID:          fmt.Sprintf("%06d_%s", s.seq, shortID(jobID)),
		Seq:         s.seq,
		Printer:     printer,
		JobID:       jobID,
		DisplayName: displayName,
		Path:        path,
		State:       "recording",
		Started:     started,
		Cameras:     []string{},
	}
	if err := os.MkdirAll(filepath.Join(s.dir, sessionsDir, sess.ID, framesDir), 0o700); err != nil {
		return session{}, err
	}
	s.sessions = append(s.sessions, sess)
	if err := s.saveLocked(); err != nil {
		return session{}, err
	}
	return sess, nil
}

// updateSession writes changed fields back to the index and disk.
func (s *store) updateSession(sess session) error {
	if s.dir == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.sessions {
		if s.sessions[i].ID == sess.ID {
			// The cameras are the store's own record (saveFrame): a copy
			// taken before the last frames came never shortens it.
			sess.Cameras = s.sessions[i].Cameras
			s.sessions[i] = sess
			break
		}
	}
	return s.saveLocked()
}

// getSession returns a copy of one session record.
func (s *store) getSession(id string) (session, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, sess := range s.sessions {
		if sess.ID == id {
			return sess, true
		}
	}
	return session{}, false
}

// listSessions returns the records newest first, optionally narrowed to one
// printer.
func (s *store) listSessions(printer string) []session {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []session
	for i := len(s.sessions) - 1; i >= 0; i-- {
		sess := s.sessions[i]
		if printer == "" || sess.Printer == printer {
			out = append(out, sess)
		}
	}
	return out
}

// activeSession returns the recording session of one printer, if any.
func (s *store) activeSession(printer string) (session, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := len(s.sessions) - 1; i >= 0; i-- {
		if s.sessions[i].Printer == printer && s.sessions[i].State == "recording" {
			return s.sessions[i], true
		}
	}
	return session{}, false
}

// recordingSessions returns every session still recording.
func (s *store) recordingSessions() []session {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []session
	for _, sess := range s.sessions {
		if sess.State == "recording" {
			out = append(out, sess)
		}
	}
	return out
}

// saveFrame writes one JPEG into the session's frames directory as the next
// sequence number and returns the file name. The next number is derived from
// the files on disk, not a counter, so a failed write or a restart can never
// leave a gap — ffmpeg's image2 demuxer stops at the first missing number in
// a %09d pattern. The session must still be recording; a frame arriving after
// settle (an in-flight grab finishing late) is refused, not written.
func (s *store) saveFrame(sess session, jpeg []byte, camera string) (string, error) {
	if s.dir == "" {
		return "", fmt.Errorf("connect-timelapse: no data directory granted")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	row := -1
	for i := range s.sessions {
		if s.sessions[i].ID == sess.ID {
			row = i
			break
		}
	}
	if row < 0 || s.sessions[row].State != "recording" || s.closing[sess.ID] {
		return "", fmt.Errorf("connect-timelapse: session %s is not recording", sess.ID)
	}
	// A thinned recording keeps only every Stride-th frame offered.
	stride := max(s.sessions[row].Stride, 1)
	s.sessions[row].Offered++
	if (s.sessions[row].Offered-1)%stride != 0 {
		return "", s.saveLocked()
	}
	dir := filepath.Join(s.dir, sessionsDir, sess.ID, framesDir)
	next := 1
	if entries, err := os.ReadDir(dir); err == nil {
		for _, e := range entries {
			if n := frameSeqOf(e.Name()); n >= next {
				next = n + 1
			}
		}
	}
	name := fmt.Sprintf("%09d.jpg", next)
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, jpeg, 0o600); err != nil {
		return "", err // no counter advanced, so the next frame reuses this number
	}
	// Frames counts the frames on disk; their numbers may have gaps after a
	// thinning until compactFrames closes them.
	s.sessions[row].Frames++
	if !slices.Contains(s.sessions[row].Cameras, camera) {
		s.sessions[row].Cameras = append(s.sessions[row].Cameras, camera)
	}
	if s.maxFrames > 0 && s.sessions[row].Frames >= s.maxFrames {
		kept, err := s.thinLocked(row, dir, next)
		if err != nil {
			_ = s.saveLocked()
			return "", err
		}
		if !kept {
			name = "" // this frame was one of those dropped
		}
	}
	if err := s.saveLocked(); err != nil {
		return "", err
	}
	return name, nil
}

// thinLocked halves a recording that reached max_frames: it keeps the 1st,
// 3rd, 5th... frame on disk, deletes the others, and doubles the stride, so
// the rest of the print is recorded at half the rate. It only deletes: the
// frames are renumbered 1..k once, by compactFrames, right before ffmpeg
// reads them, so a crash here leaves gaps that compaction closes, never a
// clobbered frame. It answers whether the frame named last survived. s.mu
// is held.
func (s *store) thinLocked(row int, dir string, last int) (bool, error) {
	seqs, err := frameSeqs(dir)
	if err != nil {
		return true, err
	}
	kept, lastKept := 0, false
	for i, n := range seqs {
		if i%2 == 0 {
			kept++
			if n == last {
				lastKept = true
			}
			continue
		}
		if err := os.Remove(filepath.Join(dir, fmt.Sprintf("%09d.jpg", n))); err != nil && !os.IsNotExist(err) {
			return true, err
		}
	}
	s.sessions[row].Frames = kept
	s.sessions[row].Stride = max(s.sessions[row].Stride, 1) * 2
	return lastKept, nil
}

// frameSeqs lists the frame numbers in dir, ascending.
func frameSeqs(dir string) ([]int, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var seqs []int
	for _, e := range entries {
		if n := frameSeqOf(e.Name()); n > 0 {
			seqs = append(seqs, n)
		}
	}
	sort.Ints(seqs)
	return seqs, nil
}

// compactFrames renumbers the frames in dir 1..k in their order, so ffmpeg's
// image2 input (which stops at the first missing number) reads all of them.
// Ascending order: the target j+1 is never above the frame's own number,
// and every number between belongs to a frame already moved, so a rename
// never lands on a frame still to be moved. It runs after the recording
// was closed (closeForAssembly), so nothing writes the directory meanwhile.
func compactFrames(dir string) (int, error) {
	seqs, err := frameSeqs(dir)
	if err != nil {
		return 0, err
	}
	for j, n := range seqs {
		if n == j+1 {
			continue
		}
		if err := os.Rename(filepath.Join(dir, fmt.Sprintf("%09d.jpg", n)), filepath.Join(dir, fmt.Sprintf("%09d.jpg", j+1))); err != nil {
			return j, err
		}
	}
	return len(seqs), nil
}

// setMaxFrames sets the max_frames cap.
func (s *store) setMaxFrames(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.maxFrames = n
}

// closeForAssembly stops a recording from taking frames before its video is
// assembled: a frame still on its way when the print ends is refused rather
// than written, renamed or deleted under ffmpeg. A save already holding the
// lock finishes first.
func (s *store) closeForAssembly(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing == nil {
		s.closing = map[string]bool{}
	}
	s.closing[id] = true
}

// frameSeqOf extracts the sequence number from a frame file name
// ("000000012.jpg" -> 12), or 0.
func frameSeqOf(name string) int {
	if !frameNameOK.MatchString(name) {
		return 0
	}
	n, err := strconv.Atoi(strings.TrimSuffix(name, ".jpg"))
	if err != nil {
		return 0
	}
	return n
}

// framePath resolves a frame file name inside one session's frames
// directory, refusing anything that escapes it.
func (s *store) framePath(sessionID, name string) (string, error) {
	if s.dir == "" || !sessionIDOK.MatchString(sessionID) || !frameNameOK.MatchString(name) {
		return "", fmt.Errorf("bad name")
	}
	dir := filepath.Join(s.dir, sessionsDir, sessionID, framesDir)
	p := filepath.Join(dir, name)
	if filepath.Dir(p) != dir {
		return "", fmt.Errorf("bad name")
	}
	return p, nil
}

// sessionDir returns the directory of one session.
func (s *store) sessionDir(sessionID string) (string, error) {
	if s.dir == "" || !sessionIDOK.MatchString(sessionID) {
		return "", fmt.Errorf("bad session id")
	}
	dir := filepath.Join(s.dir, sessionsDir, sessionID)
	if filepath.Base(dir) != sessionID {
		return "", fmt.Errorf("bad session id")
	}
	return dir, nil
}

// removeSession deletes one record and its directory.
func (s *store) removeSession(id string) error {
	if s.dir == "" {
		return fmt.Errorf("connect-timelapse: no data directory granted")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := s.sessions[:0]
	for _, sess := range s.sessions {
		if sess.ID != id {
			kept = append(kept, sess)
		}
	}
	s.sessions = kept
	if err := s.saveLocked(); err != nil {
		return err
	}
	dir, err := s.sessionDir(id)
	if err != nil {
		return err
	}
	return os.RemoveAll(dir)
}

// prune keeps only the newest keep settled records (active recordings are
// never pruned) and deletes their directories.
func (s *store) prune(keep int) {
	if s.dir == "" || keep < 1 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// keep_prints applies to each printer on its own: the jobs of one
	// printer never delete another printer's timelapses.
	settled := map[string][]session{}
	for _, sess := range s.sessions {
		if sess.State != "recording" {
			settled[sess.Printer] = append(settled[sess.Printer], sess)
		}
	}
	drop := map[string]bool{}
	for _, list := range settled {
		sort.Slice(list, func(i, j int) bool { return list[i].Seq < list[j].Seq })
		if len(list) > keep {
			for _, sess := range list[:len(list)-keep] {
				drop[sess.ID] = true
			}
		}
	}
	if len(drop) == 0 {
		return
	}
	kept := s.sessions[:0]
	for _, sess := range s.sessions {
		if !drop[sess.ID] {
			kept = append(kept, sess)
		}
	}
	s.sessions = kept
	_ = s.saveLocked()
	for id := range drop {
		_ = os.RemoveAll(filepath.Join(s.dir, sessionsDir, id))
	}
}

// setSource stores the camera input for one printer. A source with no
// camera and default settings clears it.
func (s *store) setSource(printer string, src source) error {
	if s.dir == "" {
		return fmt.Errorf("connect-timelapse: no data directory granted")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if src == (source{}) {
		// Nothing but defaults: the printer has no source of its own.
		delete(s.sources, printer)
	} else {
		s.sources[printer] = src
	}
	return s.saveSourcesLocked()
}

// sourceOf returns the camera input configured for one printer.
func (s *store) sourceOf(printer string) (source, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	src, ok := s.sources[printer]
	return src, ok
}

// allSources returns a copy of every configured source.
func (s *store) allSources() map[string]source {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]source, len(s.sources))
	for k, v := range s.sources {
		out[k] = v
	}
	return out
}

// shortID shortens a job UUID for a directory name.
func shortID(id string) string {
	id = strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			return r
		default:
			return -1
		}
	}, id)
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// writeFileAtomic replaces path with data through a temporary file and a
// rename, so a crash never leaves a torn index that would orphan recordings.
func writeFileAtomic(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
