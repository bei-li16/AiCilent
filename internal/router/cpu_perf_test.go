package router

import (
	"strings"
	"testing"

	"ai-proxy/internal/config"
)

func TestAnthropicReasoningFieldDetection(t *testing.T) {
	prefix := `{"messages":[{"role":"user","content":"` + strings.Repeat(`line\n`, 4096) + `"}],"n":9007199254740993`
	for _, tc := range []struct {
		name, fields, from string
	}{
		{"omitted", "", ""},
		{"escaped thinking", `,"th\u0069nking" : {"type":" DISABLED "}`, " DISABLED "},
		{"escaped output", `,"outp\u0075t_config":{"eff\u006frt":"no\u006ee"}`, "none"},
		{"escaped legacy", `,"reasoning\u005feffort":" NONE "`, " NONE "},
		{"invalid escape suffix", `,"reasoning_effort\q":"none"`, "none"},
		{"invalid UTF-8 key", `,"th` + "\xff" + `inking":{"type":"disabled"}`, ""},
		{"UTF-8 text", `,"text":"` + "\u4f60\u597d" + `"`, ""},
		{"nested", `,"metadata":{"thinking":{"type":"disabled"},"reasoning_effort":"none"}`, ""},
		{"duplicate", `,"thinking":{"type":"enabled"},"thinking":{"type":"disabled"}`, ""},
		{"wrong types", `,"thinking":{"type":null},"output_config":{"effort":false},"reasoning_effort":["none"]`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := prefix + tc.fields + "}"
			body := []byte(input)
			got, from, to := normalizeAnthropicReasoning(body, "")
			want := input
			if tc.from != "" {
				want = prefix + "}"
			}
			if from != tc.from || to != "" {
				t.Fatalf("effort %q -> %q, want %q -> empty", from, to, tc.from)
			}
			if string(got) != want {
				t.Fatal("unexpected request bytes")
			}
			if string(body) != input {
				t.Fatal("mutated request used for fallback")
			}
		})
	}
}

func BenchmarkCPUAnthropicPreparation(b *testing.B) {
	p := &config.Provider{ModelID: "mock", Format: "anthropic"}
	const explicit = `,"thinking":{"type":"adaptive"},"output_config":{"effort":"high"}`
	for _, tc := range []struct {
		name   string
		size   int
		fields string
	}{
		{"small", 64, ""},
		{"perfprobe", 128 << 10, ""},
		{"large", 1 << 20, ""},
		{"explicit", 128 << 10, explicit},
		{"large-explicit", 1 << 20, explicit},
		{"middle-three", 64 << 10, explicit + `,"reasoning_effort":"high","metadata":{"text":"` + strings.Repeat("a", 64<<10) + `"}`},
		{"disabled", 128 << 10, `,"thinking":{"type":"disabled"}`},
		{"escaped", 128 << 10, `,"th\u0069nking":{"type":"disabled"}`},
		{"large-escaped", 1 << 20, `,"th\u0069nking":{"type":"adaptive"}`},
	} {
		b.Run(tc.name, func(b *testing.B) {
			body := []byte(`{"messages":[{"content":"` + strings.Repeat("a", tc.size) + `","role":"user"}],"model":"P1","stream":true` + tc.fields + "}")
			b.ReportAllocs()
			b.SetBytes(int64(len(body)))
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				prepareProviderRequest(body, p, "max")
			}
		})
	}
}
