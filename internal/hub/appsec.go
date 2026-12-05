package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pablocolson/k8shark/pkg/api"
)

const (
	appSecKeyEnv        = "K8SHARK_APPSEC_API_KEY"
	appSecHeader        = "X-Crowdsec-Appsec-"
	appSecQueueSize     = 128
	appSecResponseLimit = 1 << 20
)

// AppSecOptions configures the detection-only mirror. An empty URL disables it.
type AppSecOptions struct {
	URL            string
	APIKeyFile     string // alternative to K8SHARK_APPSEC_API_KEY
	Filter         string
	RatePerSecond  int
	MaxConcurrency int
	MaxBodyBytes   int // zero forwards headers only
	Timeout        time.Duration
}

var appSecActions = []string{"allow", "ban", "captcha", "challenge", "other", "error"}
var appSecErrorKinds = []string{"request", "timeout", "transport", "unauthorized", "upstream", "protocol"}

type appSecMirror struct {
	log       *slog.Logger
	opts      AppSecOptions
	target    *url.URL
	key       string
	match     Predicate
	client    *http.Client
	queue     chan *api.Entry
	onVerdict func(*api.Entry, *api.AppSecVerdict)

	mirrored  atomic.Uint64
	dropped   atomic.Uint64
	verdicts  map[string]*atomic.Uint64
	errors    map[string]*atomic.Uint64
	lastError atomic.Pointer[string]
}

func newAppSecMirror(log *slog.Logger, opts AppSecOptions, onVerdict func(*api.Entry, *api.AppSecVerdict)) (*appSecMirror, error) {
	if opts.URL == "" {
		return nil, nil
	}
	u, err := url.Parse(opts.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" ||
		u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return nil, fmt.Errorf("AppSec URL must be an absolute HTTP(S) endpoint without credentials, query, or fragment")
	}
	if u.Path == "" {
		u.Path = "/"
	}
	opts.URL = u.String()
	if opts.Filter == "" {
		opts.Filter = "protocol == http"
	}
	match, err := CompileFilter(opts.Filter)
	if err != nil {
		return nil, fmt.Errorf("AppSec filter: %w", err)
	}
	if opts.RatePerSecond == 0 {
		opts.RatePerSecond = 10
	}
	if opts.MaxConcurrency == 0 {
		opts.MaxConcurrency = 4
	}
	if opts.Timeout == 0 {
		opts.Timeout = 2 * time.Second
	}
	if opts.RatePerSecond < 1 || opts.RatePerSecond > 10000 || opts.MaxConcurrency < 1 ||
		opts.MaxConcurrency > appSecQueueSize || opts.MaxBodyBytes < 0 || opts.Timeout < 0 {
		return nil, fmt.Errorf("AppSec requires rate 1-10000/s, concurrency 1-%d, a nonnegative body cap, and a positive timeout", appSecQueueSize)
	}
	key := os.Getenv(appSecKeyEnv)
	if opts.APIKeyFile != "" {
		raw, err := os.ReadFile(opts.APIKeyFile)
		if err != nil {
			return nil, fmt.Errorf("read AppSec API key file: %w", err)
		}
		key = string(raw)
	}
	key = strings.TrimSpace(key)
	if key == "" || strings.ContainsAny(key, "\r\n") {
		return nil, fmt.Errorf("AppSec requires a single-line API key in %s or --appsec-api-key-file", appSecKeyEnv)
	}
	transport := &http.Transport{
		DisableCompression:     true,
		ForceAttemptHTTP2:      true,
		MaxConnsPerHost:        opts.MaxConcurrency,
		MaxIdleConnsPerHost:    opts.MaxConcurrency,
		IdleConnTimeout:        90 * time.Second,
		MaxResponseHeaderBytes: 64 << 10,
	}
	m := &appSecMirror{
		log: log, opts: opts, target: u, key: key, match: match, onVerdict: onVerdict,
		client: &http.Client{
			Transport: transport, Timeout: opts.Timeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		queue:    make(chan *api.Entry, appSecQueueSize),
		verdicts: make(map[string]*atomic.Uint64, len(appSecActions)),
		errors:   make(map[string]*atomic.Uint64, len(appSecErrorKinds)),
	}
	for _, action := range appSecActions {
		m.verdicts[action] = new(atomic.Uint64)
	}
	for _, kind := range appSecErrorKinds {
		m.errors[kind] = new(atomic.Uint64)
	}
	return m, nil
}

func (m *appSecMirror) enqueue(e *api.Entry) {
	if m == nil || e.Protocol != api.ProtocolHTTP || e.Request.Method == "" || e.Request.Path == "" {
		return
	}
	select {
	case m.queue <- e:
	default:
		m.dropped.Add(1)
	}
}

func (m *appSecMirror) run(ctx context.Context) {
	m.log.Info("AppSec mirror enabled (detection only)", "endpoint", m.opts.URL)
	defer m.client.CloseIdleConnections()
	var workers sync.WaitGroup
	work := make(chan *api.Entry)
	for range m.opts.MaxConcurrency {
		workers.Go(func() {
			for e := range work {
				m.inspect(ctx, e)
			}
		})
	}
	defer func() {
		close(work)
		workers.Wait()
	}()

	// One pacing clock for all workers, reset on dispatch so an idle mirror
	// doesn't build up credit for a burst.
	t := time.NewTimer(0)
	defer t.Stop()
	interval := (time.Second + time.Duration(m.opts.RatePerSecond-1)) / time.Duration(m.opts.RatePerSecond)
	for ctx.Err() == nil {
		var e *api.Entry
		select {
		case <-ctx.Done():
			return
		case e = <-m.queue:
		}
		if !m.match(e) || m.isAppSecCheck(&e.Request) {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		select {
		case <-ctx.Done():
			return
		case work <- e:
			t.Reset(interval)
		}
	}
}

func (m *appSecMirror) isAppSecCheck(req *api.Payload) bool {
	if !strings.EqualFold(req.Host, m.target.Host) || req.Path != m.target.EscapedPath() {
		return false
	}
	var key, ip, uri, verb bool
	for name := range req.Headers {
		switch strings.ToLower(name) {
		case "x-crowdsec-appsec-api-key":
			key = true
		case "x-crowdsec-appsec-ip":
			ip = true
		case "x-crowdsec-appsec-uri":
			uri = true
		case "x-crowdsec-appsec-verb":
			verb = true
		}
	}
	return key && ip && uri && verb
}

func (m *appSecMirror) request(ctx context.Context, e *api.Entry) (*http.Request, error) {
	body := e.Request.Body[:min(len(e.Request.Body), m.opts.MaxBodyBytes)]
	method := http.MethodGet
	if body != "" {
		method = http.MethodPost
	}
	req, err := http.NewRequestWithContext(ctx, method, m.opts.URL, strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	for name, value := range e.Request.Headers {
		req.Header.Set(name, value)
	}
	ua := req.Header.Get("User-Agent")
	for _, value := range req.Header.Values("Connection") {
		for name := range strings.SplitSeq(value, ",") {
			req.Header.Del(strings.TrimSpace(name))
		}
	}
	for name := range req.Header {
		switch strings.ToLower(name) {
		case "host", "content-length", "content-encoding", "connection", "keep-alive", "proxy-connection",
			"proxy-authorization", "proxy-authenticate", "te", "trailer", "transfer-encoding", "upgrade", "expect":
			delete(req.Header, name)
		default:
			if strings.HasPrefix(strings.ToLower(name), strings.ToLower(appSecHeader)) {
				delete(req.Header, name)
			}
		}
	}
	req.Header.Set("User-Agent", ua) // also suppress net/http's default when absent
	if req.Header.Get("Content-Type") == "" && e.Request.ContentType != "" {
		req.Header.Set("Content-Type", e.Request.ContentType)
	}
	req.Header.Set(appSecHeader+"Api-Key", m.key)
	req.Header.Set(appSecHeader+"Ip", e.Source.IP)
	req.Header.Set(appSecHeader+"Uri", e.Request.Path)
	req.Header.Set(appSecHeader+"Host", e.Request.Host)
	req.Header.Set(appSecHeader+"Verb", e.Request.Method)
	req.Header.Set(appSecHeader+"User-Agent", ua)
	if e.Request.HTTP != nil {
		major, minor, ok := http.ParseHTTPVersion(e.Request.HTTP.Version)
		if ok && major < 10 && minor < 10 {
			req.Header.Set(appSecHeader+"Http-Version", fmt.Sprintf("%d%d", major, minor))
		}
	}
	return req, nil
}

func (m *appSecMirror) inspect(ctx context.Context, e *api.Entry) {
	action, status, kind := m.check(ctx, e)
	if ctx.Err() != nil {
		return
	}
	if kind != "" {
		action = "error"
		msg := kind
		if status != 0 {
			msg = fmt.Sprintf("%s (HTTP %d)", kind, status)
		}
		m.lastError.Store(&msg)
		if n := m.errors[kind].Add(1); n == 1 || n%1000 == 0 {
			m.log.Warn("AppSec check failed", "error", msg, "count", n)
		}
	}
	m.verdicts[action].Add(1)
	m.onVerdict(e, &api.AppSecVerdict{Action: action, HTTPStatus: status, CheckedAt: time.Now().UTC()})
}

func (m *appSecMirror) check(ctx context.Context, e *api.Entry) (action string, status int, kind string) {
	if net.ParseIP(e.Source.IP) == nil {
		return "", 0, "request"
	}
	req, err := m.request(ctx, e)
	if err != nil {
		return "", 0, "request"
	}
	m.mirrored.Add(1)
	resp, err := m.client.Do(req)
	if err != nil {
		return "", 0, appSecIOError(err)
	}
	defer func() { _ = resp.Body.Close() }()

	status = resp.StatusCode
	// Drain even error responses, up to a fixed bound, for connection reuse.
	body, err := io.ReadAll(io.LimitReader(resp.Body, appSecResponseLimit+1))
	switch {
	case status == http.StatusUnauthorized:
		return "", status, "unauthorized"
	case status >= 500:
		return "", status, "upstream"
	case err != nil:
		return "", status, appSecIOError(err)
	case len(body) > appSecResponseLimit || status < 200 || status/100 == 3:
		return "", status, "protocol"
	}
	var verdict struct {
		Action string `json:"action"`
	}
	if err := json.Unmarshal(body, &verdict); err != nil || verdict.Action == "" {
		return "", status, "protocol"
	}
	switch verdict.Action {
	case "allow", "ban", "captcha", "challenge":
		return verdict.Action, status, ""
	default:
		return "other", status, ""
	}
}

func appSecIOError(err error) string {
	if timeout, ok := err.(net.Error); ok && timeout.Timeout() {
		return "timeout"
	}
	return "transport"
}

type appSecStatus struct {
	Enabled   bool   `json:"enabled"`
	Endpoint  string `json:"endpoint,omitempty"`
	LastError string `json:"lastError,omitempty"`
	// Counters since hub start (also on /metrics): what was mirrored, what
	// the bounded queue dropped, and verdicts/errors by kind.
	Filter   string            `json:"filter,omitempty"`
	Mirrored uint64            `json:"mirrored"`
	Dropped  uint64            `json:"dropped"`
	Verdicts map[string]uint64 `json:"verdicts,omitempty"`
	Errors   map[string]uint64 `json:"errors,omitempty"`
}

func (m *appSecMirror) status() appSecStatus {
	if m == nil {
		return appSecStatus{}
	}
	st := appSecStatus{Enabled: true, Endpoint: m.opts.URL, Filter: m.opts.Filter,
		Mirrored: m.mirrored.Load(), Dropped: m.dropped.Load(),
		Verdicts: make(map[string]uint64, len(appSecActions)), Errors: make(map[string]uint64, len(appSecErrorKinds))}
	for _, action := range appSecActions {
		st.Verdicts[action] = m.verdicts[action].Load()
	}
	for _, kind := range appSecErrorKinds {
		st.Errors[kind] = m.errors[kind].Load()
	}
	if err := m.lastError.Load(); err != nil {
		st.LastError = *err
	}
	return st
}

func (m *appSecMirror) writeMetrics(b *strings.Builder) {
	if m == nil {
		return
	}
	const prefix = "k8shark_hub_appsec_"
	fmt.Fprintf(b, "# TYPE %[1]smirrored_total counter\n%[1]smirrored_total %[2]d\n", prefix, m.mirrored.Load())
	fmt.Fprintf(b, "# TYPE %[1]sdropped_total counter\n%[1]sdropped_total %[2]d\n", prefix, m.dropped.Load())
	fmt.Fprintf(b, "# TYPE %serrors_total counter\n", prefix)
	for _, kind := range appSecErrorKinds {
		fmt.Fprintf(b, "%serrors_total{kind=%q} %d\n", prefix, kind, m.errors[kind].Load())
	}
	fmt.Fprintf(b, "# TYPE %sverdicts_total counter\n", prefix)
	for _, action := range appSecActions {
		fmt.Fprintf(b, "%sverdicts_total{action=%q} %d\n", prefix, action, m.verdicts[action].Load())
	}
}

func (s *Server) handleAppSec(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, s.appSec.status())
}

func (s *Server) applyAppSecVerdict(e *api.Entry, verdict *api.AppSecVerdict) {
	updated := *e
	updated.AppSec = verdict
	raw, err := s.store.replace(e, &updated)
	if err != nil {
		s.log.Error("cache AppSec verdict", "err", err)
		return
	}
	s.broadcast(&updated, raw)
}
