package app

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/TNTcraftHIM/Piik/internal/server/agora"
	"github.com/TNTcraftHIM/Piik/internal/server/monitor"
	"github.com/TNTcraftHIM/Piik/internal/server/signal"
)

const (
	monitorAuthPath           = "/api/monitor/auth"
	monitorOverviewPath       = "/api/monitor/overview"
	monitorAgoraQuotaPath     = "/api/monitor/agora-quota"
	monitorSeriesPath         = "/api/monitor/series"
	monitorFailuresPath       = "/api/monitor/failures"
	monitorTestAlertPath      = "/api/monitor/test-alert"
	monitorHealthPath         = "/api/monitor/health"
	monitorHealthOverviewPath = "/api/monitor/health/overview"
	monitorLoginWindow        = 15 * time.Minute
	monitorLoginLimit         = 5
)

func isMonitorPath(path string) bool {
	switch path {
	case monitorAuthPath, monitorOverviewPath, monitorSeriesPath, monitorFailuresPath, monitorTestAlertPath,
		monitorAgoraQuotaPath, monitorHealthPath, monitorHealthOverviewPath:
		return true
	default:
		return false
	}
}

type monitorProbeLimits struct {
	mu   sync.Mutex
	next map[monitor.Probe]int64
}

func (limits *monitorProbeLimits) retryAfter(probe monitor.Probe, now int64) int64 {
	limits.mu.Lock()
	defer limits.mu.Unlock()
	if limits.next == nil {
		limits.next = make(map[monitor.Probe]int64)
	}
	if remaining := limits.next[probe] - now; remaining > 0 {
		return (remaining + 999) / 1000
	}
	limits.next[probe] = now + (10 * time.Second).Milliseconds()
	return 0
}

func (s *Server) handleMonitorHealth(writer http.ResponseWriter, request *http.Request) {
	if !allowMethod(writer, request, http.MethodPost) {
		return
	}
	token := bearerToken(request)
	host := secretMatches(token, s.config.Monitor.ProbeTokenHost)
	external := secretMatches(token, s.config.Monitor.ProbeTokenExternal)
	if token == "" || host == external || len(request.Header.Values("Authorization")) != 1 {
		writer.Header().Set("WWW-Authenticate", "Bearer")
		sendJSON(writer, http.StatusUnauthorized, errorBody{"Unauthorized"})
		return
	}
	probe := monitor.HostProbe
	if external {
		probe = monitor.ExternalProbe
	}
	if retry := s.monitorProbeLimits.retryAfter(probe, s.monitorAccess.now()); retry > 0 {
		writer.Header().Set("Retry-After", strconv.FormatInt(retry, 10))
		sendJSON(writer, http.StatusTooManyRequests, errorBody{"Too many probe requests"})
		return
	}
	recorder := s.monitor.Load()
	if recorder == nil {
		sendJSON(writer, http.StatusServiceUnavailable, errorBody{"Monitor data unavailable"})
		return
	}
	const maxBody = 16 << 10
	body, err := io.ReadAll(io.LimitReader(request.Body, maxBody+1))
	if len(body) > maxBody {
		sendJSON(writer, http.StatusRequestEntityTooLarge, errorBody{"Request body is too large"})
		return
	}
	if err != nil {
		sendJSON(writer, http.StatusBadRequest, errorBody{"Invalid health request"})
		return
	}
	accepted, err := recorder.IngestHealth(request.Context(), probe, body)
	switch {
	case errors.Is(err, monitor.ErrHealthBatch):
		sendJSON(writer, http.StatusBadRequest, errorBody{err.Error()})
	case errors.Is(err, monitor.ErrHealthTime):
		sendJSON(writer, http.StatusUnprocessableEntity, errorBody{err.Error()})
	case err != nil:
		sendJSON(writer, http.StatusServiceUnavailable, errorBody{"Monitor data unavailable"})
	default:
		sendJSON(writer, http.StatusOK, struct {
			AcceptedThrough int64 `json:"acceptedThrough"`
		}{accepted})
	}
}

type monitorAuthFailures struct {
	mu    sync.Mutex
	times []int64
}

func (failures *monitorAuthFailures) check(access *siteAccessGate, password string, valid bool) (int, int64) {
	failures.mu.Lock()
	defer failures.mu.Unlock()
	now := access.now()
	window := monitorLoginWindow.Milliseconds()
	expired := 0
	for expired < len(failures.times) && now-failures.times[expired] >= window {
		expired++
	}
	failures.times = failures.times[:copy(failures.times, failures.times[expired:])]
	if len(failures.times) >= monitorLoginLimit {
		remaining := failures.times[0] + window - now
		return http.StatusTooManyRequests, (remaining + 999) / 1000
	}
	if !valid {
		return http.StatusBadRequest, 0
	}
	if !access.passwordMatches(password) {
		failures.times = append(failures.times, now)
		return http.StatusUnauthorized, 0
	}
	return http.StatusOK, 0
}

type monitorAuthBody struct {
	Authenticated bool `json:"authenticated"`
}

func (s *Server) handleMonitorAuth(writer http.ResponseWriter, request *http.Request, access *siteAccessGate) {
	if request.Method != http.MethodPost && request.Method != http.MethodDelete {
		writer.Header().Set("Allow", "POST, DELETE")
		sendJSON(writer, http.StatusMethodNotAllowed, errorBody{"Method not allowed"})
		return
	}
	if !s.allowedRequestOrigin(request) {
		sendJSON(writer, http.StatusForbidden, errorBody{"Origin not allowed"})
		return
	}
	if request.Method == http.MethodDelete {
		writer.Header().Set("Set-Cookie", access.cookie("", 0))
		sendJSON(writer, http.StatusOK, monitorAuthBody{false})
		return
	}
	password, valid := readAccessPassword(request)
	status, retryAfter := s.monitorAuthFailures.check(access, password, valid)
	switch status {
	case http.StatusOK:
		writer.Header().Set("Set-Cookie", access.createCookie())
		sendJSON(writer, status, monitorAuthBody{true})
	case http.StatusBadRequest:
		sendJSON(writer, status, errorBody{"Invalid monitor access request"})
	case http.StatusUnauthorized:
		sendJSON(writer, status, errorBody{"Unauthorized"})
	case http.StatusTooManyRequests:
		writer.Header().Set("Retry-After", strconv.FormatInt(retryAfter, 10))
		sendJSON(writer, status, errorBody{"Too many monitor access attempts"})
	}
}

type monitorAgoraUsage struct {
	Month         string  `json:"month"`
	UsedSeconds   float64 `json:"usedSeconds"`
	BudgetSeconds float64 `json:"budgetSeconds"`
	Exhausted     bool    `json:"exhausted"`
	Unavailable   bool    `json:"unavailable"`
}

func monitorUsage(usage agora.Snapshot) *monitorAgoraUsage {
	return &monitorAgoraUsage{usage.Month, usage.UsedSeconds, usage.BudgetSeconds, usage.Exhausted, usage.Unavailable}
}

func (s *Server) handleMonitorAgoraQuota(writer http.ResponseWriter, request *http.Request) {
	fallback := s.signalOptions.SfuFallback
	if fallback == nil || fallback.Agora == nil {
		sendJSON(writer, http.StatusServiceUnavailable, errorBody{"Agora metering unavailable"})
		return
	}
	var input struct {
		Month            string `json:"month"`
		RemainingMinutes *int   `json:"remainingMinutes"`
	}
	body, err := readJSONBody(request)
	if err != nil || json.Unmarshal(body, &input) != nil || input.RemainingMinutes == nil {
		sendJSON(writer, http.StatusBadRequest, errorBody{"Invalid quota correction"})
		return
	}
	usage, err := fallback.Agora.CorrectRemaining(input.Month, *input.RemainingMinutes)
	switch {
	case errors.Is(err, agora.ErrInvalidQuota):
		sendJSON(writer, http.StatusBadRequest, errorBody{err.Error()})
	case err != nil:
		sendJSON(writer, http.StatusServiceUnavailable, errorBody{"Could not save Agora quota"})
	default:
		sendJSON(writer, http.StatusOK, monitorUsage(usage))
	}
}

type monitorOverviewBody struct {
	monitor.Overview
	Online signal.OnlineSnapshot `json:"online"`
	Agora  *monitorAgoraUsage    `json:"agora,omitempty"`
}

type monitorTestAlertBody struct {
	Results []monitor.Delivery `json:"results"`
}

func (s *Server) handleMonitor(writer http.ResponseWriter, request *http.Request) {
	path := requestPath(request)
	if path == monitorHealthPath {
		s.handleMonitorHealth(writer, request)
		return
	}
	recorder := s.monitor.Load()
	if recorder == nil {
		notFoundJSON(writer, request)
		return
	}
	access := s.accessForRequest(s.monitorAccess, request)
	if path == monitorAuthPath {
		s.handleMonitorAuth(writer, request, access)
		return
	}
	method := http.MethodGet
	if path == monitorTestAlertPath || path == monitorAgoraQuotaPath {
		method = http.MethodPost
	}
	if !allowMethod(writer, request, method) {
		return
	}
	if !access.isAuthenticated(cookieHeader(request)) {
		sendJSON(writer, http.StatusUnauthorized, errorBody{"Unauthorized"})
		return
	}
	ctx := request.Context()
	if method == http.MethodPost {
		if !s.allowedRequestOrigin(request) {
			sendJSON(writer, http.StatusForbidden, errorBody{"Origin not allowed"})
			return
		}
		if path == monitorAgoraQuotaPath {
			s.handleMonitorAgoraQuota(writer, request)
			return
		}
		results, err := recorder.TestAlert(ctx)
		if err != nil {
			sendJSON(writer, http.StatusServiceUnavailable, errorBody{"Monitor delivery canceled"})
			return
		}
		sendJSON(writer, http.StatusOK, monitorTestAlertBody{Results: results})
		return
	}
	query := request.URL.Query()
	rangeValue := query.Get("range")
	if rangeValue == "" {
		rangeValue = "24h"
	}
	window, err := monitor.ParseRange(rangeValue, time.UnixMilli(access.now()))
	if err != nil {
		sendJSON(writer, http.StatusBadRequest, errorBody{err.Error()})
		return
	}
	var body any
	switch path {
	case monitorOverviewPath:
		var overview monitor.Overview
		overview, err = recorder.Overview(ctx, window)
		if err == nil {
			response := monitorOverviewBody{Overview: overview, Online: s.signaling.Load().OnlineSnapshot()}
			if fallback := s.signalOptions.SfuFallback; fallback != nil && fallback.Agora != nil {
				response.Agora = monitorUsage(fallback.Agora.Usage(""))
			}
			body = response
		}
	case monitorSeriesPath:
		body, err = recorder.Series(ctx, window)
	case monitorHealthOverviewPath:
		body, err = recorder.HealthOverview(ctx, window)
	case monitorFailuresPath:
		limit := 50
		if value := query.Get("limit"); value != "" {
			limit, err = strconv.Atoi(value)
			if err != nil || limit < 1 || limit > 50 {
				sendJSON(writer, http.StatusBadRequest, errorBody{"limit must be an integer from 1 to 50"})
				return
			}
		}
		body, err = recorder.Failures(ctx, window, limit)
	}
	if err != nil {
		sendJSON(writer, http.StatusServiceUnavailable, errorBody{"Monitor data unavailable"})
		return
	}
	sendJSON(writer, http.StatusOK, body)
}
