package middleware

import (
	"io"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/gin-gonic/gin"
)

func TestDetectionReplayAndReadErrors(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(detectFormat(4096))
	payload := `{"content":"` + strings.Repeat("a", 4082) + `"}`
	r.POST("/", func(c *gin.Context) {
		got, err := io.ReadAll(c.Request.Body)
		if err != nil || string(got) != payload || string(c.MustGet(CtxBodyKey).([]byte)) != payload {
			t.Error("replayed and cached payloads must match the input")
		}
		c.Status(200)
	})
	for _, tc := range []struct {
		r    io.Reader
		want int
	}{
		{iotest.OneByteReader(strings.NewReader(payload)), 200},
		{iotest.DataErrReader(strings.NewReader(payload)), 200},
		{io.MultiReader(strings.NewReader(payload), iotest.ErrReader(io.ErrUnexpectedEOF)), 400},
		{strings.NewReader(payload + " "), 413},
	} {
		req := httptest.NewRequest("POST", "/", tc.r)
		req.ContentLength = -1
		res := httptest.NewRecorder()
		r.ServeHTTP(res, req)
		if res.Code != tc.want {
			t.Errorf("status %d, want %d", res.Code, tc.want)
		}
	}
}

func BenchmarkIngress(b *testing.B) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(DetectFormat())
	r.POST("/chat/completions", func(c *gin.Context) { c.Status(200) })
	for _, n := range []int{1024, 128 << 10, 4 << 20} {
		payload := `{"model":"P1","messages":[{"content":"` + strings.Repeat("a", n) + `"}]}`
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				req := httptest.NewRequest("POST", "/chat/completions", strings.NewReader(payload))
				w := httptest.NewRecorder()
				r.ServeHTTP(w, req)
				if w.Code != 200 {
					b.Fatal(w.Code)
				}
			}
		})
	}
}
