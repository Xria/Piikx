package app

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/TNTcraftHIM/Piik/internal/server/signal"
)

const (
	maxViewerReportBytes     = 1 << 20
	maxViewerReportJSONBytes = 10 << 20
	viewerReportArchiveBytes = 64 << 20
	viewerReportArchiveFiles = 512
)

var viewerReportFilename = regexp.MustCompile(`^viewer-[0-9]{8}T[0-9]{6}\.[0-9]{9}Z-r[1-9][0-9]{3}-[0-9]+\.json\.gz$`)

type viewerReports struct {
	directory string
	maxBytes  int64
	maxFiles  int
	slots     chan struct{}
	mu        sync.Mutex
}

func (s *Server) handleViewerReport(writer http.ResponseWriter, request *http.Request, signaling *signal.Server) {
	noStoreJSON(writer)
	if !allowMethod(writer, request, http.MethodPost) {
		return
	}
	if !s.allowedRequestOrigin(request) {
		sendJSON(writer, http.StatusForbidden, errorBody{"Origin not allowed"})
		return
	}
	token := bearerToken(request)
	if signaling.ViewerReportRoom(token, false) == "" {
		sendJSON(writer, http.StatusUnauthorized, errorBody{"Unauthorized"})
		return
	}
	if request.Header.Get("Content-Type") != "application/gzip" {
		sendJSON(writer, http.StatusUnsupportedMediaType, errorBody{"Expected a gzip report"})
		return
	}
	if request.ContentLength > maxViewerReportBytes {
		sendJSON(writer, http.StatusRequestEntityTooLarge, errorBody{"Report too large"})
		return
	}
	archive := s.viewerReports
	select {
	case archive.slots <- struct{}{}:
		defer func() { <-archive.slots }()
	default:
		sendJSON(writer, http.StatusServiceUnavailable, errorBody{"Report store busy"})
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(writer, request.Body, maxViewerReportBytes))
	var limit *http.MaxBytesError
	if errors.As(err, &limit) {
		sendJSON(writer, http.StatusRequestEntityTooLarge, errorBody{"Report too large"})
		return
	}
	if err != nil || !validViewerReport(body) {
		sendJSON(writer, http.StatusBadRequest, errorBody{"Invalid report"})
		return
	}
	roomID := signaling.ViewerReportRoom(token, true)
	if roomID == "" {
		sendJSON(writer, http.StatusUnauthorized, errorBody{"Unauthorized"})
		return
	}
	if err := archive.save(roomID, body); err != nil {
		s.logger.Warn("Viewer debug report could not be saved")
		sendJSON(writer, http.StatusServiceUnavailable, errorBody{"Report store unavailable"})
		return
	}
	writer.WriteHeader(http.StatusNoContent)
}

func validViewerReport(body []byte) bool {
	reader, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		return false
	}
	defer reader.Close()
	data, err := io.ReadAll(io.LimitReader(reader, maxViewerReportJSONBytes+1))
	if err != nil || len(data) > maxViewerReportJSONBytes {
		return false
	}
	data = bytes.TrimSpace(data)
	return len(data) > 0 && data[0] == '{' && json.Valid(data)
}

func (archive *viewerReports) save(roomID string, body []byte) error {
	archive.mu.Lock()
	defer archive.mu.Unlock()
	if err := os.MkdirAll(archive.directory, 0700); err != nil {
		return err
	}
	if err := archive.makeSpace(int64(len(body))); err != nil {
		return err
	}
	file, err := os.CreateTemp(archive.directory, ".incoming-report-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(body)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return err
	}
	stamp := time.Now().UTC().Format("20060102T150405.000000000Z")
	suffix := strings.TrimPrefix(filepath.Base(file.Name()), ".incoming-report-")
	name := "viewer-" + stamp + "-r" + roomID + "-" + suffix + ".json.gz"
	return os.Rename(file.Name(), filepath.Join(archive.directory, name))
}

func (archive *viewerReports) makeSpace(incomingBytes int64) error {
	if incomingBytes > archive.maxBytes {
		return errors.New("viewer report exceeds archive limit")
	}
	entries, err := os.ReadDir(archive.directory)
	if err != nil {
		return err
	}
	var used int64
	var reports []os.FileInfo
	// ReadDir orders names by timestamp, oldest first. Only manage files in
	// this archive and pending writes left by an interrupted server process.
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			continue
		}
		name := entry.Name()
		if strings.HasPrefix(name, ".incoming-report-") {
			if err := os.Remove(filepath.Join(archive.directory, name)); err != nil && !os.IsNotExist(err) {
				return err
			}
			continue
		}
		if !viewerReportFilename.MatchString(name) {
			continue
		}
		info, err := entry.Info()
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		reports = append(reports, info)
		used += info.Size()
	}
	for len(reports) >= archive.maxFiles || used+incomingBytes > archive.maxBytes {
		oldest := reports[0]
		if err := os.Remove(filepath.Join(archive.directory, oldest.Name())); err != nil && !os.IsNotExist(err) {
			return err
		}
		used -= oldest.Size()
		reports = reports[1:]
	}
	return nil
}
