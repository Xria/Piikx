package app

import (
	"bytes"
	"errors"
	"image/png"
	"io"
	"net/http"
	"strconv"

	"github.com/TNTcraftHIM/Piik/internal/server/protocol"
	"github.com/TNTcraftHIM/Piik/internal/server/signal"
)

func (s *Server) handleDebugScreenshot(writer http.ResponseWriter, request *http.Request, signaling *signal.Server) {
	noStoreJSON(writer)
	switch request.Method {
	case http.MethodPost, http.MethodGet, http.MethodDelete:
	default:
		writer.Header().Set("Allow", "POST, GET, DELETE")
		sendJSON(writer, http.StatusMethodNotAllowed, errorBody{"Method not allowed"})
		return
	}
	// Same-origin GET fetches can omit Origin. Check any supplied Origin,
	// require it for writes, and require a session-bound bearer for every method.
	origins := request.Header.Values("Origin")
	if (request.Method != http.MethodGet || len(origins) != 0) &&
		(len(origins) != 1 || !s.allowedRequestOrigin(request)) {
		sendJSON(writer, http.StatusForbidden, errorBody{"Origin not allowed"})
		return
	}
	token := bearerToken(request)
	switch request.Method {
	case http.MethodPost:
		s.uploadDebugScreenshot(writer, request, signaling, token)
	case http.MethodGet:
		data, ok := signaling.DebugScreenshot(token)
		if !ok {
			sendJSON(writer, http.StatusUnauthorized, errorBody{"Unauthorized"})
			return
		}
		writer.Header().Set("Content-Type", "image/png")
		_, _ = writer.Write(data)
	case http.MethodDelete:
		if !signaling.ReleaseDebugScreenshot(token) {
			sendJSON(writer, http.StatusUnauthorized, errorBody{"Unauthorized"})
			return
		}
		writer.WriteHeader(http.StatusNoContent)
	}
}

func (s *Server) uploadDebugScreenshot(writer http.ResponseWriter, request *http.Request, signaling *signal.Server, token string) {
	if !signaling.AuthorizeDebugScreenshotUpload(token) {
		sendJSON(writer, http.StatusUnauthorized, errorBody{"Unauthorized"})
		return
	}
	if request.Header.Get("Content-Type") != "image/png" {
		sendJSON(writer, http.StatusUnsupportedMediaType, errorBody{"Expected a PNG screenshot"})
		return
	}
	if request.ContentLength > protocol.MaxDebugScreenshotBytes {
		sendJSON(writer, http.StatusRequestEntityTooLarge, errorBody{"Screenshot too large"})
		return
	}
	upload, err := debugScreenshotMetadata(request.Header)
	if err != nil {
		sendJSON(writer, http.StatusBadRequest, errorBody{"Invalid screenshot metadata"})
		return
	}
	select {
	case s.debugScreenshotUploads <- struct{}{}:
		defer func() { <-s.debugScreenshotUploads }()
	default:
		sendJSON(writer, http.StatusServiceUnavailable, errorBody{"Screenshot uploads busy"})
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(writer, request.Body, protocol.MaxDebugScreenshotBytes))
	var limit *http.MaxBytesError
	if errors.As(err, &limit) {
		sendJSON(writer, http.StatusRequestEntityTooLarge, errorBody{"Screenshot too large"})
		return
	}
	// Require IHDR as the first chunk and use the standard parser to validate
	// the signature and header (including CRC) without decoding the pixels.
	if err != nil || !bytes.HasPrefix(body, []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\x0dIHDR")) {
		sendJSON(writer, http.StatusBadRequest, errorBody{"Invalid PNG screenshot"})
		return
	}
	image, err := png.DecodeConfig(bytes.NewReader(body))
	if err != nil || image.Width <= 0 || image.Width > protocol.MaxDebugScreenshotDimension ||
		image.Height <= 0 || image.Height > protocol.MaxDebugScreenshotDimension ||
		(upload.Width != 0 && upload.Width != image.Width) || (upload.Height != 0 && upload.Height != image.Height) {
		sendJSON(writer, http.StatusBadRequest, errorBody{"Invalid PNG dimensions or header"})
		return
	}
	upload.PNG, upload.Width, upload.Height = body, image.Width, image.Height
	switch err := signaling.StoreDebugScreenshot(token, upload); {
	case err == nil:
		writer.WriteHeader(http.StatusNoContent)
	case errors.Is(err, signal.ErrDebugScreenshotStoreFull):
		sendJSON(writer, http.StatusServiceUnavailable, errorBody{"Screenshot store is full"})
	default:
		sendJSON(writer, http.StatusUnauthorized, errorBody{"Unauthorized"})
	}
}

var errDebugScreenshotMetadata = errors.New("invalid screenshot metadata")

func debugScreenshotMetadata(header http.Header) (signal.DebugScreenshotUpload, error) {
	var upload signal.DebugScreenshotUpload
	for name, dimension := range map[string]*int{"X-Piik-Width": &upload.Width, "X-Piik-Height": &upload.Height} {
		if values := header.Values(name); len(values) != 0 {
			value, err := strconv.ParseUint(values[0], 10, 32)
			if len(values) != 1 || err != nil || value == 0 || value > protocol.MaxDebugScreenshotDimension {
				return upload, errDebugScreenshotMetadata
			}
			*dimension = int(value)
		}
	}
	if values := header.Values("X-Piik-Codec"); len(values) != 0 {
		if len(values) != 1 || !protocol.ValidDebugScreenshotCodec(values[0]) {
			return upload, errDebugScreenshotMetadata
		}
		upload.Codec = values[0]
	}
	if values := header.Values("X-Piik-Route"); len(values) != 0 {
		if len(values) != 1 || !protocol.ValidDebugScreenshotRoute(values[0]) {
			return upload, errDebugScreenshotMetadata
		}
		upload.Route = values[0]
	}
	if values := header.Values("X-Piik-Color-Space"); len(values) != 0 {
		colorSpace, err := protocol.DecodeDebugScreenshotColorSpace([]byte(values[0]))
		if len(values) != 1 || err != nil {
			return upload, errDebugScreenshotMetadata
		}
		upload.ColorSpace = &colorSpace
	}
	return upload, nil
}
