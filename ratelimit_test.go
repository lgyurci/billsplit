package main

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestClientIP(t *testing.T) {
	cases := []struct {
		xff    []string
		want   string
		wantOK bool
	}{
		{nil, "", false},
		{[]string{"203.0.113.7"}, "203.0.113.7", true},
		{[]string{"6.6.6.6, 203.0.113.7"}, "203.0.113.7", true},   // rightmost wins; left is forgeable
		{[]string{"6.6.6.6", "203.0.113.7"}, "203.0.113.7", true}, // repeated headers
		{[]string{"203.0.113.7:51234"}, "203.0.113.7", true},      // with port
		{[]string{"::ffff:203.0.113.7"}, "203.0.113.7", true},     // v4-mapped v6
		{[]string{"2001:db8::1 , "}, "2001:db8::1", true},         // trailing junk
		{[]string{"unknown"}, "unknown", true},                    // not an IP: still a key
	}
	for _, c := range cases {
		r := httptest.NewRequest("POST", "/", nil)
		for _, v := range c.xff {
			r.Header.Add("X-Forwarded-For", v)
		}
		got, _, ok := clientIP(r)
		if got != c.want || ok != c.wantOK {
			t.Errorf("xff %q: got (%q, %v), want (%q, %v)", c.xff, got, ok, c.want, c.wantOK)
		}
	}
}

func TestLimiterWindow(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	l := newLimiter(5, time.Hour)
	l.now = func() time.Time { return now }
	for i := 0; i < 5; i++ {
		if _, _, ok := l.reserve("a"); !ok {
			t.Fatalf("event %d should be allowed", i+1)
		}
		now = now.Add(10 * time.Minute)
	}
	// 12:50 now; events at 12:00..12:40
	_, retry, ok := l.reserve("a")
	if ok || retry != 10*time.Minute {
		t.Fatalf("6th should be blocked with 10m retry, got ok=%v retry=%v", ok, retry)
	}
	if _, _, ok := l.reserve("b"); !ok {
		t.Fatal("other IP must not be affected")
	}
	now = now.Add(10 * time.Minute) // 13:00: the 12:00 event expires
	at, _, ok := l.reserve("a")
	if !ok {
		t.Fatal("should be allowed after the oldest event left the window")
	}
	l.release("a", at)
	if _, _, ok := l.reserve("a"); !ok {
		t.Fatal("released slot should be reusable")
	}
}

func TestUploadRateLimit(t *testing.T) {
	s := newServer(config{}, http.DefaultClient, 4)
	s.limiter = newLimiter(5, time.Hour)
	s.process = func(_ context.Context, name string, _ []byte) Result { return Result{File: name} }
	ts := httptest.NewServer(s.routes())
	defer ts.Close()

	var pngBuf bytes.Buffer
	_ = png.Encode(&pngBuf, image.NewRGBA(image.Rect(0, 0, 2, 2)))
	upload := func(xff string, data []byte) *http.Response {
		body, ct := multipartBody(t, data)
		req, _ := http.NewRequest("POST", ts.URL+"/api/receipts", body)
		req.Header.Set("Content-Type", ct)
		if xff != "" {
			req.Header.Set("X-Forwarded-For", xff)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp
	}

	// Invalid uploads don't use up the allowance.
	for i := 0; i < 3; i++ {
		if c := upload("198.51.100.1", []byte("not an image")).StatusCode; c != http.StatusUnsupportedMediaType {
			t.Fatalf("want 415, got %d", c)
		}
	}
	for i := 0; i < 5; i++ {
		if c := upload("198.51.100.1", pngBuf.Bytes()).StatusCode; c != http.StatusAccepted {
			t.Fatalf("upload %d: want 202, got %d", i+1, c)
		}
	}
	resp := upload("198.51.100.1", pngBuf.Bytes())
	if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("6th upload: want 429 with Retry-After, got %d %q", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
	// Spoofing a different leftmost address doesn't help.
	if c := upload("10.9.9.9, 198.51.100.1", pngBuf.Bytes()).StatusCode; c != http.StatusTooManyRequests {
		t.Fatalf("spoofed chain: want 429, got %d", c)
	}
	if c := upload("198.51.100.2", pngBuf.Bytes()).StatusCode; c != http.StatusAccepted {
		t.Fatalf("other IP: want 202, got %d", c)
	}
	// No X-Forwarded-For: exempt.
	for i := 0; i < 8; i++ {
		if c := upload("", pngBuf.Bytes()).StatusCode; c != http.StatusAccepted {
			t.Fatalf("no-XFF upload %d: want 202, got %d", i+1, c)
		}
	}
}

func TestRateLimitMessage(t *testing.T) {
	s := newServer(config{}, http.DefaultClient, 1)
	s.limiter = newLimiter(1, time.Hour)
	s.process = func(_ context.Context, name string, _ []byte) Result { return Result{File: name} }
	_, _, _ = s.limiter.reserve("192.0.2.1")
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	body, ct := multipartBody(t, []byte("x"))
	req, _ := http.NewRequest("POST", ts.URL+"/api/receipts", body)
	req.Header.Set("Content-Type", ct)
	req.Header.Set("X-Forwarded-For", "192.0.2.1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var e map[string]string
	_ = json.NewDecoder(resp.Body).Decode(&e)
	if !strings.Contains(e["error"], "limit of 1 bill per hour") || !strings.Contains(e["error"], "60 minutes") {
		t.Fatalf("unexpected message: %q", e["error"])
	}
}
