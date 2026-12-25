package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	maxOpen     = 2000             // requests without an answer yet; more than that counts as failed
	answerLimit = 15 * time.Second // the platform itself gives up after 10
)

// target is one API key with a model version its workspace owns. Rows are
// sent one by one, again and again.
type target struct {
	Key       string            `json:"key"`
	ModelID   string            `json:"model_id"`
	VersionID string            `json:"model_version_id"`
	Rows      []json.RawMessage `json:"rows"`

	bodies [][]byte
}

// readTargets names no key in its errors.
func readTargets(path string) ([]target, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var out []target
	if json.Unmarshal(b, &out) != nil || len(out) == 0 {
		return nil, errors.New("the targets file must be a JSON list of targets")
	}
	for i := range out {
		t := &out[i]
		if t.Key == "" || t.ModelID == "" || t.VersionID == "" || len(t.Rows) == 0 {
			return nil, fmt.Errorf("target %d needs key, model_id, model_version_id and rows", i+1)
		}
		for _, row := range t.Rows {
			body, err := json.Marshal(map[string]any{"model_id": t.ModelID, "model_version_id": t.VersionID, "events": []json.RawMessage{row}})
			if err != nil {
				return nil, fmt.Errorf("target %d: a row is not JSON", i+1)
			}
			t.bodies = append(t.bodies, body)
		}
	}
	return out, nil
}

// result is what happened at one rate. The times are of the accepted
// predictions, in milliseconds.
type result struct {
	Rate     float64 `json:"rate"`
	Seconds  float64 `json:"seconds"`
	Sent     int     `json:"sent"`
	Accepted int     `json:"accepted"`
	Refused  int     `json:"refused"` // over the speed limit (429)
	Failed   int     `json:"failed"`
	P50      float64 `json:"p50_ms"`
	P95      float64 `json:"p95_ms"`
	P99      float64 `json:"p99_ms"`
	Max      float64 `json:"max_ms"`
}

func (r *result) times(ms []float64) {
	if len(ms) == 0 {
		return
	}
	sort.Float64s(ms)
	at := func(share float64) float64 {
		return math.Round(ms[int(math.Ceil(share*float64(len(ms))))-1]*10) / 10
	}
	r.P50, r.P95, r.P99, r.Max = at(0.50), at(0.95), at(0.99), at(1)
}

type sender struct {
	url     string
	targets []target
	client  *http.Client
	open    chan struct{}

	mu     sync.Mutex
	log    io.Writer
	logErr error
	next   int // of all predictions sent, so that every target has its turn
}

func newSender(site string, targets []target, log io.Writer) *sender {
	return &sender{
		url:     strings.TrimSuffix(site, "/") + "/v1/predictions",
		targets: targets,
		log:     log,
		open:    make(chan struct{}, maxOpen),
		client: &http.Client{
			Timeout:       answerLimit,
			Transport:     &http.Transport{MaxIdleConnsPerHost: maxOpen, IdleConnTimeout: 30 * time.Second, DisableCompression: true},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }, // the key stays here
		},
	}
}

// run sends at this rate whatever the answers do, as many customers would.
// A prediction's time counts from the moment it was due, so waiting is never
// hidden.
func (s *sender) run(ctx context.Context, rate float64, length time.Duration) result {
	total := int(math.Round(rate * length.Seconds()))
	r := result{Rate: rate}
	var (
		wg sync.WaitGroup
		mu sync.Mutex
		ms []float64
	)
	start := time.Now()
	for i := 0; i < total && ctx.Err() == nil; i++ {
		due := start.Add(time.Duration(float64(i) / rate * float64(time.Second)))
		if wait := time.Until(due); wait > 0 {
			time.Sleep(wait)
		}
		t := &s.targets[s.next%len(s.targets)]
		body := t.bodies[s.next/len(s.targets)%len(t.bodies)]
		s.next++
		r.Sent++
		select {
		case s.open <- struct{}{}:
		default:
			mu.Lock()
			r.Failed++
			mu.Unlock()
			s.note(due, 0, 0, "")
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-s.open }()
			status, id := s.send(t.Key, body)
			took := time.Since(due)
			s.note(due, status, took, id)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case status == http.StatusAccepted && id != "":
				r.Accepted++
				ms = append(ms, float64(took.Microseconds())/1000)
			case status == http.StatusTooManyRequests:
				r.Refused++
			default:
				r.Failed++
			}
		}()
	}
	wg.Wait()
	r.Seconds = math.Round(time.Since(start).Seconds()*10) / 10
	r.times(ms)
	return r
}

// send returns the status, 0 without an answer, and the accepted event's ID.
func (s *sender) send(key string, body []byte) (status int, id string) {
	req, err := http.NewRequest(http.MethodPost, s.url, bytes.NewReader(body))
	if err != nil {
		return 0, ""
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Api-Key", key)
	resp, err := s.client.Do(req)
	if err != nil {
		return 0, ""
	}
	defer resp.Body.Close()
	var a struct {
		EventID string `json:"event_id"`
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if err == nil && resp.StatusCode == http.StatusAccepted {
		_ = json.Unmarshal(b, &a)
	}
	return resp.StatusCode, a.EventID
}

// note writes a line: when the prediction was due (Unix milliseconds), the
// status, the time it took in milliseconds, and its ID.
func (s *sender) note(due time.Time, status int, took time.Duration, id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.log == nil || s.logErr != nil {
		return
	}
	_, s.logErr = fmt.Fprintf(s.log, "%d\t%d\t%.1f\t%s\n", due.UnixMilli(), status, float64(took.Microseconds())/1000, id)
}
