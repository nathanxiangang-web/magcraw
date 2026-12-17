package main

import (
	"context"
	"errors"
	"path"
	"slices"
	"strings"
)

type dailyVideo struct {
	Item     Item     `json:"item"`
	Keys     []string `json:"keys"`
	Hashes   []string `json:"hashes"`
	Decision string   `json:"decision,omitempty"`
}

type dailyList []dailyVideo

func singleVideoKey(item Item) string {
	videoCount := 0
	var mp4 string
	for _, filename := range item.files {
		if isAdText(filename) || excerpt.MatchString(filename) {
			continue
		}
		switch strings.ToLower(path.Ext(strings.TrimSpace(filename))) {
		case ".mp4":
			mp4 = filename
			videoCount++
		case ".mkv", ".avi", ".mov", ".m4v", ".wmv", ".webm", ".flv", ".ts", ".rmvb", ".mpg", ".mpeg":
			videoCount++
		}
	}
	if len(item.files) > 0 && (videoCount != 1 || mp4 == "") {
		return ""
	}
	id := identifyResource(item.Title, item.Filename)
	if id.pack || id.review || len(id.key) > 512 {
		return ""
	}
	if key := verifiedWork(mp4); key != "" && !id.partial {
		if len(id.codes) > 0 && key != id.key {
			return ""
		}
		return key
	}
	return id.key
}

func (l *dailyList) add(item Item) {
	key, hash := singleVideoKey(item), infoHash(item.Magnet)
	if key == "" || hash == "" {
		return
	}
	for _, file := range item.files {
		if strings.EqualFold(path.Ext(strings.TrimSpace(file)), ".mp4") && !isAdText(file) && !excerpt.MatchString(file) {
			item.Filename = file
			break
		}
	}
	if item.Filename != "" {
		item.Filename = path.Base(strings.ReplaceAll(strings.TrimSpace(item.Filename), "\\", "/"))
	}
	name := normalizedName(item.Filename)
	entry := dailyVideo{Item: item, Keys: []string{key}, Hashes: []string{hash}}
	insertAt := len(*l)
	for i := len(*l) - 1; i >= 0; i-- {
		existing := (*l)[i]
		sameName := name != "" && name == normalizedName(existing.Item.Filename)
		if !sameName && !slices.Contains(existing.Keys, key) && !slices.Contains(existing.Hashes, hash) {
			continue
		}
		if resourceQuality(existing.Item) >= resourceQuality(entry.Item) {
			entry.Item = existing.Item
		}
		entry.Keys = appendUnique(existing.Keys, entry.Keys)
		entry.Hashes = appendUnique(existing.Hashes, entry.Hashes)
		*l = slices.Delete(*l, i, i+1)
		insertAt = i
	}
	*l = slices.Insert(*l, insertAt, entry)
}

func normalizedName(filename string) string {
	return strings.ToLower(strings.Join(strings.Fields(filename), ""))
}

func appendUnique(values, additions []string) []string {
	for _, value := range additions {
		if !slices.Contains(values, value) {
			values = append(values, value)
		}
	}
	return values
}

type videoIndex struct {
	keys, hashes map[string]bool
}

func newVideoIndex() videoIndex {
	return videoIndex{make(map[string]bool), make(map[string]bool)}
}

func (i videoIndex) add(keys, hashes []string) {
	for _, key := range keys {
		i.keys[key] = true
	}
	for _, hash := range hashes {
		i.hashes[hash] = true
	}
}

func (i videoIndex) contains(video dailyVideo) bool {
	return slices.ContainsFunc(video.Keys, func(k string) bool { return i.keys[k] }) ||
		slices.ContainsFunc(video.Hashes, func(h string) bool { return i.hashes[h] })
}

func (s collectorState) previousVideos(yesterday string) videoIndex {
	index := newVideoIndex()
	if list, ok := s.Lists[yesterday]; ok {
		for _, video := range list {
			index.add(video.Keys, video.Hashes)
		}
		return index
	}
	if s.Day == yesterday {
		// 旧版只有汇总记录，升级后的首次对比用已知记录补足前一天。
		for hash, record := range s.Records {
			index.add([]string{record.Key}, []string{hash})
		}
	}
	return index
}

func (s collectorState) submittedVideos() videoIndex {
	index := newVideoIndex()
	for hash, record := range s.Records {
		if record.ID == 0 {
			continue
		}
		index.hashes[hash] = true
		if record.Status != "failed" && record.Status != "no_mp4" {
			index.add(append([]string{record.Key}, record.Coverage...), nil)
		}
	}
	return index
}

func (c *autoCollector) submitDaily(ctx context.Context, s *collectorState, day, yesterday string) error {
	list := s.Lists[day]
	previous, submitted := s.previousVideos(yesterday), s.submittedVideos()
	for i := range list {
		video := &list[i]
		if video.Decision != "" {
			continue
		}
		switch {
		case previous.contains(*video):
			video.Decision = "duplicate_yesterday"
		case submitted.contains(*video):
			video.Decision = "duplicate_history"
		default:
			if len(video.Keys) == 0 || infoHash(video.Item.Magnet) == "" {
				return errors.New("每日热门清单的资源记录无效")
			}
			key := video.Keys[0]
			task, err := c.broker.enqueue(ctx, video.Item, key)
			if err != nil {
				return err
			}
			s.Records[infoHash(video.Item.Magnet)] = collectorRecord{ID: task.ID, Key: key, Title: video.Item.Title, Status: task.State}
			submitted.add(video.Keys, video.Hashes)
			video.Decision = "submitted"
		}
		if err := s.save(c.statePath); err != nil {
			return err
		}
	}
	return nil
}
