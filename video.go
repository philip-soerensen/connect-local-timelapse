package main

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/prusa3d/prusa-connect/sdk/routesapi"
)

// The video of a recording is made in the browser of a person who opens the
// Timelapse tab: the tab reads the recording's frames from GET
// /timelapses/{id}/frames/{name}, encodes them with the browser's own video
// encoder (WebCodecs) and writes the MP4 itself. Nothing on the server
// decodes or encodes video.
//
// A person who may operate the printer may keep that video here, so the next
// viewer plays it at once: PUT /timelapses/{id}/video is a staged route
// (module.yaml routes.staged), so the host writes the body into the data
// folder, up to the limit the operator approved, and hands this module the
// file. The module keeps it only if it reads as the MP4 file the tab writes:
// one video track of H.264 or VP9, with no more samples than the recording
// has frames, every sample inside the media data, and no larger than the
// frames can make.
const (
	// videoRoutePattern is the staged route as module.yaml writes it, which
	// is how the operator's grant names it.
	videoRoutePattern = "/timelapses/{id}/video"
	// maxVideoMiB is the most this module keeps of one video, whatever
	// limit the operator approved for the staged route.
	maxVideoMiB = 256
	// videoBytesPerFrame bounds what one frame may take in a kept video,
	// besides videoSlack: well above what the tab's encoder writes at the
	// best quality, and far below what would make the cap meaningless.
	videoBytesPerFrame = 512 << 10
	videoSlack         = 1 << 20
	// maxBoxes caps the boxes the check reads at each level of the file, so
	// a file of many tiny boxes is refused rather than read one by one.
	maxBoxes = 64
)

// videoCap is the largest video this module keeps for a recording of the
// given frames, with the operator's grant: 0 when keeping videos is not
// approved.
func (a *app) videoCap(frames int) int64 {
	grant := int64(a.videoGrantMiB.Load())
	if grant <= 0 || frames <= 0 {
		return 0
	}
	limit := min(grant, maxVideoMiB) << 20
	return min(limit, videoSlack+int64(frames)*videoBytesPerFrame)
}

// videoRoutes are the routes that keep a video a browser made.
func (a *app) videoRoutes(mux *http.ServeMux) {
	// PUT /timelapses/{id}/video keeps the MP4 the caller's browser made of
	// a finished recording, replacing a video it had. It answers as a record
	// this module does not hold, 404, unless the caller may operate the
	// record's printer and see the record (maySeeSession), as DELETE
	// /timelapses/{id} does; only then may it learn that the record cannot
	// take a video (409) or that the file was refused (400, 413).
	mux.HandleFunc("PUT /timelapses/{id}/video", func(w http.ResponseWriter, r *http.Request) {
		store := a.storeOr503(w)
		if store == nil {
			return
		}
		sess, ok := store.getSession(r.PathValue("id"))
		if !ok {
			a.askAnyway(r)
		}
		if !ok || !a.canOperate(r, "operate", "device", sess.Printer) || !a.callerAccessFor(r).maySeeSession(r.Context(), sess) {
			http.Error(w, `{"error":"no such timelapse"}`, http.StatusNotFound)
			return
		}
		if !videoAllowed(sess) {
			http.Error(w, `{"error":"the recording has no frames to make a video of, or is still recording"}`, http.StatusConflict)
			return
		}
		limit := a.videoCap(sess.Frames)
		staged := routesapi.BodyFileOf(r)
		if limit <= 0 || staged == "" {
			// The operator did not approve the staged route, or granted no
			// data folder: the body came on the wire, cut to 1 MiB.
			http.Error(w, `{"error":"keeping videos is not approved on this server; download the video instead"}`, http.StatusRequestEntityTooLarge)
			return
		}
		dataDir := a.getDataDir()
		path, err := stagedPath(dataDir, staged)
		if err != nil {
			http.Error(w, `{"error":"the upload could not be read"}`, http.StatusBadRequest)
			return
		}
		info, err := os.Stat(path)
		if err != nil || !info.Mode().IsRegular() {
			http.Error(w, `{"error":"the upload could not be read"}`, http.StatusBadRequest)
			return
		}
		if info.Size() > limit {
			http.Error(w, fmt.Sprintf(`{"error":"a video of this recording is at most %d bytes"}`, limit), http.StatusRequestEntityTooLarge)
			return
		}
		if err := checkMP4(path, info.Size(), sess.Frames); err != nil {
			http.Error(w, fmt.Sprintf(`{"error":%q}`, "the file is not a timelapse video: "+err.Error()), http.StatusBadRequest)
			return
		}
		dir, err := store.sessionDir(sess.ID)
		if err != nil {
			http.Error(w, `{"error":"no such timelapse"}`, http.StatusNotFound)
			return
		}
		name, err := newVideoName()
		if err != nil {
			http.Error(w, `{"error":"the video could not be kept"}`, http.StatusInternalServerError)
			return
		}
		// A new name each time: a player may hold the old file open, which
		// on Windows a rename over it would fail on. The host deletes the
		// staged file after this answer, so it is moved, not copied.
		if err := os.Rename(path, filepath.Join(dir, name)); err != nil {
			slog.WarnContext(r.Context(), "a video could not be kept", "session", sess.ID, "error", err)
			http.Error(w, `{"error":"the video could not be kept"}`, http.StatusInternalServerError)
			return
		}
		old, ok := store.setVideo(sess.ID, info.Size(), name)
		if !ok {
			// The record was removed or changed meanwhile: keep nothing.
			_ = os.Remove(filepath.Join(dir, name))
			http.Error(w, `{"error":"no such timelapse"}`, http.StatusNotFound)
			return
		}
		if old != "" && old != name {
			_ = os.Remove(filepath.Join(dir, old)) // best effort; removeSession takes the rest
		}
		slog.InfoContext(r.Context(), "a video was kept", "printer", sess.Printer, "session", sess.ID, "bytes", info.Size())
		cur, _ := store.getSession(sess.ID)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(a.sessionJSON(cur))
	})
}

// stagedPath resolves the file the host wrote a staged body into, which must
// be in staged/ of the data folder.
func stagedPath(dataDir, rel string) (string, error) {
	if dataDir == "" {
		return "", errors.New("no data folder")
	}
	local := filepath.FromSlash(rel)
	if !filepath.IsLocal(local) || !strings.HasPrefix(filepath.ToSlash(filepath.Clean(local)), "staged/") {
		return "", errors.New("the staged file is outside staged/")
	}
	return filepath.Join(dataDir, local), nil
}

// videoNameOK reports whether a stored video name is one this module
// writes: video.mp4 (0.4.x) or video-<16 hex>.mp4.
func videoNameOK(name string) bool {
	if name == videoFile {
		return true
	}
	if !strings.HasPrefix(name, "video-") || !strings.HasSuffix(name, ".mp4") {
		return false
	}
	mid := strings.TrimSuffix(strings.TrimPrefix(name, "video-"), ".mp4")
	if len(mid) != 16 {
		return false
	}
	_, err := hex.DecodeString(mid)
	return err == nil
}

// newVideoName answers a fresh name for a kept video.
func newVideoName() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "video-" + hex.EncodeToString(b[:]) + ".mp4", nil
}

// mp4Brands are the major brands of an MP4 file this module keeps. The tab
// writes isom; the others are what browsers' own MP4 writers use.
var mp4Brands = map[string]bool{
	"isom": true, "iso2": true, "iso4": true, "iso5": true, "iso6": true,
	"mp41": true, "mp42": true, "avc1": true,
}

// mp4Reader reads the boxes of one file.
type mp4Reader struct {
	f    *os.File
	size int64
}

// box is one box: its type and the offsets of its body and of its end.
type box struct {
	typ        string
	body, end  int64
	headerSize int64
}

// children reads the boxes between start and end. A box whose size runs past
// end, or is smaller than its own header, is an error, and so are more than
// maxBoxes boxes; a box of size 0 runs to end, as the format allows for the
// last box.
func (m mp4Reader) children(start, end int64) ([]box, error) {
	var out []box
	for off := start; off < end; {
		if len(out) == maxBoxes {
			return nil, errors.New("the file holds more boxes than a timelapse video")
		}
		if end-off < 8 {
			return nil, errors.New("the file ends inside a box header")
		}
		var hdr [16]byte
		if _, err := m.f.ReadAt(hdr[:8], off); err != nil {
			return nil, errors.New("a box header could not be read")
		}
		size := int64(binary.BigEndian.Uint32(hdr[:4]))
		b := box{typ: string(hdr[4:8]), body: off + 8, headerSize: 8}
		switch size {
		case 0:
			size = end - off
		case 1:
			if end-off < 16 {
				return nil, errors.New("the file ends inside a box header")
			}
			if _, err := m.f.ReadAt(hdr[8:16], off+8); err != nil {
				return nil, errors.New("a box header could not be read")
			}
			large := binary.BigEndian.Uint64(hdr[8:16])
			if large > uint64(end-off) {
				return nil, errors.New("a box runs past the end of its parent")
			}
			size = int64(large)
			b.body, b.headerSize = off+16, 16
		}
		if size < b.headerSize || size > end-off {
			return nil, errors.New("a box has a size that does not fit its parent")
		}
		b.end = off + size
		out = append(out, b)
		off = b.end
	}
	return out, nil
}

// read answers n bytes at off, which must lie inside [off, limit).
func (m mp4Reader) read(off, n, limit int64) ([]byte, error) {
	if n < 0 || off < 0 || off+n > limit {
		return nil, errors.New("a box is too short for its fields")
	}
	buf := make([]byte, n)
	if _, err := m.f.ReadAt(buf, off); err != nil {
		return nil, errors.New("a box could not be read")
	}
	return buf, nil
}

// only answers the one child of the given type, and an error unless there is
// exactly one.
func only(boxes []box, typ string) (box, error) {
	var found []box
	for _, b := range boxes {
		if b.typ == typ {
			found = append(found, b)
		}
	}
	if len(found) != 1 {
		return box{}, fmt.Errorf("the file does not hold exactly one %q box where a timelapse video does", typ)
	}
	return found[0], nil
}

// checkMP4 reads the boxes of an uploaded file, without decoding any
// picture, and answers whether it is the file the Timelapse tab writes: an
// ftyp box of an MP4 brand first; one moov box with one movie header and one
// track; that track a video track ('vide' handler) whose one sample entry is
// H.264 (avc1) or VP9 (vp09); no more samples than the recording has frames;
// one or more mdat boxes; nothing else at the top but free and skip; and
// every sample, by its chunk offsets and sizes, inside the media data. The
// video route serves it as video/mp4 with nosniff.
func checkMP4(path string, size int64, frames int) error {
	f, err := os.Open(path)
	if err != nil {
		return errors.New("the upload could not be read")
	}
	defer f.Close()
	m := mp4Reader{f: f, size: size}
	top, err := m.children(0, size)
	if err != nil {
		return err
	}
	if len(top) == 0 || top[0].typ != "ftyp" {
		return errors.New("the file does not start with its type box")
	}
	var mdats []box
	for i, b := range top {
		switch b.typ {
		case "ftyp":
			if i != 0 {
				return errors.New("the file holds a second type box")
			}
			brand, err := m.read(b.body, 4, b.end)
			if err != nil {
				return err
			}
			if b.end-b.body > 256 || !mp4Brands[string(brand)] {
				return errors.New("the file is not of an MP4 brand")
			}
		case "moov", "free", "skip":
		case "mdat":
			mdats = append(mdats, b)
		default:
			return fmt.Errorf("the file holds a %q box, which a timelapse video does not", printable(b.typ))
		}
	}
	if len(mdats) == 0 {
		return errors.New("the file holds no media data")
	}
	moov, err := only(top, "moov")
	if err != nil {
		return err
	}
	inMoov, err := m.children(moov.body, moov.end)
	if err != nil {
		return err
	}
	if _, err := only(inMoov, "mvhd"); err != nil {
		return err
	}
	trak, err := only(inMoov, "trak")
	if err != nil {
		return err
	}
	stbl, err := m.videoTable(trak)
	if err != nil {
		return err
	}
	return m.checkSamples(stbl, mdats, frames)
}

// videoTable walks trak/mdia to the sample table of a video track and checks
// its one sample entry.
func (m mp4Reader) videoTable(trak box) ([]box, error) {
	inTrak, err := m.children(trak.body, trak.end)
	if err != nil {
		return nil, err
	}
	mdia, err := only(inTrak, "mdia")
	if err != nil {
		return nil, err
	}
	inMdia, err := m.children(mdia.body, mdia.end)
	if err != nil {
		return nil, err
	}
	hdlr, err := only(inMdia, "hdlr")
	if err != nil {
		return nil, err
	}
	handler, err := m.read(hdlr.body+8, 4, hdlr.end) // version+flags, pre_defined, handler_type
	if err != nil {
		return nil, err
	}
	if string(handler) != "vide" {
		return nil, errors.New("the track is not a video track")
	}
	minf, err := only(inMdia, "minf")
	if err != nil {
		return nil, err
	}
	inMinf, err := m.children(minf.body, minf.end)
	if err != nil {
		return nil, err
	}
	stblBox, err := only(inMinf, "stbl")
	if err != nil {
		return nil, err
	}
	stbl, err := m.children(stblBox.body, stblBox.end)
	if err != nil {
		return nil, err
	}
	stsd, err := only(stbl, "stsd")
	if err != nil {
		return nil, err
	}
	head, err := m.read(stsd.body, 8, stsd.end) // version+flags, entry_count
	if err != nil {
		return nil, err
	}
	if binary.BigEndian.Uint32(head[4:8]) != 1 {
		return nil, errors.New("the track does not hold exactly one sample description")
	}
	entries, err := m.children(stsd.body+8, stsd.end)
	if err != nil {
		return nil, err
	}
	if len(entries) != 1 || (entries[0].typ != "avc1" && entries[0].typ != "vp09") {
		return nil, errors.New("the video is neither H.264 nor VP9")
	}
	return stbl, nil
}

// checkSamples reads the sample sizes (stsz) and the chunk layout (stsc,
// stco or co64) and checks that there are no more samples than frames and
// that every chunk's samples lie inside one mdat box.
func (m mp4Reader) checkSamples(stbl []box, mdats []box, frames int) error {
	stsz, err := only(stbl, "stsz")
	if err != nil {
		return err
	}
	head, err := m.read(stsz.body, 12, stsz.end) // version+flags, sample_size, sample_count
	if err != nil {
		return err
	}
	fixed := int64(binary.BigEndian.Uint32(head[4:8]))
	count := int64(binary.BigEndian.Uint32(head[8:12]))
	if count == 0 || count > int64(frames) {
		return errors.New("the video holds more pictures than the recording has frames, or none")
	}
	sizes := make([]int64, count)
	if fixed != 0 {
		for i := range sizes {
			sizes[i] = fixed
		}
	} else {
		raw, err := m.read(stsz.body+12, 4*count, stsz.end)
		if err != nil {
			return err
		}
		for i := range sizes {
			sizes[i] = int64(binary.BigEndian.Uint32(raw[4*i:]))
		}
	}
	// Chunk offsets.
	var offsets []int64
	if co, err := only(stbl, "stco"); err == nil {
		h, err := m.read(co.body, 8, co.end)
		if err != nil {
			return err
		}
		n := int64(binary.BigEndian.Uint32(h[4:8]))
		if n == 0 || n > count {
			return errors.New("the chunk table does not fit the samples")
		}
		raw, err := m.read(co.body+8, 4*n, co.end)
		if err != nil {
			return err
		}
		for i := int64(0); i < n; i++ {
			offsets = append(offsets, int64(binary.BigEndian.Uint32(raw[4*i:])))
		}
	} else if co, err2 := only(stbl, "co64"); err2 == nil {
		h, err := m.read(co.body, 8, co.end)
		if err != nil {
			return err
		}
		n := int64(binary.BigEndian.Uint32(h[4:8]))
		if n == 0 || n > count {
			return errors.New("the chunk table does not fit the samples")
		}
		raw, err := m.read(co.body+8, 8*n, co.end)
		if err != nil {
			return err
		}
		for i := int64(0); i < n; i++ {
			v := binary.BigEndian.Uint64(raw[8*i:])
			if v > uint64(m.size) {
				return errors.New("a chunk lies outside the file")
			}
			offsets = append(offsets, int64(v))
		}
	} else {
		return errors.New("the track has no chunk table")
	}
	// Samples per chunk: (first_chunk, samples_per_chunk) runs.
	stsc, err := only(stbl, "stsc")
	if err != nil {
		return err
	}
	h, err := m.read(stsc.body, 8, stsc.end)
	if err != nil {
		return err
	}
	runs := int64(binary.BigEndian.Uint32(h[4:8]))
	if runs == 0 || runs > int64(len(offsets)) {
		return errors.New("the chunk layout does not fit the chunks")
	}
	raw, err := m.read(stsc.body+8, 12*runs, stsc.end)
	if err != nil {
		return err
	}
	perChunk := make([]int64, len(offsets))
	prev := int64(0)
	for i := int64(0); i < runs; i++ {
		first := int64(binary.BigEndian.Uint32(raw[12*i:]))
		if first <= prev {
			return errors.New("the chunk layout is out of order")
		}
		prev = first
		n := int64(binary.BigEndian.Uint32(raw[12*i+4:]))
		last := int64(len(offsets))
		if i+1 < runs {
			last = int64(binary.BigEndian.Uint32(raw[12*(i+1):])) - 1
		}
		if first < 1 || last > int64(len(offsets)) || first > last+1 || n > count {
			return errors.New("the chunk layout does not fit the chunks")
		}
		for c := first; c <= last; c++ {
			perChunk[c-1] = n
		}
	}
	sample := int64(0)
	for c, off := range offsets {
		length := int64(0)
		for k := int64(0); k < perChunk[c]; k++ {
			if sample >= count {
				return errors.New("the chunk layout names more samples than the video holds")
			}
			length += sizes[sample]
			sample++
		}
		inside := false
		for _, md := range mdats {
			if off >= md.body && off+length <= md.end {
				inside = true
				break
			}
		}
		if !inside {
			return errors.New("a chunk lies outside the media data")
		}
	}
	if sample != count {
		return errors.New("the chunk layout does not cover every sample")
	}
	return nil
}

// printable answers a box type with anything but printable ASCII replaced,
// so an error never carries raw bytes of the upload.
func printable(typ string) string {
	b := []byte(typ)
	for i, c := range b {
		if c < 0x20 || c > 0x7e {
			b[i] = '?'
		}
	}
	return string(b)
}
