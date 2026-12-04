package loopback

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/TNTcraftHIM/Piik/internal/app/nativecapture"
)

const debugSnapshotTTL = 30 * time.Second

type debugSnapshotStoreKey struct{}
type debugSnapshotStore func(context.Context, []byte) (string, error)

type debugSnapshotSlot struct {
	token   string
	png     []byte
	expires time.Time
	timer   *time.Timer
}

// StoreDebugSnapshot transfers ownership of png to the current control
// connection's snapshot slot. The token can only be redeemed by its Origin.
func StoreDebugSnapshot(ctx context.Context, png []byte) (string, error) {
	store, ok := ctx.Value(debugSnapshotStoreKey{}).(debugSnapshotStore)
	if !ok {
		return "", errors.New("debug snapshot store is unavailable")
	}
	return store(ctx, png)
}

func (server *Server) debugSnapshotStore(claim *controlConnection) debugSnapshotStore {
	return func(ctx context.Context, png []byte) (string, error) {
		if len(png) == 0 || len(png) > nativecapture.MaxSnapshotBytes {
			return "", errors.New("debug snapshot size is invalid")
		}
		token, err := newInstanceToken()
		if err != nil {
			return "", err
		}
		server.mu.Lock()
		defer server.mu.Unlock()
		if server.closed || claim.ctx.Err() != nil || ctx.Err() != nil {
			return "", errors.New("debug snapshot control connection has ended")
		}
		claim.clearDebugSnapshotLocked()
		slot := &debugSnapshotSlot{token: token, png: png, expires: time.Now().Add(debugSnapshotTTL)}
		slot.timer = time.AfterFunc(debugSnapshotTTL, func() {
			server.mu.Lock()
			defer server.mu.Unlock()
			if claim.snapshot != nil && claim.snapshot.token == token {
				claim.snapshot = nil
			}
		})
		claim.snapshot = slot
		return token, nil
	}
}

func (connection *controlConnection) clearDebugSnapshotLocked() {
	if connection.snapshot != nil {
		connection.snapshot.timer.Stop()
		connection.snapshot = nil
	}
}

func (server *Server) handleDebugSnapshot(response http.ResponseWriter, request *http.Request) {
	switch request.Method {
	case http.MethodOptions:
		response.Header().Set("Access-Control-Allow-Methods", "GET, DELETE")
		response.Header().Set("Access-Control-Allow-Headers", "Authorization")
		allowPrivateNetwork(response, request)
		response.WriteHeader(http.StatusNoContent)
		return
	case http.MethodGet, http.MethodDelete:
	default:
		response.Header().Set("Allow", "GET, DELETE, OPTIONS")
		http.Error(response, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	response.Header().Set("Cache-Control", "no-store")
	scheme, token, _ := strings.Cut(request.Header.Get("Authorization"), " ")
	origin := strings.TrimSpace(request.Header.Get("Origin"))
	if !strings.EqualFold(scheme, "Bearer") || token == "" || origin == "" {
		http.Error(response, "unauthorized", http.StatusUnauthorized)
		return
	}
	png := server.debugSnapshot(origin, token, request.Method == http.MethodDelete)
	if png == nil {
		http.Error(response, "unauthorized", http.StatusUnauthorized)
		return
	}
	if request.Method == http.MethodDelete {
		response.WriteHeader(http.StatusNoContent)
		return
	}
	response.Header().Set("Content-Type", "image/png")
	response.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = response.Write(png)
}

func (server *Server) debugSnapshot(origin, token string, remove bool) []byte {
	server.mu.Lock()
	defer server.mu.Unlock()
	for connection := range server.connections {
		slot := connection.snapshot
		if slot == nil || connection.ctx.Err() != nil || !sameOrigin(connection.origin, origin) || slot.token != token {
			continue
		}
		if !time.Now().Before(slot.expires) {
			connection.clearDebugSnapshotLocked()
			return nil
		}
		if remove {
			connection.clearDebugSnapshotLocked()
		}
		return slot.png
	}
	return nil
}
