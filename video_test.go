package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prusa3d/prusa-connect/sdk/routesapi"
)

// bx writes one ISO BMFF box.
func bx(typ string, body ...[]byte) []byte {
	n := 8
	for _, p := range body {
		n += len(p)
	}
	out := binary.BigEndian.AppendUint32(nil, uint32(n))
	out = append(out, typ...)
	for _, p := range body {
		out = append(out, p...)
	}
	return out
}

// u32s writes big-endian 32-bit words.
func u32s(v ...uint32) []byte {
	var out []byte
	for _, x := range v {
		out = binary.BigEndian.AppendUint32(out, x)
	}
	return out
}

// mp4Spec is what fakeMP4 lays out; every field can be bent to make a file
// the check must refuse.
type mp4Spec struct {
	samples   int    // samples in the track, each 10 bytes
	entry     string // sample entry type
	handler   string
	brand     string
	extraTop  [][]byte // boxes appended after mdat
	chunkMove int64    // added to the chunk offset
	tracks    int
}

// fakeMP4 writes the layout the Timelapse tab writes (ftyp, moov, mdat, one
// chunk of every sample), with empty pictures: checkMP4 decodes nothing.
func fakeMP4(s mp4Spec) []byte {
	if s.entry == "" {
		s.entry = "avc1"
	}
	if s.handler == "" {
		s.handler = "vide"
	}
	if s.brand == "" {
		s.brand = "isom"
	}
	if s.tracks == 0 {
		s.tracks = 1
	}
	ftyp := bx("ftyp", []byte(s.brand), u32s(0x200), []byte("isomiso2avc1mp41"))
	sizes := []uint32{0, uint32(s.samples)}
	for i := 0; i < s.samples; i++ {
		sizes = append(sizes, 10)
	}
	moovWith := func(offset uint32) []byte {
		stbl := bx("stbl",
			bx("stsd", u32s(0, 1), bx(s.entry, make([]byte, 78), bx("avcC", []byte{1, 2, 3}))),
			bx("stts", u32s(0, 1, uint32(s.samples), 1000)),
			bx("stsc", u32s(0, 1, 1, uint32(s.samples), 1)),
			bx("stsz", append(u32s(0), u32s(sizes...)...)),
			bx("stco", u32s(0, 1, offset)),
		)
		hdlr := bx("hdlr", u32s(0, 0), []byte(s.handler), make([]byte, 12), []byte("VideoHandler\x00"))
		trak := bx("trak", bx("tkhd", make([]byte, 84)), bx("mdia", bx("mdhd", make([]byte, 24)), hdlr, bx("minf", bx("vmhd", make([]byte, 12)), stbl)))
		var traks []byte
		for i := 0; i < s.tracks; i++ {
			traks = append(traks, trak...)
		}
		return bx("moov", bx("mvhd", make([]byte, 100)), traks)
	}
	moovLen := len(moovWith(0))
	offset := int64(len(ftyp)+moovLen+8) + s.chunkMove
	out := append(ftyp, moovWith(uint32(offset))...)
	out = append(out, bx("mdat", make([]byte, 10*s.samples))...)
	for _, b := range s.extraTop {
		out = append(out, b...)
	}
	return out
}

// framedRecord is a finished recording of printer-a with frames of cam-a and
// no video, the state a print leaves behind since 0.5.0.
func framedRecord(t *testing.T, f *readFixture, job string, frames int) session {
	t.Helper()
	sess, err := f.store.addSession("printer-a", job, "print", "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < frames; i++ {
		if _, err := f.store.saveFrame(sess, []byte{0xFF, 0xD8, byte(i)}, "cam-a"); err != nil {
			t.Fatal(err)
		}
	}
	cur, _ := f.store.getSession(sess.ID)
	cur.State = "done"
	if err := f.store.updateSession(cur); err != nil {
		t.Fatal(err)
	}
	cur, _ = f.store.getSession(sess.ID)
	return cur
}

// putVideo serves PUT /timelapses/{id}/video as the host does for a staged
// route: the body is a file in staged/ of the data folder, named in the
// request. An empty staged name sends body on the wire instead.
func (f *readFixture) putVideo(t *testing.T, id, principal string, body []byte, staged string) *httptest.ResponseRecorder {
	t.Helper()
	req := routesapi.Request{Method: http.MethodPut, Path: "/timelapses/" + id + "/video", Principal: principal}
	if staged != "" {
		if err := os.MkdirAll(filepath.Join(f.dir, "staged"), 0o700); err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(staged, "staged/") {
			if err := os.WriteFile(filepath.Join(f.dir, filepath.FromSlash(staged)), body, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		req.BodyFile = staged
	} else {
		req.Body = body
	}
	r, err := req.HTTP(context.Background())
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	rec := httptest.NewRecorder()
	f.app.routes(nil).ServeHTTP(rec, r)
	return rec
}

// operatorFixture is a fixture whose caller may operate printer-a and see
// it and cam-a, with keeping videos approved at 256 MiB.
func operatorFixture(t *testing.T) *readFixture {
	t.Helper()
	f := newReadFixture(t)
	f.access.allowed["printer-a"], f.access.allowed["cam-a"] = true, true
	f.access.operates["printer-a"] = true
	f.app.videoGrantMiB.Store(256)
	return f
}

// TestKeepVideo: a person who may operate the printer and see the recording
// sends the video once; the host staged it, the module checks it, moves it
// under a new name and serves it; a second video replaces the first.
func TestKeepVideo(t *testing.T) {
	f := operatorFixture(t)
	sess := framedRecord(t, f, "job-1", 5)

	rec := f.do(t, "/timelapses?printer=printer-a", "user:ada")
	for _, want := range []string{`"needs_video":true`, `"can_operate":true`, `"max_video_bytes":268435456`} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Fatalf("the listing lacks %s: %s", want, rec.Body.String())
		}
	}

	video := fakeMP4(mp4Spec{samples: 5})
	rec = f.putVideo(t, sess.ID, "user:ada", video, "staged/AAAA")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"needs_video":false`) {
		t.Fatalf("keep: %d %s", rec.Code, rec.Body.String())
	}
	got, _ := f.store.getSession(sess.ID)
	if got.VideoBytes != int64(len(video)) || got.State != "done" || !videoNameOK(got.VideoFile) || got.VideoFile == videoFile {
		t.Fatalf("the record after keeping: %+v", got)
	}
	if _, err := os.Stat(filepath.Join(f.dir, "staged", "AAAA")); !os.IsNotExist(err) {
		t.Errorf("the staged file was not moved (%v)", err)
	}
	r := moduleRequest(t, http.MethodGet, "/timelapses/"+sess.ID+"/video", "user:ada")
	r.Header.Set("Range", "bytes=0-15")
	out := httptest.NewRecorder()
	f.app.routes(nil).ServeHTTP(out, r)
	if out.Code != http.StatusPartialContent || !bytes.Equal(out.Body.Bytes(), video[:16]) {
		t.Fatalf("the kept video is not served: %d", out.Code)
	}

	first := got.VideoFile
	if rec := f.putVideo(t, sess.ID, "user:ada", fakeMP4(mp4Spec{samples: 4}), "staged/BBBB"); rec.Code != http.StatusOK {
		t.Fatalf("a second video: %d %s", rec.Code, rec.Body.String())
	}
	again, _ := f.store.getSession(sess.ID)
	if again.VideoFile == first {
		t.Fatal("the second video kept the first one's name")
	}
	if _, err := os.Stat(filepath.Join(f.dir, sessionsDir, sess.ID, first)); !os.IsNotExist(err) {
		t.Errorf("the replaced video is still there (%v)", err)
	}
	// A player resuming the first video with If-Range gets the whole new
	// one, never a range of it spliced onto the old.
	r = moduleRequest(t, http.MethodGet, "/timelapses/"+sess.ID+"/video", "user:ada")
	r.Header.Set("Range", "bytes=8-15")
	r.Header.Set("If-Range", `"`+first+`"`)
	out = httptest.NewRecorder()
	f.app.routes(nil).ServeHTTP(out, r)
	if out.Code != http.StatusOK || out.Header().Get("ETag") != `"`+again.VideoFile+`"` {
		t.Fatalf("a resume of the replaced video: %d, ETag %s", out.Code, out.Header().Get("ETag"))
	}
}

// TestKeepVideoAsksLikeDelete: who may not operate the printer, or may not
// see every camera of the recording, is told what an unknown id is told;
// only a caller who may keep a video learns the recording cannot take one.
func TestKeepVideoAsksLikeDelete(t *testing.T) {
	f := operatorFixture(t)
	sess := framedRecord(t, f, "job-1", 3)
	video := fakeMP4(mp4Spec{samples: 3})

	f.access.operates["printer-a"] = false
	if rec := f.putVideo(t, sess.ID, "user:ada", video, "staged/A1"); rec.Code != http.StatusNotFound {
		t.Errorf("an observer who may not operate: %d", rec.Code)
	}
	f.access.operates["printer-a"], f.access.allowed["cam-a"] = true, false
	if rec := f.putVideo(t, sess.ID, "user:ada", video, "staged/A2"); rec.Code != http.StatusNotFound {
		t.Errorf("an operator who may not see the camera: %d", rec.Code)
	}
	f.access.allowed["cam-a"] = true
	if rec := f.putVideo(t, "999999_nope", "user:ada", video, "staged/A3"); rec.Code != http.StatusNotFound {
		t.Errorf("an unknown record: %d", rec.Code)
	}
	if rec := f.putVideo(t, sess.ID, "", video, "staged/A4"); rec.Code != http.StatusForbidden {
		t.Errorf("no caller: %d", rec.Code)
	}

	recording, err := f.store.addSession("printer-a", "job-2", "print", "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if rec := f.putVideo(t, recording.ID, "user:ada", video, "staged/A5"); rec.Code != http.StatusConflict {
		t.Errorf("a recording still recording: %d", rec.Code)
	}
	recording.State = "empty"
	if err := f.store.updateSession(recording); err != nil {
		t.Fatal(err)
	}
	if rec := f.putVideo(t, recording.ID, "user:ada", video, "staged/A6"); rec.Code != http.StatusConflict {
		t.Errorf("a recording with no frames: %d", rec.Code)
	}
}

// TestKeepVideoNeedsTheStagedRoute: without the operator's approval of the
// staged route the body arrives on the wire and nothing is kept; a staged
// file must be in staged/; a video is no larger than its frames can make.
func TestKeepVideoNeedsTheStagedRoute(t *testing.T) {
	f := operatorFixture(t)
	sess := framedRecord(t, f, "job-1", 2)
	video := fakeMP4(mp4Spec{samples: 2})

	if rec := f.putVideo(t, sess.ID, "user:ada", video, ""); rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("a body on the wire: %d", rec.Code)
	}
	f.app.videoGrantMiB.Store(0)
	if rec := f.putVideo(t, sess.ID, "user:ada", video, "staged/B1"); rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("a staged route not approved: %d", rec.Code)
	}
	if rec := f.do(t, "/timelapses?printer=printer-a", "user:ada"); !strings.Contains(rec.Body.String(), `"max_video_bytes":0`) {
		t.Errorf("the listing offers to keep videos it cannot: %s", rec.Body.String())
	}
	f.app.videoGrantMiB.Store(256)
	// (A path outside the data folder never reaches the route: the SDK
	// refuses it when it reads the request.)
	for _, bad := range []string{"frames/x", "staged/../sessions.json", "sessions.json"} {
		if rec := f.putVideo(t, sess.ID, "user:ada", video, bad); rec.Code != http.StatusBadRequest {
			t.Errorf("a staged file at %q: %d", bad, rec.Code)
		}
	}
	// Two frames make at most videoSlack + 2*videoBytesPerFrame bytes.
	big := fakeMP4(mp4Spec{samples: 2, extraTop: [][]byte{bx("free", make([]byte, videoSlack+2*videoBytesPerFrame))}})
	if rec := f.putVideo(t, sess.ID, "user:ada", big, "staged/B2"); rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("a video larger than its frames make: %d", rec.Code)
	}
	if got, _ := f.store.getSession(sess.ID); got.VideoBytes != 0 {
		t.Errorf("a refused video was kept: %+v", got)
	}
}

// TestKeepVideoRefusesWhatIsNoTimelapse: the commit keeps only the layout
// the tab writes.
func TestKeepVideoRefusesWhatIsNoTimelapse(t *testing.T) {
	f := operatorFixture(t)
	sess := framedRecord(t, f, "job-1", 3)
	html := []byte("<!DOCTYPE html><html><script>alert(1)</script></html>")
	rec := f.putVideo(t, sess.ID, "user:ada", html, "staged/C1")
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "not a timelapse video") {
		t.Fatalf("html: %d %s", rec.Code, rec.Body.String())
	}
	if got, _ := f.store.getSession(sess.ID); got.VideoBytes != 0 {
		t.Errorf("a refused file was kept: %+v", got)
	}
}

// TestCheckMP4: the box walk keeps the layout the tab writes and refuses
// whatever else.
func TestCheckMP4(t *testing.T) {
	many := make([][]byte, maxBoxes)
	for i := range many {
		many[i] = bx("free")
	}
	cases := map[string]struct {
		file []byte
		ok   bool
	}{
		"the tab's layout":          {fakeMP4(mp4Spec{samples: 3}), true},
		"VP9":                       {fakeMP4(mp4Spec{samples: 3, entry: "vp09"}), true},
		"fewer samples than frames": {fakeMP4(mp4Spec{samples: 1}), true},
		"a free box after":          {fakeMP4(mp4Spec{samples: 3, extraTop: [][]byte{bx("free", []byte("pad"))}}), true},
		"HEVC":                      {fakeMP4(mp4Spec{samples: 3, entry: "hvc1"}), false},
		"a sound track":             {fakeMP4(mp4Spec{samples: 3, handler: "soun"}), false},
		"two tracks":                {fakeMP4(mp4Spec{samples: 3, tracks: 2}), false},
		"more samples than frames":  {fakeMP4(mp4Spec{samples: 4}), false},
		"a chunk past the data":     {fakeMP4(mp4Spec{samples: 3, chunkMove: 5}), false},
		"a chunk before the data":   {fakeMP4(mp4Spec{samples: 3, chunkMove: -12}), false},
		"a brand that is no MP4":    {fakeMP4(mp4Spec{samples: 3, brand: "qt  "}), false},
		"an unknown box":            {fakeMP4(mp4Spec{samples: 3, extraTop: [][]byte{bx("meta", []byte("x"))}}), false},
		"a second movie":            {fakeMP4(mp4Spec{samples: 3, extraTop: [][]byte{bx("moov")}}), false},
		"many tiny boxes":           {fakeMP4(mp4Spec{samples: 3, extraTop: many}), false},
		"a header cut short":        {append(fakeMP4(mp4Spec{samples: 3}), 0, 0, 0), false},
		"a box smaller than itself": {append(fakeMP4(mp4Spec{samples: 3}), 0, 0, 0, 4, 'f', 'r', 'e', 'e'), false},
		"no ftyp first":             {append(bx("free"), fakeMP4(mp4Spec{samples: 3})...), false},
		"html":                      {[]byte("<!DOCTYPE html><html></html>"), false},
	}
	good := fakeMP4(mp4Spec{samples: 3})
	cases["cut short"] = struct {
		file []byte
		ok   bool
	}{good[:len(good)-1], false}
	dir := t.TempDir()
	for name, c := range cases {
		p := filepath.Join(dir, "v")
		if err := os.WriteFile(p, c.file, 0o600); err != nil {
			t.Fatal(err)
		}
		err := checkMP4(p, int64(len(c.file)), 3)
		if (err == nil) != c.ok {
			t.Errorf("%s: err %v, want ok=%v", name, err, c.ok)
		}
	}
}

// TestFinishKeepsFramesForTheBrowser: a print's end renumbers and counts the
// frames and marks the record done without a video; nothing is assembled.
func TestFinishKeepsFramesForTheBrowser(t *testing.T) {
	f := newReadFixture(t)
	sess, err := f.store.addSession("printer-a", "job", "print", "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if _, err := f.store.saveFrame(sess, []byte{0xFF, 0xD8, byte(i)}, "cam-a"); err != nil {
			t.Fatal(err)
		}
	}
	// A gap, as thinning leaves.
	frames := filepath.Join(f.dir, sessionsDir, sess.ID, framesDir)
	if err := os.Remove(filepath.Join(frames, "000000002.jpg")); err != nil {
		t.Fatal(err)
	}
	f.app.assembleAndFinish(context.Background(), sess, "finished", time.Now())
	got, _ := f.store.getSession(sess.ID)
	if got.State != "done" || got.Frames != 2 || got.VideoBytes != 0 {
		t.Fatalf("the finished record: %+v", got)
	}
	for _, name := range []string{"000000001.jpg", "000000002.jpg"} {
		if _, err := os.Stat(filepath.Join(frames, name)); err != nil {
			t.Errorf("%s after the finish: %v", name, err)
		}
	}
	if entries, _ := filepath.Glob(filepath.Join(f.dir, sessionsDir, sess.ID, "*.mp4")); len(entries) != 0 {
		t.Errorf("a video was made on the server: %v", entries)
	}
}
