package main

// feed_test.go is shared, byte for byte, by failure-detector and
// connect-timelapse, like feed.go.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prusa3d/prusa-connect/sdk/accessapi"
)

func testHooks() rtspHooks {
	return rtspHooks{
		want:     func(context.Context, string) bool { return false },
		interval: func(string) time.Duration { return 10 * time.Second },
		frame:    func(context.Context, string, []byte) {},
		hosts:    func() []string { return nil },
	}
}

// TestFFmpegGrabRefusesNonRTSP guards the URL check: only rtsp:// and rtsps://
// reach ffmpeg, so file:/http:/concat: tricks are refused before exec.
func TestFFmpegGrabRefusesNonRTSP(t *testing.T) {
	for _, u := range []string{
		"file:///etc/passwd",
		"http://192.0.2.10/live",
		"concat:file:///etc/passwd",
		"/etc/passwd",
		"rtsp://", // no host
		"rtsp://192.0.2.10/live -f null",
	} {
		if _, err := ffmpegGrab(context.Background(), u); err == nil {
			t.Fatalf("accepted %q", u)
		}
	}
}

func TestCheckRTSPURLAllowlist(t *testing.T) {
	if err := checkRTSPURL("rtsp://192.0.2.10/live", nil); err != nil {
		t.Fatalf("an empty allowlist refused a camera: %v", err)
	}
	if err := checkRTSPURL("rtsp://192.0.2.10/live", []string{"192.0.2.11"}); err == nil {
		t.Fatal("a host off the allowlist was accepted")
	}
	if err := checkRTSPURL("rtsps://Cam.Example/live", []string{" cam.example "}); err != nil {
		t.Fatalf("a listed host was refused: %v", err)
	}
	if err := checkRTSPURL("rtsp://u:xxxxx@192.0.2.10/live", nil); err == nil {
		t.Fatal("the masked password was accepted as a password")
	}
}

func TestMaskAndKeepPassword(t *testing.T) {
	stored := "rtsp://admin:s3cret!@192.0.2.10:554/live"
	masked := maskURL(stored)
	if strings.Contains(masked, "s3cret") || !strings.Contains(masked, "admin:xxxxx@") {
		t.Fatalf("maskURL = %q", masked)
	}
	if got := keepMaskedPassword(masked, stored); got != stored {
		t.Fatalf("the mask sent back did not keep the password: %q", got)
	}
	// Another host or user must not inherit the stored password.
	if got := keepMaskedPassword("rtsp://admin:xxxxx@192.0.2.99/live", stored); strings.Contains(got, "s3cret") {
		t.Fatalf("another host got the password: %q", got)
	}
	if got := keepMaskedPassword("rtsp://root:xxxxx@192.0.2.10:554/live", stored); strings.Contains(got, "s3cret") {
		t.Fatalf("another user got the password: %q", got)
	}
}

func TestRedact(t *testing.T) {
	raw := "rtsp://admin:hunter22@192.0.2.10/live"
	msg := "ffmpeg: exit status 1: [rtsp @ 0x1] method DESCRIBE failed: 401 Unauthorized rtsp://admin:hunter22@192.0.2.10/live hunter22"
	if got := redact(msg, raw); strings.Contains(got, "hunter22") {
		t.Fatalf("redact left the password: %q", got)
	}
	if !authRefused(errors.New(msg)) {
		t.Fatal("a 401 was not read as a refused login")
	}
}

func TestBackoff(t *testing.T) {
	if got := backoff(10*time.Second, 1); got != 10*time.Second {
		t.Fatalf("first failure waits %v", got)
	}
	if got := backoff(10*time.Second, 3); got != 40*time.Second {
		t.Fatalf("third failure waits %v", got)
	}
	if got := backoff(10*time.Second, 50); got != maxPullBackoff {
		t.Fatalf("backoff is not capped: %v", got)
	}
}

func TestRTSPSourcesPersistAndValidate(t *testing.T) {
	dir := t.TempDir()
	s := newRTSPSources(testHooks())
	s.load(dir)
	if _, err := s.set(rtspConf{Printer: "p1", RTSPURL: "rtsp://u:pw12@192.0.2.10/live"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.set(rtspConf{Printer: "p1", RTSPURL: "http://192.0.2.10/snap"}); err == nil {
		t.Fatal("an http address was accepted")
	}
	// The mask sent back keeps the stored password.
	if _, err := s.set(rtspConf{Printer: "p1", RTSPURL: "rtsp://u:xxxxx@192.0.2.10/live"}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, rtspFile))
	if err != nil {
		t.Fatal(err)
	}
	var stored []rtspConf
	if err := json.Unmarshal(raw, &stored); err != nil || len(stored) != 1 {
		t.Fatalf("stored %s (%v)", raw, err)
	}
	if stored[0].RTSPURL != "rtsp://u:pw12@192.0.2.10/live" {
		t.Fatalf("stored %+v", stored[0])
	}
	p, ok := s.public("p1")
	if !ok || strings.Contains(p.RTSPURL, "pw12") || !p.HasPassword || p.Host != "192.0.2.10" {
		t.Fatalf("public = %+v", p)
	}
	if !s.has("p1") || s.has("p2") {
		t.Fatal("has() is wrong")
	}
	// A new process reads the source back.
	g := newRTSPSources(testHooks())
	g.load(dir)
	if !g.has("p1") {
		t.Fatal("the source was not read back")
	}
	if err := g.remove("p1"); err != nil {
		t.Fatal(err)
	}
	if g.has("p1") {
		t.Fatal("remove kept the source")
	}
}

// TestRTSPRoutesRefuseWithoutAccess: with no access client every read is
// empty or 404 and every write is 403, so a broken wire never opens a source.
func TestRTSPRoutesRefuseWithoutAccess(t *testing.T) {
	s := newRTSPSources(testHooks())
	s.load(t.TempDir())
	if _, err := s.set(rtspConf{Printer: "p1", RTSPURL: "rtsp://192.0.2.10/live"}); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	s.rtspRoutes(mux, func() *accessapi.Client { return nil })

	cases := []struct {
		method, path, body string
		want               int
	}{
		{"GET", "/rtsp-sources/p1", "", http.StatusNotFound},
		{"POST", "/rtsp-sources/p1", `{"rtsp_url":"rtsp://192.0.2.66/live"}`, http.StatusForbidden},
		{"DELETE", "/rtsp-sources/p1", "", http.StatusForbidden},
	}
	for _, c := range cases {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(c.method, c.path, strings.NewReader(c.body)))
		if rec.Code != c.want {
			t.Fatalf("%s %s = %d, want %d", c.method, c.path, rec.Code, c.want)
		}
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/rtsp-sources", nil))
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "p1") {
		t.Fatalf("GET /rtsp-sources leaked a source: %d %s", rec.Code, rec.Body.String())
	}
	if p, _ := s.public("p1"); !strings.Contains(p.RTSPURL, "192.0.2.10") {
		t.Fatal("a refused POST changed the source")
	}
}

// TestLoopPullsOnlyWhenWanted: a source the module does not want takes no
// picture, so an idle printer's camera is left alone.
func TestLoopPullsOnlyWhenWanted(t *testing.T) {
	asked := make(chan string, 4)
	hooks := testHooks()
	hooks.want = func(_ context.Context, p string) bool { asked <- p; return false }
	hooks.frame = func(context.Context, string, []byte) { t.Error("a frame was taken while not wanted") }
	s := newRTSPSources(hooks)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.loop(ctx, rtspConf{Printer: "p1", RTSPURL: "rtsp://192.0.2.10/live"})
	select {
	case p := <-asked:
		if p != "p1" {
			t.Fatalf("asked about %q", p)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the loop never asked whether a frame is wanted")
	}
	cancel()
}
