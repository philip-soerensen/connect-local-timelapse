package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/prusa3d/prusa-connect/sdk/accessapi"
	"github.com/prusa3d/prusa-connect/sdk/routesapi"
	"github.com/prusa3d/prusa-connect/sdk/wirerpc"
)

// maxServeChunk caps one response body: the host relays at most
// routesapi.MaxModuleBody (1 MiB) per answer, so files are served in ranged
// chunks and a request without a Range header only gets a whole file that
// fits under the cap.
const maxServeChunk = 512 << 10

// maxListItems caps the /timelapses listing so one answer stays under the
// 1 MiB the host relays: at most 200 records, each with names cut to
// maxNameRunes, is well under it.
const maxListItems = 200

// maxNameRunes caps the print name and path one record shows.
const maxNameRunes = 200

// readAction is what the caller of a read route must hold on the printer
// whose frames or video it asks for: observe, the read action of the device
// role layer in the authorization vocabulary. It is the manifest's
// `permissions` entry, not one of its `checks`: this module reads devices as
// itself, and an action is listed under one key only. access.check answers a
// question about an action the instance already holds.
const readAction = "observe"

// canOperate answers whether the caller of r may perform action on the named
// object, without writing an answer. Deny on any error, and with no access
// client at all.
func (a *app) canOperate(r *http.Request, action, objectType, objectID string) bool {
	// An empty subject is this instance itself to access.check: a request
	// with no principal is refused, never asked about.
	if a.access == nil || routesapi.PrincipalOf(r) == "" || objectID == "" {
		return false
	}
	decision, err := a.access.Check(r.Context(), accessapi.CheckParams{
		Subject:    routesapi.PrincipalOf(r),
		Action:     action,
		ObjectType: objectType,
		ObjectID:   objectID,
	})
	return err == nil && decision.Allowed
}

// mayOperate answers whether the caller of r may perform action on the named
// object, and writes 403 when not. Deny on any error.
func (a *app) mayOperate(w http.ResponseWriter, r *http.Request, action, objectType, objectID string) bool {
	if a.canOperate(r, action, objectType, objectID) {
		return true
	}
	if a.access == nil {
		http.Error(w, `{"error":"no access check available"}`, http.StatusForbidden)
		return false
	}
	http.Error(w, `{"error":"the caller may not operate this object"}`, http.StatusForbidden)
	return false
}

// callerAccess answers, for one request, which printers its caller may see.
// The answer of each printer is remembered for the life of the request, so a
// listing asks the host about a printer once rather than once per record.
//
// The subject is the principal the host authorized for the request, never an
// identity header. An empty one is the instance itself, which the access
// contract defines and which a request that did not come through the host
// never carries.
type callerAccess struct {
	access  *accessapi.Client
	subject string
	seen    map[string]bool
}

// callerAccessFor starts the read decisions of one request.
func (a *app) callerAccessFor(r *http.Request) *callerAccess {
	return &callerAccess{
		access:  a.access,
		subject: routesapi.PrincipalOf(r),
		seen:    map[string]bool{},
	}
}

// maySee reports whether the caller may read this printer: observe on the
// device, which every role that reads anything on a printer holds. No access
// client, no printer, no caller, and any error from the host are all a no.
//
// An empty subject is refused rather than asked about: the access contract
// reads it as the instance itself, which holds observe across the fleet, so
// asking would turn a request the host did not authorize into the broadest
// answer there is. The mount resolves a principal before it relays anything,
// so this never fires on a request that came through the host.
func (c *callerAccess) maySee(ctx context.Context, printer string) bool {
	if printer == "" || c.subject == "" {
		return false
	}
	if allowed, asked := c.seen[printer]; asked {
		return allowed
	}
	allowed := false
	if c.access != nil {
		decision, err := c.access.Check(ctx, accessapi.CheckParams{
			Subject:    c.subject,
			Action:     readAction,
			ObjectType: "device",
			ObjectID:   printer,
		})
		allowed = err == nil && decision.Allowed
	}
	c.seen[printer] = allowed
	return allowed
}

// maySeeSession reports whether the caller may see a recording: observe on
// its printer and on every camera it holds frames of. A camera is a device
// of its own, whose grants an administrator may withdraw apart from the
// printer's, and its frames are shown only to whom may observe it. Frames of
// the RTSP source of a 0.4.x recording came from the stream the
// administrator assigned to that printer, so observing the printer covers
// them (legacyRTSPCamera, which no camera can be named).
func (c *callerAccess) maySeeSession(ctx context.Context, sess session) bool {
	if !c.maySee(ctx, sess.Printer) {
		return false
	}
	for _, cam := range sess.Cameras {
		if cam != legacyRTSPCamera && !c.maySee(ctx, cam) {
			return false
		}
	}
	return true
}

// maySeeOr403 answers whether the caller of r may read the named printer, and
// writes 403 when not. A listing narrowed by ?printer uses this: the question
// is about a printer the caller named, and a denial there answers the same for
// an id this server has never held, so it tells the caller nothing it did not
// already ask about. A route that answers with a stored record instead uses
// maySee and answers 404, like the record the caller cannot reach.
func (c *callerAccess) maySeeOr403(w http.ResponseWriter, r *http.Request, printer string) bool {
	if c.maySee(r.Context(), printer) {
		return true
	}
	http.Error(w, `{"error":"the caller may not see this printer"}`, http.StatusForbidden)
	return false
}

// storeOr503 returns the store, or writes 503 and returns nil when
// plugin.configure has not run yet (the SDK contract says it always runs
// first; this is armor).
func (a *app) storeOr503(w http.ResponseWriter) *store {
	s := a.getStore()
	if s == nil {
		http.Error(w, `{"error":"the module is not configured yet"}`, http.StatusServiceUnavailable)
		return nil
	}
	return s
}

// routes is the module's HTTP surface, mounted by the host at
// /api/v1/modules/<namespace>/. Note the host strips that prefix before the
// request reaches the module, and it authorizes non-GET methods against the
// module instance itself (operate_resource); the checks here are the
// module's own, on top of that.
func (a *app) routes(conn *wirerpc.Conn) http.Handler {
	if conn != nil {
		a.access = accessapi.NewClient(conn)
	}
	mux := http.NewServeMux()

	// The videos browsers make of finished recordings (video.go).
	a.videoRoutes(mux)

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})

	// GET /status is the module's overall state: config summary and the
	// active recordings. The recordings are narrowed to the
	// printers the caller may see, like every other listing here.
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
		cfg := a.settings.load()
		caller := a.callerAccessFor(r)
		a.mu.Lock()
		acts := make([]*activeSession, 0, len(a.active))
		for _, act := range a.active {
			acts = append(acts, act)
		}
		a.mu.Unlock()
		// The frame count lives in the store (saveFrame advances it there), not
		// in the activeSession copy, so read it back per session.
		active := map[string]any{}
		for _, act := range acts {
			cur := act.sess
			if s := a.getStore(); s != nil {
				if c, ok := s.getSession(act.sess.ID); ok {
					cur = c
				}
			}
			if !caller.maySeeSession(r.Context(), cur) {
				continue
			}
			frames := cur.Frames
			active[act.sess.Printer] = map[string]any{
				"session": act.sess.ID,
				"job_id":  act.sess.JobID,
				"frames":  frames,
				"started": act.sess.Started.UTC().Format(time.RFC3339),
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"enabled":   cfg.Enabled,
			"data_dir":  a.getDataDir() != "",
			"recording": active,
			"sessions_kept": func() int {
				s := a.getStore()
				if s == nil {
					return 0
				}
				kept := 0
				for _, sess := range s.listSessions("") {
					if caller.maySeeSession(r.Context(), sess) {
						kept++
					}
				}
				return kept
			}(),
			"asked_by": routesapi.PrincipalOf(r),
		})
	})

	// GET /settings is what the Timelapse tab reads.
	mux.HandleFunc("GET /settings", func(w http.ResponseWriter, r *http.Request) {
		cfg := a.settings.load()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"enabled":         cfg.Enabled,
			"video_crf":       cfg.VideoCRF,
			"keep_prints":     cfg.KeepPrints,
			"max_frame_bytes": cfg.MaxFrameBytes,
			"asked_by":        routesapi.PrincipalOf(r),
		})
	})

	// GET /config answers the effective config for API users.
	mux.HandleFunc("GET /config", func(w http.ResponseWriter, r *http.Request) {
		cfg := a.settings.load()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"config":   cfg,
			"asked_by": routesapi.PrincipalOf(r),
		})
	})

	// GET /sources?printer=<id> is the per-printer camera input. A caller that
	// may not see a printer is not told whether it has one: the named form
	// answers 403, and the listing leaves it out.
	mux.HandleFunc("GET /sources", func(w http.ResponseWriter, r *http.Request) {
		store := a.storeOr503(w)
		if store == nil {
			return
		}
		caller := a.callerAccessFor(r)
		def := a.settings.load()
		out := map[string]any{}
		if id := r.URL.Query().Get("printer"); id != "" {
			if !caller.maySeeOr403(w, r, id) {
				return
			}
			if src, ok := store.sourceOf(id); ok {
				out[id] = a.publicSourceFor(r.Context(), caller, src, def)
			}
		} else {
			for id, src := range store.allSources() {
				if caller.maySee(r.Context(), id) {
					out[id] = a.publicSourceFor(r.Context(), caller, src, def)
				}
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"sources": out,
			// The built-in defaults for the per-printer capture settings, so
			// the tab can prefill its inputs for printers with no saved row.
			"defaults": map[string]any{"frame_interval_seconds": def.FrameIntervalSec, "video_fps": def.VideoFPS},
			"asked_by": routesapi.PrincipalOf(r),
		})
	})

	// POST /sources sets the camera input for one printer. Only a caller that
	// may operate the printer may change it. A source with no camera and
	// default settings clears it.
	mux.HandleFunc("POST /sources", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Printer string `json:"printer"`
			Source  source `json:"source"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&body); err != nil {
			http.Error(w, `{"error":"bad json"}`, http.StatusBadRequest)
			return
		}
		if body.Printer == "" {
			http.Error(w, `{"error":"need printer"}`, http.StatusBadRequest)
			return
		}
		body.Source.Camera = strings.TrimSpace(body.Source.Camera)
		// Per-printer capture settings: 0 means "use the default"; anything
		// else must be inside the same bounds the global options once had.
		if fi := body.Source.FrameIntervalSec; fi != 0 && (fi < minFrameInterval || fi > 86400) {
			http.Error(w, fmt.Sprintf(`{"error":"frame_interval_seconds must be 0 (the default) or between %d and 86400"}`, minFrameInterval), http.StatusBadRequest)
			return
		}
		if body.Source.VideoFPS < 0 || body.Source.VideoFPS > 120 {
			http.Error(w, `{"error":"video_fps outside [0, 120] (0 = default)"}`, http.StatusBadRequest)
			return
		}
		if !a.mayOperate(w, r, "operate", "device", body.Printer) {
			return
		}
		// The camera is a device of its own: a caller who operates this
		// printer may still not see the camera named. Its snapshots reach
		// this printer's recordings, so the caller must observe it too.
		body.Source.CameraChecked = false
		if body.Source.Camera != "" {
			if !a.callerAccessFor(r).maySee(r.Context(), body.Source.Camera) {
				http.Error(w, `{"error":"the caller may not see this camera"}`, http.StatusForbidden)
				return
			}
			body.Source.CameraChecked = true
		}
		if err := a.setSource(r.Context(), body.Printer, body.Source); err != nil {
			slog.WarnContext(r.Context(), "a source could not be saved", "printer", body.Printer, "error", err)
			http.Error(w, `{"error":"the source could not be saved"}`, http.StatusInternalServerError)
			return
		}
		src, _ := a.getStore().sourceOf(body.Printer)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "printer": body.Printer, "source": src.public(a.settings.load())})
	})

	// GET /timelapses?printer=<id> lists the retained records, newest first,
	// narrowed to the printers the caller may see. The list is capped so one
	// answer stays under the 1 MiB the host relays.
	mux.HandleFunc("GET /timelapses", func(w http.ResponseWriter, r *http.Request) {
		store := a.storeOr503(w)
		if store == nil {
			return
		}
		caller := a.callerAccessFor(r)
		printer := r.URL.Query().Get("printer")
		if printer != "" && !caller.maySeeOr403(w, r, printer) {
			return
		}
		var items []session
		for _, sess := range store.listSessions(printer) {
			if !caller.maySeeSession(r.Context(), sess) {
				continue
			}
			items = append(items, sess)
			if len(items) == maxListItems {
				break
			}
		}
		if items == nil {
			items = []session{}
		}
		out := make([]map[string]any, 0, len(items))
		for _, s := range items {
			out = append(out, a.sessionJSON(s))
		}
		answer := map[string]any{"items": out, "asked_by": routesapi.PrincipalOf(r)}
		if printer != "" {
			// Whether the caller may give this printer's recordings a video
			// (and delete them): the tab offers to keep the video it makes
			// only then. The upload routes ask again.
			answer["can_operate"] = a.canOperate(r, "operate", "device", printer)
			// The largest video the server keeps of a recording, before the
			// frame count bounds it further (video.go): 0 when the operator
			// did not approve the staged route, and the tab then offers the
			// video as a download only.
			answer["max_video_bytes"] = min(a.videoGrantMiB.Load(), maxVideoMiB) << 20
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(answer)
	})

	// GET /timelapses/{id} is one record. A record of a printer the caller may
	// not see answers exactly as one this module does not hold: the same 404,
	// so guessing an id tells the caller nothing about another printer.
	mux.HandleFunc("GET /timelapses/{id}", func(w http.ResponseWriter, r *http.Request) {
		store := a.storeOr503(w)
		if store == nil {
			return
		}
		sess, ok := store.getSession(r.PathValue("id"))
		if !ok {
			a.askAnyway(r)
		}
		if !ok || !a.callerAccessFor(r).maySeeSession(r.Context(), sess) {
			http.Error(w, `{"error":"no such timelapse"}`, http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(a.sessionJSON(sess))
	})

	// DELETE /timelapses/{id} removes one record and its files. The host
	// already requires operate_resource on this module's instance for a
	// DELETE; on top of that, the caller must be allowed to operate the
	// record's printer. A record the caller may not operate answers as one this
	// module does not hold, so a write is no more of a probe than a read is.
	mux.HandleFunc("DELETE /timelapses/{id}", func(w http.ResponseWriter, r *http.Request) {
		store := a.storeOr503(w)
		if store == nil {
			return
		}
		sess, ok := store.getSession(r.PathValue("id"))
		if !ok {
			a.askAnyway(r)
		}
		if !ok {
			http.Error(w, `{"error":"no such timelapse"}`, http.StatusNotFound)
			return
		}
		if !a.canOperate(r, "operate", "device", sess.Printer) || !a.callerAccessFor(r).maySeeSession(r.Context(), sess) {
			http.Error(w, `{"error":"no such timelapse"}`, http.StatusNotFound)
			return
		}
		if sess.State == "recording" {
			http.Error(w, `{"error":"the print is still recording"}`, http.StatusConflict)
			return
		}
		if err := store.removeSession(sess.ID); err != nil {
			slog.WarnContext(r.Context(), "a timelapse could not be removed", "session", sess.ID, "error", err)
			http.Error(w, `{"error":"the timelapse could not be removed"}`, http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "id": sess.ID})
	})

	// GET /timelapses/{id}/video serves the assembled MP4 in ranged chunks, to
	// a caller that may see the recording (maySeeSession: its printer and
	// every camera it holds frames of). A caller who may not is told what a
	// record with no video is told.
	mux.HandleFunc("GET /timelapses/{id}/video", func(w http.ResponseWriter, r *http.Request) {
		store := a.storeOr503(w)
		if store == nil {
			return
		}
		sess, ok := store.getSession(r.PathValue("id"))
		if !ok {
			a.askAnyway(r)
		}
		if !ok || !a.callerAccessFor(r).maySeeSession(r.Context(), sess) || sess.VideoBytes <= 0 {
			http.Error(w, `{"error":"no video for this timelapse"}`, http.StatusNotFound)
			return
		}
		dir, err := store.sessionDir(sess.ID)
		if err != nil {
			http.Error(w, `{"error":"bad id"}`, http.StatusBadRequest)
			return
		}
		// The name changes with every kept video: a player that resumes with
		// If-Range, or the versioned address the tab uses, never mixes
		// ranges of two videos.
		w.Header().Set("ETag", `"`+sess.videoName()+`"`)
		// A date-form If-Range (no quotes) cannot name a video and is
		// ignored. A tag of another video drops the range: RFC 9110 then
		// asks for the whole file, which one module answer carries only up
		// to 512 KiB, so a larger video answers 416 and the player starts
		// over with a range of the new one.
		if ir := r.Header.Get("If-Range"); strings.Contains(ir, `"`) && ir != `"`+sess.videoName()+`"` {
			r.Header.Del("Range")
		}
		serveFileRanged(w, r, filepath.Join(dir, sess.videoName()), "video/mp4")
	})

	// GET /timelapses/{id}/frames/{name} serves one saved frame JPEG, to a
	// caller that may see the recording (maySeeSession), and answers as a
	// record this module does not hold when it may not.
	//
	// A recording notes a camera before it writes that camera's first frame
	// (saveFrame), and the record is read again once the file is found, so a
	// frame of a camera the caller may not observe is never served from a
	// record read before that camera's first frame arrived.
	mux.HandleFunc("GET /timelapses/{id}/frames/{name}", func(w http.ResponseWriter, r *http.Request) {
		store := a.storeOr503(w)
		if store == nil {
			return
		}
		caller := a.callerAccessFor(r)
		sess, ok := store.getSession(r.PathValue("id"))
		if !ok {
			a.askAnyway(r)
		}
		if !ok || !caller.maySeeSession(r.Context(), sess) {
			http.Error(w, `{"error":"no such timelapse"}`, http.StatusNotFound)
			return
		}
		p, err := store.framePath(sess.ID, r.PathValue("name"))
		if err != nil {
			http.Error(w, `{"error":"bad name"}`, http.StatusBadRequest)
			return
		}
		if a.frameRouteHook != nil {
			a.frameRouteHook()
		}
		if _, err := os.Stat(p); err != nil {
			http.Error(w, `{"error":"no such file"}`, http.StatusNotFound)
			return
		}
		again, ok := store.getSession(sess.ID)
		if !ok || !caller.maySeeSession(r.Context(), again) {
			http.Error(w, `{"error":"no such timelapse"}`, http.StatusNotFound)
			return
		}
		serveFileRanged(w, r, p, "image/jpeg")
	})

	return callerRequired(mux)
}

// askAnyway asks the access check about nothing in particular, for a
// record that does not exist: such a request then answers no faster than
// one for a record of a printer the caller may not see, so the time of the
// answer does not tell which ids exist.
func (a *app) askAnyway(r *http.Request) {
	if a.access != nil && routesapi.PrincipalOf(r) != "" {
		_, _ = a.access.Check(r.Context(), accessapi.CheckParams{
			Subject: routesapi.PrincipalOf(r), Action: readAction, ObjectType: "device", ObjectID: "-",
		})
	}
}

// publicSourceFor is publicSourceOf for one caller: when the camera last
// sent a picture is the camera's activity, shown only to a caller who may
// observe that camera.
func (a *app) publicSourceFor(ctx context.Context, caller *callerAccess, src source, def config) publicSource {
	p := a.publicSourceOf(src, def)
	if src.Camera != "" && !caller.maySee(ctx, src.Camera) {
		// The camera is a device of its own: a caller who may see the
		// printer but not the camera learns neither its name nor when it
		// last sent a picture.
		p.Camera, p.LastSnapshotAt = "", ""
	}
	return p
}

// publicSourceOf is one printer's source as GET /sources answers it, with
// when its camera's last snapshot arrived.
func (a *app) publicSourceOf(src source, def config) publicSource {
	p := src.public(def)
	if t, ok := a.lastSnapshotOf(src.Camera); ok {
		p.LastSnapshotAt = t.UTC().Format(time.RFC3339)
	}
	return p
}

// sessionJSON is the API shape of one session record. video_fps is the
// frame rate a video made of it now plays at (the printer's setting), and
// needs_video says the recording has frames and no video yet: the Timelapse
// tab makes one in the browser (video.go).
func (a *app) sessionJSON(s session) map[string]any {
	m := map[string]any{
		"id":          s.ID,
		"printer":     s.Printer,
		"job_id":      s.JobID,
		"state":       s.State,
		"frames":      s.Frames,
		"started":     s.Started.UTC().Format(time.RFC3339),
		"video_url":   s.videoURL(),
		"video_bytes": s.VideoBytes,
		"video_tag":   s.videoName(),
		"video_fps":   a.fpsFor(s.Printer),
		"needs_video": videoAllowed(s) && s.VideoBytes <= 0,
		"frames_url":  "/timelapses/" + s.ID + "/frames/",
	}
	if s.DisplayName != "" {
		m["display_name"] = truncate(s.DisplayName, maxNameRunes)
	}
	if s.Path != "" {
		m["path"] = truncate(s.Path, maxNameRunes)
	}
	if s.Outcome != "" {
		m["outcome"] = s.Outcome
	}
	if !s.Ended.IsZero() {
		m["ended"] = s.Ended.UTC().Format(time.RFC3339)
	}
	if s.Error != "" {
		m["error"] = truncate(s.Error, 500)
	}
	return m
}

// serveFileRanged serves one file, honoring one "bytes=start-end" Range
// request in chunks of at most maxServeChunk. A request without a Range
// header is answered whole only while the file fits under the cap, and with
// 416 otherwise: the host relays at most 1 MiB per module answer, so a large
// file is only reachable through ranges (a browser's <video> always sends
// one). A malformed or inverted range is ignored per RFC 9110 and answered
// like no range at all; an unsatisfiable but well-formed range (start beyond
// the end) is 416.
func serveFileRanged(w http.ResponseWriter, r *http.Request, path, contentType string) {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		http.Error(w, `{"error":"no such file"}`, http.StatusNotFound)
		return
	}
	size := info.Size()
	f, err := os.Open(path)
	if err != nil {
		http.Error(w, `{"error":"no such file"}`, http.StatusNotFound)
		return
	}
	defer f.Close()

	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Content-Type", contentType)
	// The bytes came from a camera: never let a browser read them as
	// anything but what they are said to be.
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Last-Modified", info.ModTime().UTC().Format(http.TimeFormat))

	start, end := int64(0), size-1
	ranged := false
	unsatisfiable := false
	if rh := r.Header.Get("Range"); strings.HasPrefix(rh, "bytes=") {
		spec := strings.TrimPrefix(rh, "bytes=")
		// Only a single range is served; multi-range requests are ignored.
		if !strings.Contains(spec, ",") {
			s, e, _ := strings.Cut(spec, "-")
			var ns, ne int64
			valid := false
			switch {
			case s != "":
				// bytes=start[-end]
				if v, err := strconv.ParseInt(s, 10, 64); err == nil && v >= 0 {
					ns, ne, valid = v, size-1, true
					if e != "" {
						if ev, err := strconv.ParseInt(e, 10, 64); err == nil && ev >= ns {
							ne = ev
						} else {
							valid = false // malformed or inverted end
						}
					}
				}
			case e != "":
				// suffix range: bytes=-N, the last N bytes. A suffix of zero
				// selects nothing, which RFC 9110 makes unsatisfiable rather
				// than malformed: 416, not the whole file.
				if v, err := strconv.ParseInt(e, 10, 64); err == nil && v >= 0 {
					switch {
					case v == 0:
						unsatisfiable = true
					case v > size:
						ns, ne, valid = 0, size-1, true
					default:
						ns, ne, valid = size-v, size-1, true
					}
				}
			}
			if valid {
				if ns >= size {
					unsatisfiable = true
				} else {
					if ne > size-1 {
						ne = size - 1
					}
					start, end, ranged = ns, ne, true
				}
			}
			// An invalid range is ignored per RFC 9110: serve as no range.
		}
	}
	if unsatisfiable {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", size))
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		return
	}
	if ranged && end-start+1 > maxServeChunk {
		end = start + maxServeChunk - 1
	}
	if !ranged && size > maxServeChunk {
		// The whole file does not fit one module answer; ask for a range.
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", size))
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		return
	}
	length := end - start + 1
	if length < 0 {
		length = 0
	}
	if ranged {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, size))
		w.WriteHeader(http.StatusPartialContent)
	} else {
		w.WriteHeader(http.StatusOK)
	}
	if length == 0 {
		return
	}
	buf := make([]byte, length)
	n, err := f.ReadAt(buf, start)
	if err != nil && err != io.EOF {
		return // the recorder drops a short write and the host refuses it
	}
	// A file truncated between the stat and the read is answered with the bytes
	// that are there, never with the tail of the buffer zero-padded to the
	// length the header already promised.
	_, _ = w.Write(buf[:n])
}
