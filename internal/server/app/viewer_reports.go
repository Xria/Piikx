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
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/TNTcraftHIM/Piik/internal/server/protocol"
	"github.com/TNTcraftHIM/Piik/internal/server/signal"
)

const (
	maxViewerReportBytes     = 1 << 20
	maxViewerReportJSONBytes = 10 << 20
	viewerReportArchiveBytes = 64 << 20
	viewerReportArchiveFiles = 512
	viewerReportStampLayout  = "20060102T150405.000000000Z0700"
)

var utc8 = time.FixedZone("UTC+8", 8*60*60)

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
	if !signaling.AuthorizeViewerReportUpload(token) {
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
	timer := time.NewTimer(10 * time.Second)
	select {
	case archive.slots <- struct{}{}:
		timer.Stop()
		defer func() { <-archive.slots }()
	case <-request.Context().Done():
		timer.Stop()
		return
	case <-timer.C:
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
	grant, ok := signaling.ConsumeViewerReportToken(token)
	if !ok {
		sendJSON(writer, http.StatusUnauthorized, errorBody{"Unauthorized"})
		return
	}
	filename, savedAt, err := archive.save(grant.RoomID, body)
	if err != nil {
		s.logger.Warn("Viewer debug report could not be saved")
		if grant.Manual {
			signaling.FailManualViewerReport(grant, "upload-failed")
		}
		sendJSON(writer, http.StatusServiceUnavailable, errorBody{"Report store unavailable"})
		return
	}
	if grant.Manual {
		signaling.CompleteManualViewerReport(grant, filename, savedAt)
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

func (archive *viewerReports) save(roomID string, body []byte) (filename string, savedAt string, err error) {
	archive.mu.Lock()
	defer archive.mu.Unlock()
	if err := os.MkdirAll(archive.directory, 0700); err != nil {
		return "", "", err
	}
	if err := archive.makeSpace(int64(len(body))); err != nil {
		return "", "", err
	}
	file, err := os.CreateTemp(archive.directory, ".incoming-report-*")
	if err != nil {
		return "", "", err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(body)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return "", "", err
	}
	receivedAt := time.Now().In(utc8)
	stamp := receivedAt.Format(viewerReportStampLayout)
	savedAt = receivedAt.Format("2006-01-02T15:04:05.000Z07:00")
	suffix := strings.TrimPrefix(filepath.Base(file.Name()), ".incoming-report-")
	filename = "viewer-" + stamp + "-r" + roomID + "-" + suffix + ".json.gz"
	if err := os.Rename(file.Name(), filepath.Join(archive.directory, filename)); err != nil {
		return "", "", err
	}
	return filename, savedAt, nil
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
	type report struct {
		info       os.FileInfo
		receivedAt time.Time
	}
	var reports []report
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
		match := protocol.ViewerReportFilenamePattern.FindStringSubmatch(name)
		if match == nil {
			continue
		}
		info, err := entry.Info()
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		receivedAt, _ := time.Parse(viewerReportStampLayout, match[1])
		reports = append(reports, report{info, receivedAt})
		used += info.Size()
	}
	// Compare instants across offsets. Stable sorting retains ReadDir's filename
	// order for equal timestamps and for unparseable timestamps (zero time).
	slices.SortStableFunc(reports, func(a, b report) int {
		return a.receivedAt.Compare(b.receivedAt)
	})
	for len(reports) >= archive.maxFiles || used+incomingBytes > archive.maxBytes {
		oldest := reports[0].info
		if err := os.Remove(filepath.Join(archive.directory, oldest.Name())); err != nil && !os.IsNotExist(err) {
			return err
		}
		used -= oldest.Size()
		reports = reports[1:]
	}
	return nil
}
