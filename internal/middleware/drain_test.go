package middleware

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"net/http/httptest"

	"github.com/gin-gonic/gin"
)

func httptestRecorder() *httptest.ResponseRecorder { return httptest.NewRecorder() }

// drainServer serves two routes behind the drain: an event stream that only ends
// when its request context does (like every SSE handler here), and a slow
// ordinary request.
func drainServer(t *testing.T, d *Drain) (*http.Server, string) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	if d != nil {
		r.Use(d.Middleware())
	}
	r.GET("/api/stream/:token", func(c *gin.Context) {
		c.Header("Content-Type", "text/event-stream")
		c.Status(http.StatusOK)
		_, _ = io.WriteString(c.Writer, "data: hello\n\n")
		c.Writer.Flush()
		<-c.Request.Context().Done()
	})
	r.GET("/api/slow", func(c *gin.Context) {
		select {
		case <-time.After(300 * time.Millisecond):
			c.String(http.StatusOK, "done")
		case <-c.Request.Context().Done():
			c.String(http.StatusServiceUnavailable, "cancelled")
		}
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: r, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	return srv, "http://" + ln.Addr().String()
}

func openStream(t *testing.T, base string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, base+"/api/stream/secret-token-123", nil)
	req.Header.Set("Accept", "text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if line, err := bufio.NewReader(resp.Body).ReadString('\n'); err != nil || !strings.HasPrefix(line, "data: hello") {
		t.Fatalf("first line %q, err %v", line, err)
	}
	return resp
}

func TestDrainEndsOpenStreamsWhenShutdownStarts(t *testing.T) {
	app, stop := context.WithCancel(context.Background())
	defer stop()
	srv, base := drainServer(t, NewDrain(app))
	resp := openStream(t, base)
	defer resp.Body.Close()

	stop() // SIGTERM
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	if err := srv.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown with an open stream: %v after %s", err, time.Since(start))
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("Shutdown took %s", took)
	}
}

// The restart delay itself: with no drain, one open stream holds Shutdown to its deadline.
func TestWithoutDrainAnOpenStreamHoldsShutdown(t *testing.T) {
	srv, base := drainServer(t, nil)
	resp := openStream(t, base)
	defer resp.Body.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
	defer cancel()
	if err := srv.Shutdown(ctx); err == nil {
		t.Fatal("Shutdown returned with a stream open and no drain; expected the deadline")
	}
}

func TestDrainLetsOrdinaryRequestsFinish(t *testing.T) {
	app, stop := context.WithCancel(context.Background())
	defer stop()
	srv, base := drainServer(t, NewDrain(app))
	got := make(chan string, 1)
	go func() {
		resp, err := http.Get(base + "/api/slow")
		if err != nil {
			got <- "error: " + err.Error()
			return
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		got <- string(b)
	}()
	time.Sleep(50 * time.Millisecond)
	stop()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if body := <-got; body != "done" {
		t.Fatalf("an ordinary request was cut short by shutdown: %q", body)
	}
}

func TestDrainOpenNamesRoutesNotPaths(t *testing.T) {
	app, stop := context.WithCancel(context.Background())
	defer stop()
	d := NewDrain(app)
	srv, base := drainServer(t, d)
	resp := openStream(t, base)
	open := d.Open()
	if len(open) != 1 || !strings.HasPrefix(open[0], "GET /api/stream/:token (stream, ") {
		t.Fatalf("Open() = %q", open)
	}
	if strings.Contains(strings.Join(open, " "), "secret-token-123") {
		t.Fatal("Open() leaked a path token")
	}
	resp.Body.Close()
	stop()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
	deadline := time.Now().Add(2 * time.Second)
	for len(d.Open()) != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if left := d.Open(); len(left) != 0 {
		t.Fatalf("still open after shutdown: %q", left)
	}
}

// A POST that asks for a stream (Medi's reply, the MCP endpoint) ends on its
// own and handles shutdown itself: the drain leaves it alone.
func TestDrainLeavesPostStreamsAlone(t *testing.T) {
	app, stop := context.WithCancel(context.Background())
	defer stop()
	d := NewDrain(app)
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(d.Middleware())
	cancelled := make(chan bool, 1)
	r.POST("/api/reply", func(c *gin.Context) {
		stop()
		select {
		case <-c.Request.Context().Done():
			cancelled <- true
		case <-time.After(100 * time.Millisecond):
			cancelled <- false
		}
	})
	req, _ := http.NewRequest(http.MethodPost, "/api/reply", nil)
	req.Header.Set("Accept", "text/event-stream")
	w := httptestRecorder()
	r.ServeHTTP(w, req)
	if <-cancelled {
		t.Fatal("the drain cancelled a POST stream")
	}
}

func TestNilDrainPassesThrough(t *testing.T) {
	var d *Drain
	if d.Open() != nil {
		t.Fatal("nil Open")
	}
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(d.Middleware())
	r.GET("/x", func(c *gin.Context) { c.String(http.StatusOK, "ok") })
	w := httptestRecorder()
	req, _ := http.NewRequest(http.MethodGet, "/x", nil)
	r.ServeHTTP(w, req)
	if w.Body.String() != "ok" {
		t.Fatalf("got %q", w.Body.String())
	}
}

func TestIsEventStream(t *testing.T) {
	for accept, want := range map[string]bool{
		"text/event-stream":                   true,
		"application/json, text/event-stream": true,
		"Text/Event-Stream":                   true,
		"application/json":                    false,
		"":                                    false,
		"text/html,application/xhtml+xml,*/*": false,
	} {
		if got := IsEventStream(accept); got != want {
			t.Errorf("IsEventStream(%q) = %v, want %v", accept, got, want)
		}
	}
}
