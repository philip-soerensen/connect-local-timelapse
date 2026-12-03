package main

import (
	"bytes"
	"fmt"
	"image"
	"image/jpeg"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestStoreSessionLifecycleAndPrune(t *testing.T) {
	dir := t.TempDir()
	s := newStore(dir)

	// Three prints settle in order; keep 2.
	var ids []string
	for i := 0; i < 3; i++ {
		sess, err := s.addSession("printer-1", "job-uuid-1234567890", "benchy.gcode", "/usb/benchy.gcode", time.Now())
		if err != nil {
			t.Fatal(err)
		}
		for f := 0; f < 3; f++ {
			if _, err := s.saveFrame(sess, []byte{0xFF, 0xD8, byte(f)}, "cam"); err != nil {
				t.Fatal(err)
			}
			sess, _ = s.getSession(sess.ID)
		}
		sess.State = "done"
		sess.VideoBytes = 1234
		if err := s.updateSession(sess); err != nil {
			t.Fatal(err)
		}
		if _, err := s.saveFrame(sess, []byte{0xFF, 0xD8}, "cam"); err == nil {
			t.Error("saveFrame accepted a settled session")
		}
		ids = append(ids, sess.ID)
	}
	// A failed write must not advance the numbering: the next frame reuses
	// the slot, so ffmpeg's %09d pattern never sees a gap.
	s2 := newStore(dir)
	live, err := s2.addSession("printer-2", "job-gapless", "", "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if _, err := s2.saveFrame(live, []byte{0xFF, 0xD8, byte(i)}, "cam"); err != nil {
			t.Fatal(err)
		}
	}
	entries, err := os.ReadDir(filepath.Join(dir, sessionsDir, live.ID, framesDir))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 || entries[0].Name() != "000000001.jpg" || entries[1].Name() != "000000002.jpg" {
		t.Fatalf("frame names: %v", entries)
	}
	if got := len(s.listSessions("")); got != 3 {
		t.Fatalf("listed %d sessions, want 3", got)
	}
	s.prune(2)
	got := s.listSessions("")
	if len(got) != 2 {
		t.Fatalf("after prune(2): %d sessions, want 2", len(got))
	}
	// listSessions is newest first: got[0] is the newest.
	if got[0].ID != ids[2] || got[1].ID != ids[1] {
		t.Fatalf("kept %v, want the two newest", []string{got[0].ID, got[1].ID})
	}
	if _, err := os.Stat(filepath.Join(dir, sessionsDir, ids[0])); !os.IsNotExist(err) {
		t.Fatalf("oldest session dir still present: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, sessionsDir, ids[2], framesDir, "000000003.jpg")); err != nil {
		t.Fatalf("newest session frames missing: %v", err)
	}

	// A recording session is never pruned.
	rec, err := s.addSession("printer-1", "job-live", "live.gcode", "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	s.prune(1)
	if _, ok := s.getSession(rec.ID); !ok {
		t.Fatal("recording session was pruned")
	}
	if _, ok := s.activeSession("printer-1"); !ok {
		t.Fatal("recording session not active")
	}
}

func TestStoreFramePathSafety(t *testing.T) {
	s := newStore(t.TempDir())
	for _, bad := range []struct{ id, name string }{
		{"../sessions", "000000001.jpg"},
		{"000001_abc", "../../module.yaml"},
		{"000001_abc", "000000001.jpg/../../x"},
		{"000001_abc", "foo.jpg"},
		{"", "000000001.jpg"},
	} {
		if _, err := s.framePath(bad.id, bad.name); err == nil {
			t.Errorf("framePath(%q, %q) accepted", bad.id, bad.name)
		}
	}
	if _, err := s.framePath("000001_abc", "000000001.jpg"); err != nil {
		t.Errorf("framePath rejected a good name: %v", err)
	}
	if _, err := s.sessionDir("../evil"); err == nil {
		t.Error("sessionDir accepted a traversal")
	}
}

func TestConfigValidate(t *testing.T) {
	if err := defaultConfig().validate(); err != nil {
		t.Fatalf("defaults invalid: %v", err)
	}
	bad := defaultConfig()
	bad.KeepPrints = 0
	if err := bad.validate(); err == nil {
		t.Error("keep_prints=0 accepted")
	}
	bad = defaultConfig()
	bad.VideoFPS = 0
	if err := bad.validate(); err == nil {
		t.Error("video_fps=0 accepted")
	}
}

// TestSourcePublicFillsDefaults: per-printer capture settings fall back to
// the built-in defaults in the API answer, and a saved value wins.
func TestSourcePublicFillsDefaults(t *testing.T) {
	def := defaultConfig()
	got := source{Camera: "cam"}.public(def)
	if got.FrameIntervalSec != 10 || got.VideoFPS != 24 || got.Mode != "snapshots" {
		t.Errorf("defaults not filled: %+v", got)
	}
	got = source{Camera: "cam", FrameIntervalSec: 5, VideoFPS: 30}.public(def)
	if got.FrameIntervalSec != 5 || got.VideoFPS != 30 {
		t.Errorf("saved values not used: %+v", got)
	}
}

// TestFramesAreCappedByThinning: a recording never holds more than
// max_frames frames, thinning only deletes (gaps are closed by compactFrames
// right before ffmpeg), the first frame is always kept, and a closed
// recording takes no more frames.
func TestFramesAreCappedByThinning(t *testing.T) {
	st := newStore(t.TempDir())
	st.maxFrames = 4
	sess, err := st.addSession("p1", "job", "print", "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(st.dir, sessionsDir, sess.ID, framesDir)
	saved := 0
	for i := 1; i <= 40; i++ {
		name, err := st.saveFrame(sess, []byte{0xFF, 0xD8, byte(i)}, "cam")
		if err != nil {
			t.Fatal(err)
		}
		if name != "" {
			saved++
			if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
				t.Fatalf("saveFrame answered %s, which is not on disk", name)
			}
		}
		cur, _ := st.getSession(sess.ID)
		seqs, _ := frameSeqs(dir)
		if cur.Frames > st.maxFrames || len(seqs) != cur.Frames {
			t.Fatalf("after %d frames offered: %d counted, %d on disk, cap %d", i, cur.Frames, len(seqs), st.maxFrames)
		}
	}
	cur, _ := st.getSession(sess.ID)
	if cur.Stride < 4 {
		t.Fatalf("stride %d after 40 frames with a cap of 4", cur.Stride)
	}
	if saved >= 40 {
		t.Fatal("no frame was dropped")
	}
	// Closing refuses further frames.
	st.closeForAssembly(sess.ID)
	if _, err := st.saveFrame(sess, []byte{0xFF, 0xD8, 99}, "cam"); err == nil {
		t.Fatal("a closed recording took a frame")
	}
	n, err := compactFrames(dir)
	if err != nil || n != cur.Frames {
		t.Fatalf("compactFrames = %d, %v; want %d", n, err, cur.Frames)
	}
	entries, _ := os.ReadDir(dir)
	for i, e := range entries {
		if want := fmt.Sprintf("%09d.jpg", i+1); e.Name() != want {
			t.Fatalf("frame %d is %s, want %s (ffmpeg needs a gapless sequence)", i, e.Name(), want)
		}
	}
	first, err := os.ReadFile(filepath.Join(dir, "000000001.jpg"))
	if err != nil || first[2] != 1 {
		t.Fatalf("the first frame was not kept: %v %v", first, err)
	}
	// The kept frames are spread over the whole print, not bunched at the
	// start: the last one comes from the second half of what was offered.
	last, _ := os.ReadFile(filepath.Join(dir, fmt.Sprintf("%09d.jpg", n)))
	if len(last) < 3 || last[2] <= 20 {
		t.Fatalf("the last kept frame is offer %v of 40", last)
	}
}

// TestCompactFramesKeepsOrder: compaction never overwrites a frame and keeps
// the order, whatever the gaps.
func TestCompactFramesKeepsOrder(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []int{2, 3, 7, 8, 20} {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%09d.jpg", n)), []byte{byte(n)}, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	n, err := compactFrames(dir)
	if err != nil || n != 5 {
		t.Fatalf("compactFrames = %d, %v", n, err)
	}
	for i, want := range []byte{2, 3, 7, 8, 20} {
		got, err := os.ReadFile(filepath.Join(dir, fmt.Sprintf("%09d.jpg", i+1)))
		if err != nil || len(got) != 1 || got[0] != want {
			t.Fatalf("frame %d holds %v (%v), want %d", i+1, got, err, want)
		}
	}
}

// TestPruneIsPerPrinter: keep_prints applies to each printer on its own, so
// one printer's jobs never delete another printer's timelapses.
func TestPruneIsPerPrinter(t *testing.T) {
	st := newStore(t.TempDir())
	add := func(printer string) {
		sess, err := st.addSession(printer, "job", "print", "", time.Now())
		if err != nil {
			t.Fatal(err)
		}
		sess.State = "done"
		if err := st.updateSession(sess); err != nil {
			t.Fatal(err)
		}
	}
	add("b")
	add("b")
	for i := 0; i < 7; i++ {
		add("a")
	}
	st.prune(2)
	count := map[string]int{}
	for _, s := range st.listSessions("") {
		count[s.Printer]++
	}
	if count["a"] != 2 || count["b"] != 2 {
		t.Fatalf("kept %v, want 2 of each printer", count)
	}
}

// TestReencodeFrame: a saved frame is one JPEG this process made. A small
// image followed by a huge one (which ffmpeg would decode) comes out as the
// small one alone, and a header declaring a huge picture is refused before
// decoding.
func TestReencodeFrame(t *testing.T) {
	small := func(w, h int) []byte {
		var b bytes.Buffer
		if err := jpeg.Encode(&b, image.NewGray(image.Rect(0, 0, w, h)), nil); err != nil {
			t.Fatal(err)
		}
		return b.Bytes()
	}
	// A second image whose SOF0 says 10000 by 10000.
	huge := small(16, 16)
	sof := bytes.Index(huge, []byte{0xFF, 0xC0})
	if sof < 0 {
		t.Fatal("no SOF0")
	}
	huge[sof+5], huge[sof+6], huge[sof+7], huge[sof+8] = 0x27, 0x10, 0x27, 0x10

	out, err := reencodeFrame(append(small(64, 64), huge...))
	if err != nil {
		t.Fatal(err)
	}
	if n := bytes.Count(out, []byte{0xFF, 0xD8}); n != 1 {
		t.Fatalf("the saved frame holds %d images", n)
	}
	conf, err := jpeg.DecodeConfig(bytes.NewReader(out))
	if err != nil || conf.Width != 64 || conf.Height != 64 {
		t.Fatalf("the saved frame is %dx%d (%v)", conf.Width, conf.Height, err)
	}
	if _, err := reencodeFrame(huge); err == nil {
		t.Fatal("a header declaring 10000 by 10000 was decoded")
	}
	if _, err := reencodeFrame([]byte("not a jpeg")); err == nil {
		t.Fatal("garbage was saved")
	}
}
