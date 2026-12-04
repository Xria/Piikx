package loopback

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"
)

const (
	debugSnapshotTestPNG   = "\x89PNG\r\n\x1a\nfixture"
	debugSnapshotOtherSite = "https://other.example"
)

func debugSnapshotRequest(server *Server, method, origin, token string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, server.Endpoint().URL+"/debug-snapshot", nil)
	request.Header.Set("Origin", origin)
	request.Header.Set("Access-Control-Request-Private-Network", "true")
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response := httptest.NewRecorder()
	server.ServeHTTP(response, request)
	return response
}

func newDebugSnapshotTestServer(t *testing.T) *Server {
	t.Helper()
	return &Server{
		ctx: t.Context(), allowedOrigins: []string{testOrigin, debugSnapshotOtherSite}, maxSessions: maxControlSessions,
		endpoint:    Endpoint{URL: "http://127.0.0.1:39721", Host: "127.0.0.1:39721", Port: 39721},
		connections: make(map[*controlConnection]struct{}),
	}
}

func TestDebugSnapshotHTTP(t *testing.T) {
	server := newDebugSnapshotTestServer(t)
	claim := server.claimConnection(testOrigin)
	defer server.releaseConnection(claim)
	otherClaim := server.claimConnection(debugSnapshotOtherSite)
	defer server.releaseConnection(otherClaim)
	if server.claimConnection(testOrigin) != nil {
		t.Fatal("third control session was admitted")
	}
	store := server.debugSnapshotStore(claim)
	token, err := store(claim.ctx, []byte(debugSnapshotTestPNG))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store(claim.ctx, make([]byte, (16<<20)+1)); err == nil {
		t.Fatal("snapshot larger than 16 MiB was accepted")
	}
	otherToken, err := server.debugSnapshotStore(otherClaim)(otherClaim.ctx, []byte(debugSnapshotTestPNG))
	if err != nil {
		t.Fatal(err)
	}
	replacement, err := store(claim.ctx, []byte(debugSnapshotTestPNG))
	if err != nil || replacement == token {
		t.Fatalf("replacement failed to issue a fresh token: %v", err)
	}
	preflight := debugSnapshotRequest(server, http.MethodOptions, testOrigin, "")
	if preflight.Code != http.StatusNoContent ||
		preflight.Header().Get("Access-Control-Allow-Origin") != testOrigin ||
		preflight.Header().Get("Access-Control-Allow-Methods") != "GET, DELETE" ||
		preflight.Header().Get("Access-Control-Allow-Headers") != "Authorization" ||
		preflight.Header().Get("Access-Control-Allow-Private-Network") != "true" ||
		preflight.Header().Get("Vary") != "Origin" {
		t.Fatalf("snapshot preflight = %d, %v", preflight.Code, preflight.Header())
	}

	for _, test := range []struct {
		name, method, origin, token string
		status                      int
	}{
		{"unapproved OPTIONS", http.MethodOptions, "https://denied.example", "", http.StatusForbidden},
		{"unapproved GET", http.MethodGet, "https://denied.example", replacement, http.StatusForbidden},
		{"other approved origin", http.MethodGet, debugSnapshotOtherSite, replacement, http.StatusUnauthorized},
		{"wrong-origin DELETE", http.MethodDelete, debugSnapshotOtherSite, replacement, http.StatusUnauthorized},
		{"missing origin", http.MethodGet, "", replacement, http.StatusUnauthorized},
		{"missing token", http.MethodGet, testOrigin, "", http.StatusUnauthorized},
		{"wrong token", http.MethodGet, testOrigin, "wrong", http.StatusUnauthorized},
		{"overwritten token", http.MethodGet, testOrigin, token, http.StatusUnauthorized},
		{"first download", http.MethodGet, testOrigin, replacement, http.StatusOK},
		{"retry download", http.MethodGet, testOrigin, replacement, http.StatusOK},
		{"delete", http.MethodDelete, testOrigin, replacement, http.StatusNoContent},
		{"already deleted GET", http.MethodGet, testOrigin, replacement, http.StatusUnauthorized},
		{"already deleted DELETE", http.MethodDelete, testOrigin, replacement, http.StatusUnauthorized},
		{"second session slot", http.MethodGet, debugSnapshotOtherSite, otherToken, http.StatusOK},
	} {
		t.Run(test.name, func(t *testing.T) {
			response := debugSnapshotRequest(server, test.method, test.origin, test.token)
			if response.Code != test.status {
				t.Fatalf("status = %d, want %d", response.Code, test.status)
			}
			if response.Code == http.StatusOK &&
				(response.Body.String() != debugSnapshotTestPNG ||
					response.Header().Get("Content-Type") != "image/png" ||
					response.Header().Get("Cache-Control") != "no-store" ||
					response.Header().Get("X-Content-Type-Options") != "nosniff") {
				t.Fatalf("snapshot download = %q, %v", response.Body.String(), response.Header())
			}
		})
	}
}

func TestDebugSnapshotTTL(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := newDebugSnapshotTestServer(t)
		claim := server.claimConnection(testOrigin)
		defer server.releaseConnection(claim)
		token, err := server.debugSnapshotStore(claim)(claim.ctx, []byte(debugSnapshotTestPNG))
		if err != nil {
			t.Fatal(err)
		}
		const ttl = 30 * time.Second
		time.Sleep(ttl - time.Nanosecond)
		if response := debugSnapshotRequest(server, http.MethodGet, testOrigin, token); response.Code != http.StatusOK {
			t.Fatalf("snapshot expired before 30 seconds: %d", response.Code)
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		server.mu.Lock()
		slotReleased := claim.snapshot == nil
		server.mu.Unlock()
		if !slotReleased {
			t.Fatal("TTL elapsed without releasing the slot")
		}
		if response := debugSnapshotRequest(server, http.MethodGet, testOrigin, token); response.Code != http.StatusUnauthorized {
			t.Fatalf("expired token GET = %d", response.Code)
		}
	})
}

type debugSnapshotRetiringControl struct{ *retiringControl }

func (session debugSnapshotRetiringControl) Handle(ctx context.Context, _ []byte) (any, error) {
	token, err := StoreDebugSnapshot(ctx, []byte(debugSnapshotTestPNG))
	return struct{ Token string }{token}, err
}

func TestDebugSnapshotSlotRetiresWithControl(t *testing.T) {
	for _, mode := range []string{"disconnect", "remove-origin", "replace-origins"} {
		t.Run(mode, func(t *testing.T) {
			finish := make(chan struct{})
			closed := make(chan struct{})
			server := startTestServerWithOptions(t, Options{
				AllowedOrigins: []string{testOrigin, debugSnapshotOtherSite},
				NativeMedia:    NativeMediaCapabilities{DebugSnapshot: true},
				NewControl: func() ControlSession {
					return debugSnapshotRetiringControl{&retiringControl{
						testControlSession: &testControlSession{closed: closed},
						finish:             finish,
					}}
				},
			})
			defer close(finish)
			endpoint := server.Endpoint()
			socket := dialControl(t, endpoint, endpoint.InstanceToken, testOrigin)
			defer socket.CloseNow()
			writeControl(t, socket, requestJSON("request_hello", "hello"))
			var ready controlMessage
			readControl(t, socket, &ready)
			writeControl(t, socket, requestJSON("request_capture", "capture"))
			var result struct{ Token string }
			readControl(t, socket, &result)
			if result.Token == "" {
				t.Fatal("control did not issue a snapshot token")
			}
			switch mode {
			case "disconnect":
				_ = socket.CloseNow()
			case "remove-origin":
				go func() { _ = server.RemoveAllowedOrigin(testOrigin) }()
			case "replace-origins":
				go func() { _ = server.SetAllowedOrigins([]string{debugSnapshotOtherSite}) }()
			}
			select {
			case <-closed:
			case <-time.After(time.Second):
				t.Fatal("control session did not start closing")
			}
			// The extension is still blocked in Close, so its claim must still
			// exist while the PNG has already been released.
			server.mu.Lock()
			claims := len(server.connections)
			released := true
			for claim := range server.connections {
				released = released && claim.snapshot == nil
			}
			server.mu.Unlock()
			if claims != 1 || !released {
				t.Fatalf("while control closes: active claims = %d, slot released = %t", claims, released)
			}
			want := http.StatusUnauthorized
			if mode != "disconnect" {
				want = http.StatusForbidden
			}
			if response := debugSnapshotRequest(server, http.MethodGet, testOrigin, result.Token); response.Code != want {
				t.Fatalf("retired token GET = %d, want %d", response.Code, want)
			}
		})
	}
}
