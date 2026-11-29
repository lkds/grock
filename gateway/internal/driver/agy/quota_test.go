package agy

import (
	"context"
	"testing"

	"grock/gateway/internal/driver"
)

const realUsageFrame = `{"conversation_id":"","status":"SUCCESS","response":"Gemini Models\tWeekly Limit Remaining\t68%\t2026-12-03T07:03:01Z\nGemini Models\tFive Hour Limit Remaining\t79%\t2026-11-29T16:21:34Z\nClaude and GPT models\tWeekly Limit Remaining\t100%\t1970-01-01T00:00:00Z\nClaude and GPT models\tFive Hour Limit Remaining\t100%\t1970-01-01T00:00:00Z\n","duration_seconds":0,"num_turns":0,"usage":{"input_tokens":0,"output_tokens":0,"thinking_tokens":0,"cache_read_tokens":0,"total_tokens":0},"command":{"name":"usage","data":{"description":"Within each group, models share a weekly limit and a 5-hour limit.","groups":[{"name":"Gemini Models","description":"Models within this group: Gemini 4 Neon, Gemini 4 Carbon","buckets":[{"id":"gemini-weekly","name":"Weekly Limit Remaining","description":"You have used some of your weekly limit, it will fully refresh in 3 days, 15 hours.","window":"weekly","remaining_fraction":0.6795713901519775,"reset_time":"2026-12-03T07:03:01Z"},{"id":"gemini-5h","name":"Five Hour Limit Remaining","description":"You have used some of your 5-hour limit, it will fully refresh in 35 minutes.","window":"5h","remaining_fraction":0.7940919399261475,"reset_time":"2026-11-29T16:21:34Z"}]},{"name":"Claude and GPT models","description":"Models within this group: Claude Opus 5.5, Claude Sonnet 5.5, GPT-OSS 120B","buckets":[{"id":"3p-weekly","name":"Weekly Limit Remaining","window":"weekly","remaining_fraction":1,"reset_time":"1970-01-01T00:00:00Z"},{"id":"3p-5h","name":"Five Hour Limit Remaining","window":"5h","remaining_fraction":1,"reset_time":"1970-01-01T00:00:00Z"}]}]}}}`

const realCreditsFrame = `{"conversation_id":"","status":"SUCCESS","response":"Remaining credits\t0\nUpgrade\thttps://antigravity.google/g1-upgrade\n","duration_seconds":0,"num_turns":0,"usage":{"input_tokens":0,"output_tokens":0,"thinking_tokens":0,"cache_read_tokens":0,"total_tokens":0},"command":{"name":"credits","data":{"remaining_credits":0,"upgrade_uri":"https://antigravity.google/g1-upgrade"}}}`

func TestParseUsageFrameRealPayload(t *testing.T) {
	buckets, err := parseUsageFrame([]byte(realUsageFrame))
	if err != nil {
		t.Fatalf("parseUsageFrame: %v", err)
	}
	if len(buckets) != 4 {
		t.Fatalf("buckets = %d, want 4: %+v", len(buckets), buckets)
	}
	weekly := buckets[0]
	if weekly.ID != "gemini-weekly" || weekly.Group != "Gemini Models" || weekly.Window != "weekly" {
		t.Fatalf("weekly = %+v", weekly)
	}
	if weekly.RemainingFraction == nil || *weekly.RemainingFraction < 0.67 || *weekly.RemainingFraction > 0.68 {
		t.Fatalf("weekly fraction = %v", weekly.RemainingFraction)
	}
	if weekly.ResetAt != "2026-12-03T07:03:01Z" {
		t.Fatalf("weekly reset = %q", weekly.ResetAt)
	}
	if weekly.Detail == "" {
		t.Fatalf("weekly detail must keep the CLI description")
	}
	if weekly.Unit != "%" {
		t.Fatalf("weekly unit = %q", weekly.Unit)
	}
	// 1970-01-01 is AGY's "no reset" sentinel and must not leak into the UI.
	for _, b := range buckets[2:] {
		if b.ResetAt != "" {
			t.Fatalf("epoch reset leaked for %s: %q", b.ID, b.ResetAt)
		}
	}
}

func TestParseCreditsFrameRealPayload(t *testing.T) {
	bucket, err := parseCreditsFrame([]byte(realCreditsFrame))
	if err != nil {
		t.Fatalf("parseCreditsFrame: %v", err)
	}
	if bucket.ID != "ai-credits" || bucket.Group != "AI Credits" || bucket.Window != "credits" {
		t.Fatalf("bucket = %+v", bucket)
	}
	if bucket.Remaining == nil || *bucket.Remaining != 0 {
		t.Fatalf("remaining = %v", bucket.Remaining)
	}
	if bucket.Unit != "credits" {
		t.Fatalf("unit = %q", bucket.Unit)
	}
}

func TestParseUsageFrameClampsAndRejectsGarbage(t *testing.T) {
	frame := `{"command":{"data":{"groups":[{"name":"G","buckets":[{"id":"a","name":"A","remaining_fraction":1.7,"reset_time":"2026-01-02T03:04:05Z"},{"id":"b","name":"B","remaining_fraction":-0.2}]}]}}}`
	buckets, err := parseUsageFrame([]byte(frame))
	if err != nil {
		t.Fatal(err)
	}
	if *buckets[0].RemainingFraction != 1 || *buckets[1].RemainingFraction != 0 {
		t.Fatalf("fractions not clamped: %v %v", *buckets[0].RemainingFraction, *buckets[1].RemainingFraction)
	}
	if buckets[1].ResetAt != "" {
		t.Fatalf("empty reset should stay empty, got %q", buckets[1].ResetAt)
	}
	if _, err := parseUsageFrame([]byte("not json")); err == nil {
		t.Fatal("expected error for invalid JSON")
	}
	if _, err := parseUsageFrame([]byte(`{"command":{"data":{"groups":[]}}}`)); err == nil {
		t.Fatal("expected error for empty groups")
	}
}

func TestQueryQuotaUnsupportedForEmbeddedDriver(t *testing.T) {
	d := New(Config{ID: "not-agy"})
	if _, err := d.QueryQuota(context.Background()); err != driver.ErrUnsupported {
		t.Fatalf("err = %v, want ErrUnsupported", err)
	}
}
