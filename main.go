package main

import (
	"context"
	_ "embed"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"
)

//go:embed web/index.html
var indexHTML []byte

//go:embed web/app.js
var appJS []byte

//go:embed web/styles.css
var stylesCSS []byte

type eventFrame struct {
	body  []byte
	final bool
}

type hub struct {
	mu   sync.Mutex
	subs map[chan eventFrame]string // empty ID follows the panel's current job
}

func newHub() *hub {
	return &hub{subs: make(map[chan eventFrame]string)}
}

func (h *hub) subscribe(id string) chan eventFrame {
	ch := make(chan eventFrame, 64)
	h.mu.Lock()
	h.subs[ch] = id
	h.mu.Unlock()
	return ch
}

func (h *hub) unsubscribe(ch chan eventFrame) {
	h.mu.Lock()
	delete(h.subs, ch)
	h.mu.Unlock()
}

func frameFor(event string, data any) []byte {
	payload, err := json.Marshal(data)
	if err != nil {
		return nil
	}
	return []byte(fmt.Sprintf("event: %s\ndata: %s\n\n", event, payload))
}

func (h *hub) broadcast(id, event string, data any) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.subs) == 0 {
		return
	}
	frame := eventFrame{body: frameFor(event, data), final: event == "done"}
	for ch, filter := range h.subs {
		if filter != "" && filter != id {
			continue
		}
		select {
		case ch <- frame:
		default:
			// A slow client must reconnect for a fresh snapshot rather than silently lose events.
			delete(h.subs, ch)
			close(ch)
		}
	}
}

type server struct {
	hub     *hub
	crawl   *crawler
	api     *apiV1
	dataDir string

	jobMu    sync.Mutex
	current  *Job
	jobs     map[string]*Job
	jobOrder []string
}

func (s *server) routes() http.Handler {
	mux := http.NewServeMux()
	asset := func(h http.HandlerFunc) http.HandlerFunc { return s.api.protect(h, true, false) }
	panel := func(h http.HandlerFunc) http.HandlerFunc { return s.api.protect(h, true, true) }
	mux.HandleFunc("GET /{$}", asset(s.handleIndex))
	mux.HandleFunc("GET /app.js", asset(s.handleAppJS))
	mux.HandleFunc("GET /styles.css", asset(s.handleStylesCSS))
	mux.HandleFunc("POST /api/job", panel(s.handleCreateJob))
	mux.HandleFunc("POST /api/job/{id}/stop", panel(s.handleStopJob))
	mux.HandleFunc("GET /api/events", panel(s.handleEvents))
	mux.HandleFunc("GET /api/items", panel(s.handleItems))
	mux.HandleFunc("GET /api/export", panel(s.handleExport))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })
	s.api.routes(mux)
	// 预检请求不进入 ServeMux：Go 1.22 的 "GET /path" 模式对 OPTIONS 会直接 405。
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/v1/") {
			s.api.applyCORS(w, r)
			if r.Method == http.MethodOptions {
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		mux.ServeHTTP(w, r)
	})
}

func (s *server) handleIndex(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(indexHTML)
}

func (s *server) handleAppJS(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	_, _ = w.Write(appJS)
}

func (s *server) handleStylesCSS(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/css; charset=utf-8")
	_, _ = w.Write(stylesCSS)
}

type jobRequest struct {
	Keywords []string `json:"keywords"`
	Hot      int      `json:"hot"`
	Limit    int      `json:"limit"`
	Detail   *bool    `json:"detail"`
}

type errorResponse struct {
	Error string `json:"error"`
	JobID string `json:"job_id,omitempty"`
}

type itemsResponse struct {
	JobID string `json:"job_id"`
	Items []Item `json:"items"`
}

func (s *server) handleCreateJob(w http.ResponseWriter, r *http.Request) {
	req, errCode := parseJobRequest(r)
	if errCode != "" {
		writeJSONError(w, http.StatusBadRequest, errCode, "")
		return
	}
	j, runningID := s.startJob(req.Keywords, req.Hot, req.Limit, *req.Detail)
	if j == nil {
		writeJSONError(w, http.StatusConflict, "job_running", runningID)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]string{"job_id": j.ID})
}

func (s *server) handleStopJob(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	s.jobMu.Lock()
	j := s.current
	s.jobMu.Unlock()

	stopped := j != nil && j.ID == id && j.requestStop()
	writeJSON(w, http.StatusOK, map[string]bool{"stopped": stopped})
}

func (s *server) handleEvents(w http.ResponseWriter, r *http.Request) {
	s.streamEvents(w, r, nil)
}

func (st statusPayload) donePayload() donePayload {
	return donePayload{JobID: st.JobID, Count: st.Done, Total: st.Total, State: st.State}
}

func (s *server) streamEvents(w http.ResponseWriter, r *http.Request, job *Job) {
	if _, ok := w.(http.Flusher); !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache, no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	rc := http.NewResponseController(w)
	send := func(frame []byte) bool {
		_ = rc.SetWriteDeadline(time.Now().Add(10 * time.Second))
		_, err := w.Write(frame)
		ok := err == nil && rc.Flush() == nil
		_ = rc.SetWriteDeadline(time.Time{})
		return ok
	}
	// Subscribe before reading the snapshot so a concurrently finishing job cannot be missed.
	s.jobMu.Lock()
	id := ""
	current := job
	if job != nil {
		id = job.ID
	} else {
		current = s.current
	}
	ch := s.hub.subscribe(id)
	st := statusPayload{State: "idle"}
	var items []Item
	if current != nil {
		st = current.snapshotStatus()
		if job == nil {
			items = current.snapshotItems()
		}
	}
	s.jobMu.Unlock()
	defer s.hub.unsubscribe(ch)

	if !send(frameFor("status", st)) {
		return
	}
	if job != nil && st.State != "running" {
		send(frameFor("done", st.donePayload()))
		return
	}
	if len(items) > 0 && !send(frameFor("snapshot", itemsResponse{JobID: st.JobID, Items: items})) {
		return
	}
	ticker := time.NewTicker(20 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case frame, ok := <-ch:
			if !ok || !send(frame.body) || (id != "" && frame.final) {
				return
			}
		case <-ticker.C:
			if !send([]byte(": ping\n\n")) {
				return
			}
		case <-r.Context().Done():
			return
		}
	}
}

func (s *server) snapshot() (string, []Item) {
	s.jobMu.Lock()
	j := s.current
	s.jobMu.Unlock()
	if j == nil {
		return "", []Item{}
	}
	return j.ID, j.snapshotItems()
}

func (s *server) handleItems(w http.ResponseWriter, r *http.Request) {
	id, items := s.snapshot()
	writeJSON(w, http.StatusOK, itemsResponse{JobID: id, Items: items})
}

// Prevent spreadsheet applications from evaluating text supplied by an upstream page.
func csvText(value string) string {
	trimmed := strings.TrimSpace(value)
	if len(trimmed) > 0 && strings.ContainsAny(trimmed[:1], "=+-@") {
		return "'" + value
	}
	return value
}

func (s *server) handleExport(w http.ResponseWriter, r *http.Request) {
	id, items := s.snapshot()
	name := "magnet-items"
	if id != "" {
		name = "magnet-" + id
	}

	if r.URL.Query().Get("format") == "csv" {
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="`+name+`.csv"`)
		_, _ = w.Write([]byte("\xEF\xBB\xBF"))
		cw := csv.NewWriter(w)
		cw.UseCRLF = true
		_ = cw.Write([]string{"keyword", "title", "filename", "list_size", "size", "date", "btih", "magnet"})
		for _, it := range items {
			_ = cw.Write([]string{
				csvText(it.Keyword), csvText(it.Title), csvText(it.Filename), csvText(it.ListSize),
				csvText(it.Size), csvText(it.Date), csvText(it.Btih), csvText(it.Magnet),
			})
		}
		cw.Flush()
		return
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`.json"`)
	_ = json.NewEncoder(w).Encode(items)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, status int, errCode, jobID string) {
	writeJSON(w, status, errorResponse{Error: errCode, JobID: jobID})
}

func main() {
	port := strings.TrimSpace(os.Getenv("PORT"))
	if port == "" {
		port = "8900"
	}

	crawl, err := newCrawler()
	if err != nil {
		log.Fatal(err)
	}
	s := &server{hub: newHub(), crawl: crawl, dataDir: "data"}
	s.api = newAPIV1(s)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	srv := &http.Server{
		Addr:              ":" + port,
		Handler:           s.routes(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		IdleTimeout:       90 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	log.Printf("magcraw listening on %s, request delay %s–%s", srv.Addr, crawl.minDelay, crawl.maxDelay)
	if s.api.key == "" {
		log.Print("CI_API_KEY is empty: panel and API are unauthenticated")
	}
	errCh := make(chan error, 1)
	go func() { errCh <- srv.ListenAndServe() }()
	select {
	case err := <-errCh:
		if !errors.Is(err, http.ErrServerClosed) {
			log.Fatal(err)
		}
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdown); err != nil {
			log.Printf("shutdown: %v", err)
		}
		s.jobMu.Lock()
		j := s.current
		s.jobMu.Unlock()
		if j != nil && j.requestStop() {
			select {
			case <-j.complete:
			case <-shutdown.Done():
				log.Print("job shutdown timed out")
			}
		}
	}
}
