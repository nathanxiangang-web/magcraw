package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestManualScope(t *testing.T) {
	c := &crawler{interactive: true}
	j := newJob([]string{"demo"}, 0, 5, true)
	if !c.manual(j) || new(crawler).manual(j) {
		t.Fatal("manual opt-in")
	}
	for _, other := range []*Job{newJob(nil, 5, 5, true), newJob([]string{"a", "b"}, 0, 5, true), newJob([]string{"a"}, 0, 6, true)} {
		if c.manual(other) {
			t.Fatal("bulk search opted in")
		}
	}
	j.daily = &dailyList{}
	if c.manual(j) {
		t.Fatal("collector pacing changed")
	}
}

func TestMP4Rows(t *testing.T) {
	cases := []struct {
		html  string
		want  int64
		small bool
	}{
		{"<tr><td>demo.mp4</td><td>45MB</td></tr><tr><td>feature.mkv</td><td>4GB</td></tr>", 45 << 20, true},
		{"<tr><td>demo.mp4</td><td>45MB</td></tr><tr><td>feature.MP4</td><td>2 GiB</td></tr>", 2 << 30, false},
		{"<tr><td>demo.mp4</td></tr><tr><td>two.mp4</td><td>30MB</td></tr>", 30 << 20, false},
		{"<tr><td>demo.mp4</td><td>100 MB</td></tr>", 100 << 20, false},
		{"<tr><td>demo.mp4</td></tr>", 0, false},
		{"", 0, false},
	}
	for _, tc := range cases {
		if _, n, small := mp4Info(tc.html); n != tc.want || small != tc.small {
			t.Fatalf("row %s got %d %v", tc.html, n, small)
		}
	}
}

func TestAfterCursor(t *testing.T) {
	j := newJob([]string{"demo"}, 0, 5, true)
	api := newAPIV1(&server{current: j}, "")
	mux := http.NewServeMux()
	api.routes(mux)
	call := func(cursor string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/v1/jobs/"+j.ID+"/results?after="+cursor, nil))
		return w
	}
	if call("-1").Code != 400 || call("6").Code != 400 {
		t.Fatal("bad cursor accepted")
	}
	replies := make(chan *httptest.ResponseRecorder, 2)
	for i := 0; i < 2; i++ {
		go func() { replies <- call("0") }()
	}
	select {
	case <-replies:
		t.Fatal("poll ended before item")
	case <-time.After(50 * time.Millisecond):
	}
	j.addItem(Item{Title: "first"})
	for i := 0; i < 2; i++ {
		select {
		case w := <-replies:
			var result v1SearchResponse
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.State != "running" || result.Count != 1 || len(result.Items) != 1 {
				t.Fatal(w.Body.String())
			}
		case <-time.After(time.Second):
			t.Fatal("wake timed out")
		}
	}
	if call("0").Code != 200 {
		t.Fatal("late reader")
	}
	go func() { replies <- call("1") }()
	j.finish("done")
	if !strings.Contains((<-replies).Body.String(), `"state":"done"`) {
		t.Fatal("missing done")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	newJob(nil, 1, 1, true).waitForResult(ctx, 0, time.Hour)
}
func TestManualBackoff(t *testing.T) {
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		w.Header().Set("Retry-After", "120")
		w.WriteHeader(429)
	}))
	defer srv.Close()
	c := &crawler{client: srv.Client(), base: srv.URL, interactive: true}
	for i := 0; i < 2; i++ {
		if _, err := c.fetchHTML(newJob([]string{"a"}, 0, 5, true), func(string, any) {}, "/"); !errors.Is(err, errBusy) {
			t.Fatal(err)
		}
	}
	if n.Load() != 1 || time.Until(c.nextRequest) < 115*time.Second {
		t.Fatal("provider cool-down ignored")
	}
}
func TestManualFetch(t *testing.T) {
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		if r.URL.Path == "/search" {
			fmt.Fprint(w, `<li class="item"><div class="filename">other.mkv</div><a class="link" href="/magnet/slow"></a></li><li class="item"><div class="filename">film.mp4</div><a class="link" href="/magnet/film"></a></li>`)
			return
		}
		if r.URL.Path != "/magnet/film" {
			t.Error("wrong preference")
		}
		fmt.Fprintf(w, `<a href="%s&amp;amp;dn=film%%20clip&amp;amp;tr=udp%%3A%%2F%%2Ftracker.invalid">open</a><p>文件大小 2 GB</p><table><tr><td>film.mp4</td><td>2 GB</td></tr></table>`, dailyMagnet("a"))
	}))
	defer srv.Close()
	c := &crawler{client: srv.Client(), base: srv.URL, interactive: true}
	j := newJob([]string{"film"}, 0, 1, true)
	start := time.Now()
	c.run(j, func(string, any) {})
	if time.Since(start) < time.Second || n.Load() != 2 || j.count() != 1 || j.snapshotItems()[0].MP4Bytes != 2<<30 || !strings.HasSuffix(j.snapshotItems()[0].Magnet, "&dn=film%20clip&tr=udp%3A%2F%2Ftracker.invalid") {
		t.Fatal("bad pacing or metadata", j.snapshotStatus())
	}
}
