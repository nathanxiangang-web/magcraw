package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

const collectorPath = "/api/internal/collector/downloads"

type autoCollector struct {
	server           *server
	broker           *collectorClient
	zone             *time.Location
	hour, hot, limit int
	statePath        string
}

type collectorClient struct {
	endpoint, token string
	client          *http.Client
}

type brokerTask struct {
	ID    int64  `json:"id"`
	State string `json:"state"`
	Files []struct {
		Name string `json:"name"`
	} `json:"files"`
}

type collectorRecord struct {
	ID       int64    `json:"id,omitempty"`
	Key      string   `json:"key,omitempty"`
	Title    string   `json:"title"`
	Status   string   `json:"status"`
	Coverage []string `json:"verified_works,omitempty"`
	Pack     bool     `json:"pack,omitempty"`
}

type collectorState struct {
	Day     string                     `json:"last_completed_day"`
	Records map[string]collectorRecord `json:"records"`
	Lists   map[string]dailyList       `json:"daily_lists,omitempty"`
}

func newAutoCollector(s *server) (*autoCollector, error) {
	raw := strings.TrimSpace(os.Getenv("MAGCRAW_COLLECTOR_URL"))
	if raw == "" {
		return nil, nil
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" ||
		u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return nil, errors.New("MAGCRAW_COLLECTOR_URL 必须是 CiliHub 服务的 HTTP(S) 源地址")
	}
	token, err := os.ReadFile(os.Getenv("MAGCRAW_COLLECTOR_TOKEN_FILE"))
	if err != nil || len(strings.TrimSpace(string(token))) < 32 {
		return nil, errors.New("读取运营接口令牌失败")
	}
	hour, err := collectorNumber("MAGCRAW_DAILY_HOUR", 3, 0, 23)
	if err != nil {
		return nil, err
	}
	hot, err := collectorNumber("MAGCRAW_DAILY_KEYWORDS", 5, 1, 10)
	if err != nil {
		return nil, err
	}
	limit, err := collectorNumber("MAGCRAW_DAILY_LIMIT", 25, 1, 25)
	if err != nil {
		return nil, err
	}
	zone := time.FixedZone("Asia/Shanghai", 8*60*60)
	client := &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return &autoCollector{s, &collectorClient{strings.TrimRight(raw, "/") + collectorPath, strings.TrimSpace(string(token)), client},
		zone, hour, hot, limit, filepath.Join("data", "collector-state.json")}, nil
}

func collectorNumber(name string, fallback, min, max int) (int, error) {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback, nil
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value < min || value > max {
		return 0, fmt.Errorf("%s 必须介于 %d 和 %d", name, min, max)
	}
	return value, nil
}

func (c *autoCollector) run(ctx context.Context) {
	for {
		now := time.Now().In(c.zone)
		end := time.Date(now.Year(), now.Month(), now.Day(), c.hour+1, 0, 0, 0, c.zone)
		if now.Hour() == c.hour {
			window, cancel := context.WithDeadline(ctx, end)
			err := c.tick(window, now)
			cancel()
			if err != nil && ctx.Err() == nil {
				log.Printf("每日热门采集未完成: %v", err)
			}
		}
		next := time.Now().In(c.zone).Truncate(5 * time.Minute).Add(5 * time.Minute)
		if next.Hour() != c.hour {
			next = time.Date(next.Year(), next.Month(), next.Day(), c.hour, 0, 0, 0, c.zone)
			if !next.After(time.Now()) {
				next = next.AddDate(0, 0, 1)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Until(next)):
		}
	}
}

func (c *autoCollector) tick(ctx context.Context, now time.Time) error {
	now = now.In(c.zone)
	if now.Hour() != c.hour {
		return nil
	}
	state, err := readCollectorState(c.statePath)
	if err != nil {
		return err
	}
	return errors.Join(c.refreshTaskStates(ctx, &state), c.collectDay(ctx, &state, now))
}

func (c *autoCollector) refreshTaskStates(ctx context.Context, state *collectorState) error {
	stateChanged := false
	for hash, record := range state.Records {
		if record.ID == 0 || record.Status == "ready" || record.Status == "failed" || record.Status == "no_mp4" || record.Status == "cancelled" {
			continue
		}
		task, err := c.broker.status(ctx, record.ID)
		if err != nil {
			return err
		}
		if record.Status == task.State {
			continue
		}
		record.Status = task.State
		if task.State == "ready" && record.Pack {
			for _, file := range task.Files {
				if key := verifiedWork(file.Name); key != "" && !slices.Contains(record.Coverage, key) {
					record.Coverage = append(record.Coverage, key)
				}
			}
		}
		state.Records[hash] = record
		stateChanged = true
	}
	if stateChanged {
		if err := state.save(c.statePath); err != nil {
			return err
		}
	}
	return nil
}

func (c *autoCollector) collectDay(ctx context.Context, state *collectorState, now time.Time) error {
	day := now.Format(time.DateOnly)
	if now.Hour() != c.hour || state.Day == day {
		return nil
	}
	yesterday := now.AddDate(0, 0, -1).Format(time.DateOnly)
	if _, saved := state.Lists[day]; !saved {
		list, err := c.crawlDaily(ctx)
		if err != nil || list == nil {
			return err
		}
		if state.Lists == nil {
			state.Lists = make(map[string]dailyList)
		}
		for date := range state.Lists {
			if date != yesterday {
				delete(state.Lists, date)
			}
		}
		state.Lists[day] = list
		if err := state.save(c.statePath); err != nil {
			return err
		}
	}
	if err := c.submitDaily(ctx, state, day, yesterday); err != nil {
		return err
	}
	state.Day = day
	if err := state.save(c.statePath); err != nil {
		return err
	}
	counts := make(map[string]int)
	for _, video := range state.Lists[day] {
		counts[video.Decision]++
	}
	log.Printf("每日热门采集完成，日期 %s，清单 %d 条，昨日重复 %d，历史重复 %d，提交 %d",
		day, len(state.Lists[day]), counts["duplicate_yesterday"], counts["duplicate_history"], counts["submitted"])
	return nil
}

func (c *autoCollector) crawlDaily(ctx context.Context) (dailyList, error) {
	j, _ := c.server.startDailyJob(c.hot, c.limit)
	if j == nil {
		return nil, nil
	}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for !j.finished() {
		select {
		case <-ctx.Done():
			j.requestStop()
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
	if j.snapshotStatus().State != "done" {
		return nil, errors.New("热门采集任务未完成")
	}
	// Without a known filename the broker cannot check the drive before submission.
	return slices.DeleteFunc(slices.Clone(*j.daily), func(video dailyVideo) bool {
		return !strings.HasSuffix(normalizedName(video.Item.Filename), ".mp4")
	}), nil
}

func readCollectorState(path string) (collectorState, error) {
	state := collectorState{Records: make(map[string]collectorRecord)}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return state, nil
	}
	if err != nil {
		return state, err
	}
	if err = json.Unmarshal(data, &state); err != nil || state.Records == nil {
		return state, errors.New("每日采集记录无效")
	}
	return state, nil
}

func (s collectorState) save(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".collector-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	err = json.NewEncoder(file).Encode(s)
	if err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}

func (b *collectorClient) enqueue(ctx context.Context, item Item, key string) (brokerTask, error) {
	payload, err := json.Marshal(map[string]string{"magnet": item.Magnet, "title": item.Title, "identity": key, "filename": item.Filename})
	if err != nil {
		return brokerTask{}, err
	}
	var out struct {
		Task brokerTask `json:"task"`
	}
	err = b.request(ctx, http.MethodPost, b.endpoint, bytes.NewReader(payload), &out)
	if err == nil && out.Task.ID <= 0 {
		err = errors.New("CiliHub 未返回下载任务编号")
	}
	return out.Task, err
}

func (b *collectorClient) status(ctx context.Context, id int64) (brokerTask, error) {
	var out brokerTask
	err := b.request(ctx, http.MethodGet, b.endpoint+"/"+strconv.FormatInt(id, 10), nil, &out)
	return out, err
}

func (b *collectorClient) request(ctx context.Context, method, target string, body io.Reader, result any) error {
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return errors.New("创建 CiliHub 运营请求失败")
	}
	req.Header.Set("Authorization", "Bearer "+b.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := b.client.Do(req)
	if err != nil {
		return errors.New("CiliHub 运营接口暂时不可达")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted {
		return fmt.Errorf("CiliHub 运营接口返回 HTTP %d", resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(result); err != nil {
		return errors.New("CiliHub 运营接口响应无效")
	}
	return nil
}
