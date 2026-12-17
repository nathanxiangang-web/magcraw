package main

import (
	"encoding/base32"
	"encoding/hex"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

var (
	workCode = regexp.MustCompile(`(?i)\b([a-z]{2,12})([-_. ]*)([0-9]{1,6})\b`)
	partCode = regexp.MustCompile(`(?i)\b(cd|disc|disk|part|pt)[-_. ]*0*([0-9]{1,3})\b|第\s*([0-9]{1,3})\s*部`)
	packHint = regexp.MustCompile(`(?i)\b(pack|collection|complete|batch)\b|合集|合辑|全集|(?:[0-9]+|[一二两三四五六七八九十]+)\s*部`)
	excerpt  = regexp.MustCompile(`(?i)\b(sample|trailer|teaser|preview)\b|预告|样片|片段`)
	edition  = regexp.MustCompile(`(?i)\b(2160p|1080p|720p|480p|4k|8k|uhd|hdr(?:10)?|web[- .]?dl|webrip|blu[- .]?ray|remux|x26[45]|h26[45]|hevc|aac|mp4|mkv|avi|chs|cht|subbed)\b|简体中文|繁体中文|中文字幕|中字|无字幕`)
)

type resourceIdentity struct {
	key                   string
	codes                 []string
	pack, partial, review bool
}

func identifyResource(title, filename string) resourceIdentity {
	text := title + " " + filename
	codeText := partCode.ReplaceAllString(edition.ReplaceAllString(text, " "), " ")
	var codes []string
	for _, m := range workCode.FindAllStringSubmatch(codeText, -1) {
		prefix := strings.ToLower(m[1])
		if slices.Contains([]string{"season", "episode", "ep", "chapter", "volume", "vol"}, prefix) ||
			(strings.TrimSpace(m[2]) == "" && m[2] != "" &&
				(len(m[3]) < 3 || (len(m[3]) == 4 && m[3] >= "1900" && m[3] <= "2099"))) {
			continue
		}
		digits := strings.TrimLeft(m[3], "0")
		if digits == "" {
			digits = "0"
		}
		code := strings.ToUpper(m[1]) + "-" + digits
		if !slices.Contains(codes, code) {
			codes = append(codes, code)
		}
	}
	slices.Sort(codes)
	var parts []string
	for _, m := range partCode.FindAllStringSubmatch(text, -1) {
		part := m[2] + m[3]
		part = strings.TrimLeft(part, "0")
		if part != "" && !slices.Contains(parts, part) {
			parts = append(parts, part)
		}
	}
	pack := len(codes) > 1 || len(parts) > 1 || packHint.MatchString(partCode.ReplaceAllString(text, " "))
	partial := len(parts) > 0 || excerpt.MatchString(text)
	result := resourceIdentity{codes: codes, pack: pack, partial: partial}
	if pack {
		result.review = len(codes) < 2 || partial
		if !result.review {
			result.key = "pack:" + strings.Join(codes, "+")
		}
		return result
	}
	if excerpt.MatchString(text) {
		result.review = true
		return result
	}
	if len(codes) == 1 {
		result.key = "code:" + codes[0]
	} else {
		name := title
		if strings.TrimSpace(name) == "" {
			name = filename
		}
		name = strings.ToLower(edition.ReplaceAllString(partCode.ReplaceAllString(name, " "), " "))
		name = strings.Join(strings.FieldsFunc(name, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }), " ")
		if len([]rune(name)) < 3 {
			result.review = true
			return result
		}
		result.key = "title:" + name
	}
	if len(parts) == 1 {
		result.key += ":part:" + parts[0]
	}
	return result
}

func infoHash(magnet string) string {
	u, err := url.Parse(strings.TrimSpace(magnet))
	if err != nil || u.Scheme != "magnet" || u.Path != "" || u.Opaque != "" || u.Host != "" || u.Fragment != "" {
		return ""
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return ""
	}
	var hash string
	for _, value := range q["xt"] {
		if !strings.HasPrefix(strings.ToLower(value), "urn:btih:") {
			continue
		}
		raw := value[len("urn:btih:"):]
		var bytes []byte
		switch len(raw) {
		case 32:
			bytes, err = base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.ToUpper(raw))
		case 40:
			bytes, err = hex.DecodeString(raw)
		default:
			return ""
		}
		if err != nil || len(bytes) != 20 {
			return ""
		}
		decoded := hex.EncodeToString(bytes)
		if hash != "" && hash != decoded {
			return ""
		}
		hash = decoded
	}
	return hash
}

func resourceQuality(item Item) int {
	name := strings.ToLower(item.Filename + " " + item.Title)
	score := 0
	if strings.EqualFold(path.Ext(item.Filename), ".mp4") {
		score += 100
	}
	switch {
	case strings.Contains(name, "2160p") || strings.Contains(name, "4k"):
		score += 4
	case strings.Contains(name, "1080p"):
		score += 3
	case strings.Contains(name, "720p"):
		score += 2
	}
	return score
}

func verifiedWork(filename string) string {
	if !strings.EqualFold(path.Ext(filename), ".mp4") {
		return ""
	}
	id := identifyResource("", filename)
	if id.review || id.pack || id.partial || len(id.codes) != 1 {
		return ""
	}
	return "code:" + id.codes[0]
}
