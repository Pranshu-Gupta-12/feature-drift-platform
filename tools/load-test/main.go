// load-test sends predictions to a running platform faster than people would,
// and measures how fast they are accepted (Task 42; README.md).
//
//	load-test steady -site URL -targets FILE -rate N -for TIME [-log FILE]
//	load-test speed  -site URL -targets FILE [-rates N,N,...] [-for TIME] [-log FILE]
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"time"
)

func main() {
	if err := command(os.Args[1:], os.Stdout); err != nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, "load-test:", err)
		os.Exit(1)
	}
}

func command(args []string, out io.Writer) error {
	if len(args) == 0 || (args[0] != "steady" && args[0] != "speed") {
		return errors.New("say steady or speed")
	}
	f := flag.NewFlagSet(args[0], flag.ContinueOnError)
	site := f.String("site", "http://localhost:8000", "address of the platform")
	file := f.String("targets", "", "JSON file: keys, model versions and rows")
	logFile := f.String("log", "", "write one line for every prediction")
	length := f.Duration("for", 20*time.Second, "how long to send, in speed: at each rate")
	rate := f.Float64("rate", 20, "steady: predictions a second")
	rates := f.String("rates", "50,100,200,300,400,600,800,1000,1300,1600,2000,2500,3000,4000", "speed: predictions a second, rising")
	pause := f.Duration("pause", 3*time.Second, "speed: rest between two rates")
	if err := f.Parse(args[1:]); err != nil {
		return err
	}
	if u, err := url.Parse(*site); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errors.New("-site must be an http or https address")
	}
	if *rate <= 0 || *length <= 0 {
		return errors.New("-rate and -for must be more than 0")
	}
	steps, err := rising(*rates)
	if err != nil {
		return err
	}
	targets, err := readTargets(*file)
	if err != nil {
		return err
	}
	var log io.Writer
	if *logFile != "" {
		l, err := os.Create(*logFile)
		if err != nil {
			return err
		}
		defer l.Close()
		log = l
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	s := newSender(*site, targets, log)
	var answer any
	if args[0] == "steady" {
		answer = s.run(ctx, *rate, *length)
	} else {
		first := true
		answer = speed(steps, func(rate float64) result {
			if !first {
				time.Sleep(*pause)
			}
			first = false
			r := s.run(ctx, rate, *length)
			fmt.Fprintf(os.Stderr, "%.0f a second: %d of %d accepted, 99 of 100 within %.0f ms\n", rate, r.Accepted, r.Sent, r.P99)
			return r
		})
	}
	if s.logErr != nil {
		return s.logErr
	}
	e := json.NewEncoder(out)
	e.SetIndent("", "  ")
	return e.Encode(answer)
}

func rising(list string) ([]float64, error) {
	var out []float64
	for _, v := range strings.Split(list, ",") {
		n, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil || n <= 0 || (len(out) > 0 && n <= out[len(out)-1]) {
			return nil, errors.New("-rates must be rising numbers, separated by commas")
		}
		out = append(out, n)
	}
	return out, nil
}
