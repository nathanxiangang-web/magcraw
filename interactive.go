package main

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

var errBusy = errors.New("search provider unavailable")

func (c *crawler) manual(j *Job) bool {
	return c.interactive && j.daily == nil && j.Hot == 0 && j.Detail && len(j.Keywords) == 1 && j.Limit <= 5
}

// Only a dedicated manual worker opts in. The collector retains its own pacing.
func (c *crawler) pace(j *Job, reason string) error {
	wait := time.Until(c.nextRequest)
	if wait > 15*time.Second {
		return errBusy
	}
	if reason == "retry" && wait < 3*time.Second {
		wait = 3 * time.Second
	}
	if wait > 0 {
		time.Sleep(wait)
	}
	if j.stopped() {
		return errStopped
	}
	c.nextRequest = time.Now().Add(1250 * time.Millisecond)
	return nil
}

func (c *crawler) backoff(header string) {
	now := time.Now()
	t := now.Add(time.Minute)
	if n, err := strconv.ParseInt(header, 10, 32); err == nil && n > 60 {
		t = now.Add(time.Duration(n) * time.Second)
	} else if date, err := http.ParseTime(header); err == nil && date.After(t) {
		t = date
	}
	c.nextRequest = t
}

func preferMP4(entries []listEntry) {
	mp4 := func(i int) bool { return strings.HasSuffix(strings.ToLower(entries[i].Filename), ".mp4") }
	sort.SliceStable(entries, func(i, j int) bool { return mp4(i) && !mp4(j) })
}

// Pair name and size from the same row. A torrent's total can include other formats.
var mediaRow = regexp.MustCompile(`(?is)<tr\b[^>]*>\s*<td\b[^>]*>(.*?)</td>(?:\s*<td\b[^>]*>(.*?)</td>)?`)

func mp4Info(body string) (name string, size int64, allSmall bool) {
	found, unknown := false, false
	for _, m := range mediaRow.FindAllStringSubmatch(body, -1) {
		f := cleanText(m[1])
		if !strings.HasSuffix(strings.ToLower(f), ".mp4") {
			continue
		}
		found = true
		n := sizeToBytes(cleanText(m[2]))
		if n <= 0 {
			unknown = true
			continue
		}
		if n > size && !isAdText(f) {
			name, size = f, n
		}
		if n >= minSeedBytes && isAdText(f) {
			unknown = true
		}
	}
	return name, size, found && !unknown && size < minSeedBytes
}

// Notifications are broadcast so that multiple open tabs can wait on one job.
func (j *Job) notifyLocked() {
	if j.changed != nil {
		close(j.changed)
		j.changed = nil
	}
}
func (j *Job) waitForResult(ctx context.Context, after int, timeout time.Duration) {
	j.mu.Lock()
	if j.ended || j.done != after || j.daily != nil {
		j.mu.Unlock()
		return
	}
	if j.changed == nil {
		j.changed = make(chan struct{})
	}
	ch := j.changed
	j.mu.Unlock()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-ch:
	case <-timer.C:
	}
}
