// Command seeder fills the one-command local demo (Task 41, ADR-0034) with a
// sample workspace. LOCAL DEMO ONLY: it writes to the platform's database as
// its owner, and every prediction it makes is invented.
//
//	seeder topics    make the queue's topics (before any consumer starts)
//	seeder prepare   the sample workspace, its normal data and baseline, the
//	                 earlier predictions and more models to repair, written
//	                 straight into the queue before the stream worker first starts
//	seeder run       keep sending predictions through the API Gateway with the
//	                 sample API key; say when the demo is ready to look at
//
// topics and prepare finish and can be repeated: what is done stays as it is.
package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	eventsv1 "github.com/feature-drift-platform/tools/local-dev-stack/demo/seeder/gen/eventsv1"
)

const (
	stepNormal   = "normal_data"
	stepBaseline = "baseline"
	stepEarlier  = "earlier_predictions"

	readyFile = "/tmp/ready" // the container's health check
)

type config struct {
	brokers               []string
	dsn, bucket, keyFile  string
	gateway, site, mail   string
	email, passwordToShow string
	services              []string // host:port of each service behind the gateway
}

func configFromEnv() (config, error) {
	var missing []string
	get := func(k string) string {
		v := os.Getenv(k)
		if v == "" {
			missing = append(missing, k)
		}
		return v
	}
	dsn := url.URL{Scheme: "postgres", User: url.UserPassword(get("POSTGRES_USER"), get("POSTGRES_PASSWORD")),
		Host: get("POSTGRES_HOST") + ":" + get("POSTGRES_PORT"), Path: "/" + get("POSTGRES_DB")}
	c := config{
		brokers: strings.Split(get("KAFKA_BOOTSTRAP_SERVERS"), ","), dsn: dsn.String(), bucket: get("ARCHIVE_BUCKET"),
		keyFile: get("DEMO_API_KEY_FILE"), gateway: get("DEMO_GATEWAY_URL"), site: get("DEMO_SITE_URL"), mail: get("DEMO_MAIL_URL"),
		email: get("DEMO_USER_EMAIL"), passwordToShow: get("DEMO_USER_PASSWORD"), services: strings.Fields(get("DEMO_SERVICES")),
	}
	if len(missing) > 0 {
		return c, fmt.Errorf("not set: %s", strings.Join(missing, ", "))
	}
	return c, nil
}

func main() {
	log.SetFlags(0)
	commands := map[string]func(context.Context, config) error{"topics": runTopics, "prepare": runPrepare, "run": runDemo}
	if len(os.Args) != 2 || commands[os.Args[1]] == nil {
		log.Fatal("usage: seeder topics | prepare | run")
	}
	c, err := configFromEnv()
	if err != nil {
		log.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := commands[os.Args[1]](ctx, c); err != nil && ctx.Err() == nil {
		log.Fatalf("seeder %s: %v", os.Args[1], err)
	}
}

func runTopics(ctx context.Context, c config) error {
	cl, err := newQueue(c.brokers)
	if err != nil {
		return err
	}
	defer cl.Close()
	return makeTopics(ctx, cl)
}

func readKey(c config) (string, error) {
	b, err := os.ReadFile(c.keyFile)
	if err != nil {
		return "", fmt.Errorf("the sample API key: %w", err)
	}
	return strings.TrimSpace(string(b)), nil
}

func runPrepare(ctx context.Context, c config) error {
	key, err := readKey(c)
	if err != nil {
		return err
	}
	db, err := openStore(ctx, c.dsn)
	if err != nil {
		return err
	}
	defer db.db.Close()
	cl, err := newQueue(c.brokers)
	if err != nil {
		return err
	}
	defer cl.Close()

	if err := db.makeWorkspace(ctx, c, key); err != nil {
		return err
	}
	now := time.Now()
	put := func(step string, invented func(time.Time) []sample) (*written, error) {
		if w, err := db.done(ctx, step); w != nil || err != nil {
			return w, err
		}
		s := invented(now)
		last, err := write(ctx, cl, step, modelID, len(s), func(i int) *eventsv1.PredictionEvent {
			return event(step, i, s[i].At, modelID, versionID, s[i].example())
		})
		if err != nil {
			return nil, err
		}
		w := written{From: s[0].At, To: s[len(s)-1].At.Truncate(window).Add(window), Rows: len(s), Last: last}
		return &w, db.finish(ctx, step, w)
	}

	for _, m := range repairSamples {
		if w, err := db.done(ctx, m.name); err != nil {
			return err
		} else if w != nil {
			continue
		}
		s := m.rows(now)
		last, err := write(ctx, cl, m.name, m.modelID, len(s), func(i int) *eventsv1.PredictionEvent {
			return event(m.name, i, s[i].At, m.modelID, m.versionID, s[i].example)
		})
		if err != nil {
			return err
		}
		if err := db.finish(ctx, m.name, written{From: s[0].At, To: s[len(s)-1].At, Rows: len(s), Last: last}); err != nil {
			return err
		}
	}
	normal, err := put(stepNormal, normalData)
	if err != nil {
		return err
	}
	if b, err := db.done(ctx, stepBaseline); err != nil {
		return err
	} else if b == nil {
		log.Print("Preparing the sample data: the model's normal data first. This takes a minute or two.")
		if err := waitArchived(ctx, cl, normal.Last); err != nil {
			return err
		}
		if err := db.makeBaseline(ctx, c.bucket, *normal); err != nil {
			return err
		}
		if err := db.finish(ctx, stepBaseline, *normal); err != nil {
			return err
		}
	}
	// Last: the stream worker must find the baseline when it reads these.
	earlier, err := put(stepEarlier, earlierPredictions)
	if err != nil {
		return err
	}
	log.Printf("The sample data is in place: %d normal and %d earlier predictions.", normal.Rows, earlier.Rows)
	return nil
}

func runDemo(ctx context.Context, c config) error {
	if err := os.Remove(readyFile); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	key, err := readKey(c)
	if err != nil {
		return err
	}
	db, err := openStore(ctx, c.dsn)
	if err != nil {
		return err
	}
	defer db.db.Close()
	cl, err := newQueue(c.brokers)
	if err != nil {
		return err
	}
	defer cl.Close()
	earlier, err := db.done(ctx, stepEarlier)
	if err != nil {
		return err
	}
	if earlier == nil {
		return errors.New("the sample data is not in place: run prepare first")
	}

	gw := newSite(c.gateway, key)
	go gw.sendPredictions(ctx, liveInterval)

	for _, w := range []struct {
		what string
		f    func(context.Context) error
	}{
		{"the services", func(ctx context.Context) error { return servicesAnswer(ctx, c.services) }},
		{"the site", func(ctx context.Context) error {
			return newSite(c.gateway, "").call(ctx, http.MethodGet, "/", nil, http.StatusOK, nil)
		}},
		{"sign-in", func(ctx context.Context) error { // the gateway sends the browser on to Keycloak
			return newSite(c.gateway, "").call(ctx, http.MethodGet, "/auth/login", nil, http.StatusFound, nil)
		}},
		{"the first charts", func(ctx context.Context) error { return chartReady(ctx, gw, earlier.To, time.Now()) }},
		{"the first alert", db.alertOpen},
	} {
		if err := until(ctx, 20*time.Minute, w.what, w.f); err != nil {
			return err
		}
	}
	for _, step := range append([]string{stepEarlier}, repairNames()...) {
		w, err := db.done(ctx, step)
		if err != nil {
			return err
		}
		if err := waitArchived(ctx, cl, w.Last); err != nil {
			return err
		}
	}
	if err := os.WriteFile(readyFile, nil, 0o600); err != nil {
		return err
	}
	fmt.Print(welcome(c))
	<-ctx.Done()
	return nil
}

func repairNames() []string {
	names := make([]string, len(repairSamples))
	for i, m := range repairSamples {
		names[i] = m.name
	}
	return names
}

// chartReady: the chart shows the earlier predictions to their end. They leave
// the chart's longest range after a week; then there is nothing to wait for.
func chartReady(ctx context.Context, gw *site, end, now time.Time) error {
	if now.Sub(end) > 6*24*time.Hour {
		return nil
	}
	return gw.chartReaches(ctx, end)
}

func welcome(c config) string {
	return fmt.Sprintf(`
------------------------------------------------------------------
 The demo is ready.  Open  %s

   Sign in as    %s
   Password      %s
   E-mails       %s

 Then choose the model %s: Drift shows what changed,
 Alerts the open alert. Press Repair beside the alert and allow
 training to build a better model. More models to repair:
   %s
 Every prediction is invented.
 Local use only, not for production.
------------------------------------------------------------------

`, c.site, c.email, c.passwordToShow, c.mail, modelName, strings.Join(repairNames(), "\n   "))
}
