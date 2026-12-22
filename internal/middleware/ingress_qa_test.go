package middleware

import (
	"bytes"
	"flag"
	"fmt"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/gin-gonic/gin"
)

var qaBodyLimit = flag.Bool("qa-body-limit", false, "exercise the full 50 MiB ingress limit")

type qaSpaces struct{}

func (qaSpaces) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = ' '
	}
	return len(p), nil
}

func TestIngressHardLimitQA(t *testing.T) {
	if !*qaBodyLimit {
		t.Skip("set -qa-body-limit for full-size ingress fixtures")
	}
	gin.SetMode(gin.TestMode)
	const limit = 50 << 20
	r := gin.New()
	r.POST("/", DetectFormat(), func(c *gin.Context) {
		replayed, err := io.Copy(io.Discard, c.Request.Body)
		if err != nil || replayed != limit || len(c.MustGet(CtxBodyKey).([]byte)) != limit {
			t.Errorf("invalid replay length %d: %v", replayed, err)
		}
		c.Status(204)
	})
	for _, tc := range []struct{ size, declared, status int }{
		{limit, limit, 204}, {limit, 1, 204}, {limit + 1, 1, 413},
	} {
		// Generate the body lazily to avoid holding a second 50 MiB copy.
		body := &countingBody{Reader: io.MultiReader(strings.NewReader("{}"), io.LimitReader(qaSpaces{}, int64(tc.size-2)))}
		req := httptest.NewRequest("POST", "/", nil)
		req.Body, req.ContentLength = body, int64(tc.declared)
		res := httptest.NewRecorder()
		r.ServeHTTP(res, req)
		if res.Code != tc.status || body.read != tc.size {
			t.Fatalf("size=%d declared=%d: status=%d bytes=%d", tc.size, tc.declared, res.Code, body.read)
		}
	}
}

// A positive length can guide allocation, but it must not truncate replay,
// bypass the actual read cap, or turn a partial read into a valid request.
func TestDeclaredLengthReplayQA(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const limit = 8192
	const suffix = `{"model":"P1","system":"at end"}`
	for _, tc := range []struct {
		size, declared, status int
	}{
		{4095, 4095, 204}, {4096, 4096, 204}, {4097, 4097, 204},
		{4097, limit, 204}, {limit, 1, 204}, {limit + 1, 4096, 413},
		{4096, limit, 400},
	} {
		body := strings.Repeat(" ", tc.size-len(suffix)) + suffix
		var reader io.Reader = iotest.HalfReader(strings.NewReader(body))
		if tc.status == 400 {
			reader = io.MultiReader(reader, iotest.ErrReader(io.ErrUnexpectedEOF))
		}
		r := gin.New()
		r.POST("/", detectFormat(limit), func(c *gin.Context) {
			replay, err := io.ReadAll(c.Request.Body)
			if err != nil || string(replay) != body || string(c.MustGet(CtxBodyKey).([]byte)) != body || GetRequestFormat(c) != "anthropic" {
				t.Errorf("size=%d declared=%d: invalid body or format after replay: %v", tc.size, tc.declared, err)
			}
			c.Status(204)
		})
		req := httptest.NewRequest("POST", "/", reader)
		req.ContentLength = int64(tc.declared)
		res := httptest.NewRecorder()
		r.ServeHTTP(res, req)
		if res.Code != tc.status {
			t.Errorf("size=%d declared=%d: got %d, want %d", tc.size, tc.declared, res.Code, tc.status)
		}
	}
}

func TestIngressThresholdQA(t *testing.T) {
	if testing.Short() {
		t.Skip("full-size ingress fixtures")
	}
	gin.SetMode(gin.TestMode)
	for _, threshold := range []int{32 << 10, 8 << 20} {
		checkIngressThresholdQA(t, threshold)
	}
}

func checkIngressThresholdQA(t *testing.T, threshold int) {
	t.Helper()
	const suffix = `{"model":"P1","system":"at end"}`
	payload := strings.Repeat(" ", threshold+1-len(suffix)) + suffix
	var replay bytes.Buffer
	for _, size := range []int{threshold - 1, threshold, threshold + 1} {
		raw := payload[len(payload)-size:]
		for _, tc := range []struct {
			name     string
			declared int
			readErr  bool
			withData bool
		}{
			{"exact", size, false, false},
			{"short-hint", size - 1, false, false},
			{"long-hint", size + 2, false, false},
			{"unknown", -1, false, true},
			{"late-error", size, true, false},
			{"short-hint-error", size - 2, true, true},
		} {
			t.Run(fmt.Sprintf("%d/%s", size, tc.name), func(t *testing.T) {
				var reader io.Reader = strings.NewReader(raw)
				want := 204
				if tc.readErr {
					// Even a complete JSON document must not hide a transport error.
					reader = io.MultiReader(reader, iotest.ErrReader(io.ErrUnexpectedEOF))
					want = 400
				}
				if tc.withData {
					reader = iotest.DataErrReader(reader)
				}
				body := &countingBody{Reader: reader}
				req := httptest.NewRequest("POST", "/", nil)
				req.Body, req.ContentLength = body, int64(tc.declared)
				res := httptest.NewRecorder()
				r := gin.New()
				r.POST("/", DetectFormat(), func(c *gin.Context) {
					if tc.readErr {
						t.Fatal("forwarded a request after a read failure")
					}
					replay.Reset()
					_, err := io.Copy(&replay, c.Request.Body)
					if err != nil || replay.String() != raw || string(c.MustGet(CtxBodyKey).([]byte)) != raw || GetRequestFormat(c) != "anthropic" {
						t.Fatalf("invalid replay, cache or format: %v", err)
					}
					c.Status(204)
				})
				r.ServeHTTP(res, req)
				if res.Code != want || body.read != size || res.Body.Len() != 0 {
					t.Fatalf("declared=%d status=%d read=%d response=%q", tc.declared, res.Code, body.read, res.Body)
				}
			})
		}
	}
}
