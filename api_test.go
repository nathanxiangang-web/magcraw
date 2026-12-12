package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func testServer(t *testing.T, c *crawler) *server {
	t.Helper()
	s := &server{hub: newHub(), crawl: c, dataDir: t.TempDir()}
	s.api = &apiV1{s: s}
	t.Cleanup(func() {
		s.jobMu.Lock()
		j := s.current
		s.jobMu.Unlock()
		if j != nil {
			j.requestStop()
			awaitJob(t, j)
		}
	})
	return s
}

func awaitJob(t *testing.T, j *Job) {
	t.Helper()
	select {
	case <-j.complete:
	case <-time.After(2 * time.Second):
		t.Fatalf("job %s did not finish", j.ID)
	}
}

func request(h http.Handler, method, path, body string, headers ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	for i := 0; i < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestHotOnlyFetchesOnePage(t *testing.T) {
	var requests atomic.Int32
	c := testCrawler(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path != "/search/hot" {
			t.Errorf("unexpected request %s", r.URL)
		}
		for i := 0; i < 25; i++ {
			fmt.Fprintf(w, `<a href="/search?q=word%d">tag</a>`, i)
		}
	})
	s := testServer(t, c)
	w := request(s.routes(), "GET", "/api/v1/hot", "")
	var result struct {
		Count    int
		Keywords []string
		State    string
	}
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || w.Code != 200 || result.State != "done" || result.Count != 10 || len(result.Keywords) != 10 || requests.Load() != 1 {
		t.Fatalf("hot %d %s requests %d", w.Code, w.Body, requests.Load())
	}
	files, err := os.ReadDir(s.dataDir)
	if err != nil || len(files) > 0 {
		t.Fatalf("unexpected snapshot %v %v", files, err)
	}
}

func TestValidation(t *testing.T) {
	for _, tc := range []struct{ payload, code string }{
		{`{"keywords":[" example ","","example","other"],"limit":2}`, ""},
		{`{"keywords":["x"],"limit":2,"detail":false}`, "bad_detail"},
		{`{"hot":51,"limit":2}`, "bad_hot"},
		{`{"hot":1,"limit":25}`, "bad_limit"},
		{`{"keywords":[" "],"limit":1}`, "no_keywords"},
		{`{"hot":1,"limit":1}{}`, "bad_request"},
		{`{"hot":1,"limit":1}` + strings.Repeat(" ", 1<<20), "bad_request"},
	} {
		r := httptest.NewRequest("POST", "/api/job", strings.NewReader(tc.payload))
		req, code := parseJobRequest(r)
		if code != tc.code {
			t.Errorf("got %q, want %q", code, tc.code)
		}
		if code == "" && (!reflect.DeepEqual(req.Keywords, []string{"example", "other"}) || !*req.Detail) {
			t.Errorf("request %+v", req)
		}
	}
}

func TestPanelAndV1Authentication(t *testing.T) {
	s := testServer(t, &crawler{})
	s.api.key = "test-key"
	s.api.origins = []string{"https://allowed.example"}
	h := s.routes()
	for _, path := range []string{"/", "/app.js", "/styles.css", "/api/events", "/api/items", "/api/export", "/api/job", "/api/job/one/stop", "/api/v1/health", "/api/v1/jobs", "/api/v1/jobs/one/stop", "/api/v1/hot", "/api/v1/search"} {
		method := "GET"
		if path == "/api/job" || path == "/api/v1/jobs" || strings.HasSuffix(path, "/stop") {
			method = "POST"
		}
		if w := request(h, method, path, "", "X-API-Key", "wrong"); w.Code != 401 {
			t.Errorf("%s returned %d", path, w.Code)
		}
	}
	if w := request(h, "GET", "/healthz", ""); w.Code != 204 || w.Body.Len() != 0 {
		t.Errorf("health %v", w)
	}
	r := httptest.NewRequest("GET", "/", nil)
	r.SetBasicAuth("magcraw", "test-key")
	auth := r.Header.Get("Authorization")
	if w := request(h, "GET", "/api/items", "", "Authorization", auth); w.Code != 200 {
		t.Errorf("panel login %d", w.Code)
	}
	if w := request(h, "GET", "/api/v1/health", "", "Authorization", auth); w.Code != 401 {
		t.Error("basic auth unexpectedly accepted on v1")
	}
	if w := request(h, "POST", "/api/job", "", "Authorization", auth, "Origin", "https://other.example"); w.Code != 403 {
		t.Error("accepted cross-origin panel POST")
	}
	if w := request(h, "OPTIONS", "/api/v1/jobs", "", "Origin", "https://allowed.example"); w.Code != 204 || w.Header().Get("Access-Control-Allow-Origin") != "https://allowed.example" || len(w.Header().Values("Vary")) != 1 {
		t.Fatalf("CORS %+v", w)
	}
	if w := request(h, "GET", "/api/v1/health", "", "Origin", "https://other.example", "Authorization", "Bearer test-key"); w.Code != 200 || w.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Errorf("bearer or origin check %v", w)
	}
	s.api.rl = newRateLimiter(1, time.Minute)
	if w := request(h, "GET", "/api/items", "", "X-API-Key", "test-key"); w.Code != 200 {
		t.Error(w.Code)
	}
	if w := request(h, "GET", "/api/v1/health", "", "X-API-Key", "test-key"); w.Code != 429 {
		t.Errorf("missing shared limit: %d", w.Code)
	}
}

func TestRateLimiterWindowAndCleanup(t *testing.T) {
	l := newRateLimiter(2, time.Minute)
	now := time.Now()
	if !l.allowAt("a", now) || !l.allowAt("b", now) || !l.allowAt("a", now.Add(10*time.Second)) || l.allowAt("a", now.Add(20*time.Second)) {
		t.Fatal("incorrect initial window")
	}
	if !l.allowAt("a", now.Add(time.Minute)) || l.allowAt("a", now.Add(time.Minute)) {
		t.Fatal("incorrect window boundary")
	}
	if _, ok := l.hits["b"]; ok {
		t.Fatal("expired IP retained")
	}
	if !l.allowAt("a", now.Add(70*time.Second)) {
		t.Fatal("expected a free slot")
	}
}

func TestSingleJobTimeoutAndStop(t *testing.T) {
	s := testServer(t, &crawler{minDelay: time.Hour, maxDelay: time.Hour})
	h := s.routes()
	j, _ := s.startJob([]string{"one"}, 0, 1, true)
	if j == nil {
		t.Fatal("missing initial job")
	}
	w := request(h, "POST", "/api/v1/jobs", `{"keywords":["two"],"limit":2}`)
	if w.Code != 409 || !strings.Contains(w.Body.String(), j.ID) {
		t.Fatalf("conflict %v", w)
	}
	if !waitForJob(context.Background(), j, time.Millisecond) {
		t.Fatal("wait lost response")
	}
	if code, msg := syncStatus(j.results().State); code != 504 || msg != "timeout" {
		t.Fatal(code, msg)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if waitForJob(ctx, j, time.Hour) || !j.isRunning() {
		t.Fatal("disconnect should only end the HTTP wait")
	}
	w = request(h, "POST", "/api/v1/jobs/"+j.ID+"/stop", "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"stopped":true`) {
		t.Fatal(w.Body)
	}
	awaitJob(t, j)
	if j.snapshotStatus().State != "stopped" || j.requestStop() {
		t.Fatalf("invalid terminal status %+v", j.snapshotStatus())
	}
}

func TestSyncErrors(t *testing.T) {
	s := testServer(t, testCrawler(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(404) }))
	h := s.routes()
	for _, path := range []string{"/api/v1/search?q=sample", "/api/v1/hot"} {
		w := request(h, "GET", path, "")
		if w.Code != 502 || !strings.Contains(w.Body.String(), `"error":"upstream_error"`) || !strings.Contains(w.Body.String(), `"state":"error"`) {
			t.Fatalf("unexpected %s response %d %s", path, w.Code, w.Body)
		}
	}
}

func TestJobHistoryAndSSE(t *testing.T) {
	s := testServer(t, testCrawler(t, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, `<a href="/?q=word">tag</a>`) }))
	var first, last *Job
	for i := 0; i <= jobHistorySize; i++ {
		last, _ = s.startJob(nil, 1, 1, false)
		if i == 0 {
			first = last
		}
		awaitJob(t, last)
	}
	if s.jobByID(first.ID) != nil || s.jobByID(last.ID) == nil {
		t.Fatal("history eviction failed")
	}
	active, _ := s.startJob(nil, 1, 1, false)
	w := request(s.routes(), "GET", "/api/v1/jobs/"+last.ID+"/events", "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), last.ID) || strings.Contains(w.Body.String(), active.ID) || strings.Count(w.Body.String(), "event: done") != 1 {
		t.Fatalf("wrong historical stream %d %s", w.Code, w.Body)
	}
	awaitJob(t, active)
}

func TestLiveSSEIsolation(t *testing.T) {
	s := testServer(t, &crawler{minDelay: time.Hour, maxDelay: time.Hour})
	j, _ := s.startJob([]string{"live"}, 0, 1, true)
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	client := ts.Client()
	client.Timeout = 2 * time.Second
	resp, err := client.Get(ts.URL + "/api/v1/jobs/" + j.ID + "/events")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	s.hub.broadcast("another", "item", Item{Title: "irrelevant"})
	s.hub.broadcast(j.ID, "item", Item{Title: "expected"})
	j.requestStop()
	body, err := io.ReadAll(resp.Body)
	if err != nil || strings.Contains(string(body), "irrelevant") || !strings.Contains(string(body), "expected") || !strings.Contains(string(body), "event: done") {
		t.Fatalf("live events %v %s", err, body)
	}
}

func TestPanelRestoreAndExport(t *testing.T) {
	s := testServer(t, testCrawler(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/search" {
			io.WriteString(w, listRow("demo", "1GB"))
			return
		}
		io.WriteString(w, detailPage(strings.Repeat("a", 40)))
	}))
	h := s.routes()
	w := request(h, "GET", "/api/v1/search?q=%3Ddemo&limit=1", "")
	var result v1SearchResponse
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || result.Count != 1 || result.State != "done" {
		t.Fatalf("sync %s", w.Body)
	}
	files, err := os.ReadDir(s.dataDir)
	if err != nil || len(files) != 1 {
		t.Fatalf("snapshot directory %v %v", files, err)
	}
	body, err := os.ReadFile(filepath.Join(s.dataDir, files[0].Name()))
	var stored []Item
	if err != nil || json.Unmarshal(body, &stored) != nil || !reflect.DeepEqual(stored, result.Items) {
		t.Errorf("invalid snapshot %s %v", body, err)
	}
	w = request(h, "GET", "/api/export?format=csv", "")
	if !strings.Contains(w.Body.String(), "'=demo,") {
		t.Error(w.Body)
	}
	w = request(h, "GET", "/api/export?format=json", "")
	if !strings.Contains(w.Body.String(), `"keyword":"=demo"`) {
		t.Error(w.Body)
	}
	ts := httptest.NewServer(h)
	defer ts.Close()
	client := ts.Client()
	client.Timeout = 2 * time.Second
	resp, err := client.Get(ts.URL + "/api/events")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() {
		if scanner.Text() == "event: snapshot" && scanner.Scan() && strings.Contains(scanner.Text(), "movie.MP4") {
			return
		}
	}
	t.Fatal("missing initial items")
}

func TestConcurrentStart(t *testing.T) {
	s := testServer(t, &crawler{minDelay: time.Hour, maxDelay: time.Hour})
	var wg sync.WaitGroup
	var started atomic.Int32
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if j, _ := s.startJob([]string{"demo"}, 0, 1, true); j != nil {
				started.Add(1)
			}
		}()
	}
	wg.Wait()
	if started.Load() != 1 {
		t.Fatalf("%d jobs started", started.Load())
	}
}

func TestPanelAndJobAPI(t *testing.T) {
	s := testServer(t, &crawler{minDelay: time.Hour, maxDelay: time.Hour})
	h := s.routes()
	for _, path := range []string{"/", "/app.js", "/styles.css", "/api/v1/health"} {
		w := request(h, "GET", path, "")
		if w.Code != 200 || w.Body.Len() == 0 {
			t.Fatalf("GET %s failed: %d", path, w.Code)
		}
	}
	var doc struct {
		Paths map[string]map[string]struct {
			Responses  map[string]any
			Parameters []struct {
				Name     string
				Required bool
			}
		}
	}
	if err := json.Unmarshal(request(h, "GET", "/api/v1/openapi.json", "").Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if _, ok := doc.Paths["/api/v1/jobs/{id}/stop"]["post"]; !ok {
		t.Fatal("missing stop endpoint")
	}
	for path, methods := range doc.Paths {
		for _, op := range methods {
			if len(op.Responses) == 0 {
				t.Error("missing responses", path)
			}
			if strings.Contains(path, "{id}") && (len(op.Parameters) == 0 || op.Parameters[0].Name != "id" || !op.Parameters[0].Required) {
				t.Error("missing id parameter", path)
			}
		}
	}
	for _, create := range []struct {
		path   string
		status int
	}{{"/api/job", 201}, {"/api/v1/jobs", 202}} {
		w := request(h, "POST", create.path, `{"keywords":["demo"],"limit":1}`)
		var result v1JobResponse
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || w.Code != create.status || result.JobID == "" {
			t.Fatalf("create %d %s", w.Code, w.Body)
		}
		job := s.jobByID(result.JobID)
		for _, suffix := range []string{"", "/results"} {
			w = request(h, "GET", "/api/v1/jobs/"+job.ID+suffix, "")
			if w.Code != 200 || !strings.Contains(w.Body.String(), `"state":"running"`) {
				t.Errorf("%d %s", w.Code, w.Body)
			}
		}
		w = request(h, "POST", "/api/job/"+job.ID+"/stop", "")
		if w.Code != 200 || !strings.Contains(w.Body.String(), `"stopped":true`) {
			t.Fatal(w.Body)
		}
		awaitJob(t, job)
	}
	for _, suffix := range []string{"", "/results", "/events", "/stop"} {
		method := "GET"
		if suffix == "/stop" {
			method = "POST"
		}
		w := request(h, method, "/api/v1/jobs/unknown"+suffix, "")
		if w.Code != 404 || !strings.Contains(w.Body.String(), "job_not_found") {
			t.Error(suffix, w.Code)
		}
	}
}
