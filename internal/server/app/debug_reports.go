package app

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/TNTcraftHIM/Piik/internal/diagnostics"
	"github.com/TNTcraftHIM/Piik/internal/server/monitor"
	"github.com/TNTcraftHIM/Piik/internal/server/protocol"
	"github.com/TNTcraftHIM/Piik/internal/server/signal"
)

const (
	maxDebugReportBytes     = 1 << 20
	maxDebugReportJSONBytes = 10 << 20
	debugReportAutoBytes    = 64 << 20
	debugReportAutoFiles    = 512
	debugReportManualBytes  = 32 << 20
	debugReportManualFiles  = 256
	debugReportStampLayout  = "20060102T150405.000000000Z0700"
)

type debugReportClassification struct {
	role string
	mode string
}

// debugReportArchive owns one classified directory and its retention limits.
// Automatic and manual archives rotate independently so a manual upload is
// never evicted by the periodic stream.
type debugReportArchive struct {
	directory string
	role      string
	mode      string
	maxBytes  int64
	maxFiles  int
	slots     chan struct{}
	mu        sync.Mutex
}

type debugReports struct {
	archives map[debugReportClassification]*debugReportArchive
}

func newDebugReports(root string) *debugReports {
	archive := func(role, mode string, maxBytes int64, maxFiles int) *debugReportArchive {
		return &debugReportArchive{
			directory: filepath.Join(root, role, mode),
			role:      role, mode: mode,
			maxBytes: maxBytes, maxFiles: maxFiles,
			slots: make(chan struct{}, 4),
		}
	}
	return &debugReports{archives: map[debugReportClassification]*debugReportArchive{
		{protocol.DebugReportRoleHost, protocol.DebugReportModeAuto}: archive(
			protocol.DebugReportRoleHost, protocol.DebugReportModeAuto, debugReportAutoBytes, debugReportAutoFiles),
		{protocol.DebugReportRoleHost, protocol.DebugReportModeManual}: archive(
			protocol.DebugReportRoleHost, protocol.DebugReportModeManual, debugReportManualBytes, debugReportManualFiles),
		{protocol.DebugReportRoleViewer, protocol.DebugReportModeAuto}: archive(
			protocol.DebugReportRoleViewer, protocol.DebugReportModeAuto, debugReportAutoBytes, debugReportAutoFiles),
		{protocol.DebugReportRoleViewer, protocol.DebugReportModeManual}: archive(
			protocol.DebugReportRoleViewer, protocol.DebugReportModeManual, debugReportManualBytes, debugReportManualFiles),
	}}
}

func (reports *debugReports) archive(role string, manual bool) *debugReportArchive {
	mode := protocol.DebugReportModeAuto
	if manual {
		mode = protocol.DebugReportModeManual
	}
	return reports.archives[debugReportClassification{role: role, mode: mode}]
}

// debugReportReceipt is the manual self-upload response so the page can show
// the Server filename to the person who uploaded it.
type debugReportReceipt struct {
	Role     string `json:"role"`
	Mode     string `json:"mode"`
	Filename string `json:"filename"`
	SavedAt  string `json:"savedAt"`
}

// handleDebugReport stores one authenticated session diagnostic. The token
// grant decides the archive role and mode; the request cannot choose either.
func (s *Server) handleDebugReport(writer http.ResponseWriter, request *http.Request, signaling *signal.Server, legacyViewerOnly bool) {
	noStoreJSON(writer)
	if !allowMethod(writer, request, http.MethodPost) {
		return
	}
	if !s.allowedRequestOrigin(request) {
		sendJSON(writer, http.StatusForbidden, errorBody{"Origin not allowed"})
		return
	}
	token := bearerToken(request)
	role, authorized := signaling.AuthorizeDebugReportUpload(token)
	if !authorized || (legacyViewerOnly && role != protocol.DebugReportRoleViewer) {
		sendJSON(writer, http.StatusUnauthorized, errorBody{"Unauthorized"})
		return
	}
	if request.Header.Get("Content-Type") != "application/gzip" {
		sendJSON(writer, http.StatusUnsupportedMediaType, errorBody{"Expected a gzip report"})
		return
	}
	if request.ContentLength > maxDebugReportBytes {
		sendJSON(writer, http.StatusRequestEntityTooLarge, errorBody{"Report too large"})
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(writer, request.Body, maxDebugReportBytes))
	var limit *http.MaxBytesError
	if errors.As(err, &limit) {
		sendJSON(writer, http.StatusRequestEntityTooLarge, errorBody{"Report too large"})
		return
	}
	if err != nil || !validDebugReport(body) {
		sendJSON(writer, http.StatusBadRequest, errorBody{"Invalid report"})
		return
	}
	grant, ok := signaling.ConsumeDebugReportToken(token)
	if !ok {
		sendJSON(writer, http.StatusUnauthorized, errorBody{"Unauthorized"})
		return
	}
	if legacyViewerOnly && grant.Role != protocol.DebugReportRoleViewer {
		sendJSON(writer, http.StatusUnauthorized, errorBody{"Unauthorized"})
		return
	}
	archive := s.debugReports.archive(grant.Role, grant.Manual)
	if archive == nil {
		sendJSON(writer, http.StatusServiceUnavailable, errorBody{"Report store unavailable"})
		return
	}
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
	filename, savedAt, err := archive.save(grant.RoomID, body)
	if err != nil {
		s.logger.Warn("Debug report could not be saved")
		if grant.RequestID != "" {
			signaling.FailManualDebugReport(grant, "upload-failed")
		}
		sendJSON(writer, http.StatusServiceUnavailable, errorBody{"Report store unavailable"})
		return
	}
	if recorder := s.monitor.Load(); recorder != nil {
		recorder.Record(monitor.Event{Type: monitor.DebugReportSaved, TSMS: time.Now().UnixMilli(),
			RoomID: grant.RoomID, ReportFilename: filename, Reason: archive.role + "-" + archive.mode, ReportFor: grant.ReportFor,
			ShareSeq: grant.ReportFor.ShareSeq, ViewerSeq: grant.ReportFor.ViewerSeq})
	}
	if grant.RequestID != "" {
		// Host-requested Viewer uploads still answer through the room control
		// channel; older Viewers expect the legacy 204 response.
		signaling.CompleteManualDebugReport(grant, filename, savedAt)
		writer.WriteHeader(http.StatusNoContent)
		return
	}
	if grant.Receipt {
		sendJSON(writer, http.StatusOK, debugReportReceipt{
			Role: grant.Role, Mode: protocol.DebugReportModeManual, Filename: filename, SavedAt: savedAt,
		})
		return
	}
	writer.WriteHeader(http.StatusNoContent)
}

func validDebugReport(body []byte) bool {
	reader, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		return false
	}
	defer reader.Close()
	data, err := io.ReadAll(io.LimitReader(reader, maxDebugReportJSONBytes+1))
	if err != nil || len(data) > maxDebugReportJSONBytes {
		return false
	}
	data = bytes.TrimSpace(data)
	return len(data) > 0 && data[0] == '{' && json.Valid(data)
}

func (archive *debugReportArchive) save(roomID string, body []byte) (filename string, savedAt string, err error) {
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
	receivedAt := time.Now().In(diagnostics.UTC8())
	stamp := receivedAt.Format(debugReportStampLayout)
	savedAt = receivedAt.Format("2006-01-02T15:04:05.000Z07:00")
	suffix := strings.TrimPrefix(filepath.Base(file.Name()), ".incoming-report-")
	filename = fmt.Sprintf("%s-%s-%s-r%s-%s.json.gz", archive.role, archive.mode, stamp, roomID, suffix)
	if err := os.Rename(file.Name(), filepath.Join(archive.directory, filename)); err != nil {
		return "", "", err
	}
	return filename, savedAt, nil
}

func (archive *debugReportArchive) makeSpace(incomingBytes int64) error {
	if incomingBytes > archive.maxBytes {
		return errors.New("debug report exceeds archive limit")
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
		match := protocol.DebugReportFilenamePattern.FindStringSubmatch(name)
		if match == nil || match[1] != archive.role || match[2] != archive.mode {
			continue
		}
		info, err := entry.Info()
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		receivedAt, _ := time.Parse(debugReportStampLayout, match[3])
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
