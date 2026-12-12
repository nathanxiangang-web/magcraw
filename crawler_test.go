package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func discardEvent(string, any) {}

func testCrawler(t *testing.T, handler http.HandlerFunc) *crawler {
	t.Helper()
	upstream := httptest.NewServer(handler)
	t.Cleanup(upstream.Close)
	return &crawler{base: upstream.URL, client: upstream.Client()}
}

func TestDelaySettings(t *testing.T) {
	for _, key := range []string{"CI_DELAY_MIN", "CI_DELAY_MAX", "CI_BASE", "CI_PROXY"} {
		t.Setenv(key, "")
	}
	c, err := newCrawler()
	if err != nil || c.minDelay != 3*time.Second || c.maxDelay != 5*time.Second {
		t.Fatalf("default crawler %+v, %v", c, err)
	}

	// Check the actual delay sent over SSE without sleeping for each sample.
	for i := 0; i < 32; i++ {
		j := newJob(nil, 1, 1, false)
		err := c.wait(j, func(event string, data any) {
			delay := data.(delayPayload)
			if event != "delay" || delay.Seconds < 3 || delay.Seconds > 5 {
				t.Fatalf("bad delay %+v", delay)
			}
			j.requestStop()
		}, "request")
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("wait returned %v", err)
		}
	}
	t.Setenv("CI_DELAY_MIN", "3.5")
	t.Setenv("CI_DELAY_MAX", "3.5")
	if c, err := newCrawler(); err != nil || c.minDelay != 3500*time.Millisecond || c.maxDelay != c.minDelay {
		t.Errorf("fixed delay %+v %v", c, err)
	}
	for _, v := range []string{"garbage", "0", "-1", "2", "NaN"} {
		t.Setenv("CI_DELAY_MAX", v)
		if _, err := newCrawler(); err == nil {
			t.Errorf("accepted max %q", v)
		}
	}
}

func TestStopInterruptsUpstream(t *testing.T) {
	started, canceled := make(chan struct{}), make(chan struct{})
	c := testCrawler(t, func(w http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-r.Context().Done():
			close(canceled)
		case <-time.After(3 * time.Second):
			t.Error("request not canceled")
		}
	})
	j := newJob([]string{"demo"}, 0, 1, true)
	defer j.requestStop()
	finished := make(chan string, 1)
	go func() { finished <- c.run(j, discardEvent) }()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("no request")
	}
	j.requestStop()
	select {
	case result := <-finished:
		if result != "stopped" {
			t.Fatal(result)
		}
	case <-time.After(time.Second):
		t.Fatal("stop blocked")
	}
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("upstream request still running")
	}
}

func TestRetryPolicy(t *testing.T) {
	for _, test := range []struct{ code, attempts int }{{404, 1}, {403, 1}, {500, 2}, {408, 2}, {503, 2}} {
		t.Run(fmt.Sprint(test.code), func(t *testing.T) {
			var calls atomic.Int32
			c := testCrawler(t, func(w http.ResponseWriter, r *http.Request) { calls.Add(1); w.WriteHeader(test.code) })
			j := newJob(nil, 1, 1, false)
			defer j.requestStop()
			if state := c.run(j, discardEvent); state != "error" || int(calls.Load()) != test.attempts {
				t.Errorf("state %s, %d attempts", state, calls.Load())
			}
		})
	}
	now := time.Now().UTC().Truncate(time.Second)
	for _, header := range []string{"60", now.Add(time.Minute).Format(http.TimeFormat)} {
		if !retryDeadline(header, now).Equal(now.Add(time.Minute)) {
			t.Errorf("invalid deadline for %q", header)
		}
	}
}

func TestRetryAfterPersistsAcrossJobs(t *testing.T) {
	var calls atomic.Int32
	c := testCrawler(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "120")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	for i := 0; i < 2; i++ {
		j := newJob(nil, 1, 1, false)
		ctxStop := time.AfterFunc(time.Second, func() { j.requestStop() })
		var delayed bool
		state := c.run(j, func(event string, v any) {
			if event == "delay" && v.(delayPayload).Reason == "backoff" {
				delayed = v.(delayPayload).Seconds > 115
				j.requestStop()
			}
		})
		ctxStop.Stop()
		if state != "stopped" || !delayed || calls.Load() != 1 {
			t.Fatalf("job %d, state %s, delayed %t, calls %d", i, state, delayed, calls.Load())
		}
	}
}

func TestParseHot(t *testing.T) {
	page := `<a href="/search?q=%20">blank</a><a href="/search?q=Go+docs&amp;x=1">a</a>
<a href="/?q=Go%20docs">dupe</a><a href="/?q=%E8%AE%B0%E5%BD%95">b</a><a href="/?q=unused">c</a>`
	if got := parseHotKeywords(page, 2); !reflect.DeepEqual(got, []string{"Go docs", "记录"}) {
		t.Fatalf("%q", got)
	}
}

func TestFilterSeed(t *testing.T) {
	for _, tc := range []struct {
		name, filename, listSize, detailSize string
		files                                []string
		accept                               bool
	}{
		{"boundary", "a.mp4", "100MB", "", nil, false},
		{"strict", "a.mp4", "100GB", "100 MiB", nil, false},
		{"fallback", "a.MP4", "101 MB", "", nil, true},
		{"false suffix", "a.mp4.exe", "101 MB", "", nil, false},
		{"unknown", "a.mp4", "", "", nil, false},
		{"detail", "a.mkv", "1GB", "1.5 GiB", []string{"demo.mp4"}, true},
		{"non-video", "a.mp4", "1GB", "", []string{"other.zip"}, false},
		{"ad", "a.mp4", "1GB", "", []string{"ok.mp4", "推广地址 demo.xyz"}, false},
		{"masked", "[email protected]/video.mp4", "1GB", "", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reason := filterSeed(listEntry{Filename: tc.filename, ListSize: tc.listSize}, detailInfo{Size: tc.detailSize, Files: tc.files})
			if (reason == "") != tc.accept {
				t.Fatalf("filter reason %q", reason)
			}
		})
	}
}

func listRow(id, size string) string {
	return fmt.Sprintf(`<li class="item"><div class="result-title">Demo</div><div class="filename">movie.MP4</div><div class="size">%s</div><a class="link" href="/magnet/%s"></a></li>`, size, id)
}

func detailPage(hash string) string {
	return fmt.Sprintf(`<a href="magnet:?xt=urn:btih:%s&amp;dn=demo">video</a> 文件大小：1.2 GiB 2026-01-02 <tr><td>Movie.MP4</td></tr>`, hash)
}

func TestDeduplicateAcrossKeywords(t *testing.T) {
	var requests atomic.Int32
	c := testCrawler(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		switch r.URL.RequestURI() {
		case "/search?q=one":
			io.WriteString(w, listRow("tiny", "100MB")+listRow("abc", "1GB")+listRow("abc", "1GB"))
		case "/search?q=two":
			io.WriteString(w, listRow("abc", "1GB")+listRow("same", "1GB")+listRow("second", "1GB")+listRow("unused", "1GB"))
		case "/magnet/abc":
			io.WriteString(w, detailPage(strings.Repeat("A", 40)))
		case "/magnet/same":
			io.WriteString(w, detailPage(strings.Repeat("a", 40)))
		case "/magnet/second":
			io.WriteString(w, detailPage(strings.Repeat("b", 40)))
		default:
			t.Errorf("unexpected path %s", r.URL)
			w.WriteHeader(404)
		}
	})
	j := newJob([]string{"one", "two", "three"}, 0, 2, true)
	defer j.requestStop()
	if state := c.run(j, discardEvent); state != "done" {
		t.Fatal(state)
	}
	items := j.snapshotItems()
	if requests.Load() != 5 || len(items) != 2 || items[0].Page != "abc" || items[1].Page != "second" || items[1].Keyword != "two" || j.filteredCount() != 1 {
		t.Fatalf("requests %d results %+v", requests.Load(), items)
	}
	if !strings.HasSuffix(items[0].Magnet, "&dn=demo") || items[0].Size != "1.2 GiB" || items[0].Date != "2026-01-02" {
		t.Fatalf("bad parsing %+v", items[0])
	}
}
