package app

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/TNTcraftHIM/Piik/internal/server/protocol"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

type screenshotSocket struct {
	t    *testing.T
	ctx  context.Context
	conn *websocket.Conn
}

func connectScreenshotSocket(t *testing.T, h *harness, cookie string, message protocol.ClientMessage) screenshotSocket {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	t.Cleanup(cancel)
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(h.baseURL, "http")+"/signal", &websocket.DialOptions{
		HTTPHeader: http.Header{"Origin": []string{allowedOrigin}, "Cookie": []string{cookie}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.CloseNow() })
	socket := screenshotSocket{t: t, ctx: ctx, conn: conn}
	socket.write(message)
	socket.read("authenticated")
	return socket
}

func (s screenshotSocket) write(message protocol.ClientMessage) {
	s.t.Helper()
	if err := wsjson.Write(s.ctx, s.conn, message); err != nil {
		s.t.Fatal(err)
	}
}

func (s screenshotSocket) read(want string) protocol.ServerMessage {
	s.t.Helper()
	for {
		_, raw, err := s.conn.Read(s.ctx)
		if err != nil {
			s.t.Fatalf("wait for %s: %v", want, err)
		}
		var header struct{ Type string }
		if err := json.Unmarshal(raw, &header); err != nil || header.Type == "error" {
			s.t.Fatalf("signaling while waiting for %s: %s (%v)", want, raw, err)
		}
		if header.Type == want {
			message, err := protocol.DecodeServerMessage(raw)
			if err != nil {
				s.t.Fatal(err)
			}
			return message
		}
	}
}

func screenshotRound(t *testing.T, h *harness, viewerCount int) (screenshotSocket, []string) {
	t.Helper()
	cookie := h.cookie()
	created := h.createRoom(roomRequest{cookie: cookie, codeEntryPolicy: "private"}).expectStatus(http.StatusCreated).room()
	invite, err := url.Parse(created.InviteURL)
	if err != nil {
		t.Fatal(err)
	}
	host := connectScreenshotSocket(t, h, cookie, protocol.AuthenticateHostMessage{
		Type: "authenticate", Protocol: protocol.SignalingProtocol, Role: protocol.RoleHost,
		RoomID: created.RoomID, ClientID: "screenshot-host", Token: created.HostToken,
	})
	viewers := make([]screenshotSocket, 0, viewerCount)
	for i := range viewerCount {
		viewer := connectScreenshotSocket(t, h, cookie, protocol.AuthenticateViewerMessage{
			Type: "authenticate", Protocol: protocol.SignalingProtocol, Role: protocol.RoleViewer,
			RoomID: created.RoomID, ClientID: fmt.Sprintf("screenshot-viewer-%d", i), ViewerGrant: strings.TrimPrefix(invite.Fragment, "v="),
		})
		viewer.write(protocol.SubscribeDebugScreenshotMessage{Type: "subscribe-debug-screenshot"})
		viewer.write(protocol.SignalingChallengeMessage{Type: "signaling-challenge", Sequence: 1})
		viewer.read("signaling-challenge-response")
		viewers = append(viewers, viewer)
	}
	host.write(protocol.RequestDebugScreenshotMessage{Type: "request-debug-screenshot", RequestID: "app-screenshot-round"})
	host.read("debug-screenshot-started")
	uploads := make([]string, 0, viewerCount)
	for _, viewer := range viewers {
		uploads = append(uploads, viewer.read("debug-screenshot-request").(protocol.DebugScreenshotRequestMessage).UploadToken)
	}
	return host, uploads
}

func screenshotHTTP(h *harness, method, token string, body io.Reader, options ...requestOption) reply {
	h.t.Helper()
	request := httptest.NewRequest(method, debugScreenshotPath, body)
	withBearer(token)(request)
	if method == http.MethodPost {
		request.Header.Set("Content-Type", "image/png")
	}
	for _, option := range options {
		option(request)
	}
	recorder := httptest.NewRecorder()
	h.ServeHTTP(recorder, request)
	return (reply{t: h.t, status: recorder.Code, header: recorder.Header(), body: recorder.Body.String()}).
		expectHeader("Cache-Control", "no-store").expectHeader("X-Content-Type-Options", "nosniff")
}

func screenshotPNG(t *testing.T, width, height int) []byte {
	t.Helper()
	var data bytes.Buffer
	if err := png.Encode(&data, image.NewGray(image.Rect(0, 0, width, height))); err != nil {
		t.Fatal(err)
	}
	return data.Bytes()
}

type screenshotUnreadBody struct{ t *testing.T }

func (body screenshotUnreadBody) Read([]byte) (int, error) {
	body.t.Fatal("request body was read before upload admission")
	return 0, io.EOF
}

func TestDebugScreenshotHTTP(t *testing.T) {
	h := start(t, Options{})
	var capabilities protocol.RuntimeCapabilities
	if err := json.Unmarshal([]byte(h.do(http.MethodGet, "/api/capabilities").expectStatus(http.StatusOK).body), &capabilities); err != nil || !capabilities.DebugScreenshot {
		t.Fatalf("screenshot capability = %v, decode: %v", capabilities.DebugScreenshot, err)
	}
	host, uploads := screenshotRound(t, h, 1)
	otherHost, otherUploads := screenshotRound(t, h, 1)
	upload := uploads[0]
	origin := withOrigin(allowedOrigin)
	foreign := withOrigin("https://foreign.test")
	wrongRoom := func(ownToken, otherToken string) string {
		_, nonce, _ := protocol.SessionTokenParts(ownToken)
		otherSession, _, _ := protocol.SessionTokenParts(otherToken)
		return otherSession + "." + nonce
	}
	screenshotHTTP(h, http.MethodPut, "", nil).expectStatus(http.StatusMethodNotAllowed).expectHeader("Allow", "POST, GET, DELETE")
	for _, token := range []string{"", "invalid", wrongRoom(upload, otherUploads[0])} {
		screenshotHTTP(h, http.MethodPost, token, screenshotUnreadBody{t}, origin).expectStatus(http.StatusUnauthorized)
	}
	screenshotHTTP(h, http.MethodPost, upload, screenshotUnreadBody{t}, foreign).expectStatus(http.StatusForbidden)
	screenshotHTTP(h, http.MethodPost, upload, screenshotUnreadBody{t}).expectStatus(http.StatusForbidden)
	screenshotHTTP(h, http.MethodPost, upload, screenshotUnreadBody{t}, origin, func(r *http.Request) {
		r.Header.Set("Content-Type", "image/jpeg")
	}).expectStatus(http.StatusUnsupportedMediaType)
	screenshotHTTP(h, http.MethodPost, upload, screenshotUnreadBody{t}, origin, func(r *http.Request) {
		r.ContentLength = protocol.MaxDebugScreenshotBytes + 1
	}).expectStatus(http.StatusRequestEntityTooLarge)
	oversized := make([]byte, protocol.MaxDebugScreenshotBytes+1)
	screenshotHTTP(h, http.MethodPost, upload, bytes.NewBuffer(oversized), origin, func(r *http.Request) {
		r.ContentLength = -1
	}).expectStatus(http.StatusRequestEntityTooLarge)

	picture := screenshotPNG(t, 2, 3)
	corruptIHDR := bytes.Clone(picture)
	corruptIHDR[29] ^= 1 // The IHDR CRC starts here.
	for name, body := range map[string][]byte{
		"wrong signature": []byte("not a PNG"), "truncated IHDR": picture[:24],
		"bad IHDR CRC": corruptIHDR, "oversized width": screenshotPNG(t, protocol.MaxDebugScreenshotDimension+1, 1),
	} {
		t.Run(name, func(t *testing.T) {
			screenshotHTTP(h, http.MethodPost, upload, bytes.NewReader(body), origin).expectStatus(http.StatusBadRequest)
		})
	}
	for _, header := range []struct{ name, value string }{
		{"X-Piik-Width", "0"}, {"X-Piik-Width", "3"}, {"X-Piik-Height", "1.5"},
		{"X-Piik-Codec", "H264"}, {"X-Piik-Route", "unknown"},
		{"X-Piik-Color-Space", `{"fullRange":"false"}`}, {"X-Piik-Color-Space", `{"hdr":false}`},
		{"X-Piik-Color-Space", "null"},
	} {
		screenshotHTTP(h, http.MethodPost, upload, bytes.NewReader(picture), origin, func(r *http.Request) {
			r.Header.Set(header.name, header.value)
		}).expectStatus(http.StatusBadRequest)
	}
	screenshotHTTP(h, http.MethodPost, upload, bytes.NewReader(picture), origin, func(r *http.Request) {
		r.Header.Set("X-Piik-Width", "2")
		r.Header.Set("X-Piik-Height", "3")
		r.Header.Set("X-Piik-Codec", "video/H264")
		r.Header.Set("X-Piik-Route", "p2p")
		r.Header.Set("X-Piik-Color-Space", `{"matrix":"bt709","fullRange":false}`)
	}).expect(http.StatusNoContent, "")
	ready := host.read("debug-screenshot-ready").(protocol.DebugScreenshotReadyMessage)
	if ready.Bytes != protocol.Int(len(picture)) || ready.Width != 2 || ready.Height != 3 || ready.Codec != "video/H264" || ready.Route != "p2p" ||
		ready.ColorSpace == nil || ready.ColorSpace.Matrix != "bt709" || ready.ColorSpace.FullRange == nil || *ready.ColorSpace.FullRange {
		t.Fatalf("metadata = %+v", ready)
	}
	screenshotHTTP(h, http.MethodPost, upload, screenshotUnreadBody{t}, origin).expectStatus(http.StatusUnauthorized)
	screenshotHTTP(h, http.MethodPost, otherUploads[0], bytes.NewReader(picture), origin).expectStatus(http.StatusNoContent)
	otherReady := otherHost.read("debug-screenshot-ready").(protocol.DebugScreenshotReadyMessage)
	for _, token := range []string{"", upload, wrongRoom(ready.DownloadToken, otherReady.DownloadToken)} {
		screenshotHTTP(h, http.MethodGet, token, nil).expectStatus(http.StatusUnauthorized)
		screenshotHTTP(h, http.MethodDelete, token, nil, origin).expectStatus(http.StatusUnauthorized)
	}
	screenshotHTTP(h, http.MethodGet, ready.DownloadToken, nil, foreign).expectStatus(http.StatusForbidden)
	screenshotHTTP(h, http.MethodGet, ready.DownloadToken, nil, withOrigin("")).expectStatus(http.StatusForbidden)
	screenshotHTTP(h, http.MethodDelete, ready.DownloadToken, nil, foreign).expectStatus(http.StatusForbidden)
	screenshotHTTP(h, http.MethodDelete, ready.DownloadToken, nil).expectStatus(http.StatusForbidden)
	// This is the same-origin fetch form sent by the browser without Origin.
	h.do(http.MethodGet, debugScreenshotPath, withBearer(ready.DownloadToken)).expect(http.StatusOK, string(picture)).expectHeader("Content-Type", "image/png")
	screenshotHTTP(h, http.MethodGet, ready.DownloadToken, nil, origin).expect(http.StatusOK, string(picture))
	screenshotHTTP(h, http.MethodDelete, ready.DownloadToken, nil, origin).expect(http.StatusNoContent, "")
	screenshotHTTP(h, http.MethodGet, ready.DownloadToken, nil).expectStatus(http.StatusUnauthorized)
	screenshotHTTP(h, http.MethodDelete, ready.DownloadToken, nil, origin).expectStatus(http.StatusUnauthorized)
}

// Add a valid ancillary text chunk before IEND to reach an exact byte limit.
func screenshotPNGOfSize(t *testing.T, size int) []byte {
	t.Helper()
	base := screenshotPNG(t, 1, 1)
	const iend = 12
	prefix := len(base) - iend
	data := make([]byte, size)
	copy(data, base[:prefix])
	chunk := data[prefix : size-iend]
	binary.BigEndian.PutUint32(chunk, uint32(len(chunk)-12))
	copy(chunk[4:], "tEXtpadding\x00")
	for i := 16; i < len(chunk)-4; i++ {
		chunk[i] = 'a'
	}
	binary.BigEndian.PutUint32(chunk[len(chunk)-4:], crc32.ChecksumIEEE(chunk[4:len(chunk)-4]))
	copy(data[size-iend:], base[prefix:])
	return data
}

func TestDebugScreenshotGlobalStoreLimit(t *testing.T) {
	h := start(t, Options{})
	firstHost, firstUploads := screenshotRound(t, h, 3)
	secondHost, secondUploads := screenshotRound(t, h, 4)
	fullPNG := screenshotPNGOfSize(t, protocol.MaxDebugScreenshotBytes)
	tailPNG := screenshotPNGOfSize(t, 4<<20)
	post := func(token string, picture []byte) reply {
		return screenshotHTTP(h, http.MethodPost, token, bytes.NewReader(picture), withOrigin(allowedOrigin))
	}
	var firstDownload string
	for i, token := range firstUploads {
		post(token, fullPNG).expectStatus(http.StatusNoContent)
		ready := firstHost.read("debug-screenshot-ready").(protocol.DebugScreenshotReadyMessage)
		if i == 0 {
			firstDownload = ready.DownloadToken
		}
	}
	for i, png := range [][]byte{fullPNG, fullPNG, tailPNG} {
		post(secondUploads[i], png).expectStatus(http.StatusNoContent)
		secondHost.read("debug-screenshot-ready")
	}
	pending := secondUploads[3]
	post(pending, tailPNG).expectStatus(http.StatusServiceUnavailable)
	screenshotHTTP(h, http.MethodDelete, firstDownload, nil, withOrigin(allowedOrigin)).expectStatus(http.StatusNoContent)
	post(pending, tailPNG).expectStatus(http.StatusNoContent)
	secondHost.read("debug-screenshot-ready")
}
