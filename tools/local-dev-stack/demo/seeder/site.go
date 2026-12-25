package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math/rand"
	"net"
	"net/http"
	"time"
)

// site is the platform as an outside program sees it: the API Gateway, with
// an API key.
type site struct {
	url, key string
	http     *http.Client
}

func newSite(url, key string) *site {
	return &site{url: url, key: key, http: &http.Client{Timeout: 15 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

func (s *site) call(ctx context.Context, method, path string, body []byte, want int, into any) error {
	req, err := http.NewRequestWithContext(ctx, method, s.url+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	if s.key != "" {
		req.Header.Set("X-Api-Key", s.key)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	answer, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != want {
		return fmt.Errorf("%s %s answered %d: %.200s", method, path, resp.StatusCode, answer)
	}
	if into == nil {
		return nil
	}
	return json.Unmarshal(answer, into)
}

// servicesAnswer returns nil once each of addrs takes connections. Until then
// a page of the site can still show an error.
func servicesAnswer(ctx context.Context, addrs []string) error {
	for _, a := range addrs {
		conn, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", a)
		if err != nil {
			return fmt.Errorf("%s does not answer: %w", a, err)
		}
		conn.Close()
	}
	return nil
}

// predictionRequest is p as a customer's program would send it.
func predictionRequest(p prediction) ([]byte, error) {
	x := p.example()
	return json.Marshal(map[string]any{
		"model_id":         modelID,
		"model_version_id": versionID,
		"events": []any{map[string]any{
			"features": x.features, "prediction": x.prediction, "ground_truth": x.label,
		}},
	})
}

// sendPredictions keeps sending changed traffic through the gateway until ctx
// ends. A prediction that is refused is dropped; the first one and then one a
// minute is reported.
func (s *site) sendPredictions(ctx context.Context, every time.Duration) {
	r := rand.New(rand.NewSource(time.Now().UnixNano()))
	tick := time.NewTicker(every)
	defer tick.Stop()
	var told time.Time
	for {
		body, err := predictionRequest(invent(r, 1, true))
		if err == nil {
			err = s.call(ctx, http.MethodPost, "/v1/predictions", body, http.StatusAccepted, nil)
		}
		if ctx.Err() != nil {
			return
		}
		if err != nil && time.Since(told) > time.Minute {
			log.Printf("a sample prediction was not accepted (the demo goes on trying): %v", err)
			told = time.Now()
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// chartReaches returns nil once the drift chart of the sample model has a
// point for the window that ends at end.
func (s *site) chartReaches(ctx context.Context, end time.Time) error {
	var series []struct {
		Points []struct {
			WindowEnd time.Time `json:"window_end"`
		} `json:"points"`
	}
	path := "/v1/models/" + modelID + "/versions/" + versionID + "/drift?window=7d&feature_name=amount&metric_type=psi"
	if err := s.call(ctx, http.MethodGet, path, nil, http.StatusOK, &series); err != nil {
		return err
	}
	points := 0
	for _, x := range series {
		for _, p := range x.Points {
			points++
			if !p.WindowEnd.Before(end) {
				return nil
			}
		}
	}
	return fmt.Errorf("the chart has %d points so far", points)
}
