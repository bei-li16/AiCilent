package stream

import (
	"strings"
	"testing"
	"time"
)

func FuzzMemoryParseEvent(f *testing.F) {
	for _, seed := range []string{
		"", ":ping\n\n", "data\n\n", "data:\n\n", "event: type\ndata: x\n\n",
		"\ufeff: note\r\nevent: first\revent: last\ndata:  x:y\rdata\nid: 2\ndata:\xff\r\n\r\n",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		// Reference the original normalization, including empty data fields.
		text := strings.ReplaceAll(strings.TrimPrefix(raw, "\ufeff"), "\r\n", "\n")
		var kind string
		var data []string
		for _, line := range strings.Split(strings.ReplaceAll(text, "\r", "\n"), "\n") {
			field, value, _ := strings.Cut(line, ":")
			value = strings.TrimPrefix(value, " ")
			switch field {
			case "event":
				kind = value
			case "data":
				data = append(data, value)
			}
		}
		e := parseEvent([]byte(raw))
		if e.Type != kind || e.HasData != (len(data) != 0) || e.Data == nil || string(e.Data) != strings.Join(data, "\n") {
			t.Fatalf("event = %#v, want type %q, data %q", e, kind, data)
		}
		clear(e.Data)
		if string(e.Raw) != raw {
			t.Fatal("data changed raw bytes")
		}
		clear(e.Raw)
		if e.Type != kind {
			t.Fatal("raw bytes changed event type")
		}
	})
}

func BenchmarkMemoryParseEvent(b *testing.B) {
	for _, tc := range []struct {
		name, raw string
	}{
		{"Text512", "data: " + strings.Repeat("x", 512) + "\n\n"},
		{"NamedCRLF", "event: content_block_delta\r\ndata: " + strings.Repeat("x", 512) + "\r\n\r\n"},
		{"Multiline", strings.Repeat("data: "+strings.Repeat("x", 128)+"\n", 16) + "\n"},
		{"Completion", "event: response.completed\ndata: " + strings.Repeat("x", 256<<10) + "\n\n"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			raw := []byte(tc.raw)
			b.ReportAllocs()
			b.SetBytes(int64(len(raw)))
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if !parseEvent(raw).HasData {
					b.Fatal("missing data")
				}
			}
		})
	}
}

func TestMemoryUsageTiming(t *testing.T) {
	for _, tc := range []struct {
		format, kind, data string
		generated          bool
	}{
		{"anthropic", "content_block_delta", `{"delta":{"text":"","thinking":"","partial_json":""}}`, false},
		{"anthropic", "content_block_delta", `{"delta":{"text":"\n"}}`, true},
		{"anthropic", "", `{"type":"content_block_delta","delta":{"text":null,"thinking":"plan"}}`, true},
		{"anthropic", "content_block_delta", `{"delta":{"text":42,"partial_json":"{"}}`, true},
		{"anthropic", "ping", `{"type":"content_block_delta","delta":{"text":"ignore"}}`, false},
		{"anthropic", "content_block_start", `{"content_block":{"type":"tool_use"}}`, true},
		{"openai", "", `{"choices":[{"delta":{"role":"assistant","content":""}}]}`, false},
		{"openai", "", `{"choices":[{"delta":{}},{"delta":{"content":"second"}}]}`, true},
		{"openai", "", `{"choices":[{"delta":{"reasoning_content":"plan"}}]}`, true},
		{"openai", "", `{"choices":[{"delta":{"reasoning":"plan"}}]}`, true},
		{"openai", "", `{"choices":[{"delta":{"function_call":{}}}]}`, true},
		{"openai", "", `{"choices":[{"delta":{"tool_calls":[]}}]}`, false},
		{"openai", "", `{"choices":[{"delta":{"tool_calls":null}}]}`, false},
		{"openai", "", `{"choices":[{"delta":{"tool_calls":[null]}}]}`, true},
		{"openai", "", `{"choices":[{"delta":{"tool_calls":{}}}]}`, true},
	} {
		var meter UsageMeter
		first, last := time.Unix(10, 0), time.Unix(20, 0)
		event := Event{Type: tc.kind, Data: []byte(tc.data), HasData: true}
		meter.ObserveEvent(event, tc.format, first)
		meter.ObserveEvent(event, tc.format, last)
		event.HasData = false
		meter.ObserveEvent(event, tc.format, last.Add(time.Second))
		if !tc.generated {
			first, last = time.Time{}, time.Time{}
		}
		if meter.FirstOutput != first || meter.LastOutput != last {
			t.Errorf("%s %s: first=%v last=%v, generated=%t", tc.format, tc.data, meter.FirstOutput, meter.LastOutput, tc.generated)
		}
	}
}

func TestMemoryUsageAccounting(t *testing.T) {
	var meter UsageMeter
	start := Event{HasData: true, Type: "message_start", Data: []byte(`{"message":{"usage":{"input_tokens":10,"cache_read_input_tokens":4,"cache_creation_input_tokens":2,"output_tokens":0}}}`)}
	update := Event{HasData: true, Type: "message_delta", Data: []byte(`{"usage":{"output_tokens":5,"input_tokens":-1}}`)}
	meter.ObserveEvent(start, "anthropic", time.Unix(1, 0))
	meter.ObserveEvent(update, "anthropic", time.Unix(2, 0))
	if counts, ok := meter.Counts("anthropic"); !ok || counts != (TokenCounts{Input: 16, Output: 5, CachedInput: 4, CacheEligible: 16}) {
		t.Fatalf("anthropic: %+v, ok=%t", counts, ok)
	}

	meter = UsageMeter{}
	mixed := Event{HasData: true, Data: []byte(`{"choices":[{"delta":{"content":"hi"}}],"usage":{"prompt_tokens":12,"completion_tokens":1,"prompt_cache_hit_tokens":3}}`)}
	final := Event{HasData: true, Data: []byte(`{"choices":[],"usage":{"prompt_tokens":12,"completion_tokens":5,"prompt_tokens_details":{"cached_tokens":4},"prompt_cache_hit_tokens":8}}`)}
	at := time.Unix(1, 0)
	meter.ObserveEvent(mixed, "openai", at)
	meter.ObserveEvent(final, "openai", at.Add(time.Second))
	if IsUsageOnly(mixed) || !IsUsageOnly(final) || meter.FirstOutput != at || meter.LastOutput != at {
		t.Fatalf("unexpected usage-only detection or timing: %+v", meter)
	}
	if counts, ok := meter.Counts("openai"); !ok || counts != (TokenCounts{Input: 12, Output: 5, CachedInput: 4, CacheEligible: 12}) {
		t.Fatalf("openai: %+v, ok=%t", counts, ok)
	}
}

func BenchmarkMemoryUsageEvent(b *testing.B) {
	for _, tc := range []struct {
		name, format, kind, data string
	}{
		{"AnthropicText", "anthropic", "content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hello"}}`},
		{"AnthropicText512", "anthropic", "content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"` + strings.Repeat("x", 512) + `"}}`},
		{"AnthropicArguments", "anthropic", "content_block_delta", `{"type":"content_block_delta","delta":{"type":"input_json_delta","partial_json":"{\"a\":"}}`},
		{"OpenAIText", "openai", "", `{"id":"mock","choices":[{"index":0,"delta":{"content":"hello"}}]}`},
		{"OpenAIText512", "openai", "", `{"id":"mock","choices":[{"index":0,"delta":{"content":"` + strings.Repeat("x", 512) + `"}}]}`},
		{"OpenAITools", "openai", "", `{"choices":[{"delta":{"tool_calls":[` + strings.Repeat(`{"index":0},`, 15) + `{"index":1}]}}]}`},
	} {
		b.Run(tc.name, func(b *testing.B) {
			var meter UsageMeter
			event := Event{Type: tc.kind, HasData: true, Data: []byte(tc.data)}
			at := time.Unix(1, 0)
			b.SetBytes(int64(len(event.Data)))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				meter.ObserveEvent(event, tc.format, at)
			}
			if meter.FirstOutput != at || meter.LastOutput != at {
				b.Fatal("missing generated output")
			}
		})
	}
}
