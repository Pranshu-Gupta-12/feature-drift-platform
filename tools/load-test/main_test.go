package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	keyA = "fddp_test_key_a"
	keyB = "fddp_test_key_b"
)

func twoTargets(t *testing.T) []target {
	t.Helper()
	p := filepath.Join(t.TempDir(), "targets.json")
	body := `[{"key":"` + keyA + `","model_id":"m1","model_version_id":"v1","rows":[{"features":{"amount":1},"prediction":{"ok":true}},{"features":{"amount":2},"prediction":{"ok":false}}]},
	          {"key":"` + keyB + `","model_id":"m2","model_version_id":"v2","rows":[{"features":{"amount":3},"prediction":{"ok":true}}]}]`
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := readTargets(p)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// site answers every prediction with h, and accepts it when h is nil.
func site(t *testing.T, h http.HandlerFunc) string {
	t.Helper()
	var n atomic.Int64
	if h == nil {
		h = func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusAccepted)
			fmt.Fprintf(w, `{"event_id":"e%d"}`, n.Add(1))
		}
	}
	s := httptest.NewServer(h)
	t.Cleanup(s.Close)
	return s.URL
}

func TestRun_SendsAtTheRateToEveryTargetInTurn(t *testing.T) {
	var mu sync.Mutex
	seen := map[string]int{}
	var n int
	url := site(t, func(w http.ResponseWriter, r *http.Request) {
		var b struct {
			ModelID   string            `json:"model_id"`
			VersionID string            `json:"model_version_id"`
			Events    []json.RawMessage `json:"events"`
		}
		if err := json.NewDecoder(r.Body).Decode(&b); err != nil || len(b.Events) != 1 || r.URL.Path != "/v1/predictions" || r.Method != http.MethodPost {
			t.Errorf("%s %s: %v, %d events", r.Method, r.URL.Path, err, len(b.Events))
		}
		mu.Lock()
		defer mu.Unlock()
		seen[r.Header.Get("X-Api-Key")+" "+b.ModelID+" "+b.VersionID+" "+string(b.Events[0])]++
		n++
		w.WriteHeader(http.StatusAccepted)
		fmt.Fprintf(w, `{"event_id":"e%d"}`, n)
	})
	var log strings.Builder
	start := time.Now()
	r := newSender(url, twoTargets(t), &log).run(context.Background(), 200, 600*time.Millisecond)
	if took := time.Since(start); took < 550*time.Millisecond || took > 3*time.Second {
		t.Errorf("120 at 200 a second took %v", took)
	}
	if r.Sent != 120 || r.Accepted != 120 || r.Refused+r.Failed != 0 || r.Rate != 200 {
		t.Errorf("result %+v", r)
	}
	want := map[string]int{
		keyA + ` m1 v1 {"features":{"amount":1},"prediction":{"ok":true}}`:  30,
		keyA + ` m1 v1 {"features":{"amount":2},"prediction":{"ok":false}}`: 30,
		keyB + ` m2 v2 {"features":{"amount":3},"prediction":{"ok":true}}`:  60,
	}
	if fmt.Sprint(seen) != fmt.Sprint(want) {
		t.Errorf("sent %v, want %v", seen, want)
	}
	ids := map[string]bool{}
	for sc := bufio.NewScanner(strings.NewReader(log.String())); sc.Scan(); {
		f := strings.Split(sc.Text(), "\t") // when it was due, status, milliseconds, event ID
		if len(f) != 4 || f[1] != "202" {
			t.Fatalf("log line %q", sc.Text())
		}
		ids[f[3]] = true
	}
	if len(ids) != 120 || strings.Contains(log.String(), "fddp_test_key") {
		t.Errorf("%d different IDs in the log, or a key", len(ids))
	}
}

// A slow site must not slow the sender down: that would hide the waiting.
func TestRun_KeepsTheRateWhileTheSiteIsStuck(t *testing.T) {
	begin := time.Now()
	url := site(t, func(w http.ResponseWriter, _ *http.Request) {
		if d := 400*time.Millisecond - time.Since(begin); d > 0 {
			time.Sleep(d)
		}
		w.WriteHeader(http.StatusAccepted)
		fmt.Fprint(w, `{"event_id":"e"}`)
	})
	r := newSender(url, twoTargets(t), nil).run(context.Background(), 100, 400*time.Millisecond)
	if r.Sent != 40 || r.Accepted != 40 {
		t.Fatalf("result %+v", r)
	}
	if r.P99 < 300 || r.P50 < 100 || r.P50 > r.P95 || r.P95 > r.P99 || r.P99 > r.Max {
		t.Errorf("times %+v: the requests sent into the pause waited up to 0.4 s", r)
	}
}

type slowLog struct{}

func (slowLog) Write(b []byte) (int, error) {
	time.Sleep(60 * time.Millisecond)
	return len(b), nil
}

// The program itself is held up here, not the site: that waiting counts too.
func TestRun_ATimeStartsWhenThePredictionWasDue(t *testing.T) {
	url := site(t, func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(5 * time.Millisecond)
		w.WriteHeader(http.StatusAccepted)
		fmt.Fprint(w, `{"event_id":"e"}`)
	})
	s := newSender(url, twoTargets(t), slowLog{})
	s.open = make(chan struct{}, 1) // the second one finds no room, and noting that takes long
	if r := s.run(context.Background(), 1000, 5*time.Millisecond); r.Accepted < 2 || r.Max < 40 {
		t.Errorf("result %+v: the third one was due 55 ms before it was sent", r)
	}
}

func TestRun_RefusedAndFailedAreNotAccepted(t *testing.T) {
	var n atomic.Int64
	url := site(t, func(w http.ResponseWriter, r *http.Request) {
		switch n.Add(1) % 4 {
		case 0:
			w.WriteHeader(http.StatusTooManyRequests)
		case 1:
			w.WriteHeader(http.StatusServiceUnavailable)
		case 2:
			w.WriteHeader(http.StatusAccepted) // without an ID nobody can look for it
		default:
			w.WriteHeader(http.StatusAccepted)
			fmt.Fprint(w, `{"event_id":"e"}`)
		}
	})
	r := newSender(url, twoTargets(t), nil).run(context.Background(), 400, 100*time.Millisecond)
	if r.Sent != 40 || r.Accepted != 10 || r.Refused != 10 || r.Failed != 20 {
		t.Errorf("result %+v", r)
	}
}

func TestRun_TooManyOpenRequestsFail(t *testing.T) {
	release := make(chan struct{})
	url := site(t, func(w http.ResponseWriter, _ *http.Request) {
		<-release
		w.WriteHeader(http.StatusAccepted)
		fmt.Fprint(w, `{"event_id":"e"}`)
	})
	s := newSender(url, twoTargets(t), nil)
	s.open = make(chan struct{}, 5)
	time.AfterFunc(300*time.Millisecond, func() { close(release) })
	if r := s.run(context.Background(), 100, 200*time.Millisecond); r.Sent != 20 || r.Accepted != 5 || r.Failed != 15 {
		t.Errorf("result %+v", r)
	}
}

func TestRun_NeverFollowsToAnotherSite(t *testing.T) {
	other := site(t, func(http.ResponseWriter, *http.Request) { t.Error("the key went to another site") })
	url := site(t, func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, other, http.StatusTemporaryRedirect) })
	if r := newSender(url, twoTargets(t), nil).run(context.Background(), 10, 100*time.Millisecond); r.Failed != 1 {
		t.Errorf("result %+v", r)
	}
}

func TestSpeed_StopsWhereTheSiteBreaks(t *testing.T) {
	answers := map[float64]result{
		50:  {Sent: 1000, Accepted: 1000, P99: 20},
		100: {Sent: 1000, Accepted: 1000, P99: 149},
		200: {Sent: 1000, Accepted: 1000, P99: 150}, // over the goal, still standing
		400: {Sent: 1000, Accepted: 989, P99: 900},  // more than 1 in 100 not accepted
		800: {Sent: 1000, Accepted: 1000, P99: 10},  // never tried
	}
	var tried []float64
	got := speed([]float64{50, 100, 200, 400, 800}, func(rate float64) result {
		tried = append(tried, rate)
		r := answers[rate]
		r.Rate = rate
		return r
	})
	if fmt.Sprint(tried) != "[50 100 200 400]" || len(got.Steps) != 4 {
		t.Errorf("tried %v", tried)
	}
	if got.WithinGoal != 100 || got.Top != 200 {
		t.Errorf("within the goal %v, top %v; want 100 and 200", got.WithinGoal, got.Top)
	}
	answers[400] = result{Sent: 1000, Accepted: 1000, P99: 20} // fast again: luck does not count
	got = speed([]float64{100, 200, 400}, func(rate float64) result { return answers[rate] })
	if got.WithinGoal != 100 || got.Top != 400 {
		t.Errorf("after a slow step: within the goal %v, top %v; want 100 and 400", got.WithinGoal, got.Top)
	}
	if r := (result{Sent: 1000, Accepted: 1000, P99: 1001}); !r.broken() {
		t.Error("a site that answers after more than a second is not broken")
	}
	if r := (result{Sent: 1000, Accepted: 998, P99: 10}); r.good() || r.broken() {
		t.Error("2 of 1000 not accepted: not good, not broken")
	}
}

func TestPercentiles(t *testing.T) {
	var ms []float64
	for i := 100; i >= 1; i-- {
		ms = append(ms, float64(i))
	}
	var r result
	r.times(ms)
	if r.P50 != 50 || r.P95 != 95 || r.P99 != 99 || r.Max != 100 {
		t.Errorf("%+v", r)
	}
	r = result{}
	r.times(nil)
	if r.Max != 0 {
		t.Errorf("no times: %+v", r)
	}
}

func TestTargets_ErrorsHoldNoKey(t *testing.T) {
	for name, body := range map[string]string{
		"not JSON":   keyA,
		"empty":      `[]`,
		"no key":     `[{"model_id":"m","model_version_id":"v","rows":[{}]}]`,
		"no model":   `[{"key":"` + keyA + `","model_version_id":"v","rows":[{}]}]`,
		"no rows":    `[{"key":"` + keyA + `","model_id":"m","model_version_id":"v","rows":[]}]`,
		"wrong type": `[{"key":["` + keyA + `"]}]`,
	} {
		p := filepath.Join(t.TempDir(), "t.json")
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := readTargets(p); err == nil || strings.Contains(err.Error(), keyA) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestCommand(t *testing.T) {
	url := site(t, nil)
	dir := t.TempDir()
	targets := filepath.Join(dir, "targets.json")
	if err := os.WriteFile(targets, []byte(`[{"key":"k","model_id":"m","model_version_id":"v","rows":[{}]}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	log := filepath.Join(dir, "log.tsv")
	if err := command([]string{"steady", "-site", url, "-targets", targets, "-rate", "50", "-for", "200ms", "-log", log}, &out); err != nil {
		t.Fatal(err)
	}
	var r result
	if err := json.Unmarshal([]byte(out.String()), &r); err != nil || r.Accepted != 10 {
		t.Errorf("%v: %s", err, out.String())
	}
	if b, err := os.ReadFile(log); err != nil || strings.Count(string(b), "\n") != 10 {
		t.Errorf("log %q, %v", b, err)
	}
	out.Reset()
	if err := command([]string{"speed", "-site", url, "-targets", targets, "-rates", "50,100", "-for", "100ms", "-pause", "0s"}, &out); err != nil {
		t.Fatal(err)
	}
	var s ladder
	if err := json.Unmarshal([]byte(out.String()), &s); err != nil || len(s.Steps) != 2 {
		t.Errorf("%v: %s", err, out.String())
	}
	for _, wrong := range [][]string{nil, {"other"}, {"steady", "-site", url}, {"steady", "-site", url, "-targets", targets, "-rate", "0"},
		{"speed", "-site", url, "-targets", targets, "-rates", "100,50"}, {"steady", "-site", "ftp://x", "-targets", targets}} {
		if err := command(wrong, &out); err == nil {
			t.Errorf("accepted: %v", wrong)
		}
	}
}
