package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Item 是 C-ITEM@1 的逐字结构，缺失字段一律空串。
type Item struct {
	Keyword  string `json:"keyword"`
	Page     string `json:"page"`
	Title    string `json:"title"`
	Filename string `json:"filename"`
	ListSize string `json:"list_size"`
	Size     string `json:"size"`
	Date     string `json:"date"`
	Btih     string `json:"btih"`
	Magnet   string `json:"magnet"`
}

type statusPayload struct {
	JobID   string `json:"job_id"`
	State   string `json:"state"`
	Stage   string `json:"stage"`
	Keyword string `json:"keyword"`
	Done    int    `json:"done"`
	Total   int    `json:"total"`
	Note    string `json:"note"`
}

type delayPayload struct {
	Seconds float64 `json:"seconds"`
	Reason  string  `json:"reason"`
}

type donePayload struct {
	JobID string `json:"job_id"`
	Count int    `json:"count"`
	Total int    `json:"total"`
	State string `json:"state"`
}

type emitter func(event string, data any)

var lastJobID atomic.Int64

// Keep numeric IDs and snapshot names unique even if several fast jobs finish in one millisecond.
func nextJobID() string {
	for {
		prev := lastJobID.Load()
		id := max(time.Now().UnixMilli(), prev+1)
		if lastJobID.CompareAndSwap(prev, id) {
			return "j" + strconv.FormatInt(id, 10)
		}
	}
}

type Job struct {
	ID       string
	Keywords []string
	Hot      int
	Limit    int
	Detail   bool
	Created  time.Time

	mu       sync.Mutex
	hotWords []string
	state    string
	stage    string
	keyword  string
	done     int
	total    int
	note     string
	ctx      context.Context
	cancel   context.CancelFunc
	complete chan struct{}
	filtered int
	items    []Item
}

func newJob(keywords []string, hot, limit int, detail bool) *Job {
	ctx, cancel := context.WithCancel(context.Background())
	return &Job{
		ctx:      ctx,
		cancel:   cancel,
		complete: make(chan struct{}),
		ID:       nextJobID(),
		Keywords: keywords,
		Hot:      hot,
		Limit:    limit,
		Detail:   detail,
		Created:  time.Now(),
		state:    "running",
		total:    limit,
	}
}

func (j *Job) createdAt() string {
	return j.Created.Format(time.RFC3339)
}

func (j *Job) setHot(words []string) {
	j.mu.Lock()
	j.hotWords = words
	j.mu.Unlock()
}

func (j *Job) snapshotHot() []string {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.hotWords == nil {
		return []string{}
	}
	out := make([]string, len(j.hotWords))
	copy(out, j.hotWords)
	return out
}

func (j *Job) addFiltered() {
	j.mu.Lock()
	j.filtered++
	j.mu.Unlock()
}

func (j *Job) filteredCount() int {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.filtered
}

func (j *Job) snapshotStatus() statusPayload {
	j.mu.Lock()
	defer j.mu.Unlock()
	return statusPayload{
		JobID:   j.ID,
		State:   j.state,
		Stage:   j.stage,
		Keyword: j.keyword,
		Done:    j.done,
		Total:   j.total,
		Note:    j.note,
	}
}

func (j *Job) isRunning() bool {
	select {
	case <-j.complete:
		return false
	default:
		return true
	}
}

func (j *Job) requestStop() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.state != "running" {
		return false
	}
	j.cancel()
	return true
}

func (j *Job) setStage(stage, keyword string) {
	j.mu.Lock()
	j.stage = stage
	j.keyword = keyword
	j.mu.Unlock()
}

func (j *Job) setNote(note string) {
	j.mu.Lock()
	j.note = note
	j.mu.Unlock()
}

func (j *Job) addItem(it Item) {
	j.mu.Lock()
	j.items = append(j.items, it)
	j.done = len(j.items)
	j.mu.Unlock()
}

func (j *Job) count() int {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.done
}

func (j *Job) finish(state string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.ctx.Err() != nil {
		state = "stopped"
	}
	j.state = state
	j.cancel()
	close(j.complete)
}

func (j *Job) snapshotItems() []Item {
	j.mu.Lock()
	defer j.mu.Unlock()
	if len(j.items) == 0 {
		return []Item{}
	}
	out := make([]Item, len(j.items))
	copy(out, j.items)
	return out
}

var userAgents = []string{
	"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0.0.0 Safari/537.36",
	"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.5 Safari/605.1.15",
	"Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/125.0.0.0 Safari/537.36",
}

type crawler struct {
	client             *http.Client
	base               string
	uaSeq              atomic.Uint64
	minDelay, maxDelay time.Duration
	// Only the single active worker reads or updates the upstream retry deadline.
	retryAt time.Time
}

func delaySetting(name string, fallback time.Duration) (time.Duration, error) {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback, nil
	}
	d, err := time.ParseDuration(raw + "s")
	if err != nil || d < time.Second {
		return 0, fmt.Errorf("%s must be a number of seconds >= 1", name)
	}
	return d, nil
}

func newCrawler() (*crawler, error) {
	minDelay, err := delaySetting("CI_DELAY_MIN", 3*time.Second)
	if err != nil {
		return nil, err
	}
	maxDelay, err := delaySetting("CI_DELAY_MAX", 5*time.Second)
	if err != nil {
		return nil, err
	}
	if maxDelay < minDelay {
		return nil, errors.New("CI_DELAY_MAX must be >= CI_DELAY_MIN")
	}

	transport := &http.Transport{}
	if proxy := strings.TrimSpace(os.Getenv("CI_PROXY")); proxy != "" {
		u, err := url.Parse(proxy)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https" && u.Scheme != "socks5" && u.Scheme != "socks5h") {
			return nil, errors.New("invalid CI_PROXY")
		}
		transport.Proxy = http.ProxyURL(u)
	}

	base := strings.TrimRight(strings.TrimSpace(os.Getenv("CI_BASE")), "/")
	if base == "" {
		base = "https://cilisousuo.co"
	}

	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return nil, errors.New("invalid CI_BASE")
	}
	return &crawler{
		minDelay: minDelay,
		maxDelay: maxDelay,
		client:   &http.Client{Transport: transport, Timeout: 30 * time.Second},
		base:     base,
	}, nil
}

// Respect Retry-After across retries and subsequent jobs, even after cancellation.
func retryDeadline(value string, now time.Time) time.Time {
	if seconds, err := strconv.ParseUint(strings.TrimSpace(value), 10, 32); err == nil {
		return now.Add(time.Duration(seconds) * time.Second)
	}
	deadline, _ := http.ParseTime(value)
	return deadline
}

func (c *crawler) wait(j *Job, emit emitter, reason string) error {
	if err := j.ctx.Err(); err != nil {
		return err
	}
	delay := c.minDelay
	if c.maxDelay > c.minDelay {
		delay += time.Duration(rand.Int64N(int64(c.maxDelay-c.minDelay) + 1))
	}
	if wait := time.Until(c.retryAt); wait > delay {
		delay = wait
		reason = "backoff"
	}
	emit("delay", delayPayload{Seconds: delay.Seconds(), Reason: reason})
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-j.ctx.Done():
	case <-timer.C:
	}
	return j.ctx.Err()
}

const maxPageSize = 4 << 20

// get returns the response body and whether a failed request is worth retrying.
func (c *crawler) get(j *Job, path string) (string, bool, error) {
	req, err := http.NewRequestWithContext(j.ctx, http.MethodGet, c.base+path, nil)
	if err != nil {
		return "", false, err
	}
	req.Header.Set("User-Agent", userAgents[c.uaSeq.Add(1)%uint64(len(userAgents))])
	req.Header.Set("Accept", "text/html,application/xhtml+xml")
	resp, err := c.client.Do(req)
	if err != nil {
		return "", true, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		code := resp.StatusCode
		if code == http.StatusTooManyRequests || code == http.StatusServiceUnavailable {
			now := time.Now()
			c.retryAt = retryDeadline(resp.Header.Get("Retry-After"), now)
			if code == http.StatusTooManyRequests && !c.retryAt.After(now) {
				c.retryAt = now.Add(30 * time.Second)
			}
		}
		retry := code == http.StatusRequestTimeout || code == http.StatusTooManyRequests || code >= 500
		return "", retry, fmt.Errorf("upstream status %d", code)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxPageSize+1))
	if err != nil {
		return "", true, err
	}
	if len(body) > maxPageSize {
		return "", false, errors.New("upstream page exceeds 4 MiB")
	}
	return string(body), false, nil
}

func (c *crawler) fetchHTML(j *Job, emit emitter, path string) (string, error) {
	for reason := "request"; ; reason = "retry" {
		if err := c.wait(j, emit, reason); err != nil {
			return "", err
		}
		body, retry, err := c.get(j, path)
		if j.ctx.Err() != nil {
			return "", j.ctx.Err()
		}
		if !retry || reason == "retry" {
			return body, err
		}
	}
}

func (c *crawler) run(j *Job, emit emitter) string {
	emit("status", j.snapshotStatus())
	keywords := j.Keywords
	if len(keywords) == 0 {
		j.setStage("hot", "")
		emit("status", j.snapshotStatus())
		body, err := c.fetchHTML(j, emit, "/search/hot")
		if err != nil {
			if j.ctx.Err() != nil {
				return "stopped"
			}
			j.setNote(err.Error())
			return "error"
		}
		keywords = parseHotKeywords(body, j.Hot)
		j.setHot(keywords)
		if len(keywords) == 0 {
			j.setNote("hot list empty")
			return "error"
		}
		// The keywords endpoint has no use for search or detail pages.
		if !j.Detail {
			return "done"
		}
	}

	failStreak, failures := 0, 0
	var lastFailure string
	fail := func(err error) bool {
		failStreak++
		failures++
		lastFailure = err.Error()
		j.setNote(lastFailure)
		emit("status", j.snapshotStatus())
		return failStreak >= 3
	}
	pages := make(map[string]bool)
	seen := make(map[string]bool)
	for _, kw := range keywords {
		if j.ctx.Err() != nil {
			return "stopped"
		}
		if j.count() >= j.Limit {
			break
		}
		j.setStage("list", kw)
		emit("status", j.snapshotStatus())
		body, err := c.fetchHTML(j, emit, "/search?q="+url.QueryEscape(kw))
		if j.ctx.Err() != nil {
			return "stopped"
		}
		if err != nil {
			if fail(err) {
				return "error"
			}
			continue
		}
		entries := parseListPage(body)
		if len(entries) == 0 {
			if fail(errors.New("no entries parsed from list page")) {
				return "error"
			}
			continue
		}
		failStreak = 0
		for _, e := range entries {
			if j.ctx.Err() != nil {
				return "stopped"
			}
			if j.count() >= j.Limit {
				break
			}
			if pages[e.Page] {
				continue
			}
			if isAdText(e.Title) || isAdText(e.Filename) {
				j.addFiltered()
				continue
			}
			if n := sizeToBytes(e.ListSize); n > 0 && n <= minSeedBytes {
				j.addFiltered()
				continue
			}
			j.setStage("detail", kw)
			emit("status", j.snapshotStatus())
			detailBody, err := c.fetchHTML(j, emit, "/magnet/"+url.PathEscape(e.Page))
			if j.ctx.Err() != nil {
				return "stopped"
			}
			if err != nil {
				if fail(err) {
					return "error"
				}
				continue
			}
			failStreak = 0
			pages[e.Page] = true
			detail := parseDetailPage(detailBody)
			if detail.Magnet == "" {
				j.setNote("no magnet on " + e.Page)
				emit("status", j.snapshotStatus())
				continue
			}
			if reason := filterSeed(e, detail); reason != "" {
				j.addFiltered()
				j.setNote(reason + " on " + e.Page)
				emit("status", j.snapshotStatus())
				continue
			}
			key := detail.Btih
			if key == "" {
				key = detail.Magnet
			}
			if seen[key] {
				continue
			}
			seen[key] = true
			item := Item{
				Keyword:  kw,
				Page:     e.Page,
				Title:    e.Title,
				Filename: e.Filename,
				ListSize: e.ListSize,
				Size:     detail.Size,
				Date:     detail.Date,
				Btih:     detail.Btih,
				Magnet:   detail.Magnet,
			}
			j.addItem(item)
			emit("item", item)
			emit("status", j.snapshotStatus())
		}
	}
	if failures > 0 {
		j.setNote(fmt.Sprintf("%d 次请求或解析失败，最后一次为 %s", failures, lastFailure))
		if j.count() == 0 {
			return "error"
		}
	} else if n := j.filteredCount(); n > 0 {
		j.setNote(strconv.Itoa(n) + " 条被过滤（广告 / 不超过 100MB / 非 mp4 等）")
	}
	return "done"
}

func persistJob(j *Job, dir string) {
	if dir == "" || !j.Detail {
		return
	}
	if err := writeSnapshot(j, dir); err != nil {
		log.Printf("persist job %s: %v", j.ID, err)
	}
}

func writeSnapshot(j *Job, dir string) error {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".job-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	enc := json.NewEncoder(f)
	enc.SetIndent("", "  ")
	err = enc.Encode(j.snapshotItems())
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	name := "job-" + strings.TrimPrefix(j.ID, "j") + ".json"
	return os.Rename(f.Name(), filepath.Join(dir, name))
}

var (
	// 列表页每个结果是一个 <li class="item"> 块，字段在块内、磁链锚点（<a class="link" href="/magnet/{id}">）在块尾
	listItemRe   = regexp.MustCompile(`(?is)<li[^>]*class="[^"]*\bitem\b[^"]*"[^>]*>(.*?)</li>`)
	listIDRe     = regexp.MustCompile(`(?is)<a[^>]*class="[^"]*\blink\b[^"]*"[^>]*href="(?:https?://[^/"]+)?/magnet/([^"/?#]+)"`)
	listTitleRe  = regexp.MustCompile(`(?is)<div[^>]*class="[^"]*result-title[^"]*"[^>]*>(.*?)</div>`)
	listFileRe   = regexp.MustCompile(`(?is)<div[^>]*class="[^"]*filename[^"]*"[^>]*>(.*?)</div>`)
	listSizeRe   = regexp.MustCompile(`(?is)<div[^>]*class="[^"]*\bsize\b[^"]*"[^>]*>(.*?)</div>`)
	hotKeywordRe = regexp.MustCompile(`(?is)href="[^"]*[?&]q=([^"&]+)[^"]*"`)
	sizeRe       = regexp.MustCompile(`(?i)(\d+(?:\.\d+)?\s*(?:[KMGT]i?B|[KMGT]B))`)
	detailSizeRe = regexp.MustCompile(`(?is)(?:文件大小|文件尺寸|大小|file\s*size|size)\s*[:：]?\s*(\d+(?:\.\d+)?\s*(?:[KMGT]i?B|[KMGT]B))`)
	dateRe       = regexp.MustCompile(`(\d{4}-\d{2}-\d{2})`)
	magnetRe     = regexp.MustCompile(`(?i)magnet:\?[^"'<>\s]+`)
	btihRe       = regexp.MustCompile(`(?i)urn:btih:([0-9a-z]+)`)
	tagRe        = regexp.MustCompile(`(?s)<[^>]*>`)
)

type listEntry struct {
	Page     string
	Title    string
	Filename string
	ListSize string
}

type detailInfo struct {
	Magnet string
	Btih   string
	Size   string
	Date   string
	Files  []string
}

func cleanText(s string) string {
	s = tagRe.ReplaceAllString(s, " ")
	return strings.TrimSpace(html.UnescapeString(s))
}

func firstMatch(re *regexp.Regexp, s string) string {
	m := re.FindStringSubmatch(s)
	if len(m) < 2 {
		return ""
	}
	return strings.Clone(strings.TrimSpace(html.UnescapeString(m[1])))
}

func parseHotKeywords(body string, n int) []string {
	if n <= 0 {
		return nil
	}
	out := make([]string, 0, n)
	seen := make(map[string]bool, n)
	for len(out) < n {
		m := hotKeywordRe.FindStringSubmatchIndex(body)
		if m == nil {
			break
		}
		raw := body[m[2]:m[3]]
		body = body[m[1]:]
		kw, err := url.QueryUnescape(raw)
		if err != nil {
			kw = raw
		}
		kw = strings.TrimSpace(html.UnescapeString(kw))
		if kw == "" || seen[kw] {
			continue
		}
		seen[kw] = true
		out = append(out, strings.Clone(kw))
	}
	return out
}

func parseListPage(body string) []listEntry {
	blocks := listItemRe.FindAllStringSubmatch(body, -1)
	entries := make([]listEntry, 0, len(blocks))
	seen := make(map[string]bool, len(blocks))
	for _, b := range blocks {
		blk := b[1]
		page := firstMatch(listIDRe, blk)
		if page == "" || seen[page] {
			continue
		}
		seen[page] = true

		title := tidyName(cleanText(firstMatch(listTitleRe, blk)))
		filename := tidyName(cleanText(firstMatch(listFileRe, blk)))
		if filename == "" {
			filename = title
		}

		entries = append(entries, listEntry{
			Page:     page,
			Title:    title,
			Filename: filename,
			ListSize: cleanText(firstMatch(listSizeRe, blk)),
		})
	}
	return entries
}

func parseDetailPage(body string) detailInfo {
	var d detailInfo
	if raw := magnetRe.FindString(body); raw != "" {
		// 详情页把 & 转义成 &amp;，契约要求还原为完整磁链
		d.Magnet = strings.Clone(html.UnescapeString(raw))
	}
	if btih := btihRe.FindStringSubmatch(d.Magnet); len(btih) == 2 {
		d.Btih = strings.ToLower(btih[1])
	}
	d.Size = firstMatch(detailSizeRe, body)
	if d.Size == "" {
		d.Size = firstMatch(sizeRe, body)
	}
	d.Date = firstMatch(dateRe, body)
	d.Files = parseFileList(body)
	return d
}

// minSeedBytes 是用户要求的种子总大小下限：100MB。
const minSeedBytes = 100 << 20

var (
	fileRowRe   = regexp.MustCompile(`(?is)<tr[^>]*>\s*<td[^>]*>(.*?)</td>`)
	emailMaskRe = regexp.MustCompile(`(?i)\[email[^]]*protected\]`)
	domainRe    = regexp.MustCompile(`(?i)[a-z0-9][a-z0-9-]{1,62}\.(?:xyz|com|cc|top|vip|net|org|io|me|tv|club|shop|info|cn|co|link)\b`)
)

// adWords 为站点常见的推广话术，命中即视为广告条目。
var adWords = []string{
	"手机搜", "加群", "发布页", "最新地址", "永久域名", "防止失联", "备用地址",
	"导航", "官网", "福利", "扫码", "收费", "邀请注册", "免费观看", "在线看", "下载",
}

// tidyName 清掉站点对邮箱的 Cloudflare 混淆占位与多余分隔符。
func tidyName(s string) string {
	s = emailMaskRe.ReplaceAllString(strings.ReplaceAll(s, "\u00a0", " "), " ")
	s = strings.Join(strings.Fields(s), " ")
	return strings.TrimSpace(strings.TrimRight(s, "/ "))
}

func parseFileList(body string) []string {
	var out []string
	for _, m := range fileRowRe.FindAllStringSubmatch(body, -1) {
		name := cleanText(m[1])
		if name == "" || sizeRe.FindString(name) == name {
			continue
		}
		out = append(out, name)
	}
	return out
}

func isAdText(s string) bool {
	if s == "" {
		return false
	}
	t := emailMaskRe.ReplaceAllString(strings.ToLower(strings.ReplaceAll(s, "\u00a0", " ")), " ")
	if domainRe.MatchString(t) {
		return true
	}
	for _, w := range adWords {
		if strings.Contains(t, w) {
			return true
		}
	}
	return false
}

func sizeToBytes(s string) int64 {
	m := sizeRe.FindStringSubmatch(strings.TrimSpace(s))
	if len(m) < 2 {
		return 0
	}
	v := strings.ToUpper(strings.TrimSpace(m[1]))
	num, mult := v, int64(1)
	for _, u := range []struct {
		suffix string
		mul    int64
	}{
		{"TIB", 1 << 40}, {"TB", 1 << 40}, {"GIB", 1 << 30}, {"GB", 1 << 30},
		{"MIB", 1 << 20}, {"MB", 1 << 20}, {"KIB", 1 << 10}, {"KB", 1 << 10}, {"B", 1},
	} {
		if strings.HasSuffix(v, u.suffix) {
			mult = u.mul
			num = strings.TrimSpace(strings.TrimSuffix(v, u.suffix))
			break
		}
	}
	f, err := strconv.ParseFloat(num, 64)
	if err != nil {
		return 0
	}
	return int64(f * float64(mult))
}

func hasMp4(files []string) bool {
	for _, f := range files {
		if strings.HasSuffix(strings.ToLower(strings.TrimSpace(f)), ".mp4") {
			return true
		}
	}
	return false
}

// filterSeed 返回非空字符串表示该条应被剔除（原因是给人看的）。
// 规则：只要 mp4、种子总大小 > 100MB、剔除广告。
func filterSeed(e listEntry, d detailInfo) string {
	if isAdText(e.Title) || isAdText(e.Filename) {
		return "ad"
	}
	size := sizeToBytes(d.Size)
	if size == 0 {
		size = sizeToBytes(e.ListSize)
	}
	switch {
	case size == 0:
		return "size unknown"
	case size <= minSeedBytes:
		return "at or below 100MB"
	}
	for _, name := range d.Files {
		if isAdText(name) {
			return "ad"
		}
	}
	if hasMp4(d.Files) {
		return ""
	}
	if len(d.Files) == 0 {
		if strings.HasSuffix(strings.ToLower(strings.TrimSpace(e.Filename)), ".mp4") {
			return ""
		}
		return "file list unavailable"
	}
	return "no mp4"
}
