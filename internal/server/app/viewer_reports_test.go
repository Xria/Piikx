package app

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/TNTcraftHIM/Piik/internal/server/protocol"
)

func TestViewerReportUploadUsesCurrentViewerAuthority(t *testing.T) {
	directory := t.TempDir()
	var now atomic.Int64
	now.Store(time.Now().UnixMilli())
	server := start(t, Options{ViewerReportDirectory: directory, Now: now.Load})
	var capabilities protocol.RuntimeCapabilities
	if err := json.Unmarshal([]byte(server.do(http.MethodGet, "/api/capabilities").expectStatus(200).body), &capabilities); err != nil || !capabilities.ViewerReportUpload {
		t.Fatalf("viewer-report capability: %+v, %v", capabilities, err)
	}
	created := server.createRoom(roomRequest{cookie: server.cookie(), codeEntryPolicy: "private"}).expectStatus(201).room()
	invite, err := url.Parse(created.InviteURL)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.baseURL, "http")+"/signal", &websocket.DialOptions{
		HTTPHeader: http.Header{"Origin": []string{allowedOrigin}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	write := func(message protocol.ClientMessage) {
		t.Helper()
		if err := wsjson.Write(ctx, conn, message); err != nil {
			t.Fatal(err)
		}
	}
	read := func(want string) protocol.ServerMessage {
		t.Helper()
		for {
			_, raw, err := conn.Read(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var header struct{ Type string }
			if err := json.Unmarshal(raw, &header); err != nil {
				t.Fatal(err)
			}
			if header.Type == "error" {
				t.Fatalf("signaling returned an error: %s", raw)
			}
			if header.Type == want {
				message, err := protocol.DecodeServerMessage(raw)
				if err != nil {
					t.Fatal(err)
				}
				return message
			}
		}
	}
	write(protocol.AuthenticateViewerMessage{
		Type: "authenticate", Protocol: protocol.SignalingProtocol, Role: protocol.RoleViewer,
		RoomID: created.RoomID, ClientID: "viewer-report-test", ViewerGrant: strings.TrimPrefix(invite.Fragment, "v="),
	})
	read("authenticated")
	nextToken := func() string {
		write(protocol.RequestViewerReportUploadMessage{Type: "request-viewer-report-upload"})
		return read("viewer-report-upload").(protocol.ViewerReportUploadMessage).UploadToken
	}

	var compressed bytes.Buffer
	gzipWriter := gzip.NewWriter(&compressed)
	if _, err := gzipWriter.Write([]byte(`{"events":[{"event":"first-frame"}]}`)); err != nil {
		t.Fatal(err)
	}
	if err := gzipWriter.Close(); err != nil {
		t.Fatal(err)
	}
	const path = "/api/viewer-debug-report"
	post := func(origin, token, body string) reply {
		return server.do(http.MethodPost, path, withOrigin(origin), withBearer(token), withBody("application/gzip", body))
	}
	token := nextToken()
	post(allowedOrigin, "", compressed.String()).expectStatus(http.StatusUnauthorized)
	post("https://foreign.test", token, compressed.String()).expectStatus(http.StatusForbidden)
	post(allowedOrigin, token, "invalid gzip").expectStatus(http.StatusBadRequest)
	post(allowedOrigin, token, strings.Repeat("a", maxViewerReportBytes+1)).expectStatus(http.StatusRequestEntityTooLarge)
	post(allowedOrigin, token, compressed.String()).expect(http.StatusNoContent, "")
	post(allowedOrigin, token, compressed.String()).expectStatus(http.StatusUnauthorized)
	server.do(http.MethodGet, path, withOrigin(allowedOrigin), withBearer(token)).expectStatus(http.StatusMethodNotAllowed)
	now.Add(5 * 60_000)
	token = nextToken()
	now.Add(time.Minute.Milliseconds())
	post(allowedOrigin, token, compressed.String()).expectStatus(http.StatusUnauthorized)

	files, err := os.ReadDir(directory)
	if err != nil || len(files) != 1 {
		t.Fatalf("saved viewer reports: %v, %v", files, err)
	}
	name := files[0].Name()
	if !viewerReportFilename.MatchString(name) || !strings.Contains(name, "+0800-r"+created.RoomID+"-") {
		t.Fatalf("saved filename = %q, want a UTC+8 stamp and room %s", name, created.RoomID)
	}
	saved, err := os.ReadFile(filepath.Join(directory, name))
	if err != nil || !bytes.Equal(saved, compressed.Bytes()) {
		t.Fatalf("saved file differs from the uploaded gzip: %v", err)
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
			if err := archive.save("1234", []byte("345")); err != nil {
				t.Fatal(err)
			}
			files, err := os.ReadDir(directory)
			if err != nil || len(files) != 3 || files[0].Name() != newer || files[2].Name() != other {
				t.Fatalf("retained files = %v, %v", files, err)
			}
		})
	}
}
