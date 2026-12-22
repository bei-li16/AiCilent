package router

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// Keep the 9657a7a1 implementation as the byte-for-byte differential oracle.
func originalNormalizeDeveloperRole(body []byte) []byte {
	if !gjson.ValidBytes(body) {
		return body
	}
	messages := gjson.GetBytes(body, "messages")
	if !messages.IsArray() {
		return body
	}
	messages.ForEach(func(index, message gjson.Result) bool {
		if role := message.Get("role"); role.Type == gjson.String && role.Str == "developer" {
			if changed, err := sjson.SetBytes(body, fmt.Sprintf("messages.%d.role", index.Int()), "system"); err == nil {
				body = changed
			}
		}
		return true
	})
	return body
}

func TestDeveloperRoleDifferential(t *testing.T) {
	for _, tc := range []struct{ name, input string }{
		{"empty", ""},
		{"no messages", `{"input":"hello"}`},
		{"omitted", `{"messages":[{"role":"user","content":"one\ntwo"}]}`},
		{"multiple", `{"messages":[{"role":"developer","n":9007199254740993},{"role":"user"},{"role":"developer"}]}`},
		{"escaped value", `{"messages":[{"role":"devel\u006fper"}]}`},
		{"escaped keys", `{"mess\u0061ges":[{"r\u006fle":"\u0064eveloper"}]}`},
		{"duplicate role", `{"messages":[{"role":"user","role":"developer"},{"role":"developer","role":"user"}]}`},
		{"duplicate messages", `{"messages":[],"messages":[{"role":"developer"}]}`},
		{"false positive", `{"messages":[{"role":"user","content":"developer","nested":{"role":"developer"}}]}`},
		{"escaped text", `{"messages":[{"content":"\u4f60\u597d"}]}`},
		{"wrong types", `{"messages":[null,3,"developer",{"role":["developer"]},{"role":"Developer"}]}`},
		{"malformed", `{"messages":[{"role":"developer"}]`},
		{"invalid escape", `{"messages":[{"role":"devel\qoper"}]}`},
		{"invalid UTF-8", `{"messages":[{"role":"dev` + "\xff" + `eloper"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(tc.input)
			want := originalNormalizeDeveloperRole(bytes.Clone(body))
			got := normalizeDeveloperRole(body)
			if !bytes.Equal(got, want) {
				t.Fatalf("got %q, want %q", got, want)
			}
			if string(body) != tc.input {
				t.Fatal("modified original request")
			}
		})
	}
}

func BenchmarkDeveloperRole(b *testing.B) {
	for _, size := range []int{128 << 10, 1 << 20} {
		for _, tc := range []struct{ name, role string }{
			{"absent", "user"},
			{"explicit", "developer"},
			{"escaped", `devel\u006fper`},
		} {
			b.Run(fmt.Sprintf("%dKiB-%s", size>>10, tc.name), func(b *testing.B) {
				body := []byte(`{"model":"P1","messages":[{"role":"` + tc.role + `","content":"` + strings.Repeat("a", size) + `"}]}`)
				b.ReportAllocs()
				b.SetBytes(int64(len(body)))
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					normalizeDeveloperRole(body)
				}
			})
		}
	}
}
