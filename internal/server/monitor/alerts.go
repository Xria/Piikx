package monitor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/TNTcraftHIM/Piik/internal/diagnostics"
	"github.com/TNTcraftHIM/Piik/internal/server/config"
)

type Delivery struct {
	TimestampMS int64  `json:"timestampMs"`
	Target      string `json:"target"`
	AlertKind   string `json:"alertKind"`
	Status      string `json:"status"`
	Attempts    int    `json:"attempts"`
	LatencyMS   int64  `json:"latencyMs"`
	ErrorClass  string `json:"errorClass,omitempty"`
}

type deliveryWrite struct {
	Delivery
	done chan struct{}
}

type notification struct {
	kind, title, body string
	level, relayType  string
}

type alertTarget struct {
	config.MonitorAlertTarget
	name string
}

type cooldownKey struct {
	room   string
	kind   EventType
	reason string
}

type cooldownWindow struct {
	until time.Time
	timer *time.Timer
	last  Event
	extra int
}

type alertService struct {
	ctx     context.Context
	cancel  context.CancelFunc
	client  *http.Client
	wait    func(context.Context, time.Duration) bool
	targets []alertTarget
	token   string
	results chan deliveryWrite

	mu       sync.Mutex // Serializes cooldown windows and worker admission with stop.
	workers  sync.WaitGroup
	cooldown time.Duration
	windows  map[cooldownKey]*cooldownWindow
}

func newAlertService(options Options) *alertService {
	ctx, cancel := context.WithCancel(context.Background())
	a := &alertService{
		ctx: ctx, cancel: cancel, token: options.AlertRelayToken,
		cooldown: options.AlertCooldown, windows: make(map[cooldownKey]*cooldownWindow),
		results: make(chan deliveryWrite), wait: waitForRetry,
		client: &http.Client{
			Timeout: 5 * time.Second,
			// A configured target is the only destination for this message and its credentials.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
	counts := make(map[string]int)
	for _, target := range options.AlertTargets {
		counts[target.Format]++
		a.targets = append(a.targets, alertTarget{target, fmt.Sprintf("%s#%d", target.Format, counts[target.Format])})
	}
	return a
}

func (a *alertService) stop() {
	a.mu.Lock()
	if a.ctx.Err() != nil {
		a.mu.Unlock()
		return
	}
	a.cancel()
	for _, window := range a.windows {
		window.timer.Stop()
	}
	clear(a.windows)
	a.mu.Unlock()
	go func() {
		a.workers.Wait()
		close(a.results)
	}()
}

func unavailableNotification(at int64) notification {
	return notification{"monitor_unavailable", "监控不可用", "分享监控数据库不可用，事件可能丢失。\n时间：" + beijingTime(at), "timeSensitive", "failure"}
}

// NotifyUnavailable sends without the recorder when the database cannot open.
// The app owns cancellation. Neither SQLite nor a delivery consumer is assumed.
func NotifyUnavailable(options Options) func() {
	a := newAlertService(options)
	message := unavailableNotification(time.Now().UnixMilli())
	for _, target := range a.targets {
		a.workers.Go(func() {
			result := a.deliver(a.ctx, target, message)
			if result.ErrorClass != "" && a.ctx.Err() == nil && options.Logger != nil {
				options.Logger.Warn("Monitor unavailable notification failed", "target", target.name, "error_class", result.ErrorClass)
			}
		})
	}
	return func() {
		a.cancel()
		a.workers.Wait()
	}
}

// observe receives only events accepted into the recorder queue. All network
// requests, waits and delivery results run outside the event writer.
func (a *alertService) observe(event Event) {
	switch event.Type {
	case HostShareFailed, ViewerWatchFailed, ViewerWatchLost:
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.ctx.Err() != nil {
			return
		}
		key := cooldownKey{event.RoomID, event.Type, event.Reason}
		now := time.Now()
		if previous := a.windows[key]; previous != nil {
			if now.Before(previous.until) {
				previous.extra++
				previous.last = event
				return
			}
			previous.timer.Stop()
			a.finishWindow(key, previous)
		}
		a.startLocked(a.ctx, eventNotification(event, 0), nil)
		window := &cooldownWindow{until: now.Add(a.cooldown)}
		a.windows[key] = window
		window.timer = time.AfterFunc(time.Until(window.until), func() {
			a.mu.Lock()
			defer a.mu.Unlock()
			if a.windows[key] == window {
				a.finishWindow(key, window)
			}
		})
	}
}

func (a *alertService) finishWindow(key cooldownKey, window *cooldownWindow) {
	delete(a.windows, key)
	if window.extra > 0 {
		a.startLocked(a.ctx, eventNotification(window.last, window.extra), nil)
	}
}

func (a *alertService) send(message notification) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.startLocked(a.ctx, message, nil)
}

type indexedDelivery struct {
	index  int
	result Delivery
}

func (a *alertService) startLocked(ctx context.Context, message notification, completed chan<- indexedDelivery) {
	if a.ctx.Err() != nil || ctx.Err() != nil {
		return
	}
	for index, target := range a.targets {
		a.workers.Go(func() {
			result := a.deliver(ctx, target, message)
			if result.Attempts > 0 {
				write := deliveryWrite{Delivery: result, done: make(chan struct{})}
				a.results <- write
				<-write.done
			}
			if completed != nil {
				completed <- indexedDelivery{index, result}
			}
		})
	}
}

func (r *Recorder) TestAlert(ctx context.Context) ([]Delivery, error) {
	a := r.alerts
	if a == nil {
		return []Delivery{}, nil
	}
	now := time.Now()
	message := notification{"test", "监控测试", "时间：" + beijingTime(now.UnixMilli()), "active", "info"}
	results := make([]Delivery, len(a.targets))
	completed := make(chan indexedDelivery, len(results))
	pushCtx, cancel := context.WithCancel(a.ctx)
	defer cancel()
	stop := context.AfterFunc(ctx, cancel)
	defer stop()
	a.mu.Lock()
	a.startLocked(pushCtx, message, completed)
	a.mu.Unlock()
	for range results {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-pushCtx.Done():
			return nil, pushCtx.Err()
		case delivery := <-completed:
			results[delivery.index] = delivery.result
		}
	}
	if err := pushCtx.Err(); err != nil {
		return nil, err
	}
	return results, nil
}

func eventNotification(event Event, extra int) notification {
	message := notification{kind: string(event.Type), level: "timeSensitive", relayType: "failure"}
	switch event.Type {
	case HostShareFailed, ViewerWatchFailed, ViewerWatchLost:
		message.title = failureTitle(event.Type)
	case AgoraQuotaLow:
		message.title, message.relayType = "声网额度不足", "warning"
	case AgoraQuotaExhausted:
		message.title = "声网额度已用尽"
	}
	message.body = "时间：" + beijingTime(event.TSMS)
	if event.BudgetSeconds > 0 {
		message.body += fmt.Sprintf("\n本月已用 %.2f / %.2f 标准分钟（%.1f%%）", event.UsedSeconds/60, event.BudgetSeconds/60, 100*event.UsedSeconds/event.BudgetSeconds)
	} else if event.RoomID != "" {
		message.body = failureText(event.Type, event.TSMS, event.RoomID, event.ViewerSeq, event.RoutePolicy, event.Reason,
			strings.Split(event.AttemptedRoutes, ","), event.DurationMS)
	}
	if extra > 0 {
		message.kind, message.level = message.kind+"_summary", "active"
		message.body = fmt.Sprintf("另有 %d 次\n%s", extra, message.body)
	}
	return message
}

func beijingTime(ms int64) string {
	return time.UnixMilli(ms).In(diagnostics.UTC8()).Format("2006-01-02 15:04:05（UTC+8）")
}

func failureTitle(kind EventType) string {
	switch kind {
	case HostShareFailed:
		return "房主开播失败"
	case ViewerWatchLost:
		return "观看中断未恢复"
	default:
		return "观看失败"
	}
}

func failureText(kind EventType, ts int64, room string, viewer int64, policy, reason string, routes []string, duration int64) string {
	var body strings.Builder
	fmt.Fprintf(&body, "时间：%s\n房间 %s", beijingTime(ts), room)
	if kind == HostShareFailed {
		label := map[string]string{
			"capture-denied": "获取画面被拒", "capture-timeout": "获取画面超时",
			"app-missing": "未连接到 App", "app-incompatible": "App 与页面不兼容",
			"app-refused": "App 拒绝了请求", "publish-failed": "发布失败",
		}[reason]
		if label == "" {
			label = "其他原因"
		}
		return body.String() + " · " + label
	}
	fmt.Fprintf(&body, " · 第 %d 位观众", viewer)
	if policy != "" {
		fmt.Fprintf(&body, " · 转发：%s", policy)
	}
	if reason != "" {
		fmt.Fprintf(&body, "\n原因：%s", reason)
	}
	var tried []string
	for _, route := range routes {
		switch route {
		case "direct":
			tried = append(tried, "直连")
		case "relay":
			tried = append(tried, "观众转发")
		case "sfu":
			tried = append(tried, "内置 SFU")
		case "agora":
			tried = append(tried, "声网")
		}
	}
	if len(tried) > 0 {
		fmt.Fprintf(&body, "\n已试：%s", strings.Join(tried, " → "))
	}
	fmt.Fprintf(&body, "\n耗时：%.1f 秒", float64(duration)/1000)
	return body.String()
}

func waitForRetry(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (a *alertService) deliver(ctx context.Context, target alertTarget, message notification) Delivery {
	started := time.Now()
	result := Delivery{Target: target.name, AlertKind: message.kind, Status: "failed"}
	for _, delay := range [...]time.Duration{0, 5 * time.Second, 30 * time.Second, 2 * time.Minute} {
		if delay > 0 && !a.wait(ctx, delay) {
			break
		}
		if ctx.Err() != nil {
			break
		}
		result.Attempts++
		result.ErrorClass = a.attempt(ctx, target, message)
		if result.ErrorClass == "" {
			result.Status = "ok"
			break
		}
	}
	finished := time.Now()
	result.TimestampMS = finished.UnixMilli()
	result.LatencyMS = finished.Sub(started).Milliseconds()
	return result
}

func (a *alertService) attempt(ctx context.Context, target alertTarget, message notification) string {
	payload := map[string]string{"title": message.title, "body": message.body}
	if target.Format == "bark" {
		payload["group"], payload["level"] = "Piik", message.level
	} else {
		payload["type"] = message.relayType
	}
	data, _ := json.Marshal(payload)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, target.URL, bytes.NewReader(data))
	if err != nil {
		return "network"
	}
	request.Header.Set("Content-Type", "application/json; charset=utf-8")
	if target.Format == "relay" {
		request.Header.Set("Authorization", "Bearer "+a.token)
	}
	response, err := a.client.Do(request)
	if err != nil {
		return requestErrorClass(err)
	}
	defer response.Body.Close()
	switch status := response.StatusCode; {
	case status >= 400 && status < 500:
		return "http-4xx"
	case status >= 500 && status < 600:
		return "http-5xx"
	case status < 200 || status >= 300:
		return "invalid-response"
	}
	if target.Format == "bark" {
		const maxResponseBytes = 4096
		body, err := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes+1))
		if err != nil {
			return requestErrorClass(err)
		}
		var payload struct{ Code int }
		if len(body) > maxResponseBytes || json.Unmarshal(body, &payload) != nil || payload.Code != http.StatusOK {
			return "invalid-response"
		}
	}
	return ""
}

func requestErrorClass(err error) string {
	var timeout net.Error
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &timeout) && timeout.Timeout()) {
		return "timeout"
	}
	return "network"
}
