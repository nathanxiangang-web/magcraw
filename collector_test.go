package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestDailyCollector(t *testing.T) {
	if testing.Short() {
		t.Skip("daily crawler uses the normal pacing between HTTP requests")
	}
	const token = "synthetic-token-for-testing-only"
	var paths []string
	var submitted []string
	seed := dailyMagnet("a")
	better := dailyMagnet("b")
	second := dailyMagnet("c")
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.RequestURI())
		switch r.URL.Path {
		case "/search/hot":
			fmt.Fprint(w, `<a href="/search?q=STAR">STAR</a>`)
		case "/search":
			fmt.Fprint(w, `<li class="item"><div class="result-title">STAR-001</div><div class="filename">STAR-001.mp4</div><div class="size">200 MB</div><a class="link" href="/magnet/demo">查看</a></li>
<li class="item"><div class="result-title">STAR-001 4K</div><div class="filename">STAR-001.mp4</div><div class="size">200 MB</div><a class="link" href="/magnet/better">查看</a></li>
<li class="item"><div class="result-title">STAR-002</div><div class="filename">STAR-002.mp4</div><div class="size">200 MB</div><a class="link" href="/magnet/second">查看</a></li>`)
		case "/magnet/demo":
			fmt.Fprintf(w, `<a href="%s">magnet</a><p>文件大小 200 MB</p><table><tr><td>STAR-001.mp4</td></tr></table>`, seed)
		case "/magnet/better":
			fmt.Fprintf(w, `<a href="%s">magnet</a><p>文件大小 200 MB</p><table><tr><td>STAR-001.mp4</td></tr></table>`, better)
		case "/magnet/second":
			fmt.Fprintf(w, `<a href="%s">magnet</a><p>文件大小 200 MB</p><table><tr><td>STAR-002.mp4</td></tr></table>`, second)
		default:
			http.NotFound(w, r)
		}
	}))
	defer source.Close()
	broker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(401)
			return
		}
		if r.Method == "GET" {
			fmt.Fprint(w, `{"id":1,"state":"ready","files":[{"name":"STAR-001.mp4"}]}`)
			return
		}
		var request map[string]string
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || (request["magnet"] != better && request["magnet"] != second) {
			w.WriteHeader(400)
			return
		}
		if request["filename"] != "STAR-001.mp4" && request["filename"] != "STAR-002.mp4" {
			t.Errorf("unexpected filename %q", request["filename"])
		}
		submitted = append(submitted, request["identity"])
		w.WriteHeader(202)
		fmt.Fprintf(w, `{"task":{"id":%d,"state":"queued"}}`, len(submitted))
	}))
	defer broker.Close()
	crawler := &crawler{client: source.Client(), base: source.URL}
	s := &server{hub: newHub(), crawl: crawler}
	collector := autoCollector{
		server: s, broker: &collectorClient{broker.URL + collectorPath, token, broker.Client()}, zone: time.FixedZone("CST", 8*3600),
		hour: 3, hot: 1, limit: 2, statePath: filepath.Join(t.TempDir(), "collector-state.json"),
	}
	ctx, cancel := context.WithTimeout(context.Background(), 85*time.Second)
	defer cancel()
	now := time.Date(2026, 11, 22, 3, 0, 0, 0, collector.zone)
	if err := collector.tick(ctx, now); err != nil {
		t.Fatal(err)
	}
	if err := collector.tick(ctx, now.Add(5*time.Minute)); err != nil {
		t.Fatal(err)
	}
	state, err := readCollectorState(collector.statePath)
	if err != nil {
		t.Fatal(err)
	}
	if state.Day != "2026-11-22" || len(state.Lists[state.Day]) != 2 || state.Records[infoHash(better)].Status != "ready" {
		t.Fatalf("invalid stored state: %+v", state)
	}
	if !slices.Equal(paths, []string{"/search/hot", "/search?q=STAR", "/magnet/demo", "/magnet/better", "/magnet/second"}) ||
		!slices.Equal(submitted, []string{"code:STAR-1", "code:STAR-2"}) {
		t.Fatalf("unexpected source or submission flow: %v, %v", paths, submitted)
	}
}

func TestCollectorWindowAndFilename(t *testing.T) {
	zone := time.FixedZone("CST", 8*3600)
	collector := autoCollector{zone: zone, hour: 3, statePath: t.TempDir()}
	for _, hour := range []int{2, 4, 12, 23} {
		if err := collector.tick(context.Background(), time.Date(2026, 12, 16, hour, 0, 0, 0, zone).UTC()); err != nil {
			t.Fatal("outside window should not touch state or upstream", err)
		}
	}
	var list dailyList
	list.add(Item{Title: "Review A", Filename: "dir/Example Film.mp4", Magnet: dailyMagnet("a")})
	list.add(Item{Title: "Review B", Filename: "EXAMPLEFILM.MP4", Magnet: dailyMagnet("b")})
	if len(list) != 1 || len(list[0].Hashes) != 2 {
		t.Fatalf("duplicates not merged: %+v", list)
	}
}

func TestResourceIdentity(t *testing.T) {
	cases := []struct {
		title, file, key string
		review           bool
	}{
		{"STAR-001 4K 子幕", "STAR001.mp4", "code:STAR-1", false},
		{"STAR 001 1080p 中文字幕", "STAR-001.mp4", "code:STAR-1", false},
		{"STAR-002 1080p", "", "code:STAR-2", false},
		{"STAR-001 CD1", "", "code:STAR-1:part:1", false},
		{"STAR-001 CD2", "", "code:STAR-1:part:2", false},
		{"STAR 两部", "", "", true},
		{"Example Movie 2020 1080p", "", "title:example movie 2020", false},
		{"Another Movie 2020 4K", "", "title:another movie 2020", false},
	}
	for _, tc := range cases {
		id := identifyResource(tc.title, tc.file)
		if id.key != tc.key || id.review != tc.review {
			t.Errorf("%q: %+v", tc.title, id)
		}
	}
	if verifiedWork("STAR-002.mp4") != "code:STAR-2" || verifiedWork("STAR-002 CD2.mp4") != "" ||
		verifiedWork("STAR-002.srt") != "" || verifiedWork("STAR-001 & STAR-002.mp4") != "" {
		t.Fatal("a partial or ambiguous file was recorded as completed")
	}
}

func dailyMagnet(hexDigit string) string {
	return "magnet:?xt=urn:btih:" + strings.Repeat(hexDigit, 40)
}

func TestDailyListKeepsOneVideoPerWork(t *testing.T) {
	items := []Item{
		{Title: "STAR-001 720p", Filename: "STAR001.mp4", Magnet: dailyMagnet("1")},
		{Title: "STAR 001 4K 中文字幕", Filename: "STAR-001.mp4", Magnet: dailyMagnet("2")},
		{Title: "STAR-002", Filename: "STAR-002.mp4", Magnet: dailyMagnet("3")},
		{Title: "STAR 两部", Magnet: dailyMagnet("4"), files: []string{"STAR-001.mp4", "STAR-002.mp4"}},
		{Title: "STAR-003", Magnet: dailyMagnet("5"), files: []string{"STAR-003.mp4", "Bonus.mkv"}},
		{Title: "STAR-002 CD2", Filename: "STAR-002 CD2.mp4", Magnet: dailyMagnet("6")},
		{Title: "电影名", Magnet: dailyMagnet("7"), files: []string{"STAR-003.mp4", "扫码.mp4", "notes.txt"}},
		{Title: "电影名 1080p", Magnet: dailyMagnet("7")},
		{Title: "电影名 4K", Magnet: dailyMagnet("8")},
	}
	var list dailyList
	for _, item := range items {
		list.add(item)
	}
	if len(list) != 4 {
		t.Fatalf("want four single videos, got %+v", list)
	}
	if list[0].Item.Magnet != dailyMagnet("2") || !slices.Equal(list[0].Hashes, []string{infoHash(dailyMagnet("1")), infoHash(dailyMagnet("2"))}) {
		t.Fatal("variants were not merged into the best available video")
	}
	if list[1].Keys[0] != "code:STAR-2" || list[2].Keys[0] != "code:STAR-2:part:2" ||
		!slices.Equal(list[3].Keys, []string{"code:STAR-3", "title:电影名"}) || len(list[3].Hashes) != 2 {
		t.Fatalf("wrong identity or alias matching: %+v", list)
	}
}

func TestPreviousListBlocksFailedAndDifferentMagnet(t *testing.T) {
	const yesterday = "2026-11-22"
	const today = "2026-11-23"
	st := filepath.Join(t.TempDir(), "collector-state.json")
	var posts []string
	broker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			fmt.Fprint(w, `{"state":"queued"}`)
			return
		}
		saved, err := readCollectorState(st)
		if err != nil || len(saved.Lists[today]) != 5 {
			http.Error(w, "clean daily list must be saved before enqueue", 500)
			return
		}
		var request map[string]string
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, "invalid JSON", 400)
			return
		}
		posts = append(posts, request["identity"])
		if request["identity"] == "code:STAR-5" && len(posts) == 2 {
			http.Error(w, "simulated service restart", 503)
			return
		}
		fmt.Fprintf(w, `{"task":{"id":%d,"state":"queued"}}`, len(posts))
	}))
	defer broker.Close()
	c := autoCollector{
		statePath: st, broker: &collectorClient{broker.URL + collectorPath, "synthetic", broker.Client()},
		zone: time.UTC, hour: 3,
	}
	state, _ := readCollectorState(st)
	state.Day = yesterday
	state.Records[infoHash(dailyMagnet("1"))] = collectorRecord{ID: 6, Key: "code:STAR-1", Status: "failed"}
	state.Records[infoHash(dailyMagnet("2"))] = collectorRecord{Key: "code:STAR-2", Status: "review"}
	state.Records[infoHash(dailyMagnet("3"))] = collectorRecord{ID: 7, Key: "code:STAR-3", Status: "ready"}
	state.Lists = map[string]dailyList{yesterday: {}, today: {}}
	old := state.Lists[yesterday]
	old.add(Item{Title: "STAR-001", Magnet: dailyMagnet("1")})
	old.add(Item{Title: "STAR-002", Magnet: dailyMagnet("2")})
	state.Lists[yesterday] = old
	list := state.Lists[today]
	list.add(Item{Title: "STAR-001 4K", Magnet: dailyMagnet("a")})
	list.add(Item{Title: "标题已变", Magnet: dailyMagnet("2")})
	list.add(Item{Title: "STAR-003", Magnet: dailyMagnet("b")})
	list.add(Item{Title: "STAR-004", Magnet: dailyMagnet("c")})
	list.add(Item{Title: "STAR-005", Magnet: dailyMagnet("d")})
	state.Lists[today] = list
	if err := state.save(st); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 23, 3, 0, 0, 0, time.UTC)
	if err := c.tick(context.Background(), now); err == nil {
		t.Fatal("first run should return the simulated error")
	}
	// A fresh load resumes the persisted snapshot without crawling or repeating the successful POST.
	if err := c.tick(context.Background(), now); err != nil {
		t.Fatal(err)
	}
	state, err := readCollectorState(st)
	if err != nil {
		t.Fatal(err)
	}
	var decisions []string
	for _, video := range state.Lists[today] {
		decisions = append(decisions, video.Decision)
	}
	if state.Day != today || !slices.Equal(decisions, []string{"duplicate_yesterday", "duplicate_yesterday", "duplicate_history", "submitted", "submitted"}) ||
		!slices.Equal(posts, []string{"code:STAR-4", "code:STAR-5", "code:STAR-5"}) {
		t.Fatalf("day=%s, decisions=%v, posts=%v", state.Day, decisions, posts)
	}
}

func TestLegacyListFallbackAndPackCoverage(t *testing.T) {
	state := collectorState{
		Day: "2026-11-22",
		Records: map[string]collectorRecord{
			infoHash(dailyMagnet("a")): {ID: 1, Key: "code:STAR-1", Status: "failed"},
			infoHash(dailyMagnet("b")): {ID: 2, Key: "pack:STAR-2+STAR-3", Status: "ready", Pack: true, Coverage: []string{"code:STAR-2"}},
		},
	}
	video := dailyVideo{Keys: []string{"code:STAR-1"}, Hashes: []string{infoHash(dailyMagnet("c"))}}
	if !state.previousVideos("2026-11-22").contains(video) || state.previousVideos("2026-11-21").contains(video) {
		t.Fatal("legacy records should fill the gap only for the previous completed day")
	}
	if !state.submittedVideos().contains(dailyVideo{Keys: []string{"code:STAR-2"}}) ||
		state.submittedVideos().contains(dailyVideo{Keys: []string{"code:STAR-3"}}) {
		t.Fatal("historical pack deduplication must use verified coverage")
	}
}
