//go:build gui

package main

import (
	"encoding/json"
	"io"
	"strings"
	"testing"
)

func previousRunning(r io.Reader) bool {
	var stats map[string]interface{}
	json.NewDecoder(r).Decode(&stats)
	running, _ := stats["running"].(bool)
	return running
}

func TestRunningEquivalence(t *testing.T) {
	for _, body := range []string{
		`{"running": true, "providers":[{"running":false}]}`, `{"running":false}`,
		`{"Running": true}`, `{"running":true,"running":null}`, `{"running":true,"running":false}`,
		`{"run\u006eing":true}`, `{"running":"true"}`, `{"running":1}`,
		`{"running":true`, `{}`, `null`, `{"running":true}extra`,
	} {
		if readRunning(strings.NewReader(body)) != previousRunning(strings.NewReader(body)) {
			t.Fatalf("changed forward state for %q", body)
		}
	}
}

func BenchmarkStatusPolling(b *testing.B) {
	provider := `{"name":"mock","priority":2,"model_id":"mock","total":50,"success":45,"rate":90}`
	body := `{"running":true,"providers":[` + strings.Repeat(provider+",", 89) + provider +
		`],"latency_curve":[` + strings.Repeat("0.15,", 239) + "0.2]}"
	for _, tc := range []struct {
		name string
		read func(io.Reader) bool
	}{
		{"original", previousRunning}, {"current", readRunning},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if !tc.read(strings.NewReader(body)) {
					b.Fatal("missing running state")
				}
			}
		})
	}
}
