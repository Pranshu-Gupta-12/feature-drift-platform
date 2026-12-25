package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestSite_SendsPredictionsWithTheKeyAndGoesOnAfterARefusal(t *testing.T) {
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/v1/predictions" || r.Header.Get("X-Api-Key") != "k" {
			t.Errorf("%s %s with key %q", r.Method, r.URL.Path, r.Header.Get("X-Api-Key"))
		}
		if n.Add(1) == 1 {
			http.Error(w, "not yet", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()
	ctx, stop := context.WithCancel(context.Background())
	ended := make(chan struct{})
	go func() { newSite(srv.URL, "k").sendPredictions(ctx, 10*time.Millisecond); close(ended) }()
	for deadline := time.Now().Add(10 * time.Second); n.Load() < 4; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d predictions sent", n.Load())
		}
	}
	stop()
	select {
	case <-ended:
	case <-time.After(10 * time.Second):
		t.Fatal("sending did not stop")
	}
}

func TestSite_ChartIsReadyAtTheEndOfTheEarlierPredictions(t *testing.T) {
	end := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	last := end.Add(-window)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if want := "/v1/models/" + modelID + "/versions/" + versionID + "/drift"; r.URL.Path != want {
			t.Errorf("path %s", r.URL.Path)
		}
		fmt.Fprintf(w, `[{"feature_name":"amount","points":[{"window_end":%q}]}]`, last.Format(time.RFC3339))
	}))
	defer srv.Close()
	s := newSite(srv.URL, "k")
	if s.chartReaches(context.Background(), end) == nil {
		t.Error("ready one window early")
	}
	last = end
	if err := chartReady(context.Background(), s, end, end.Add(time.Hour)); err != nil {
		t.Error(err)
	}
	srv.Close()
	if err := chartReady(context.Background(), s, end, end.Add(8*24*time.Hour)); err != nil {
		t.Errorf("a demo started again after a week waits for a chart that can no longer show its first day: %v", err)
	}
}

func TestServicesAnswer_NamesTheOneThatDoesNot(t *testing.T) {
	open := httptest.NewServer(http.NotFoundHandler())
	defer open.Close()
	closed := httptest.NewServer(http.NotFoundHandler())
	up, down := open.Listener.Addr().String(), closed.Listener.Addr().String()
	if err := servicesAnswer(context.Background(), []string{up, down}); err != nil {
		t.Errorf("both take connections: %v", err)
	}
	closed.Close()
	if err := servicesAnswer(context.Background(), []string{up, down}); err == nil || !strings.Contains(err.Error(), down) {
		t.Errorf("one does not answer: %v", err)
	}
}
