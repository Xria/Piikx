package app

import (
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/TNTcraftHIM/Piik/internal/server/monitor"
	"github.com/TNTcraftHIM/Piik/internal/server/signal"
)

const (
	monitorAuthPath      = "/api/monitor/auth"
	monitorOverviewPath  = "/api/monitor/overview"
	monitorSeriesPath    = "/api/monitor/series"
	monitorFailuresPath  = "/api/monitor/failures"
	monitorTestAlertPath = "/api/monitor/test-alert"
	monitorLoginWindow   = 15 * time.Minute
	monitorLoginLimit    = 5
)

func isMonitorPath(path string) bool {
	switch path {
	case monitorAuthPath, monitorOverviewPath, monitorSeriesPath, monitorFailuresPath, monitorTestAlertPath:
		return true
	default:
		return false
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

type monitorOverviewBody struct {
	monitor.Overview
	Online signal.OnlineSnapshot `json:"online"`
	Agora  *monitorAgoraUsage    `json:"agora,omitempty"`
}

type monitorTestAlertBody struct {
	Results []monitor.Delivery `json:"results"`
}

func (s *Server) handleMonitor(writer http.ResponseWriter, request *http.Request) {
	recorder := s.monitor.Load()
	if recorder == nil {
		notFoundJSON(writer, request)
		return
	}
	path := requestPath(request)
	access := s.accessForRequest(s.monitorAccess, request)
	if path == monitorAuthPath {
		s.handleMonitorAuth(writer, request, access)
		return
	}
	method := http.MethodGet
	if path == monitorTestAlertPath {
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
	if path == monitorTestAlertPath {
		if !s.allowedRequestOrigin(request) {
			sendJSON(writer, http.StatusForbidden, errorBody{"Origin not allowed"})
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
				usage := fallback.Agora.Usage("")
				response.Agora = &monitorAgoraUsage{usage.Month, usage.UsedSeconds, usage.BudgetSeconds, usage.Exhausted, usage.Unavailable}
			}
			body = response
		}
	case monitorSeriesPath:
		body, err = recorder.Series(ctx, window)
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
