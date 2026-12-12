package app

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/TNTcraftHIM/Piik/internal/server/config"
	"github.com/TNTcraftHIM/Piik/internal/server/protocol"
)

const (
	debugReportUploadPath  = "/api/debug-report"
	legacyViewerReportPath = "/api/viewer-debug-report"
)

func createViewerReportRoom(t *testing.T, server *harness) (protocol.CreateRoomResponse, string) {
	t.Helper()
	created := server.createRoom(roomRequest{cookie: server.cookie(), codeEntryPolicy: "private"}).expectStatus(201).room()
	invite, err := url.Parse(created.InviteURL)
	if err != nil {
		t.Fatal(err)
	}
	return created, strings.TrimPrefix(invite.Fragment, "v=")
}

type viewerReportSocket struct {
	t    *testing.T
	ctx  context.Context
	conn *websocket.Conn
}

func openViewerReportSocket(t *testing.T, ctx context.Context, server *harness, auth protocol.ClientMessage) *viewerReportSocket {
	t.Helper()
	header := http.Header{"Origin": []string{allowedOrigin}}
	if _, isHost := auth.(protocol.AuthenticateHostMessage); isHost {
		header.Set("Cookie", server.cookie())
	}
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.baseURL, "http")+"/signal", &websocket.DialOptions{
		HTTPHeader: header,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.CloseNow() })
	socket := &viewerReportSocket{t: t, ctx: ctx, conn: conn}
	socket.write(auth)
	socket.read("authenticated")
	return socket
}

func (socket *viewerReportSocket) write(message protocol.ClientMessage) {
	socket.t.Helper()
	if err := wsjson.Write(socket.ctx, socket.conn, message); err != nil {
		socket.t.Fatal(err)
	}
}

func (socket *viewerReportSocket) read(want ...string) protocol.ServerMessage {
	socket.t.Helper()
	for {
		_, raw, err := socket.conn.Read(socket.ctx)
		if err != nil {
			socket.t.Fatal(err)
		}
		var header struct{ Type string }
		if err := json.Unmarshal(raw, &header); err != nil {
			socket.t.Fatal(err)
		}
		if header.Type == "error" {
			socket.t.Fatalf("signaling returned an error: %s", raw)
		}
		if slices.Contains(want, header.Type) {
			message, err := protocol.DecodeServerMessage(raw)
			if err != nil {
				socket.t.Fatal(err)
			}
			return message
		}
	}
}

func viewerReportGzip(t *testing.T) string {
	t.Helper()
	var compressed bytes.Buffer
	gzipWriter := gzip.NewWriter(&compressed)
	if _, err := gzipWriter.Write([]byte(`{"events":[{"event":"first-frame"}]}`)); err != nil {
		t.Fatal(err)
	}
	if err := gzipWriter.Close(); err != nil {
		t.Fatal(err)
	}
	return compressed.String()
}

func requestDebugToken(socket *viewerReportSocket, manual bool) protocol.DebugReportUploadMessage {
	socket.t.Helper()
	socket.write(protocol.RequestDebugReportUploadMessage{Type: "request-debug-report-upload", Manual: manual})
	message := socket.read("debug-report-upload")
	token, ok := message.(protocol.DebugReportUploadMessage)
	if !ok {
		socket.t.Fatalf("unexpected upload token: %T", message)
	}
	return token
}

func requestLegacyViewerToken(socket *viewerReportSocket) protocol.ViewerReportUploadMessage {
	socket.t.Helper()
	socket.write(protocol.RequestViewerReportUploadMessage{Type: "request-viewer-report-upload"})
	message := socket.read("viewer-report-upload")
	token, ok := message.(protocol.ViewerReportUploadMessage)
	if !ok {
		socket.t.Fatalf("unexpected legacy upload token: %T", message)
	}
	return token
}

func readDebugReportReceipt(t *testing.T, response reply) debugReportReceipt {
	t.Helper()
	var receipt debugReportReceipt
	if err := json.Unmarshal([]byte(response.body), &receipt); err != nil {
		t.Fatalf("receipt %q: %v", response.body, err)
	}
	return receipt
}

func debugReportFiles(t *testing.T, directory, role, mode string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(directory, role, mode))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

func checkSavedDebugReport(t *testing.T, directory, role, mode, filename string) {
	t.Helper()
	match := protocol.DebugReportFilenamePattern.FindStringSubmatch(filename)
	if match == nil || match[1] != role || match[2] != mode || !strings.Contains(filename, "+0800-r") {
		t.Fatalf("saved filename = %q, want role %s mode %s with a UTC+8 room stamp", filename, role, mode)
	}
	if _, err := os.ReadFile(filepath.Join(directory, role, mode, filename)); err != nil {
		t.Fatalf("saved report file: %v", err)
	}
}

func TestLegacyViewerReportUploadUsesViewerAutoArchive(t *testing.T) {
	directory := t.TempDir()
	var now atomic.Int64
	now.Store(time.Now().UnixMilli())
	path := filepath.Join(t.TempDir(), "monitor.sqlite")
	configuration := testConfig(t)
	configuration.Monitor = &config.MonitorConfig{DatabasePath: path, AccessPassword: "test-only", RetentionDays: 90}
	server := start(t, Options{Config: configuration, DebugReportDirectory: directory, Now: now.Load})
	var capabilities protocol.RuntimeCapabilities
	if err := json.Unmarshal([]byte(server.do(http.MethodGet, "/api/capabilities").expectStatus(200).body), &capabilities); err != nil ||
		!capabilities.ViewerReportUpload || !capabilities.ViewerReportCollection ||
		!capabilities.HostReportUpload || !capabilities.DebugReportManualUpload {
		t.Fatalf("debug-report capabilities: %+v, %v", capabilities, err)
	}
	created, grant := createViewerReportRoom(t, server)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	viewer := openViewerReportSocket(t, ctx, server, protocol.AuthenticateViewerMessage{
		Type: "authenticate", Protocol: protocol.SignalingProtocol, Role: protocol.RoleViewer,
		RoomID: created.RoomID, ClientID: "viewer-report-test", ViewerGrant: grant,
	})

	compressed := viewerReportGzip(t)
	post := func(path, origin, token, body string) reply {
		return server.do(http.MethodPost, path, withOrigin(origin), withBearer(token), withBody("application/gzip", body))
	}
	token := requestLegacyViewerToken(viewer).UploadToken
	post(legacyViewerReportPath, allowedOrigin, "", compressed).expectStatus(http.StatusUnauthorized)
	post(legacyViewerReportPath, "https://foreign.test", token, compressed).expectStatus(http.StatusForbidden)
	post(legacyViewerReportPath, allowedOrigin, token, "invalid gzip").expectStatus(http.StatusBadRequest)
	post(legacyViewerReportPath, allowedOrigin, token,
		strings.Repeat("a", maxDebugReportBytes+1)).expectStatus(http.StatusRequestEntityTooLarge)
	post(legacyViewerReportPath, allowedOrigin, token, compressed).expect(http.StatusNoContent, "")
	post(legacyViewerReportPath, allowedOrigin, token, compressed).expectStatus(http.StatusUnauthorized)
	server.do(http.MethodGet, legacyViewerReportPath, withOrigin(allowedOrigin), withBearer(token)).
		expectStatus(http.StatusMethodNotAllowed)
	// A Host token cannot use the legacy Viewer-only route.
	host := openViewerReportSocket(t, ctx, server, protocol.AuthenticateHostMessage{
		Type: "authenticate", Protocol: protocol.SignalingProtocol, Role: protocol.RoleHost,
		RoomID: created.RoomID, ClientID: "report-host", Token: created.HostToken, RoomSession: true, RoomOnly: true,
	})
	now.Add(5 * 60_000)
	hostToken := requestDebugToken(host, false).UploadToken
	post(legacyViewerReportPath, allowedOrigin, hostToken, compressed).expectStatus(http.StatusUnauthorized)
	now.Add(time.Minute.Milliseconds())
	post(legacyViewerReportPath, allowedOrigin, token, compressed).expectStatus(http.StatusUnauthorized)

	files := debugReportFiles(t, directory, "viewer", "auto")
	if len(files) != 1 {
		t.Fatalf("saved viewer auto reports = %v", files)
	}
	checkSavedDebugReport(t, directory, "viewer", "auto", files[0])
	saved, err := os.ReadFile(filepath.Join(directory, "viewer", "auto", files[0]))
	if err != nil || string(saved) != compressed {
		t.Fatalf("saved file differs from the uploaded gzip: %v", err)
	}
	if err := server.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var count int
	var roomID, reason, filename string
	err = db.QueryRow(`SELECT COUNT(*), room_id, reason, report_filename
		FROM monitor_events WHERE event_type = 'debug_report_saved'`).Scan(&count, &roomID, &reason, &filename)
	if err != nil || count != 1 || roomID != created.RoomID || reason != "viewer-auto" || filename != files[0] {
		t.Fatalf("saved report event = %d, %q, %q, %q, error %v", count, roomID, reason, filename, err)
	}
}

func TestWatchFailureReportUploadUsesViewerAutoArchive(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(t.TempDir(), "monitor.sqlite")
	configuration := testConfig(t)
	configuration.Monitor = &config.MonitorConfig{DatabasePath: path, AccessPassword: "test-only", RetentionDays: 90}
	server := start(t, Options{Config: configuration, DebugReportDirectory: directory})
	created, grant := createViewerReportRoom(t, server)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	host := openViewerReportSocket(t, ctx, server, protocol.AuthenticateHostMessage{
		Type: "authenticate", Protocol: protocol.SignalingProtocol, Role: protocol.RoleHost,
		RoomID: created.RoomID, ClientID: "report-host", Token: created.HostToken, RoomSession: true, RoomOnly: true,
	})
	const generation = "failure-report-share"
	host.write(protocol.StartSharingMessage{Type: "start-sharing", ShareGeneration: generation,
		RoutePolicy: protocol.RoutePolicy{PeerOnly: true}})
	host.read("sharing-started")
	viewer := openViewerReportSocket(t, ctx, server, protocol.AuthenticateViewerMessage{
		Type: "authenticate", Protocol: protocol.SignalingProtocol, Role: protocol.RoleViewer,
		RoomID: created.RoomID, ClientID: "report-viewer", ViewerGrant: grant,
	})
	viewer.write(protocol.SubscribeViewerReportMessage{Type: "subscribe-viewer-report", Status: "ready"})
	viewer.read("route-update")
	viewer.write(protocol.ViewerReceiveFailureMessage{Type: "viewer-receive-failure", ShareGeneration: generation,
		Failure: protocol.VideoRejected})
	request := viewer.read("viewer-report-request").(protocol.ViewerReportRequestMessage)
	server.do(http.MethodPost, legacyViewerReportPath, withOrigin(allowedOrigin), withBearer(request.UploadToken),
		withBody("application/gzip", viewerReportGzip(t))).expect(http.StatusNoContent, "")
	files := debugReportFiles(t, directory, "viewer", "auto")
	if len(files) != 1 {
		t.Fatalf("saved viewer auto reports = %v", files)
	}
	checkSavedDebugReport(t, directory, "viewer", "auto", files[0])
	if err := server.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var roomID, reason, filename string
	err = db.QueryRow(`SELECT room_id, reason, report_filename
		FROM monitor_events WHERE event_type = 'debug_report_saved'`).Scan(&roomID, &reason, &filename)
	if err != nil || roomID != created.RoomID || reason != "viewer-auto" || filename != files[0] {
		t.Fatalf("saved report event = %q, %q, %q, error %v", roomID, reason, filename, err)
	}
	err = db.QueryRow(`SELECT report_filename FROM monitor_events WHERE event_type='viewer_watch_failed'
		AND share_seq=1 AND viewer_seq=1`).Scan(&filename)
	if err != nil || filename != files[0] {
		t.Fatalf("linked failure report = %q, %v", filename, err)
	}
}

// A classification test: each role/mode token writes only its own archive and
// a self-initiated manual upload answers with the saved filename.
func TestDebugReportUploadIsClassifiedByRoleAndMode(t *testing.T) {
	directory := t.TempDir()
	var now atomic.Int64
	now.Store(time.Now().UnixMilli())
	server := start(t, Options{DebugReportDirectory: directory, Now: now.Load})
	created, grant := createViewerReportRoom(t, server)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	host := openViewerReportSocket(t, ctx, server, protocol.AuthenticateHostMessage{
		Type: "authenticate", Protocol: protocol.SignalingProtocol, Role: protocol.RoleHost,
		RoomID: created.RoomID, ClientID: "report-host", Token: created.HostToken, RoomSession: true, RoomOnly: true,
	})
	viewer := openViewerReportSocket(t, ctx, server, protocol.AuthenticateViewerMessage{
		Type: "authenticate", Protocol: protocol.SignalingProtocol, Role: protocol.RoleViewer,
		RoomID: created.RoomID, ClientID: "report-viewer", ViewerGrant: grant,
	})
	compressed := viewerReportGzip(t)
	now.Add(time.Second.Milliseconds())

	hostAuto := requestDebugToken(host, false)
	server.do(http.MethodPost, debugReportUploadPath, withOrigin(allowedOrigin), withBearer(hostAuto.UploadToken),
		withBody("application/gzip", compressed)).expectStatus(http.StatusNoContent)

	hostManual := requestDebugToken(host, true)
	receipt := readDebugReportReceipt(t, server.do(http.MethodPost, debugReportUploadPath, withOrigin(allowedOrigin),
		withBearer(hostManual.UploadToken), withBody("application/gzip", compressed)).expectStatus(http.StatusOK))
	if receipt.Role != "host" || receipt.Mode != "manual" || receipt.Filename == "" || receipt.SavedAt == "" {
		t.Fatalf("host manual receipt = %+v", receipt)
	}
	checkSavedDebugReport(t, directory, "host", "manual", receipt.Filename)

	viewerManual := requestDebugToken(viewer, true)
	viewerReceipt := readDebugReportReceipt(t, server.do(http.MethodPost, debugReportUploadPath, withOrigin(allowedOrigin),
		withBearer(viewerManual.UploadToken), withBody("application/gzip", compressed)).expectStatus(http.StatusOK))
	if viewerReceipt.Role != "viewer" || viewerReceipt.Mode != "manual" {
		t.Fatalf("viewer manual receipt = %+v", viewerReceipt)
	}
	checkSavedDebugReport(t, directory, "viewer", "manual", viewerReceipt.Filename)

	hostFiles := debugReportFiles(t, directory, "host", "auto")
	if len(hostFiles) != 1 {
		t.Fatalf("saved host auto reports = %v", hostFiles)
	}
	checkSavedDebugReport(t, directory, "host", "auto", hostFiles[0])
	if files := debugReportFiles(t, directory, "viewer", "auto"); len(files) != 0 {
		t.Fatalf("classification leaked into viewer auto archives: %v", files)
	}

	// Tokens are single-use and repeated manual requests stay inside the
	// server-side cooldown.
	server.do(http.MethodPost, debugReportUploadPath, withOrigin(allowedOrigin),
		withBearer(hostManual.UploadToken), withBody("application/gzip", compressed)).expectStatus(http.StatusUnauthorized)
	host.write(protocol.RequestDebugReportUploadMessage{Type: "request-debug-report-upload", Manual: true})
	host.write(protocol.SignalingChallengeMessage{Type: "signaling-challenge", Sequence: 1})
	host.read("signaling-challenge-response")
}

func beginManualViewerReport(t *testing.T, ctx context.Context, server *harness, viewerCount int) (*viewerReportSocket, protocol.ViewerReportStartedMessage, []string) {
	t.Helper()
	created, grant := createViewerReportRoom(t, server)
	host := openViewerReportSocket(t, ctx, server, protocol.AuthenticateHostMessage{
		Type: "authenticate", Protocol: protocol.SignalingProtocol, Role: protocol.RoleHost,
		RoomID: created.RoomID, ClientID: "report-host", Token: created.HostToken, RoomSession: true, RoomOnly: true,
	})
	viewers := make([]*viewerReportSocket, viewerCount)
	for i := range viewers {
		viewer := openViewerReportSocket(t, ctx, server, protocol.AuthenticateViewerMessage{
			Type: "authenticate", Protocol: protocol.SignalingProtocol, Role: protocol.RoleViewer,
			RoomID: created.RoomID, ClientID: fmt.Sprintf("report-viewer-%d", i), ViewerGrant: grant,
		})
		viewer.write(protocol.SubscribeViewerReportMessage{Type: "subscribe-viewer-report", Status: "ready"})
		viewer.write(protocol.SignalingChallengeMessage{Type: "signaling-challenge", Sequence: 1})
		viewer.read("signaling-challenge-response")
		viewers[i] = viewer
	}
	host.write(protocol.RequestViewerReportsMessage{Type: "request-viewer-reports", RequestID: "manual-round"})
	started := host.read("viewer-report-started").(protocol.ViewerReportStartedMessage)
	if started.RequestID != "manual-round" || len(started.Targets) != viewerCount {
		t.Fatalf("round started = %+v, want %d Viewers", started, viewerCount)
	}
	tokens := make([]string, viewerCount)
	for i, viewer := range viewers {
		request := viewer.read("viewer-report-request").(protocol.ViewerReportRequestMessage)
		if request.RequestID != started.RequestID {
			t.Fatalf("request = %+v, want round %q", request, started.RequestID)
		}
		tokens[i] = request.UploadToken
	}
	return host, started, tokens
}

// The slot select observes Done before it can proceed, so the test can release
// the held slots once every HTTP request has reached the queue.
type viewerReportQueueContext struct {
	context.Context
	entered chan<- struct{}
	once    sync.Once
}

func (ctx *viewerReportQueueContext) Done() <-chan struct{} {
	ctx.once.Do(func() { ctx.entered <- struct{}{} })
	return ctx.Context.Done()
}

func TestManualViewerReportConcurrentUploads(t *testing.T) {
	const viewerCount = 6
	directory := t.TempDir()
	app := newServer(t, Options{DebugReportDirectory: directory})
	entered := make(chan struct{}, viewerCount)
	app.httpServer.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == legacyViewerReportPath {
			r = r.WithContext(&viewerReportQueueContext{Context: r.Context(), entered: entered})
		}
		app.ServeHTTP(w, r)
	})
	port, err := app.Listen(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	server := &harness{Server: app, t: t, baseURL: baseURL(port), client: testClient(t)}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	host, started, tokens := beginManualViewerReport(t, ctx, server, viewerCount)
	compressed := viewerReportGzip(t)

	archive := app.debugReports.archive(protocol.DebugReportRoleViewer, true)
	if archive == nil || cap(archive.slots) != 4 {
		t.Fatalf("manual archive slots missing")
	}
	slots := archive.slots
	for range cap(slots) {
		slots <- struct{}{}
	}
	releaseSlots := sync.OnceFunc(func() {
		for range cap(slots) {
			<-slots
		}
	})
	defer releaseSlots()
	type uploadResult struct {
		status int
		err    error
	}
	results := make(chan uploadResult, viewerCount)
	for _, token := range tokens {
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, server.baseURL+legacyViewerReportPath, strings.NewReader(compressed))
		if err != nil {
			t.Fatal(err)
		}
		withOrigin(allowedOrigin)(request)
		withBearer(token)(request)
		request.Header.Set("Content-Type", "application/gzip")
		go func() {
			response, err := server.client.Do(request)
			if err != nil {
				results <- uploadResult{err: err}
				return
			}
			_ = response.Body.Close()
			results <- uploadResult{status: response.StatusCode}
		}()
	}
	for range viewerCount {
		select {
		case <-entered:
		case result := <-results:
			t.Fatalf("upload finished while all slots were held: %+v", result)
		case <-ctx.Done():
			t.Fatal("uploads did not reach the archive queue")
		}
	}
	releaseSlots()
	for range viewerCount {
		result := <-results
		if result.err != nil || result.status != http.StatusNoContent {
			t.Fatalf("manual upload = %+v, want HTTP 204", result)
		}
	}

	targets := make(map[string]protocol.DisplayName, viewerCount)
	for _, target := range started.Targets {
		targets[target.PeerID] = target.DisplayName
	}
	for range viewerCount {
		saved := host.read("viewer-report-saved").(protocol.ViewerReportSavedMessage)
		if name, ok := targets[saved.PeerID]; !ok || saved.DisplayName != name || saved.RequestID != started.RequestID {
			t.Fatalf("unexpected saved result: %+v", saved)
		}
		delete(targets, saved.PeerID)
		checkSavedDebugReport(t, directory, "viewer", "manual", saved.Filename)
		match := protocol.DebugReportFilenamePattern.FindStringSubmatch(saved.Filename)
		stamp, stampErr := time.Parse(debugReportStampLayout, match[3])
		savedAt, savedAtErr := time.Parse(time.RFC3339Nano, saved.SavedAt)
		if stampErr != nil || savedAtErr != nil || !stamp.Truncate(time.Millisecond).Equal(savedAt) {
			t.Fatalf("savedAt %q does not match archive filename %q", saved.SavedAt, saved.Filename)
		}
	}
	for _, token := range tokens {
		server.do(http.MethodPost, legacyViewerReportPath, withOrigin(allowedOrigin), withBearer(token),
			withBody("application/gzip", compressed)).expectStatus(http.StatusUnauthorized)
	}
	if files := debugReportFiles(t, directory, "viewer", "manual"); len(files) != viewerCount {
		t.Fatalf("saved report files = %v", files)
	}
}

func TestManualViewerReportDiskSaveFailure(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "reports")
	if err := os.WriteFile(directory, []byte("blocks archive directory creation"), 0600); err != nil {
		t.Fatal(err)
	}
	server := start(t, Options{DebugReportDirectory: directory})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	host, started, tokens := beginManualViewerReport(t, ctx, server, 1)

	server.do(http.MethodPost, legacyViewerReportPath, withOrigin(allowedOrigin), withBearer(tokens[0]),
		withBody("application/gzip", viewerReportGzip(t))).expect(http.StatusServiceUnavailable, `{"error":"Report store unavailable"}`)
	message := host.read("viewer-report-failed", "viewer-report-saved")
	target := started.Targets[0]
	failed, ok := message.(protocol.ViewerReportFailedMessage)
	if !ok || failed.RequestID != started.RequestID || failed.PeerID != target.PeerID ||
		failed.DisplayName != target.DisplayName || failed.Reason != "upload-failed" {
		t.Fatalf("disk failure result = %+v", message)
	}
	host.write(protocol.SignalingChallengeMessage{Type: "signaling-challenge", Sequence: 1})
	message = host.read("signaling-challenge-response", "viewer-report-saved")
	if _, ok := message.(protocol.SignalingChallengeResponseMessage); !ok {
		t.Fatalf("disk failure also produced a saved result: %+v", message)
	}
}

func TestDebugReportArchiveEvictsOldestAtEitherLimit(t *testing.T) {
	for _, test := range []struct {
		name  string
		bytes int64
		files int
	}{
		{"bytes", 5, 512}, {"files", 64, 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			directory := t.TempDir()
			// The UTC+8 name sorts later, but its instant is one nanosecond earlier.
			oldest := "viewer-auto-20000102T040000.000000000+0800-r1234-1.json.gz"
			newer := "viewer-auto-20000101T200000.000000001Z-r1234-2.json.gz"
			other := "viewer-saved-by-operator.json.gz"
			for _, name := range []string{oldest, newer, other, ".incoming-report-1"} {
				if err := os.WriteFile(filepath.Join(directory, name), []byte("12"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			archive := debugReportArchive{
				directory: directory, role: "viewer", mode: "auto", maxBytes: test.bytes, maxFiles: test.files,
			}
			if _, _, err := archive.save("1234", []byte("345")); err != nil {
				t.Fatal(err)
			}
			files, err := os.ReadDir(directory)
			if err != nil || len(files) != 3 || files[0].Name() != newer || files[2].Name() != other {
				t.Fatalf("retained files = %v, %v", files, err)
			}
		})
	}
}
