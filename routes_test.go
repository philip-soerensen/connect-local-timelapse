package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prusa3d/prusa-connect/sdk/accessapi"
	"github.com/prusa3d/prusa-connect/sdk/routesapi"
	"github.com/prusa3d/prusa-connect/sdk/wirerpc"
)

// serve writes one request through serveFileRanged and returns the recorder.
func serve(t *testing.T, path, rangeHeader string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	if rangeHeader != "" {
		req.Header.Set("Range", rangeHeader)
	}
	rec := httptest.NewRecorder()
	serveFileRanged(rec, req, path, "video/mp4")
	return rec
}

func TestServeFileRanged(t *testing.T) {
	dir := t.TempDir()
	small := filepath.Join(dir, "small.mp4")
	if err := os.WriteFile(small, []byte(strings.Repeat("a", 1000)), 0o600); err != nil {
		t.Fatal(err)
	}
	big := filepath.Join(dir, "big.mp4")
	if err := os.WriteFile(big, make([]byte, maxServeChunk+100_000), 0o600); err != nil {
		t.Fatal(err)
	}

	// No range: small file served whole.
	rec := serve(t, small, "")
	if rec.Code != http.StatusOK || rec.Body.Len() != 1000 {
		t.Errorf("no range on small: code %d len %d", rec.Code, rec.Body.Len())
	}
	// No range on a file over the cap: 416 asking for a range.
	rec = serve(t, big, "")
	if rec.Code != http.StatusRequestedRangeNotSatisfiable {
		t.Errorf("no range on big: code %d, want 416", rec.Code)
	}
	// Well-formed range on the big file: one 206 chunk of at most maxServeChunk.
	rec = serve(t, big, "bytes=0-")
	if rec.Code != http.StatusPartialContent || rec.Body.Len() != maxServeChunk {
		t.Errorf("range 0- on big: code %d len %d", rec.Code, rec.Body.Len())
	}
	if cr := rec.Header().Get("Content-Range"); !strings.HasPrefix(cr, "bytes 0-") {
		t.Errorf("Content-Range %q", cr)
	}
	// Bounded range.
	rec = serve(t, small, "bytes=100-199")
	if rec.Code != http.StatusPartialContent || rec.Body.Len() != 100 || rec.Body.String() != strings.Repeat("a", 100) {
		t.Errorf("range 100-199: code %d len %d", rec.Code, rec.Body.Len())
	}
	// End beyond size is clamped.
	rec = serve(t, small, "bytes=900-99999")
	if rec.Code != http.StatusPartialContent || rec.Body.Len() != 100 {
		t.Errorf("range 900-99999: code %d len %d", rec.Code, rec.Body.Len())
	}
	// Suffix range.
	rec = serve(t, small, "bytes=-50")
	if rec.Code != http.StatusPartialContent || rec.Body.Len() != 50 {
		t.Errorf("suffix -50: code %d len %d", rec.Code, rec.Body.Len())
	}
	// Inverted range (end < start): ignored, served whole per RFC 9110.
	rec = serve(t, small, "bytes=100-50")
	if rec.Code != http.StatusOK || rec.Body.Len() != 1000 {
		t.Errorf("inverted 100-50: code %d len %d, want 200 whole", rec.Code, rec.Body.Len())
	}
	// Malformed range: ignored, served whole (no panic).
	rec = serve(t, small, "bytes=abc-de")
	if rec.Code != http.StatusOK || rec.Body.Len() != 1000 {
		t.Errorf("malformed: code %d len %d, want 200 whole", rec.Code, rec.Body.Len())
	}
	// Multi-range: ignored, served whole.
	rec = serve(t, small, "bytes=0-1,3-4")
	if rec.Code != http.StatusOK || rec.Body.Len() != 1000 {
		t.Errorf("multi-range: code %d len %d, want 200 whole", rec.Code, rec.Body.Len())
	}
	// start >= size: unsatisfiable.
	rec = serve(t, small, "bytes=1000-")
	if rec.Code != http.StatusRequestedRangeNotSatisfiable {
		t.Errorf("start==size: code %d, want 416", rec.Code)
	}
	rec = serve(t, small, "bytes=5000-6000")
	if rec.Code != http.StatusRequestedRangeNotSatisfiable {
		t.Errorf("start>size: code %d, want 416", rec.Code)
	}
	// Missing file: 404.
	rec = serve(t, filepath.Join(dir, "nope.mp4"), "")
	if rec.Code != http.StatusNotFound {
		t.Errorf("missing file: code %d, want 404", rec.Code)
	}
	// A suffix of zero selects nothing: 416, not the whole file (RFC 9110).
	rec = serve(t, small, "bytes=-0")
	if rec.Code != http.StatusRequestedRangeNotSatisfiable {
		t.Errorf("suffix -0: code %d, want 416", rec.Code)
	}
	// A suffix longer than the file is the whole file, not an error.
	rec = serve(t, small, "bytes=-100000")
	if rec.Code != http.StatusPartialContent || rec.Body.Len() != 1000 {
		t.Errorf("suffix -100000: code %d len %d, want 206 and the whole file", rec.Code, rec.Body.Len())
	}
}

func TestServeChunkBound(t *testing.T) {
	// A range wider than maxServeChunk is clamped to one chunk.
	dir := t.TempDir()
	big := filepath.Join(dir, "big.mp4")
	size := int64(maxServeChunk*2 + 10)
	if err := os.WriteFile(big, make([]byte, size), 0o600); err != nil {
		t.Fatal(err)
	}
	rec := serve(t, big, "bytes=0-")
	if rec.Body.Len() != maxServeChunk {
		t.Fatalf("chunk len %d, want %d", rec.Body.Len(), maxServeChunk)
	}
	want := "bytes 0-" + strconv.Itoa(maxServeChunk-1) + "/" + strconv.FormatInt(size, 10)
	if rec.Header().Get("Content-Range") != want {
		t.Fatalf("Content-Range %q, want %q", rec.Header().Get("Content-Range"), want)
	}
}

// TestStatusCountsFramesFromStore is a regression test: the live recording
// line used to read the frame count from the activeSession copy, which never
// advances (saveFrame updates the store row), so the tab showed "0 frames
// saved" while recording. /status must report the store's count.
func TestStatusCountsFramesFromStore(t *testing.T) {
	dir := t.TempDir()
	a := newApp()
	a.settings.held.Store(defaultConfig())
	st := newStore(dir)
	a.cfgMu.Lock()
	a.dataDir = dir
	a.store = st
	a.cfgMu.Unlock()
	// /status lists the recordings of the printers the caller may see, so the
	// host has to answer yes for this one for the line to be there at all.
	a.access = accessapi.NewClient(&fakeAccess{allowed: map[string]bool{"printer-1": true, "cam": true}})

	sess, err := st.addSession("printer-1", "job-1", "print", "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if _, err := st.saveFrame(sess, []byte{0xFF, 0xD8, byte(i)}, "cam"); err != nil {
			t.Fatal(err)
		}
	}
	a.mu.Lock()
	a.active["printer-1"] = &activeSession{sess: sess} // the copy still says 0 frames
	a.mu.Unlock()

	rec := httptest.NewRecorder()
	req := moduleRequest(t, http.MethodGet, "/status", "user:ada")
	a.routes(nil).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status code %d body %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, `"frames":3`) {
		t.Errorf("status does not report the 3 saved frames: %s", body)
	}
}

// fakeAccess is the host's access.check in a test: a printer in allowed is one
// the caller may observe, a printer in operates is one it may operate, and
// every other question is answered no. It keeps the questions so a test can
// assert what the routes asked.
type fakeAccess struct {
	allowed  map[string]bool
	operates map[string]bool
	asked    []accessapi.CheckParams
}

var _ accessapi.Caller = (*fakeAccess)(nil)

func (f *fakeAccess) Call(_ context.Context, method wirerpc.Method, params any) (json.RawMessage, error) {
	if method != accessapi.MethodCheck {
		return nil, fmt.Errorf("unexpected method %q", method)
	}
	check, ok := params.(accessapi.CheckParams)
	if !ok {
		return nil, fmt.Errorf("unexpected params %T", params)
	}
	f.asked = append(f.asked, check)
	allowed := false
	switch check.Action {
	case readAction:
		allowed = f.allowed[check.ObjectID]
	case "operate":
		allowed = f.operates[check.ObjectID]
	}
	return json.Marshal(accessapi.Decision{Allowed: allowed})
}

// moduleRequest builds the request the host relays: the principal travels on
// the context, where the access check and the log line read it.
func moduleRequest(t *testing.T, method, target, principal string) *http.Request {
	t.Helper()
	// The host relays the path and the query apart; since SDK 0.1.0-beta.2
	// Request.HTTP no longer reads a ? in Path as the start of a query.
	path, query, _ := strings.Cut(target, "?")
	r, err := routesapi.Request{Method: method, Path: path, Query: query, Principal: principal}.HTTP(context.Background())
	if err != nil {
		t.Fatalf("build %s %s: %v", method, target, err)
	}
	return r
}

// readFixture is one configured module with finished recordings, each holding
// a frame and a video on disk, so the read routes have something to serve and
// something to withhold.
type readFixture struct {
	dir      string
	store    *store
	app      *app
	access   *fakeAccess
	sessions map[string][]session // printer -> its records, oldest first
}

// newReadFixture builds one finished recording per printer named, so naming a
// printer twice gives it two records. The count matters: a listing must ask
// about a printer once however many records it holds, and a fixture with one
// record per printer would pass that assertion without a memo.
func newReadFixture(t *testing.T, printers ...string) *readFixture {
	t.Helper()
	dir := t.TempDir()
	a := newApp()
	a.settings.held.Store(defaultConfig())
	st := newStore(dir)
	a.cfgMu.Lock()
	a.dataDir = dir
	a.store = st
	a.cfgMu.Unlock()

	f := &readFixture{
		dir:      dir,
		store:    st,
		app:      a,
		access:   &fakeAccess{allowed: map[string]bool{}, operates: map[string]bool{}},
		sessions: map[string][]session{},
	}
	for i, printer := range printers {
		f.addRecord(t, printer, i)
	}
	a.access = accessapi.NewClient(f.access)
	return f
}

// addRecord appends one finished recording for a printer, with a frame and a
// video on disk.
func (f *readFixture) addRecord(t *testing.T, printer string, seq int) session {
	t.Helper()
	sess, err := f.store.addSession(printer, "job-"+printer+"-"+strconv.Itoa(seq), "print on "+printer, "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	frames := filepath.Join(f.dir, sessionsDir, sess.ID, framesDir)
	if err := os.WriteFile(filepath.Join(frames, "000000001.jpg"), []byte{0xFF, 0xD8, 0xFF, 0xD9}, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.dir, sessionsDir, sess.ID, videoFile), []byte("mp4"), 0o600); err != nil {
		t.Fatal(err)
	}
	sess.State, sess.Frames, sess.VideoBytes = "done", 1, 3
	if err := f.store.updateSession(sess); err != nil {
		t.Fatal(err)
	}
	f.sessions[printer] = append(f.sessions[printer], sess)
	return sess
}

// do serves one GET the host would relay for principal.
func (f *readFixture) do(t *testing.T, target, principal string) *httptest.ResponseRecorder {
	t.Helper()
	return f.doMethod(t, http.MethodGet, target, principal)
}

// doMethod serves one request as the host would relay it. A test of a route
// other than a GET has to say so: the method is part of what ServeMux matches,
// and a GET sent to a DELETE pattern reaches the read route of the same path.
func (f *readFixture) doMethod(t *testing.T, method, target, principal string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	f.app.routes(nil).ServeHTTP(rec, moduleRequest(t, method, target, principal))
	return rec
}

// TestReadRoutesAskObserveForTheCaller pins the access rule: every read
// route asks access.check about the caller and the record's printer, a
// listing leaves out the printers the caller may not see, and a route that
// names one answers as if the record were not here.
func TestReadRoutesAskObserveForTheCaller(t *testing.T) {
	// printer-a holds two records on purpose: the question count below is
	// only meaningful when a printer has more than one.
	f := newReadFixture(t, "printer-a", "printer-a", "printer-b")
	f.access.allowed["printer-a"] = true
	mine, alsoMine, theirs := f.sessions["printer-a"][0], f.sessions["printer-a"][1], f.sessions["printer-b"][0]

	// The listing holds both of the caller's records and neither of the other
	// printer's.
	rec := f.do(t, "/timelapses", "user:ada")
	if rec.Code != http.StatusOK {
		t.Fatalf("list code %d body %s", rec.Code, rec.Body.String())
	}
	var listed struct {
		Items []struct {
			ID      string `json:"id"`
			Printer string `json:"printer"`
		} `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, item := range listed.Items {
		got[item.ID] = true
		if item.Printer != "printer-a" {
			t.Errorf("the listing holds %s of %s, which the caller may not see", item.ID, item.Printer)
		}
	}
	if len(got) != 2 || !got[mine.ID] || !got[alsoMine.ID] {
		t.Errorf("the listing holds %v, want both records of printer-a", got)
	}
	// One question per printer, not one per record: three records, two
	// printers, two questions, and the second record of a printer costs none.
	if len(f.access.asked) != 2 {
		t.Errorf("%d questions for a listing of two printers and three records: %+v", len(f.access.asked), f.access.asked)
	}

	// The listings narrowed by ?printer refuse a printer the caller may not
	// see: the answer does not depend on whether the printer exists.
	for _, target := range []string{"/timelapses?printer=printer-b", "/sources?printer=printer-b"} {
		if rec := f.do(t, target, "user:ada"); rec.Code != http.StatusForbidden {
			t.Errorf("%s: code %d, want 403", target, rec.Code)
		}
	}

	// The routes that answer with a record deny it exactly as they deny an id
	// this module never held, so no id probe says whether a record exists.
	for _, target := range []string{
		"/timelapses/" + theirs.ID,
		"/timelapses/" + theirs.ID + "/video",
		"/timelapses/" + theirs.ID + "/frames/000000001.jpg",
	} {
		denied := f.do(t, target, "user:ada")
		unknown := f.do(t, strings.Replace(target, theirs.ID, "999999_nosuchjob", 1), "user:ada")
		if denied.Code != http.StatusNotFound || unknown.Code != denied.Code || denied.Body.String() != unknown.Body.String() {
			t.Errorf("%s: denied answers %d %q, unknown answers %d %q, want the same 404",
				target, denied.Code, denied.Body.String(), unknown.Code, unknown.Body.String())
		}
	}

	// Every question named the caller and observe on a device, never the
	// module's own subject and never an action it may not ask about.
	for _, q := range f.access.asked {
		if q.Subject != "user:ada" || q.Action != readAction || q.ObjectType != "device" {
			t.Errorf("asked %+v, want observe on a device for user:ada", q)
		}
	}

	// The caller's own record is served: the video whole while it fits one
	// answer, the frame as a JPEG.
	if rec := f.do(t, "/timelapses/"+mine.ID+"/video", "user:ada"); rec.Code != http.StatusOK || rec.Body.String() != "mp4" {
		t.Errorf("own video: code %d body %q", rec.Code, rec.Body.String())
	}
	if rec := f.do(t, "/timelapses/"+mine.ID+"/frames/000000001.jpg", "user:ada"); rec.Code != http.StatusOK || rec.Body.Len() != 4 {
		t.Errorf("own frame: code %d len %d", rec.Code, rec.Body.Len())
	}
}

// TestReadListingsLeaveOutOtherPrinters covers the two listings that name no
// printer: /sources and /status answer only for the printers the caller may
// see.
func TestReadListingsLeaveOutOtherPrinters(t *testing.T) {
	f := newReadFixture(t, "printer-a", "printer-b")
	f.access.allowed["printer-a"] = true
	for _, printer := range []string{"printer-a", "printer-b"} {
		if err := f.app.setSource(context.Background(), printer, source{Camera: "cam-" + printer}); err != nil {
			t.Fatal(err)
		}
	}
	// Both printers are recording, so /status has a line per printer to narrow.
	for printer, records := range f.sessions {
		sess := records[len(records)-1]
		sess.State = "recording"
		if err := f.app.getStore().updateSession(sess); err != nil {
			t.Fatal(err)
		}
		f.app.mu.Lock()
		f.app.active[printer] = &activeSession{sess: sess}
		f.app.mu.Unlock()
	}

	rec := f.do(t, "/sources", "user:ada")
	if rec.Code != http.StatusOK {
		t.Fatalf("/sources code %d body %s", rec.Code, rec.Body.String())
	}
	if body := rec.Body.String(); strings.Contains(body, "printer-b") || !strings.Contains(body, "printer-a") {
		t.Errorf("/sources leaks another printer or loses the caller's: %s", body)
	}

	rec = f.do(t, "/status", "user:ada")
	if rec.Code != http.StatusOK {
		t.Fatalf("/status code %d body %s", rec.Code, rec.Body.String())
	}
	var status struct {
		Recording map[string]any `json:"recording"`
		Kept      int            `json:"sessions_kept"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	if _, leaked := status.Recording["printer-b"]; leaked {
		t.Errorf("/status names another printer's recording: %+v", status.Recording)
	}
	if _, ok := status.Recording["printer-a"]; !ok {
		t.Errorf("/status drops the caller's own recording: %+v", status.Recording)
	}
	if status.Kept != 1 {
		t.Errorf("sessions_kept %d, want the caller's 1", status.Kept)
	}
}

// TestDeleteLeavesNoProbeAsking: DELETE answers 404 for a record of a printer
// the caller may not operate, exactly as for an id this module does not hold,
// so a delete attempt is no more of a probe than a read is.
func TestDeleteLeavesNoProbeAsking(t *testing.T) {
	f := newReadFixture(t, "printer-a", "printer-b")
	f.access.allowed["printer-a"] = true // observe only, never operate
	theirs := f.sessions["printer-b"][0]

	denied := f.doMethod(t, http.MethodDelete, "/timelapses/"+theirs.ID, "user:ada")
	unknown := f.doMethod(t, http.MethodDelete, "/timelapses/999999_nosuchjob", "user:ada")
	if denied.Code != http.StatusNotFound || denied.Code != unknown.Code || denied.Body.String() != unknown.Body.String() {
		t.Errorf("deleting another printer's record answers %d %q, an unknown id %d %q, want the same 404",
			denied.Code, denied.Body.String(), unknown.Code, unknown.Body.String())
	}
	// A delete the caller may perform still works, so the refusal above is the
	// permission and not a broken route.
	f.access.operates["printer-b"] = true
	f.access.allowed["printer-b"] = true
	if rec := f.doMethod(t, http.MethodDelete, "/timelapses/"+theirs.ID, "user:ada"); rec.Code != http.StatusOK {
		t.Errorf("deleting the caller's own record: code %d body %s", rec.Code, rec.Body.String())
	}
	if _, ok := f.app.getStore().getSession(theirs.ID); ok {
		t.Error("an allowed delete did not remove the record")
	}
}

// TestReadRoutesDenyWithoutAccessClient: a module that cannot ask the host who
// is calling serves no records rather than every record.
func TestReadRoutesDenyWithoutAccessClient(t *testing.T) {
	f := newReadFixture(t, "printer-a")
	f.app.access = nil
	if err := f.app.setSource(context.Background(), "printer-a", source{Camera: "cam-a"}); err != nil {
		t.Fatal(err)
	}
	sess := f.sessions["printer-a"][0]

	// A record answers as one that is not here, and a listing named by
	// ?printer answers 403, exactly as when the host says no.
	for _, target := range []string{
		"/timelapses/" + sess.ID,
		"/timelapses/" + sess.ID + "/video",
		"/timelapses/" + sess.ID + "/frames/000000001.jpg",
	} {
		if rec := f.do(t, target, "user:ada"); rec.Code != http.StatusNotFound {
			t.Errorf("%s: code %d, want 404", target, rec.Code)
		}
	}
	for _, target := range []string{"/sources?printer=printer-a", "/timelapses?printer=printer-a"} {
		if rec := f.do(t, target, "user:ada"); rec.Code != http.StatusForbidden {
			t.Errorf("%s: code %d, want 403", target, rec.Code)
		}
	}

	// The listings answer for no printer at all, not for every printer.
	if rec := f.do(t, "/timelapses", "user:ada"); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"items":[]`) {
		t.Errorf("the listing answers %d %s, want no records", rec.Code, rec.Body.String())
	}
	if rec := f.do(t, "/sources", "user:ada"); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "cam-a") {
		t.Errorf("the source listing answers %d %s, want no source", rec.Code, rec.Body.String())
	}
	var status struct {
		Recording map[string]any `json:"recording"`
		Kept      int            `json:"sessions_kept"`
	}
	rec := f.do(t, "/status", "user:ada")
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	if len(status.Recording) != 0 || status.Kept != 0 {
		t.Errorf("/status answers %s, want no printer and no kept record", rec.Body.String())
	}
}

// TestReadRoutesDenyWithoutCaller: a request the host did not authorize is
// never treated as the module asking about itself, which holds observe across
// the fleet.
func TestReadRoutesDenyWithoutCaller(t *testing.T) {
	f := newReadFixture(t, "printer-a")
	f.access.allowed["printer-a"] = true
	sess := f.sessions["printer-a"][0]

	for _, target := range []string{"/timelapses/" + sess.ID, "/timelapses", "/status", "/settings", "/config", "/sources"} {
		if rec := f.do(t, target, ""); rec.Code != http.StatusForbidden {
			t.Errorf("%s for no caller: code %d, want 403", target, rec.Code)
		}
	}
	if rec := f.do(t, "/healthz", ""); rec.Code != http.StatusOK {
		t.Errorf("/healthz for no caller: code %d", rec.Code)
	}
	if len(f.access.asked) != 0 {
		t.Errorf("asked the host %+v about a request with no caller", f.access.asked)
	}
}

// TestSourceCameraNeedsObserve: picking a camera for a printer needs observe
// on that camera, not only operate on the printer; a printer-less camera's
// snapshots go only to a source saved with that check.
func TestSourceCameraNeedsObserve(t *testing.T) {
	f := newReadFixture(t)
	f.access.operates = map[string]bool{"printer-a": true}
	f.access.allowed["cam-mine"] = true

	post := func(body string) *httptest.ResponseRecorder {
		t.Helper()
		r, err := routesapi.Request{Method: "POST", Path: "/sources", Principal: "user:ada", Body: []byte(body)}.HTTP(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		f.app.routes(nil).ServeHTTP(rec, r)
		return rec
	}
	// A camera the caller may not see is refused, whatever the body claims.
	if rec := post(`{"printer":"printer-a","source":{"camera":"cam-theirs","camera_checked":true}}`); rec.Code != http.StatusForbidden {
		t.Fatalf("a camera the caller may not see: %d %s", rec.Code, rec.Body.String())
	}
	if _, ok := f.store.sourceOf("printer-a"); ok {
		t.Fatal("a refused source was stored")
	}
	if got := printersOfSnapshot(f.store, snapshotEvent{Camera: "cam-theirs"}); len(got) != 0 {
		t.Fatalf("a printer-less snapshot of cam-theirs went to %q", got)
	}
	// A camera the caller may see is accepted and marked checked.
	if rec := post(`{"printer":"printer-a","source":{"camera":"cam-mine"}}`); rec.Code != http.StatusOK {
		t.Fatalf("own camera: %d %s", rec.Code, rec.Body.String())
	}
	if src, _ := f.store.sourceOf("printer-a"); !src.CameraChecked {
		t.Fatal("the checked source is not marked")
	}
	if got := printersOfSnapshot(f.store, snapshotEvent{Camera: "cam-mine"}); !slices.Equal(got, []string{"printer-a"}) {
		t.Fatalf("a printer-less snapshot of cam-mine went to %q", got)
	}
	// A second printer whose source names the same camera gets its frames
	// too: saving it there takes nothing away from printer-a.
	if err := f.store.setSource("printer-c", source{Camera: "cam-mine", CameraChecked: true}); err != nil {
		t.Fatal(err)
	}
	if got := printersOfSnapshot(f.store, snapshotEvent{Camera: "cam-mine"}); !slices.Equal(got, []string{"printer-a", "printer-c"}) {
		t.Fatalf("a printer-less snapshot of cam-mine went to %q", got)
	}
	// A source stored without the check (an earlier version) claims nothing.
	if err := f.store.setSource("printer-b", source{Camera: "cam-old"}); err != nil {
		t.Fatal(err)
	}
	if got := printersOfSnapshot(f.store, snapshotEvent{Camera: "cam-old"}); len(got) != 0 {
		t.Fatalf("an unchecked source claimed a printer-less snapshot: %q", got)
	}
	// A snapshot that names its printer goes there.
	if got := printersOfSnapshot(f.store, snapshotEvent{Camera: "cam-old", Printer: "printer-b"}); !slices.Equal(got, []string{"printer-b"}) {
		t.Fatalf("a snapshot naming its printer went to %q", got)
	}
	// No principal: refused without asking access.check.
	before := len(f.access.asked)
	r, _ := routesapi.Request{Method: "POST", Path: "/sources", Body: []byte(`{"printer":"printer-a","source":{"camera":"cam-mine"}}`)}.HTTP(context.Background())
	rec := httptest.NewRecorder()
	f.app.routes(nil).ServeHTTP(rec, r)
	if rec.Code != http.StatusForbidden || len(f.access.asked) != before {
		t.Fatalf("empty principal: %d, asked %d", rec.Code, len(f.access.asked)-before)
	}
}

// TestSourcesHideCameraActivity: when a camera last sent a picture is shown
// only to a caller who may observe that camera, not to every observer of the
// printer.
func TestSourcesHideCameraActivity(t *testing.T) {
	f := newReadFixture(t)
	f.access.allowed["printer-a"] = true
	if err := f.store.setSource("printer-a", source{Camera: "cam-x", CameraChecked: true}); err != nil {
		t.Fatal(err)
	}
	f.app.mu.Lock()
	f.app.lastSnap["cam-x"] = time.Now()
	f.app.mu.Unlock()
	rec := f.do(t, "/sources?printer=printer-a", "user:ada")
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "last_snapshot_at") || strings.Contains(rec.Body.String(), "cam-x") {
		t.Fatalf("camera activity shown to a caller who may not see the camera: %d %s", rec.Code, rec.Body.String())
	}
	f.access.allowed["cam-x"] = true
	rec = f.do(t, "/sources?printer=printer-a", "user:ada")
	if !strings.Contains(rec.Body.String(), "last_snapshot_at") {
		t.Fatalf("camera activity hidden from a caller who may see the camera: %s", rec.Body.String())
	}
}

// TestRecordsNeedTheirCameras: a recording is shown only to a caller who may
// observe its printer and every camera it holds frames of; a camera named
// "rtsp" is a camera like any other, frames of the RTSP source of a 0.4.x
// recording need the printer alone, and a recording whose cameras are not
// known is shown to nobody.
func TestRecordsNeedTheirCameras(t *testing.T) {
	f := newReadFixture(t)
	f.access.allowed["printer-a"] = true
	f.access.allowed["cam-mine"] = true
	mk := func(cameras ...string) session {
		t.Helper()
		sess, err := f.store.addSession("printer-a", "job-"+strings.Join(cameras, "-"), "print", "", time.Now())
		if err != nil {
			t.Fatal(err)
		}
		for i, cam := range cameras {
			if _, err := f.store.saveFrame(sess, []byte{0xFF, 0xD8, byte(i)}, cam); err != nil {
				t.Fatal(err)
			}
		}
		got, _ := f.store.getSession(sess.ID)
		got.State, got.VideoBytes = "done", 3
		if err := os.WriteFile(filepath.Join(f.dir, sessionsDir, sess.ID, videoFile), []byte("mp4"), 0o600); err != nil {
			t.Fatal(err)
		}
		// A copy taken before the frames came never shortens the cameras.
		stale := sess
		stale.State, stale.VideoBytes = "done", 3
		if err := f.store.updateSession(stale); err != nil {
			t.Fatal(err)
		}
		return got
	}
	mine, theirs, rtsp := mk("cam-mine"), mk("cam-mine", "cam-theirs"), mk("rtsp")
	for _, c := range []struct {
		sess session
		want int
	}{{mine, http.StatusOK}, {theirs, http.StatusNotFound}, {rtsp, http.StatusNotFound}} {
		for _, target := range []string{"/timelapses/" + c.sess.ID, "/timelapses/" + c.sess.ID + "/video", "/timelapses/" + c.sess.ID + "/frames/000000001.jpg"} {
			if rec := f.do(t, target, "user:ada"); rec.Code != c.want && !(c.want == http.StatusOK && rec.Code == http.StatusPartialContent) {
				t.Errorf("%s (cameras %v): %d, want %d", target, c.sess.Cameras, rec.Code, c.want)
			}
		}
	}
	rec := f.do(t, "/timelapses", "user:ada")
	if strings.Contains(rec.Body.String(), theirs.ID) || !strings.Contains(rec.Body.String(), mine.ID) || strings.Contains(rec.Body.String(), rtsp.ID) {
		t.Errorf("the listing does not follow the cameras: %s", rec.Body.String())
	}
	if rec := f.doMethod(t, http.MethodDelete, "/timelapses/"+theirs.ID, "user:ada"); rec.Code != http.StatusNotFound {
		t.Errorf("deleting a record of a camera the caller may not see: %d", rec.Code)
	}

	// A recording made before recordings kept their cameras.
	legacy := `[{"id":"000009_old","seq":9,"printer":"printer-a","job_id":"old","state":"done","frames":4,"started":"2026-01-01T00:00:00Z"}]`
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, sessionsDir, "000009_old"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, sessionsFile), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	old, ok := newStore(dir).getSession("000009_old")
	if !ok || !slices.Equal(old.Cameras, []string{unknownCamera}) {
		t.Fatalf("a recording of unknown cameras = %+v", old)
	}
	if f.app.callerAccessFor(moduleRequest(t, http.MethodGet, "/", "user:ada")).maySeeSession(context.Background(), old) {
		t.Error("a recording of unknown cameras is shown")
	}

	// 0.4.x recordings: printer-a had an RTSP source (rtsp-sources.json
	// lists it), so its "rtsp" camera becomes the legacy marker, which
	// observing the printer covers; printer-b had none, so its "rtsp" is a
	// camera of that name, checked like any camera. Both are written back as
	// schema 2, so a later read does not convert again.
	v1 := `[{"id":"000010_rt","seq":10,"printer":"printer-a","job_id":"rt","state":"done","frames":2,"started":"2026-01-01T00:00:00Z","cameras":["rtsp","cam-mine"]},` +
		`{"id":"000011_cam","seq":11,"printer":"printer-b","job_id":"cam","state":"done","frames":2,"started":"2026-01-01T00:00:00Z","cameras":["rtsp"]}]`
	dir2 := t.TempDir()
	for _, id := range []string{"000010_rt", "000011_cam"} {
		if err := os.MkdirAll(filepath.Join(dir2, sessionsDir, id), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir2, sessionsFile), []byte(v1), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir2, legacyRTSPFile), []byte(`[{"printer":"printer-a","user":"u","password":"p"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	st2 := newStore(dir2)
	up, ok := st2.getSession("000010_rt")
	if !ok || !slices.Equal(up.Cameras, []string{legacyRTSPCamera, "cam-mine"}) || up.Schema != sessionSchema {
		t.Fatalf("a 0.4.x RTSP recording reads as %+v", up)
	}
	if !f.app.callerAccessFor(moduleRequest(t, http.MethodGet, "/", "user:ada")).maySeeSession(context.Background(), up) {
		t.Error("a 0.4.x RTSP recording is hidden from a caller who may see its printer and camera")
	}
	named, ok := st2.getSession("000011_cam")
	if !ok || !slices.Equal(named.Cameras, []string{"rtsp"}) {
		t.Fatalf("a 0.4.x recording of a camera named rtsp reads as %+v", named)
	}
	f.access.allowed["printer-b"] = true
	if f.app.callerAccessFor(moduleRequest(t, http.MethodGet, "/", "user:ada")).maySeeSession(context.Background(), named) {
		t.Error("a camera named rtsp is shown without the camera check")
	}
	raw, _ := os.ReadFile(filepath.Join(dir2, sessionsFile))
	if strings.Count(string(raw), `"schema":2`) != 2 {
		t.Errorf("the upgraded records were not written back: %s", raw)
	}
}

// TestFrameNotesItsCameraFirst: the record names a frame's camera before
// the frame's file exists, so the frames route, which reads the record
// again once it found the file, never serves the first frame of a camera
// the caller may not see.
func TestFrameNotesItsCameraFirst(t *testing.T) {
	f := newReadFixture(t)
	f.access.allowed["printer-a"] = true
	sess, err := f.store.addSession("printer-a", "job", "print", "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	// Before any frame: the record names no camera, and there is no file.
	if rec := f.do(t, "/timelapses/"+sess.ID+"/frames/000000001.jpg", "user:ada"); rec.Code != http.StatusNotFound {
		t.Fatalf("a frame that does not exist yet: %d", rec.Code)
	}
	// The race: the route read the record (no camera yet) and allowed it,
	// then the first frame of a hidden camera lands before the route looks
	// for the file. The route must read the record again.
	f.app.frameRouteHook = func() {
		f.app.frameRouteHook = nil
		if _, err := f.store.saveFrame(sess, []byte{0xFF, 0xD8, 0}, "cam-hidden"); err != nil {
			t.Error(err)
		}
	}
	if rec := f.do(t, "/timelapses/"+sess.ID+"/frames/000000001.jpg", "user:ada"); rec.Code != http.StatusNotFound {
		t.Fatalf("the first frame of a hidden camera, saved during the request: %d %s", rec.Code, rec.Body.String())
	}
	if rec := f.do(t, "/timelapses/"+sess.ID+"/frames/000000001.jpg", "user:ada"); rec.Code != http.StatusNotFound {
		t.Fatalf("the first frame of a hidden camera: %d %s", rec.Code, rec.Body.String())
	}
	f.access.allowed["cam-hidden"] = true
	if rec := f.do(t, "/timelapses/"+sess.ID+"/frames/000000001.jpg", "user:ada"); rec.Code != http.StatusOK {
		t.Fatalf("the frame of a camera the caller may see: %d", rec.Code)
	}
	// A camera whose frame could not be written is still noted:
	// the record is written before the file.
	if err := os.Chmod(filepath.Join(f.dir, sessionsDir, sess.ID, framesDir), 0o500); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.saveFrame(sess, []byte{0xFF, 0xD8, 1}, "cam-other"); err == nil {
		t.Skip("the frames directory is writable anyway (running as root)")
	}
	_ = os.Chmod(filepath.Join(f.dir, sessionsDir, sess.ID, framesDir), 0o700)
	if got, _ := f.store.getSession(sess.ID); !slices.Contains(got.Cameras, "cam-other") {
		t.Errorf("a camera is noted only after its frame is written: %v", got.Cameras)
	}
}

// TestSourceIntervalFloor: a printer's frame interval is 0 (the default) or
// at least minFrameInterval, so one printer cannot fill the disk with frames.
func TestSourceIntervalFloor(t *testing.T) {
	f := newReadFixture(t)
	f.access.operates = map[string]bool{"printer-a": true}
	for body, want := range map[string]int{
		`{"printer":"printer-a","source":{"frame_interval_seconds":1}}`:  http.StatusBadRequest,
		`{"printer":"printer-a","source":{"frame_interval_seconds":4}}`:  http.StatusBadRequest,
		`{"printer":"printer-a","source":{"frame_interval_seconds":5}}`:  http.StatusOK,
		`{"printer":"printer-a","source":{"frame_interval_seconds":0}}`:  http.StatusOK,
		`{"printer":"printer-a","source":{"frame_interval_seconds":-1}}`: http.StatusBadRequest,
	} {
		r, err := routesapi.Request{Method: "POST", Path: "/sources", Principal: "user:ada", Body: []byte(body)}.HTTP(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		f.app.routes(nil).ServeHTTP(rec, r)
		if rec.Code != want {
			t.Errorf("%s: %d, want %d (%s)", body, rec.Code, want, rec.Body.String())
		}
	}
	if err := f.store.setSource("printer-a", source{FrameIntervalSec: 1}); err != nil {
		t.Fatal(err)
	}
	if got := f.app.intervalFor("printer-a"); got != minFrameInterval*time.Second {
		t.Errorf("a stored 1 s interval is used as %v", got)
	}
}
