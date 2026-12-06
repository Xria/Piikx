package app

import (
	"bytes"
	"compress/gzip"
	"context"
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

	"github.com/TNTcraftHIM/Piik/internal/server/protocol"
)

const viewerReportUploadPath = "/api/viewer-debug-report"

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

func TestViewerReportUploadUsesCurrentViewerAuthority(t *testing.T) {
	directory := t.TempDir()
	var now atomic.Int64
	now.Store(time.Now().UnixMilli())
	server := start(t, Options{ViewerReportDirectory: directory, Now: now.Load})
	var capabilities protocol.RuntimeCapabilities
	if err := json.Unmarshal([]byte(server.do(http.MethodGet, "/api/capabilities").expectStatus(200).body), &capabilities); err != nil ||
		!capabilities.ViewerReportUpload || !capabilities.ViewerReportCollection {
		t.Fatalf("viewer-report capability: %+v, %v", capabilities, err)
	}
	created, grant := createViewerReportRoom(t, server)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	viewer := openViewerReportSocket(t, ctx, server, protocol.AuthenticateViewerMessage{
		Type: "authenticate", Protocol: protocol.SignalingProtocol, Role: protocol.RoleViewer,
		RoomID: created.RoomID, ClientID: "viewer-report-test", ViewerGrant: grant,
	})
	nextToken := func() string {
		viewer.write(protocol.RequestViewerReportUploadMessage{Type: "request-viewer-report-upload"})
		return viewer.read("viewer-report-upload").(protocol.ViewerReportUploadMessage).UploadToken
	}

	compressed := viewerReportGzip(t)
	post := func(origin, token, body string) reply {
		return server.do(http.MethodPost, viewerReportUploadPath, withOrigin(origin), withBearer(token), withBody("application/gzip", body))
	}
	token := nextToken()
	post(allowedOrigin, "", compressed).expectStatus(http.StatusUnauthorized)
	post("https://foreign.test", token, compressed).expectStatus(http.StatusForbidden)
	post(allowedOrigin, token, "invalid gzip").expectStatus(http.StatusBadRequest)
	post(allowedOrigin, token, strings.Repeat("a", maxViewerReportBytes+1)).expectStatus(http.StatusRequestEntityTooLarge)
	post(allowedOrigin, token, compressed).expect(http.StatusNoContent, "")
	post(allowedOrigin, token, compressed).expectStatus(http.StatusUnauthorized)
	server.do(http.MethodGet, viewerReportUploadPath, withOrigin(allowedOrigin), withBearer(token)).expectStatus(http.StatusMethodNotAllowed)
	now.Add(5 * 60_000)
	token = nextToken()
	now.Add(time.Minute.Milliseconds())
	post(allowedOrigin, token, compressed).expectStatus(http.StatusUnauthorized)

	files, err := os.ReadDir(directory)
	if err != nil || len(files) != 1 {
		t.Fatalf("saved viewer reports: %v, %v", files, err)
	}
	name := files[0].Name()
	if !protocol.ViewerReportFilenamePattern.MatchString(name) || !strings.Contains(name, "+0800-r"+created.RoomID+"-") {
		t.Fatalf("saved filename = %q, want a UTC+8 stamp and room %s", name, created.RoomID)
	}
	saved, err := os.ReadFile(filepath.Join(directory, name))
	if err != nil || string(saved) != compressed {
		t.Fatalf("saved file differs from the uploaded gzip: %v", err)
	}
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
	app := newServer(t, Options{ViewerReportDirectory: directory})
	entered := make(chan struct{}, viewerCount)
	app.httpServer.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == viewerReportUploadPath {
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

	slots := app.viewerReports.slots
	if cap(slots) != 4 {
		t.Fatalf("archive slots = %d, want 4", cap(slots))
	}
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
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, server.baseURL+viewerReportUploadPath, strings.NewReader(compressed))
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
		filename := protocol.ViewerReportFilenamePattern.FindStringSubmatch(saved.Filename)
		if filename == nil {
			t.Fatalf("invalid report filename %q", saved.Filename)
		}
		stamp, stampErr := time.Parse(viewerReportStampLayout, filename[1])
		savedAt, savedAtErr := time.Parse(time.RFC3339Nano, saved.SavedAt)
		if stampErr != nil || savedAtErr != nil || !stamp.Truncate(time.Millisecond).Equal(savedAt) {
			t.Fatalf("savedAt %q does not match archive filename %q", saved.SavedAt, saved.Filename)
		}
		checkManualViewerReportFile(t, filepath.Join(directory, saved.Filename))
	}
	for _, token := range tokens {
		server.do(http.MethodPost, viewerReportUploadPath, withOrigin(allowedOrigin), withBearer(token),
			withBody("application/gzip", compressed)).expectStatus(http.StatusUnauthorized)
	}
	if files, err := os.ReadDir(directory); err != nil || len(files) != viewerCount {
		t.Fatalf("saved report files = %v, %v", files, err)
	}
}

func checkManualViewerReportFile(t *testing.T, path string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	reader, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	var report struct {
		Events []json.RawMessage `json:"events"`
	}
	if err := json.NewDecoder(reader).Decode(&report); err != nil || len(report.Events) != 1 {
		t.Fatalf("invalid saved report events: %v, %v", report.Events, err)
	}
}

func TestManualViewerReportDiskSaveFailure(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "reports")
	if err := os.WriteFile(directory, []byte("blocks archive directory creation"), 0600); err != nil {
		t.Fatal(err)
	}
	server := start(t, Options{ViewerReportDirectory: directory})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	host, started, tokens := beginManualViewerReport(t, ctx, server, 1)

	server.do(http.MethodPost, viewerReportUploadPath, withOrigin(allowedOrigin), withBearer(tokens[0]),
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

func TestViewerReportArchiveEvictsOldestAtEitherLimit(t *testing.T) {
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
			oldest := "viewer-20000102T040000.000000000+0800-r1234-1.json.gz"
			newer := "viewer-20000101T200000.000000001Z-r1234-2.json.gz"
			other := "viewer-saved-by-operator.json.gz"
			for _, name := range []string{oldest, newer, other, ".incoming-report-1"} {
				if err := os.WriteFile(filepath.Join(directory, name), []byte("12"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			archive := viewerReports{directory: directory, maxBytes: test.bytes, maxFiles: test.files}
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
