package main

import (
	"strings"
	"testing"
	"time"
)

// BenchmarkRateLimitFull represents a client continuing to poll once its minute is full.
func BenchmarkRateLimitFull(b *testing.B) {
	l := newRateLimiter(60, time.Minute)
	for i := 0; i < 60; i++ {
		l.allow("client")
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		l.allow("client")
	}
}

func BenchmarkHotTop10(b *testing.B) {
	var page strings.Builder
	for i := 0; i < 1000; i++ {
		page.WriteString(`<a href="/search?q=` + string(rune(0x4E00+i)) + `">tag</a>`)
	}
	html := page.String()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if len(parseHotKeywords(html, 10)) != 10 {
			b.Fatal("missing keywords")
		}
	}
}
