package handlers

import (
	"bufio"
	"context"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/mrrobotisreal/media_manipulator_api/internal/config"
)

// http.Server.Shutdown waits for every request already being served and does not
// cancel their contexts. A job event stream for a job that is still running only
// ends on a terminal state or a client disconnect, so before SetShutdown each open
// stream held a restart for the full 30 s shutdown deadline ("graceful shutdown
// failed: context deadline exceeded").

// serveOneStream starts a real server with one job event stream open and returns
// how long Shutdown took (bounded by limit).
func serveOneStream(t *testing.T, shutdown <-chan struct{}, signal func(), limit time.Duration) (time.Duration, error) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	jm, job := ownedJob(t, nil) // no owner: the ownership check lets it through
	h := &ConversionHandler{cfg: &config.Config{}, jobManager: jm}
	h.SetShutdown(shutdown)
	r := gin.New()
	r.GET("/api/job/:jobId/events", h.StreamJobEvents)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: r, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()

	resp, err := http.Get("http://" + ln.Addr().String() + "/api/job/" + job.ID + "/events")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	// Wait for the first snapshot, so the handler is inside its loop.
	line, err := bufio.NewReader(resp.Body).ReadString('\n')
	if err != nil || !strings.HasPrefix(line, "event: update") {
		t.Fatalf("first line %q, err %v", line, err)
	}
	if job.Status == "completed" || job.Status == "failed" {
		t.Fatalf("job must still be running for this test, got %q", job.Status)
	}

	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	start := time.Now()
	signal()
	err = srv.Shutdown(ctx)
	return time.Since(start), err
}

func TestJobEventsStreamEndsWhenShutdownStarts(t *testing.T) {
	appCtx, stop := context.WithCancel(context.Background())
	defer stop()
	took, err := serveOneStream(t, appCtx.Done(), stop, 5*time.Second)
	if err != nil {
		t.Fatalf("Shutdown with an open job stream: %v after %s; the stream did not end on the shutdown signal", err, took)
	}
	if took > 2*time.Second {
		t.Fatalf("Shutdown took %s; want well under the deadline", took)
	}
}

// Without the signal the stream holds Shutdown until its deadline: this is the
// restart delay the signal removes.
func TestJobEventsStreamWithoutShutdownSignalHoldsShutdown(t *testing.T) {
	took, err := serveOneStream(t, nil, func() {}, 700*time.Millisecond)
	if err == nil {
		t.Fatalf("Shutdown returned in %s with a stream open and no shutdown signal; expected the deadline", took)
	}
}
