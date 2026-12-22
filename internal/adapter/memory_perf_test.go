package adapter

import (
	"bytes"
	"io"
	"strings"
	"testing"

	"ai-proxy/internal/stream"
)

func TestMemoryResponseText(t *testing.T) {
	for _, tc := range []struct {
		from, to, body, want string
	}{
		{
			"anthropic", "openai",
			`{"id":"a","content":[{"type":"text","text":"a\n"},null,{"type":"text","text":42},{"type":"thinking","text":"skip"},{"type":"tool_use","id":"t","name":"f","input":{"x":1}},{"type":"text","text":""},{"type":"text","text":"b<&"}],"stop_reason":"tool_use"}`,
			`{"choices":[{"finish_reason":"tool_calls","index":0,"message":{"content":"a\nb\u003c\u0026","role":"assistant","tool_calls":[{"function":{"arguments":"{\"x\":1}","name":"f"},"id":"t","type":"function"}]}}],"id":"a","model":"mock","object":"chat.completion"}`,
		},
		{
			"openai", "responses",
			`{"id":"b","created":123,"choices":[{"message":{"content":"a\nb<&"}},{"message":{"content":"skip"}}]}`,
			`{"created_at":123,"id":"b","model":"mock","object":"response","output":[{"content":[{"annotations":[],"text":"a\nb\u003c\u0026","type":"output_text"}],"id":"msg_proxy","role":"assistant","status":"completed","type":"message"}],"output_text":"a\nb\u003c\u0026","status":"completed"}`,
		},
	} {
		got, err := ConvertResponse([]byte(tc.body), tc.from, tc.to, "mock")
		if err != nil || string(got) != tc.want {
			t.Errorf("%s -> %s: got %s (%v), want %s", tc.from, tc.to, got, err, tc.want)
		}
	}
}

func TestMemoryAnthropicMultilineDelta(t *testing.T) {
	src := "event: content_block_delta\r\ndata:" + `{"type":"content_block_delta",` + "\r\n" +
		`data: "index":0,"delta":{"type":"text_delta","text":"a\nb"}}` + "\r\n\r\n" +
		"event: message_stop\ndata:" + `{"type":"message_stop"}` + "\n\n"
	want := `data: {"choices":[{"delta":{"content":"a\nb"},"index":0}]}` + "\n\ndata: [DONE]\n\n"
	var dst strings.Builder
	var meter stream.UsageMeter
	if err := StreamConvertResponse(strings.NewReader(src), &dst, "anthropic", "openai", &meter); err != nil {
		t.Fatal(err)
	}
	if dst.String() != want || meter.FirstOutput.IsZero() || meter.LastOutput != meter.FirstOutput {
		t.Fatalf("output = %q, usage = %+v", dst.String(), meter)
	}
}

func BenchmarkMemoryResponsesRequest(b *testing.B) {
	const size = 128 << 10
	body := []byte(`{"model":"mock","stream":true,"input":"` + strings.Repeat("x", size) + `"}`)
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		out, err := ConvertRequest(body, "responses", "openai")
		if err != nil || len(out) < size {
			b.Fatalf("output = %d bytes, err = %v", len(out), err)
		}
	}
}

func BenchmarkMemoryResponseConversion(b *testing.B) {
	// Hold total text at 128 KiB to isolate the cost of splitting it across blocks.
	const size = 128 << 10
	for _, tc := range []struct {
		name, from, to string
		blocks         int
	}{
		{"Anthropic1", "anthropic", "openai", 1},
		{"Anthropic16", "anthropic", "openai", 16},
		{"Anthropic256", "anthropic", "openai", 256},
		{"Responses", "openai", "responses", 1},
	} {
		b.Run(tc.name, func(b *testing.B) {
			var body []byte
			if tc.from == "openai" {
				body = []byte(`{"id":"b","created":123,"choices":[{"message":{"content":"` + strings.Repeat("x", size) + `"}}]}`)
			} else {
				block := `{"type":"text","text":"` + strings.Repeat("x", size/tc.blocks) + `"}`
				body = []byte(`{"id":"a","content":[` + strings.Repeat(block+",", tc.blocks-1) + block + `]}`)
			}
			b.SetBytes(int64(len(body)))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				out, err := ConvertResponse(body, tc.from, tc.to, "mock")
				if err != nil || len(out) < size {
					b.Fatalf("output = %d bytes, err = %v", len(out), err)
				}
			}
		})
	}
}

func BenchmarkMemoryStreamConversion(b *testing.B) {
	for _, tc := range []struct {
		name, from, to string
		count, size    int
	}{
		{"Responses64x512", "openai", "responses", 64, 512},
		{"Responses24x32768", "openai", "responses", 24, 32768},
		{"Anthropic64x512", "openai", "anthropic", 64, 512},
		{"OpenAI64x512", "anthropic", "openai", 64, 512},
	} {
		b.Run(tc.name, func(b *testing.B) {
			content := strings.Repeat("x", tc.size)
			delta := `data: {"id":"mock","created":123,"choices":[{"index":0,"delta":{"content":"` + content + `"}}]}` + "\n\n"
			end := `data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n" +
				`data: {"choices":[],"usage":{"prompt_tokens":7,"completion_tokens":4}}` + "\n\ndata: [DONE]\n\n"
			if tc.from == "anthropic" {
				delta = "event: content_block_delta\n" + `data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"` + content + `"}}` + "\n\n"
				end = "event: message_delta\n" + `data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"input_tokens":7,"output_tokens":4}}` + "\n\n" +
					"event: message_stop\n" + `data: {"type":"message_stop"}` + "\n\n"
			}
			src := []byte(strings.Repeat(delta, tc.count) + end)
			b.SetBytes(int64(len(src)))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				var meter stream.UsageMeter
				if err := StreamConvertResponse(bytes.NewReader(src), io.Discard, tc.from, tc.to, &meter); err != nil {
					b.Fatal(err)
				}
				if counts, ok := meter.Counts(tc.from); !ok || counts.Input != 7 || counts.Output != 4 || meter.FirstOutput.IsZero() {
					b.Fatalf("unexpected usage: %+v", meter)
				}
			}
		})
	}
}
