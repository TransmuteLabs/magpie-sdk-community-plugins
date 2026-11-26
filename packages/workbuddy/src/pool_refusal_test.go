package workbuddy

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestFlashPoolRefusalNeedsTypedFutureReset(t *testing.T) {
	const model = "deepseek-v4.1-flash"
	const reply = `{"error":{"type":"rate_limit_exceeded","message":"Usage limit reached. Your usage will reset at 2026-11-26 18:32:30 UTC+8"}}`
	const resetText = "2026-11-26T10:32:30Z"
	reset, err := time.Parse(time.RFC3339, resetText)
	if err != nil {
		t.Fatal(err)
	}
	now := reset.Add(-time.Minute).UnixMilli()
	t.Run("both aliases", func(t *testing.T) {
		for _, modelID := range []string{model, "deepseek-v4.1-flash-sg"} {
			result, timestamp := flashPoolRefusal(http.StatusTooManyRequests, modelID, "", []byte(reply), now)
			if timestamp != reset.UnixMilli() || result.Outcome != "not-started" || result.Refusal == nil ||
				result.Refusal.Evidence != "rejected-before-effect" || len(result.Refusal.Windows) != 1 {
				t.Fatalf("typed refusal %s: %+v, reset %d", modelID, result, timestamp)
			}
			window := result.Refusal.Windows[0]
			if window.ResetAt != resetText || !slices.Equal(window.Models, []string{model, "deepseek-v4.1-flash-sg"}) {
				t.Fatalf("pool window: %+v", window)
			}
		}
	})
	gzipped := func(text string) []byte {
		t.Helper()
		var compressed bytes.Buffer
		writer := gzip.NewWriter(&compressed)
		if _, err := io.WriteString(writer, text); err != nil {
			t.Fatal(err)
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		return compressed.Bytes()
	}
	t.Run("gzip response", func(t *testing.T) {
		result, timestamp := flashPoolRefusal(429, model, "gzip", gzipped(reply), now)
		if timestamp != reset.UnixMilli() || result.Refusal == nil {
			t.Fatalf("gzip refused result=%+v reset=%d", result, timestamp)
		}
	})
	t.Run("oversize decoded response", func(t *testing.T) {
		_, timestamp := flashPoolRefusal(429, model, "gzip", gzipped(reply+strings.Repeat(" ", 64<<10)), now)
		if timestamp != 0 {
			t.Fatalf("oversize response accepted: reset=%d", timestamp)
		}
	})
	t.Run("truncated gzip response", func(t *testing.T) {
		body := gzipped(reply)
		_, timestamp := flashPoolRefusal(429, model, "gzip", body[:len(body)-1], now)
		if timestamp != 0 {
			t.Fatalf("truncated gzip accepted: reset=%d", timestamp)
		}
	})
	for _, testcase := range []struct {
		name   string
		status int
		model  string
		body   string
		now    int64
	}{
		{"paid model", 429, "glm-5.3", reply, now},
		{"server error", 503, model, reply, now},
		{"expired", 429, model, reply, reset.UnixMilli()},
		{"untyped", 429, model, strings.Replace(reply, "rate_limit_exceeded", "error", 1), now},
		{"no reset", 429, model, strings.Replace(reply, "reset at", "return on", 1), now},
		{"invalid date", 429, model, strings.Replace(reply, "18:32:30", "17:92:30", 1), now},
		{"unknown time zone", 429, model, strings.Replace(reply, "UTC+8", "unknown", 1), now},
		{"trailing garbage", 429, model, reply + "not-json", now},
	} {
		t.Run(testcase.name, func(t *testing.T) {
			result, timestamp := flashPoolRefusal(testcase.status, testcase.model, "", []byte(testcase.body), testcase.now)
			if timestamp != 0 || result.Refusal != nil {
				t.Fatalf("unexpected refusal: %+v, reset %d", result, timestamp)
			}
		})
	}
}
