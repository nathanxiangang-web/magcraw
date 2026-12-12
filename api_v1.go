package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// v1 是对外调用的稳定接口层。面板与 v1 共享密钥和限流配额。
const (
	maxSyncWaitSeconds = 120
	maxSyncLimit       = 5
	jobHistorySize     = 20
)

// startJob 创建并启动任务；返回 (nil, runningID) 表示已有任务在跑。
func (s *server) startJob(keywords []string, hot, limit int, detail bool) (*Job, string) {
	s.jobMu.Lock()
	if s.current != nil && s.current.isRunning() {
		id := s.current.ID
		s.jobMu.Unlock()
		return nil, id
	}
	j := newJob(keywords, hot, limit, detail)
	s.current = j
	if s.jobs == nil {
		s.jobs = make(map[string]*Job)
	}
	s.jobs[j.ID] = j
	s.jobOrder = append(s.jobOrder, j.ID)
	for len(s.jobOrder) > jobHistorySize {
		delete(s.jobs, s.jobOrder[0])
		s.jobOrder = s.jobOrder[1:]
	}
	s.jobMu.Unlock()

	go s.runJob(j)
	return j, ""
}

func (s *server) runJob(j *Job) {
	emit := func(event string, data any) { s.hub.broadcast(j.ID, event, data) }
	state := s.crawl.run(j, emit)
	persistJob(j, s.dataDir)
	// Publish terminal events before allowing the next job to take over the panel.
	s.jobMu.Lock()
	defer s.jobMu.Unlock()
	j.finish(state)
	st := j.snapshotStatus()
	emit("status", st)
	emit("done", st.donePayload())
}

func (s *server) jobByID(id string) *Job {
	s.jobMu.Lock()
	defer s.jobMu.Unlock()
	if j := s.jobs[id]; j != nil {
		return j
	}
	if s.current != nil && s.current.ID == id {
		return s.current
	}
	return nil
}

// ---- CORS / 鉴权 / 限流 ----

type apiV1 struct {
	s       *server
	key     string
	origins []string
	rl      *rateLimiter
}

func newAPIV1(s *server) *apiV1 {
	a := &apiV1{s: s, key: strings.TrimSpace(os.Getenv("CI_API_KEY"))}
	if raw := strings.TrimSpace(os.Getenv("CI_CORS_ORIGINS")); raw != "" {
		for _, o := range strings.Split(raw, ",") {
			if o = strings.TrimSpace(o); o != "" {
				a.origins = append(a.origins, o)
			}
		}
	}
	perMin := 60
	if v := strings.TrimSpace(os.Getenv("CI_RATE_LIMIT")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			perMin = n
		}
	}
	if perMin > 0 {
		a.rl = newRateLimiter(perMin, time.Minute)
	}
	return a
}

func (a *apiV1) routes(mux *http.ServeMux) {
	g := a.guard
	mux.HandleFunc("GET /api/v1/health", g(a.handleHealth))
	mux.HandleFunc("GET /api/v1/openapi.json", g(a.handleOpenAPI))
	mux.HandleFunc("POST /api/v1/jobs", g(a.handleCreateJob))
	mux.HandleFunc("GET /api/v1/jobs/{id}", g(a.handleJobStatus))
	mux.HandleFunc("GET /api/v1/jobs/{id}/results", g(a.handleJobResults))
	mux.HandleFunc("GET /api/v1/jobs/{id}/events", g(a.handleJobEvents))
	mux.HandleFunc("POST /api/v1/jobs/{id}/stop", g(a.handleStopJob))
	mux.HandleFunc("GET /api/v1/search", g(a.handleSyncSearch))
	mux.HandleFunc("GET /api/v1/hot", g(a.handleHot))
}

func (a *apiV1) guard(next http.HandlerFunc) http.HandlerFunc {
	return a.protect(next, false, true)
}

// Basic authentication on the panel also works with native EventSource and download links.
// Programmatic callers can keep using the two API key headers.
func (a *apiV1) protect(next http.HandlerFunc, panel, limited bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if a.key != "" && !a.authorized(r) {
			user, pass, ok := r.BasicAuth()
			if !panel || !ok || user != "magcraw" || !a.validKey(pass) {
				if panel {
					w.Header().Set("WWW-Authenticate", `Basic realm="magcraw", charset="UTF-8"`)
				}
				writeJSONError(w, http.StatusUnauthorized, "unauthorized", "")
				return
			}
		}
		// Browsers attach cached Basic credentials to same-host requests automatically.
		if panel && r.Method == http.MethodPost && r.Header.Get("Origin") != "" {
			origin, err := url.Parse(r.Header.Get("Origin"))
			if err != nil || !strings.EqualFold(origin.Host, r.Host) {
				writeJSONError(w, http.StatusForbidden, "bad_origin", "")
				return
			}
		}
		if limited && a.rl != nil && !a.rl.allow(clientIP(r)) {
			writeJSONError(w, http.StatusTooManyRequests, "rate_limited", "")
			return
		}
		next(w, r)
	}
}

func (a *apiV1) applyCORS(w http.ResponseWriter, r *http.Request) {
	origin := r.Header.Get("Origin")
	if len(a.origins) > 0 {
		w.Header().Add("Vary", "Origin")
	}
	switch {
	case len(a.origins) == 0 || contains(a.origins, "*"):
		w.Header().Set("Access-Control-Allow-Origin", "*")
	case origin != "" && contains(a.origins, origin):
		w.Header().Set("Access-Control-Allow-Origin", origin)
	}
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type, X-API-Key, Authorization")
	w.Header().Set("Access-Control-Max-Age", "600")
	w.Header().Set("X-API-Version", "v1")
}

func (a *apiV1) validKey(key string) bool {
	return subtle.ConstantTimeCompare([]byte(key), []byte(a.key)) == 1
}

func (a *apiV1) authorized(r *http.Request) bool {
	if a.validKey(strings.TrimSpace(r.Header.Get("X-API-Key"))) {
		return true
	}
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		return a.validKey(strings.TrimSpace(strings.TrimPrefix(h, "Bearer ")))
	}
	return false
}

func contains(list []string, v string) bool {
	for _, it := range list {
		if it == v {
			return true
		}
	}
	return false
}

func clientIP(r *http.Request) string {
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

type rateLimiter struct {
	mu        sync.Mutex
	hits      map[string][]time.Time
	limit     int
	window    time.Duration
	nextSweep time.Time
}

func newRateLimiter(limit int, window time.Duration) *rateLimiter {
	return &rateLimiter{hits: make(map[string][]time.Time), limit: limit, window: window}
}

func (l *rateLimiter) allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.allowAt(key, time.Now())
}

// Timestamps are ordered. Evict stale clients at most once per window,
// instead of scanning every IP on each request once the map grows.
func (l *rateLimiter) allowAt(key string, now time.Time) bool {
	cut := now.Add(-l.window)
	if !now.Before(l.nextSweep) {
		for k, times := range l.hits {
			if len(times) == 0 || !times[len(times)-1].After(cut) {
				delete(l.hits, k)
			}
		}
		l.nextSweep = now.Add(l.window)
	}
	hits := l.hits[key]
	for len(hits) > 0 && !hits[0].After(cut) {
		hits = hits[1:]
	}
	if len(hits) >= l.limit {
		return false
	}
	l.hits[key] = append(hits, now)
	return true
}

// ---- handlers ----

type v1JobResponse struct {
	JobID       string   `json:"job_id"`
	State       string   `json:"state"`
	Stage       string   `json:"stage"`
	Keyword     string   `json:"keyword"`
	Done        int      `json:"done"`
	Total       int      `json:"total"`
	Count       int      `json:"count"`
	Note        string   `json:"note"`
	HotKeywords []string `json:"hot_keywords,omitempty"`
	CreatedAt   string   `json:"created_at"`
	ResultsURL  string   `json:"results_url"`
	PollURL     string   `json:"poll_url"`
}

type v1SearchResponse struct {
	Error string `json:"error,omitempty"`
	Note  string `json:"note,omitempty"`
	JobID string `json:"job_id"`
	State string `json:"state"`
	Count int    `json:"count"`
	Items []Item `json:"items"`
}

func (a *apiV1) handleHealth(w http.ResponseWriter, r *http.Request) {
	a.s.jobMu.Lock()
	running := a.s.current != nil && a.s.current.isRunning()
	a.s.jobMu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"api":           "v1",
		"job_running":   running,
		"auth_required": a.key != "",
	})
}

func (a *apiV1) handleCreateJob(w http.ResponseWriter, r *http.Request) {
	req, errCode := parseJobRequest(r)
	if errCode != "" {
		writeJSONError(w, http.StatusBadRequest, errCode, "")
		return
	}
	j, runningID := a.s.startJob(req.Keywords, req.Hot, req.Limit, *req.Detail)
	if j == nil {
		writeJSONError(w, http.StatusConflict, "job_running", runningID)
		return
	}
	writeJSON(w, http.StatusAccepted, a.jobStatus(j))
}

func (a *apiV1) handleStopJob(w http.ResponseWriter, r *http.Request) {
	j := a.s.jobByID(r.PathValue("id"))
	if j == nil {
		writeJSONError(w, http.StatusNotFound, "job_not_found", "")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"stopped": j.requestStop()})
}

func (a *apiV1) handleJobStatus(w http.ResponseWriter, r *http.Request) {
	j := a.s.jobByID(r.PathValue("id"))
	if j == nil {
		writeJSONError(w, http.StatusNotFound, "job_not_found", "")
		return
	}
	writeJSON(w, http.StatusOK, a.jobStatus(j))
}

func (a *apiV1) handleJobResults(w http.ResponseWriter, r *http.Request) {
	j := a.s.jobByID(r.PathValue("id"))
	if j == nil {
		writeJSONError(w, http.StatusNotFound, "job_not_found", "")
		return
	}
	writeJSON(w, http.StatusOK, j.results())
}

func (j *Job) results() v1SearchResponse {
	j.mu.Lock()
	defer j.mu.Unlock()
	return v1SearchResponse{JobID: j.ID, State: j.state, Count: len(j.items), Items: append([]Item{}, j.items...), Note: j.note}
}

func (a *apiV1) handleJobEvents(w http.ResponseWriter, r *http.Request) {
	j := a.s.jobByID(r.PathValue("id"))
	if j == nil {
		writeJSONError(w, http.StatusNotFound, "job_not_found", "")
		return
	}
	a.s.streamEvents(w, r, j)
}

func (a *apiV1) handleSyncSearch(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		writeJSONError(w, http.StatusBadRequest, "no_keywords", "")
		return
	}
	limit := intQuery(r, "limit", 2, 1, maxSyncLimit)
	wait := intQuery(r, "wait", 45, 5, maxSyncWaitSeconds)

	j, runningID := a.s.startJob([]string{q}, 0, limit, true)
	if j == nil {
		writeJSONError(w, http.StatusConflict, "job_running", runningID)
		return
	}
	if !waitForJob(r.Context(), j, time.Duration(wait)*time.Second) {
		return
	}
	result := j.results()
	code, resultError := syncStatus(result.State)
	result.Error = resultError
	writeJSON(w, code, result)
}

func (a *apiV1) handleHot(w http.ResponseWriter, r *http.Request) {
	n := intQuery(r, "n", 10, 1, 50)
	wait := intQuery(r, "wait", 45, 5, maxSyncWaitSeconds)

	j, runningID := a.s.startJob(nil, n, 1, false)
	if j == nil {
		writeJSONError(w, http.StatusConflict, "job_running", runningID)
		return
	}
	if !waitForJob(r.Context(), j, time.Duration(wait)*time.Second) {
		return
	}
	st := j.snapshotStatus()
	words := j.snapshotHot()
	code, errCode := syncStatus(st.State)
	response := map[string]any{"job_id": j.ID, "state": st.State, "count": len(words), "keywords": words}
	if errCode != "" {
		response["error"] = errCode
	}
	if st.Note != "" {
		response["note"] = st.Note
	}
	writeJSON(w, code, response)
}

// A client timeout only ends the wait. The job remains available by ID.
func waitForJob(ctx context.Context, j *Job, wait time.Duration) bool {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-j.complete:
	case <-timer.C:
	}
	return ctx.Err() == nil
}

func syncStatus(state string) (int, string) {
	switch state {
	case "running":
		return http.StatusGatewayTimeout, "timeout"
	case "error":
		return http.StatusBadGateway, "upstream_error"
	default:
		return http.StatusOK, ""
	}
}

func (a *apiV1) jobStatus(j *Job) v1JobResponse {
	st := j.snapshotStatus()
	base := "/api/v1/jobs/" + j.ID
	return v1JobResponse{
		JobID:       j.ID,
		State:       st.State,
		Stage:       st.Stage,
		Keyword:     st.Keyword,
		Done:        st.Done,
		Total:       st.Total,
		Count:       st.Done,
		Note:        st.Note,
		HotKeywords: j.snapshotHot(),
		CreatedAt:   j.createdAt(),
		ResultsURL:  base + "/results",
		PollURL:     base,
	}
}

func parseJobRequest(r *http.Request) (jobRequest, string) {
	var req jobRequest
	const maxBody = 1 << 20
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil || len(body) > maxBody || json.Unmarshal(body, &req) != nil {
		return req, "bad_request"
	}
	keywords := make([]string, 0, len(req.Keywords))
	seen := make(map[string]bool, len(req.Keywords))
	for _, k := range req.Keywords {
		if k = strings.TrimSpace(k); k != "" && !seen[k] {
			seen[k] = true
			keywords = append(keywords, k)
		}
	}
	if len(keywords) == 0 && req.Hot == 0 {
		return req, "no_keywords"
	}
	if req.Limit < 1 || req.Limit > 24 {
		return req, "bad_limit"
	}
	if req.Hot < 0 || req.Hot > 50 {
		return req, "bad_hot"
	}
	if req.Detail != nil && !*req.Detail && len(keywords) > 0 {
		return req, "bad_detail"
	}
	req.Keywords = keywords
	if req.Detail == nil {
		t := true
		req.Detail = &t
	}
	return req, ""
}

func intQuery(r *http.Request, key string, def, min, max int) int {
	v := strings.TrimSpace(r.URL.Query().Get(key))
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return def
	}
	if n < min {
		return min
	}
	if n > max {
		return max
	}
	return n
}

// handleOpenAPI 给对接方一份机器可读的接口描述（精简版）。
func (a *apiV1) handleOpenAPI(w http.ResponseWriter, r *http.Request) {
	items := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"keyword":   map[string]any{"type": "string"},
			"page":      map[string]any{"type": "string"},
			"title":     map[string]any{"type": "string"},
			"filename":  map[string]any{"type": "string"},
			"list_size": map[string]any{"type": "string"},
			"size":      map[string]any{"type": "string"},
			"date":      map[string]any{"type": "string"},
			"btih":      map[string]any{"type": "string"},
			"magnet":    map[string]any{"type": "string", "description": "完整 magnet 链接"},
		},
	}
	id := []map[string]any{{"name": "id", "in": "path", "required": true, "schema": map[string]any{"type": "string"}}}
	ok := map[string]any{"200": map[string]any{"description": "OK"}}
	syncResponses := map[string]any{
		"200": map[string]any{"description": "OK"},
		"409": map[string]any{"description": "任务已在运行"},
		"502": map[string]any{"description": "上游错误"},
		"504": map[string]any{"description": "等待超时，返回 job_id 与已有结果"},
	}
	security := []map[string][]string{}
	if a.key != "" {
		security = []map[string][]string{{"ApiKeyAuth": {}}, {"BearerAuth": {}}}
	}
	params := []map[string]any{{"name": "q", "in": "query", "required": true, "schema": map[string]any{"type": "string"}}}
	writeJSON(w, http.StatusOK, map[string]any{
		"openapi": "3.0.3",
		"info": map[string]any{
			"title":       "magnet-crawler API",
			"version":     "v1",
			"description": fmt.Sprintf("仅 .mp4、单种子 >100MB、剔除广告。串行抓取，每次请求前等待 %s–%s，限流时延长。", a.s.crawl.minDelay, a.s.crawl.maxDelay),
		},
		"servers": []map[string]any{{"url": "/"}},
		"components": map[string]any{
			"securitySchemes": map[string]any{
				"BearerAuth": map[string]any{"type": "http", "scheme": "bearer"},
				"ApiKeyAuth": map[string]any{"type": "apiKey", "in": "header", "name": "X-API-Key"},
			},
			"schemas": map[string]any{"Item": items},
		},
		"security": security,
		"paths": map[string]any{
			"/api/v1/health": map[string]any{"get": map[string]any{"summary": "健康检查", "responses": ok}},
			"/api/v1/jobs": map[string]any{"post": map[string]any{
				"summary": "创建抓取任务（异步）",
				"requestBody": map[string]any{"required": true, "content": map[string]any{"application/json": map[string]any{
					"schema": map[string]any{"type": "object", "required": []string{"limit"}, "properties": map[string]any{
						"keywords": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
						"hot":      map[string]any{"type": "integer", "minimum": 0, "maximum": 50},
						"limit":    map[string]any{"type": "integer", "minimum": 1, "maximum": 24},
						"detail":   map[string]any{"type": "boolean", "default": true, "description": "false 仅适用于只取热榜关键词"},
					}},
				}}},
				"responses": map[string]any{"202": map[string]any{"description": "任务已创建"}, "409": map[string]any{"description": "已有任务在跑"}},
			}},
			"/api/v1/jobs/{id}": map[string]any{"get": map[string]any{"summary": "查询任务状态（轮询）", "parameters": id, "responses": ok}},
			"/api/v1/jobs/{id}/results": map[string]any{"get": map[string]any{"parameters": id, "summary": "取任务结果", "responses": map[string]any{
				"200": map[string]any{"description": "OK", "content": map[string]any{"application/json": map[string]any{
					"schema": map[string]any{"type": "object", "properties": map[string]any{
						"job_id": map[string]any{"type": "string"},
						"state":  map[string]any{"type": "string"},
						"count":  map[string]any{"type": "integer"},
						"items":  map[string]any{"type": "array", "items": map[string]any{"$ref": "#/components/schemas/Item"}},
					}},
				}}},
			}}},
			"/api/v1/jobs/{id}/events": map[string]any{"get": map[string]any{"summary": "SSE 实时事件", "parameters": id, "responses": ok}},
			"/api/v1/jobs/{id}/stop":   map[string]any{"post": map[string]any{"summary": "停止任务", "parameters": id, "responses": ok}},
			"/api/v1/search": map[string]any{"get": map[string]any{
				"summary":   "同步抓取（最长 120 秒，limit ≤ 5）",
				"responses": syncResponses,
				"parameters": append(params,
					map[string]any{"name": "limit", "in": "query", "schema": map[string]any{"type": "integer", "default": 2, "minimum": 1, "maximum": 5}},
					map[string]any{"name": "wait", "in": "query", "schema": map[string]any{"type": "integer", "default": 45, "minimum": 5, "maximum": 120}},
				),
			}},
			"/api/v1/hot": map[string]any{"get": map[string]any{"summary": "热榜关键词", "responses": syncResponses, "parameters": []map[string]any{
				{"name": "n", "in": "query", "schema": map[string]any{"type": "integer", "default": 10, "minimum": 1, "maximum": 50}},
				{"name": "wait", "in": "query", "schema": map[string]any{"type": "integer", "default": 45, "minimum": 5, "maximum": 120}},
			}}},
		},
	})
}
