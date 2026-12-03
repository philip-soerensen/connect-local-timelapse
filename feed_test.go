package main

// feed_test.go is shared, byte for byte, by failure-detector and
// connect-timelapse, like feed.go.

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/liberrors"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	"github.com/prusa3d/prusa-connect/sdk/accessapi"
)

func testHooks() rtspHooks {
	return rtspHooks{
		want:     func(context.Context, string) bool { return false },
		interval: func(string) time.Duration { return 10 * time.Second },
		frame:    func(context.Context, string, []byte) {},
		hosts:    func() []string { return []string{"192.0.2.10", "cam.example"} },
		streams:  func() []string { return []string{"p1=192.0.2.10/live"} },
	}
}

// TestFFmpegGrabRefusesNonRTSP guards the address check: only an rtsp://
// address without credentials is dialled, so file:/http:/concat: tricks are
// refused before anything connects.
func TestFFmpegGrabRefusesNonRTSP(t *testing.T) {
	for _, u := range []string{
		"file:///etc/passwd",
		"http://192.0.2.10/live",
		"concat:file:///etc/passwd",
		"/etc/passwd",
		"rtsp://", // no host
		"rtsp://192.0.2.10/live -f null",
		"rtsps://192.0.2.10/live",
		"rtsp://u:pw@192.0.2.10/live",
		"rtsp://192.0.2.10/live#x",
	} {
		if _, err := ffmpegGrab(context.Background(), u, "", "", maxGrabBytes); err == nil {
			t.Fatalf("accepted %q", u)
		}
	}
}

func TestCheckRTSPURLAllowlist(t *testing.T) {
	if err := checkRTSPURL("rtsp://192.0.2.10/live", nil); err != nil {
		t.Fatalf("an empty allowlist refused a camera: %v", err)
	}
	if err := checkRTSPURL("rtsp://192.0.2.10/live", []string{"192.0.2.11"}); !errors.Is(err, errNoCameraHost) {
		t.Fatalf("a host off the allowlist = %v", err)
	}
	if err := checkRTSPURL("rtsp://Cam.Example/live", []string{" cam.example "}); err != nil {
		t.Fatalf("a listed host was refused: %v", err)
	}
	if err := checkRTSPURL("rtsp://cam.example./live", []string{"cam.example"}); err == nil {
		t.Fatal("a host with a trailing dot was taken for the listed one")
	}
	if err := checkRTSPURL("rtsp://[2001:db8:0:0::1]/live", []string{"2001:DB8::1"}); err != nil {
		t.Fatalf("an IPv6 host written differently was refused: %v", err)
	}
	if err := checkRTSPURL("rtsp://192.0.2.10/xxxxx", nil); err == nil {
		t.Fatal("an address holding the mask was accepted")
	}
}

// TestCheckRTSPURLPorts: only rtsp:// on the port module.yaml declares for
// egress (554) or no port is accepted; a host ffmpeg could read differently
// from Go's URL parser is refused, and so is a loopback or link-local
// address. Errors never echo the address.
func TestCheckRTSPURLPorts(t *testing.T) {
	for _, ok := range []string{
		"rtsp://192.0.2.10/live",
		"rtsp://192.0.2.10:554/live",
		"rtsp://192.168.1.100/live",
		"rtsp://10.0.0.7/live",
		"rtsp://cam.example/live?channel=1",
		"rtsp://[2001:db8::1]:554/live",
		"rtsp://[2001:db8::1]/live",
	} {
		if err := checkRTSPURL(ok, nil); err != nil {
			t.Errorf("%s refused: %v", ok, err)
		}
	}
	for _, bad := range []string{
		"rtsp://192.0.2.10:8554/live",
		"rtsp://192.0.2.10:22/live",
		"rtsps://192.0.2.10/live",
		"rtsps://192.0.2.10:322/live",
		"rtsp://u:pw12@192.0.2.10:80/live",
		"rtsp://evil.example:8080:554/live", // ffmpeg reads port 8080, Go reads 554
		"rtsp://192.0.2.10:8080:554/live",
		"rtsp://a@evil.example:8080@192.0.2.10/live",
		"rtsp://[2001:db8::1]:8080/live",
		"rtsp://[not-an-ip]:554/live",
		"rtsp://192.0.2.10:+554/live",
		"rtsp://192.0.2.10:0554/live",
		"rtsp://192.0.2.10\\@evil.example/live",
		"rtsp:192.0.2.10/live",
		"rtsp://127.0.0.1/live",
		"rtsp://127.1.2.3/live",
		"rtsp://localhost/live",
		"rtsp://LocalHost./live",
		"rtsp://0.0.0.0/live",
		"rtsp://0.1.2.3/live",
		"rtsp://169.254.169.254/live",
		"rtsp://[::1]/live",
		"rtsp://[::ffff:127.0.0.1]/live",
		"rtsp://[fe80::1]/live",
		"rtsp://224.0.0.1/live",
		"rtsp://192.0.2.10/live#pw12",
	} {
		err := checkRTSPURL(bad, nil)
		if err == nil {
			t.Errorf("%s accepted", bad)
			continue
		}
		if strings.Contains(err.Error(), "pw12") || strings.Contains(err.Error(), "evil.example") {
			t.Errorf("the error echoes the address: %v", err)
		}
	}
}

func TestDialAllowed(t *testing.T) {
	for _, bad := range []string{"127.0.0.1:554", "[::1]:554", "0.0.0.0:554", "169.254.169.254:554", "[fe80::1]:554", "224.0.0.1:554", "[::ffff:127.0.0.1]:554", "[64:ff9b::7f00:1]:554"} {
		if err := dialAllowed("tcp", bad, nil); err == nil {
			t.Errorf("dial to %s allowed", bad)
		}
	}
	for _, ok := range []string{"192.168.1.100:554", "10.0.0.7:554", "192.0.2.10:554", "[2001:db8::1]:554"} {
		if err := dialAllowed("tcp", ok, nil); err != nil {
			t.Errorf("dial to %s refused: %v", ok, err)
		}
	}
}

// TestPublicAddressHidesEveryCredential: the address the routes and logs
// show holds the host only; userinfo, path, query and fragment are masked,
// whatever form a credential takes there.
func TestPublicAddressHidesEveryCredential(t *testing.T) {
	cases := map[string]string{
		"rtsp://admin:hunter22@192.0.2.10:554/live":                              "rtsp://xxxxx@192.0.2.10:554/xxxxx",
		"rtsp://hunter22token@192.0.2.10/live":                                   "rtsp://xxxxx@192.0.2.10/xxxxx",
		"rtsp://admin%3Ahunter22@192.0.2.10/live":                                "rtsp://xxxxx@192.0.2.10/xxxxx",
		"rtsp://192.0.2.10/user=admin_password=hunter22_channel=1_stream=0.sdp":  "rtsp://192.0.2.10/xxxxx",
		"rtsp://192.0.2.10/live?loginpas=hunter22&pass_word=hunter22&p=hunter22": "rtsp://192.0.2.10/xxxxx",
		"rtsp://192.0.2.10/live#password=hunter22":                               "rtsp://192.0.2.10/xxxxx",
		"rtsp://192.0.2.10/":                                                     "rtsp://192.0.2.10",
		"rtsp://192.0.2.10":                                                      "rtsp://192.0.2.10",
		"rtsp://[2001:db8::1]:554/live":                                          "rtsp://[2001:db8::1]:554/xxxxx",
		"rtsp://admin:p@ss@192.0.2.10/live":                                      "(hidden)",
	}
	for in, want := range cases {
		if got := publicAddress(in); got != want || strings.Contains(got, "hunter22") || strings.Contains(got, "ss@") {
			t.Errorf("publicAddress(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCappedBuffer(t *testing.T) {
	c := &cappedBuffer{limit: 4}
	_, _ = c.Write([]byte("ab"))
	_, _ = c.Write([]byte("cdef"))
	if c.String() != "abcd" || !c.over {
		t.Fatalf("cappedBuffer = %q over=%v", c.String(), c.over)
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

// TestAssignedStream: a printer's stream is the one camera_streams assigns
// to it, on a host camera_hosts lists, without credentials; a printer with
// none, or with two, has none.
func TestAssignedStream(t *testing.T) {
	entries := []string{
		"p2=192.0.2.20/live",
		" p1 = 192.0.2.10:554/live?channel=1 ",
		"p3=192.0.2.99/live",
		"p4=rtsp://u:pw12@192.0.2.10/live",
		"p5=192.0.2.10/a", "p5=192.0.2.10/b",
		"192.0.2.10/live",
		"p6=rtsp://192.0.2.10:8554/live",
	}
	hosts := []string{"192.0.2.10", "192.0.2.20"}
	got, err := assignedStream(entries, hosts, "p1")
	if err != nil || got != "rtsp://192.0.2.10:554/live?channel=1" {
		t.Fatalf("p1 = %q, %v", got, err)
	}
	if got, err := assignedStream(entries, hosts, "p2"); err != nil || got != "rtsp://192.0.2.20/live" {
		t.Fatalf("p2 = %q, %v", got, err)
	}
	if _, err := assignedStream(entries, hosts, "p3"); !errors.Is(err, errNoCameraHost) {
		t.Errorf("a host camera_hosts does not list = %v", err)
	}
	if _, err := assignedStream(entries, hosts, "p4"); !errors.Is(err, errStreamCredentials) {
		t.Errorf("a stream with credentials = %v", err)
	}
	if _, err := assignedStream(entries, hosts, "p5"); err == nil {
		t.Error("a printer with two streams got one")
	}
	if _, err := assignedStream(entries, hosts, "p6"); err == nil {
		t.Error("a stream on another port was accepted")
	}
	if _, err := assignedStream(entries, hosts, "p9"); !errors.Is(err, errNoStream) {
		t.Errorf("a printer with none = %v", err)
	}
	if _, err := assignedStream(entries, hosts, ""); !errors.Is(err, errNoStream) {
		t.Errorf("no printer = %v", err)
	}
	if _, err := assignedStream(entries, nil, "p1"); !errors.Is(err, errNoCameraHost) {
		t.Errorf("no camera_hosts = %v", err)
	}
}

// TestRTSPSourcesKeepCredentials: a source holds only the camera's user name
// and password; the routes show them as the mask, the mask sent back keeps
// them, and a printer camera_streams assigns nothing cannot have a source.
func TestRTSPSourcesKeepCredentials(t *testing.T) {
	dir := t.TempDir()
	s := newRTSPSources(testHooks())
	s.load(dir)
	if err := s.set("p1", "admin", "pw12"); err != nil {
		t.Fatal(err)
	}
	var bad *badSource
	if err := s.set("p2", "admin", "pw12"); !errors.As(err, &bad) || !errors.Is(err, errNoStream) {
		t.Fatalf("a printer with no stream = %v", err)
	}
	if err := s.set("p1", "admin", "pw\n12"); !errors.As(err, &bad) {
		t.Fatalf("a password with a newline = %v", err)
	}
	p := s.public("p1")
	if !p.Saved || !p.Assigned || p.User != maskedSecret || p.Password != maskedSecret ||
		p.Stream != "rtsp://192.0.2.10/xxxxx" || p.Host != "192.0.2.10" {
		t.Fatalf("public = %+v", p)
	}
	if raw, _ := json.Marshal(p); strings.Contains(string(raw), "pw12") || strings.Contains(string(raw), "admin") || strings.Contains(string(raw), "/live") {
		t.Fatalf("public shows a credential or the path: %s", raw)
	}
	// The mask sent back keeps the stored credentials.
	if err := s.set("p1", maskedSecret, maskedSecret); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, rtspFile))
	if err != nil {
		t.Fatal(err)
	}
	var list []rtspConf
	if err := json.Unmarshal(raw, &list); err != nil || len(list) != 1 || list[0].User != "admin" || list[0].Password != "pw12" {
		t.Fatalf("stored %s (%v)", raw, err)
	}
	if info, err := os.Stat(filepath.Join(dir, rtspFile)); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("the sources file is not 0600: %v %v", info.Mode(), err)
	}
	// No credentials saved: the mask keeps nothing.
	if err := s.set("p1", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.set("p1", "", maskedSecret); !errors.As(err, &bad) {
		t.Fatalf("the mask with no password saved = %v", err)
	}
	if p := s.public("p2"); p.Saved || p.Assigned || p.Problem == "" {
		t.Fatalf("an unassigned printer = %+v", p)
	}
	if !s.has("p1") || s.has("p2") {
		t.Fatal("has() is wrong")
	}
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

// TestRTSPSourcesConvertTheOldFile: a source an earlier version stored as a
// whole address keeps its user name and password and drops the address.
func TestRTSPSourcesConvertTheOldFile(t *testing.T) {
	dir := t.TempDir()
	old := `[{"printer":"p1","rtsp_url":"rtsp://admin:pw%4012@192.0.2.99/other"}]`
	if err := os.WriteFile(filepath.Join(dir, rtspFile), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	s := newRTSPSources(testHooks())
	s.load(dir)
	s.mu.Lock()
	c := s.confs["p1"]
	s.mu.Unlock()
	if c.User != "admin" || c.Password != "pw@12" || c.RTSPURL != "" {
		t.Fatalf("converted = %+v", c)
	}
	raw, _ := os.ReadFile(filepath.Join(dir, rtspFile))
	if strings.Contains(string(raw), "192.0.2.99") || strings.Contains(string(raw), "rtsp_url") {
		t.Fatalf("the old address is still stored: %s", raw)
	}
	// The stream is the assigned one, not the old address.
	if p := s.public("p1"); p.Stream != "rtsp://192.0.2.10/xxxxx" {
		t.Fatalf("public = %+v", p)
	}
}

// TestRefusedLoginHoldsBack: saving the same credentials again leaves a
// stopped source stopped, and neither other credentials nor removing and
// saving the source again lets the camera be asked to log in again within
// authPause.
func TestRefusedLoginHoldsBack(t *testing.T) {
	s := newRTSPSources(testHooks())
	s.load(t.TempDir())
	if err := s.set("p1", "admin", "pw12"); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.state["p1"] = &rtspState{Stopped: true, Failures: 1, LastError: errCameraAuth.Error()}
	s.refused["p1"] = time.Now()
	s.mu.Unlock()
	if err := s.set("p1", maskedSecret, maskedSecret); err != nil {
		t.Fatal(err)
	}
	if p := s.public("p1"); !p.Stopped || p.NextLogin == "" {
		t.Fatalf("saving the same credentials restarted the source: %+v", p)
	}
	if err := s.set("p1", "admin", "pw13"); err != nil {
		t.Fatal(err)
	}
	if p := s.public("p1"); p.Stopped {
		t.Fatalf("other credentials did not restart the source: %+v", p)
	}
	if s.loginWait("p1") <= 0 {
		t.Fatal("other credentials allowed a login at once")
	}
	if err := s.remove("p1"); err != nil {
		t.Fatal(err)
	}
	if err := s.set("p1", "admin", "pw14"); err != nil {
		t.Fatal(err)
	}
	if s.loginWait("p1") <= 0 {
		t.Fatal("removing the source allowed a login at once")
	}
}

// TestPullRecovers: a panic while taking a picture is one failed pull.
func TestPullRecovers(t *testing.T) {
	hooks := testHooks()
	hooks.streams = func() []string { panic("a broken option") }
	s := newRTSPSources(hooks)
	s.confs["p1"] = rtspConf{Printer: "p1"}
	if _, _, err := s.pull(context.Background(), "p1"); err == nil {
		t.Fatal("a panicking pull reported no error")
	}
}

// TestRTSPRoutesRefuseWithoutAccess: with no access client every read is
// empty or 404 and every write is 403, so a broken wire never opens a source.
func TestRTSPRoutesRefuseWithoutAccess(t *testing.T) {
	s := newRTSPSources(testHooks())
	s.load(t.TempDir())
	if err := s.set("p1", "", ""); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	s.rtspRoutes(mux, func() *accessapi.Client { return nil })
	cases := []struct {
		method, path, body string
		want               int
	}{
		{"GET", "/rtsp-sources/p1", "", http.StatusNotFound},
		{"POST", "/rtsp-sources/p1", `{"user":"a","password":"b"}`, http.StatusForbidden},
		{"POST", "/rtsp-sources/p1", `{"rtsp_url":"rtsp://192.0.2.66/live"}`, http.StatusBadRequest},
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
	go s.loop(ctx, "p1")
	select {
	case p := <-asked:
		if p != "p1" {
			t.Fatalf("asked about %q", p)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the loop never asked whether a frame is wanted")
	}
}

// allowLoopback lets a grab reach a fake camera on 127.0.0.1 for one test.
func allowLoopback(t *testing.T) {
	t.Helper()
	old := relayControl
	relayControl = func(string, string, syscall.RawConn) error { return nil }
	t.Cleanup(func() { relayControl = old })
}

// fakeRTSP is a fake camera: it answers each request with what reply says
// for its method and request URL, echoing the request's CSeq.
func fakeRTSP(t *testing.T, reply func(method, target string) (status, headers, body string)) (addr string, served chan struct{}) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	served = make(chan struct{}, 16)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			served <- struct{}{}
			go func(c net.Conn) {
				defer c.Close()
				br := bufio.NewReader(c)
				for {
					first, err := br.ReadString('\n')
					if err != nil {
						return
					}
					parts := strings.Fields(first)
					method, target := "", ""
					if len(parts) >= 2 {
						method, target = parts[0], parts[1]
					}
					cseq := "0"
					for {
						line, err := br.ReadString('\n')
						if err != nil {
							return
						}
						line = strings.TrimSpace(line)
						if line == "" {
							break
						}
						if k, v, ok := strings.Cut(line, ":"); ok && strings.EqualFold(k, "CSeq") {
							cseq = strings.TrimSpace(v)
						}
					}
					status, headers, body := reply(method, target)
					msg := "RTSP/1.0 " + status + "\r\nCSeq: " + cseq + "\r\n" + headers
					if body != "" {
						msg += "Content-Length: " + strconv.Itoa(len(body)) + "\r\n"
					}
					msg += "\r\n" + body
					if _, err := c.Write([]byte(msg)); err != nil {
						return
					}
				}
			}(c)
		}
	}()
	return ln.Addr().String(), served
}

// TestGrabDoesNotFollowRedirects: a camera that redirects DESCRIBE to another
// host and port gets no connection made there; the grab says so.
func TestGrabDoesNotFollowRedirects(t *testing.T) {
	allowLoopback(t)
	other, otherServed := fakeRTSP(t, func(string, string) (string, string, string) { return "200 OK", "", "" })
	cam, camServed := fakeRTSP(t, func(method, _ string) (string, string, string) {
		if method == "OPTIONS" {
			return "200 OK", "Public: OPTIONS, DESCRIBE, SETUP, PLAY\r\n", ""
		}
		return "302 Found", "Location: rtsp://" + other + "/stolen\r\n", ""
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, _, err := keyframe(ctx, "rtsp://"+cam+"/live", "admin", "hunter22", maxGrabBytes)
	if !errors.Is(err, errRTSPRedirect) {
		t.Fatalf("keyframe = %v, want the redirect refusal", err)
	}
	select {
	case <-camServed:
	default:
		t.Fatal("the camera was never reached")
	}
	select {
	case <-otherServed:
		t.Fatal("the grab connected to the redirect target")
	case <-time.After(300 * time.Millisecond):
	}
}

// TestGrabStaysOnTheCheckedHost: a stream description that points its
// control URL and Content-Base at another host does not make the grab
// connect there. The fake camera answers SETUP and PLAY, so the grab runs to
// the end (no keyframe ever comes) on the one connection it opened.
func TestGrabStaysOnTheCheckedHost(t *testing.T) {
	allowLoopback(t)
	other, otherServed := fakeRTSP(t, func(string, string) (string, string, string) { return "200 OK", "", "" })
	sdp := "v=0\r\no=- 0 0 IN IP4 127.0.0.1\r\ns=x\r\nt=0 0\r\nm=video 0 RTP/AVP 96\r\na=rtpmap:96 H264/90000\r\na=control:rtsp://" + other + "/track1\r\n"
	var mu sync.Mutex
	var seen []string
	cam, camServed := fakeRTSP(t, func(method, target string) (string, string, string) {
		mu.Lock()
		seen = append(seen, method+" "+target)
		mu.Unlock()
		switch method {
		case "OPTIONS":
			return "200 OK", "Public: OPTIONS, DESCRIBE, SETUP, PLAY, TEARDOWN\r\n", ""
		case "DESCRIBE":
			return "200 OK", "Content-Type: application/sdp\r\nContent-Base: rtsp://" + other + "/\r\n", sdp
		case "SETUP":
			return "200 OK", "Transport: RTP/AVP/TCP;unicast;interleaved=0-1\r\nSession: 12345678\r\n", ""
		case "PLAY":
			return "200 OK", "Session: 12345678\r\n", ""
		}
		return "200 OK", "", ""
	})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, _, err := keyframe(ctx, "rtsp://"+cam+"/live", "", "", maxGrabBytes); err == nil {
		t.Fatal("a grab from a camera that sends no video succeeded")
	}
	select {
	case <-otherServed:
		t.Fatal("the grab connected to the host the description named")
	case <-time.After(300 * time.Millisecond):
	}
	if n := len(camServed); n != 1 {
		t.Fatalf("%d connections to the camera, want 1", n)
	}
	mu.Lock()
	defer mu.Unlock()
	t.Logf("requests: %q", seen)
	played := false
	for _, s := range seen {
		played = played || strings.HasPrefix(s, "PLAY ")
	}
	if !played {
		t.Fatalf("the grab never got to PLAY, so the test proves nothing: %q", seen)
	}
}

// TestDialCamera: only the checked target is dialled, and never a loopback
// address.
func TestDialCamera(t *testing.T) {
	ctx := context.Background()
	if _, err := dialCamera(ctx, "tcp", "192.0.2.99:8080", "192.0.2.10:554"); !errors.Is(err, errRTSPRedirect) {
		t.Fatalf("another address: %v", err)
	}
	if _, err := dialCamera(ctx, "udp", "192.0.2.10:554", "192.0.2.10:554"); err == nil {
		t.Fatal("UDP was dialled")
	}
	// A listener on 127.0.0.1 that would accept: only the connect-time
	// check (dialAllowed, wired in as the dialer's Control) refuses it.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if _, err := dialCamera(ctx, "tcp", ln.Addr().String(), ln.Addr().String()); !errors.Is(err, errCameraUnreachable) {
		t.Fatalf("loopback: %v", err)
	}
}

// TestSummarizeRTSPNeverEchoes: what a camera says never reaches an error.
func TestSummarizeRTSPNeverEchoes(t *testing.T) {
	err := summarizeRTSP(liberrors.ErrClientBadStatusCode{Code: base.StatusUnauthorized, Message: "hunter22 at 10.0.0.5"}, false)
	if !authRefused(err) || strings.Contains(err.Error(), "hunter22") {
		t.Fatalf("401: %v", err)
	}
	err = summarizeRTSP(liberrors.ErrClientBadStatusCode{Code: base.StatusInternalServerError, Message: "hunter22"}, false)
	if strings.Contains(err.Error(), "hunter22") {
		t.Fatalf("500: %v", err)
	}
	if !errors.Is(summarizeRTSP(liberrors.ErrClientAuthSetup{Err: errors.New("hunter22")}, false), errBasicOnly) {
		t.Fatal("a camera offering only Basic was not summarized")
	}
	if !errors.Is(summarizeRTSP(errors.New("dial tcp 10.0.0.5:554: refused"), false), errCameraUnreachable) {
		t.Fatal("a dial error was not summarized")
	}
	if !errors.Is(summarizeRTSP(errors.New("x"), true), errRTSPRedirect) {
		t.Fatal("a redirect was not summarized")
	}
}

// TestGrabRefusesBasicLogin: a camera that asks for a Basic login gets no
// password: the grab ends without sending one.
func TestGrabRefusesBasicLogin(t *testing.T) {
	allowLoopback(t)
	cam, _ := fakeRTSP(t, func(method, _ string) (string, string, string) {
		if method == "OPTIONS" {
			return "200 OK", "Public: OPTIONS, DESCRIBE\r\n", ""
		}
		return "401 Unauthorized", "WWW-Authenticate: Basic realm=\"cam\"\r\n", ""
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, _, err := keyframe(ctx, "rtsp://"+cam+"/live", "admin", "hunter22", maxGrabBytes); !errors.Is(err, errBasicOnly) {
		t.Fatalf("keyframe = %v, want errBasicOnly", err)
	}
}

// TestCheckCodedSize: the coded size of an ordinary 4K picture passes (4096
// by 2160 is coded as 4096 by 2176), a larger one does not.
func TestCheckCodedSize(t *testing.T) {
	for _, wh := range [][2]int64{{4096, 2176}, {2176, 4096}, {3840, 2160}, {1920, 1088}} {
		if err := checkCodedSize(wh[0], wh[1]); err != nil {
			t.Errorf("%dx%d refused", wh[0], wh[1])
		}
	}
	for _, wh := range [][2]int64{{4112, 16}, {4096, 2192}, {4096, 4096}, {0, 16}} {
		if checkCodedSize(wh[0], wh[1]) == nil {
			t.Errorf("%dx%d accepted", wh[0], wh[1])
		}
	}
}

func TestCheckSize(t *testing.T) {
	if checkSize(1920, 1080) != nil || checkSize(3840, 2160) != nil || checkSize(4096, 2160) != nil {
		t.Fatal("an ordinary size was refused")
	}
	for _, wh := range [][2]int{{0, 1080}, {4608, 100}, {100, 4608}, {4096, 4096}, {65535, 65535}} {
		if checkSize(wh[0], wh[1]) == nil {
			t.Errorf("%dx%d accepted", wh[0], wh[1])
		}
	}
}

// TestDecodeKeyframe runs ffmpeg (skipped without it, or without an H.264
// encoder to make the test stream) on one H.264 keyframe through its pipe.
func TestDecodeKeyframe(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("no ffmpeg")
	}
	stream, err := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "testsrc=size=320x240:rate=1",
		"-frames:v", "1", "-c:v", "libx264", "-f", "h264", "pipe:1").Output()
	if err != nil || len(stream) == 0 {
		t.Skip("no H.264 encoder to make a test stream")
	}
	jpeg, err := decodeKeyframe(context.Background(), stream, "h264", maxGrabBytes)
	if err != nil {
		t.Fatal(err)
	}
	if len(jpeg) < 3 || jpeg[0] != 0xFF || jpeg[1] != 0xD8 {
		t.Fatal("no JPEG")
	}
	if _, err := decodeKeyframe(context.Background(), []byte("not a stream"), "h264", maxGrabBytes); err == nil {
		t.Fatal("garbage was decoded")
	}
}

// TestGrabMakesOneConnection: a camera that redirects to itself (the same
// host and port, which the host check alone would allow) gets exactly one
// connection: no redirect is followed, so no loop.
func TestGrabMakesOneConnection(t *testing.T) {
	allowLoopback(t)
	var cam string
	var served chan struct{}
	cam, served = fakeRTSP(t, func(method, _ string) (string, string, string) {
		if method == "OPTIONS" {
			return "200 OK", "Public: OPTIONS, DESCRIBE\r\n", ""
		}
		return "302 Found", "Location: rtsp://" + cam + "/again\r\n", ""
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	_, _, err := keyframe(ctx, "rtsp://"+cam+"/live", "admin", "hunter22", maxGrabBytes)
	if !errors.Is(err, errRTSPRedirect) {
		t.Fatalf("keyframe = %v", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("the grab looped until its timeout")
	}
	time.Sleep(200 * time.Millisecond)
	if n := len(served); n != 1 {
		t.Fatalf("%d connections to the camera, want 1", n)
	}
}

// h264SPS encodes one frame with x264 and answers its SPS. params are extra
// x264 parameters.
func h264SPS(t *testing.T, size, params string) []byte {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("no ffmpeg")
	}
	args := []string{"-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "testsrc=size=" + size + ":rate=1",
		"-frames:v", "1", "-c:v", "libx264"}
	if params != "" {
		args = append(args, "-x264-params", params)
	}
	out, err := exec.Command("ffmpeg", append(args, "-f", "h264", "pipe:1")...).Output()
	if err != nil || len(out) == 0 {
		t.Skip("no H.264 encoder to make a test stream")
	}
	var au h264.AnnexB
	if err := au.Unmarshal(out); err != nil {
		t.Fatal(err)
	}
	for _, n := range au {
		if len(n) > 0 && h264.NALUType(n[0]&0x1f) == h264.NALUTypeSPS {
			return n
		}
	}
	t.Fatal("no SPS")
	return nil
}

// TestCheckH264SizeEverySPS: an SPS sent in the keyframe that declares a
// larger picture than the one in the stream description is refused.
func TestCheckH264SizeEverySPS(t *testing.T) {
	small, big := h264SPS(t, "320x240", ""), h264SPS(t, "4608x16", "")
	if err := checkH264Size([][]byte{small}); err != nil {
		t.Fatalf("an ordinary SPS was refused: %v", err)
	}
	if err := checkH264Size([][]byte{small, big}); !errors.Is(err, errTooLarge) {
		t.Fatalf("a larger in-band SPS = %v, want errTooLarge", err)
	} // A 4096 by 2160 stream, coded as 4096 by 2176, is an ordinary 4K one.
	if err := checkH264Size([][]byte{h264SPS(t, "4096x2160", "")}); err != nil {
		t.Fatalf("a 4096x2160 SPS was refused: %v", err)
	}
}

// TestCheckH264SizeIsTheCodedSize: an SPS whose cropped picture is small but
// whose coded picture is huge is refused: the decoder allocates the coded
// one.
func TestCheckH264SizeIsTheCodedSize(t *testing.T) {
	cropped := h264SPS(t, "4608x32", "crop-rect=0,0,4288,0")
	var sps h264.SPS
	if err := sps.Unmarshal(cropped); err != nil {
		t.Fatal(err)
	}
	if sps.Width() != 320 {
		t.Skipf("the encoder did not crop (cropped width %d)", sps.Width())
	}
	if err := checkH264Size([][]byte{cropped}); !errors.Is(err, errTooLarge) {
		t.Fatalf("a 4608-wide coded picture cropped to 320 = %v, want errTooLarge", err)
	}
}
