package main

import (
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestParseWindow_Grammar(t *testing.T) {
	ok := map[string]time.Duration{
		"1h": time.Hour, "9h": 9 * time.Hour, "10h": 10 * time.Hour, "24h": 24 * time.Hour, "99h": 99 * time.Hour,
		"100h": 100 * time.Hour, "159h": 159 * time.Hour, "160h": 160 * time.Hour, "168h": 168 * time.Hour,
		"1d": 24 * time.Hour, "7d": 7 * 24 * time.Hour,
	}
	for in, want := range ok {
		if got, valid := parseWindow(in); !valid || got != want {
			t.Errorf("parseWindow(%q) = %v, %v; want %v", in, got, valid, want)
		}
	}
	for _, bad := range []string{"0h", "0d", "169h", "170h", "200h", "8d", "30d", "5m", "1w", "-1d", "+1d", "1.5h",
		"01h", "07d", "1H", "1D", " 1d", "1d ", "", "h", "d", "1", "1hh", "1h1d", "１h"} {
		if _, valid := parseWindow(bad); valid {
			t.Errorf("parseWindow(%q) accepted", bad)
		}
	}
}

func fieldsOf(errs []fieldError) []string {
	var out []string
	for _, e := range errs {
		out = append(out, e.Field)
	}
	return out
}

func TestParseDriftQuery_DefaultsAndFilters(t *testing.T) {
	q, errs := parseDriftQuery("")
	if errs != nil || q.Window != 24*time.Hour || q.Features != nil || q.Metrics != nil {
		t.Fatalf("defaults: %+v %v", q, errs)
	}
	q, errs = parseDriftQuery("window=7d&feature_name=age&feature_name=country&feature_name=age&metric_type=psi&metric_type=ks&metric_type=psi")
	if errs != nil || q.Window != 7*24*time.Hour ||
		!reflect.DeepEqual(q.Features, []string{"age", "country"}) || !reflect.DeepEqual(q.Metrics, []string{"psi", "ks"}) {
		t.Fatalf("filters: %+v %v", q, errs)
	}
}

func repeat(param, value string, n int) string {
	parts := make([]string, n)
	for i := range parts {
		parts[i] = param + "=" + value
	}
	return strings.Join(parts, "&")
}

func distinctFeatures(n int) string {
	parts := make([]string, n)
	for i := range parts {
		parts[i] = "feature_name=f" + strings.Repeat("x", i%3) + string(rune('a'+i%26)) + string(rune('a'+i/26))
	}
	return strings.Join(parts, "&")
}

// R1 / P-6…P-10, P-16: raw and distinct occurrence limits.
func TestParseDriftQuery_OccurrenceLimits(t *testing.T) {
	cases := []struct {
		name    string
		query   string
		wantErr []string
		check   func(driftQuery) bool
	}{
		{"P-6 101 identical feature_name", repeat("feature_name", "age", 101), []string{"feature_name"}, nil},
		{"P-7 51 distinct within 100 raw", distinctFeatures(51), []string{"feature_name"}, nil},
		{"P-8 100 raw / 50 distinct", distinctFeatures(50) + "&" + distinctFeatures(50), nil,
			func(q driftQuery) bool { return len(q.Features) == 50 }},
		{"P-9 9 metric_type", repeat("metric_type", "psi", 9), []string{"metric_type"}, nil},
		{"P-10 8 identical metric_type", repeat("metric_type", "psi", 8), nil,
			func(q driftQuery) bool { return reflect.DeepEqual(q.Metrics, []string{"psi"}) }},
		{"P-16 duplicate-heavy within limits", repeat("feature_name", "age", 100) + "&" + repeat("metric_type", "ks", 8), nil,
			func(q driftQuery) bool {
				return reflect.DeepEqual(q.Features, []string{"age"}) && reflect.DeepEqual(q.Metrics, []string{"ks"})
			}},
		{"both raw limits exceeded", repeat("feature_name", "a", 101) + "&" + repeat("metric_type", "psi", 9),
			[]string{"feature_name", "metric_type"}, nil},
		// Encoded keys are still counted (no bypass by encoding the name).
		{"percent-encoded key counted", repeat("feature%5Fname", "a", 101), []string{"feature_name"}, nil},
		{"mixed encoded/plain keys counted", repeat("feature%5Fname", "a", 60) + "&" + repeat("feature_name", "a", 41), []string{"feature_name"}, nil},
		{"encoded metric key counted", repeat("metric%5ftype", "psi", 9), []string{"metric_type"}, nil},
		// An encoded '&' inside a value is part of the value, not a delimiter.
		{"encoded ampersand stays one value", "feature_name=" + strings.Repeat("a%26", 30) + "a", nil,
			func(q driftQuery) bool { return len(q.Features) == 1 && strings.Count(q.Features[0], "&") == 30 }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			q, errs := parseDriftQuery(tc.query)
			if !reflect.DeepEqual(fieldsOf(errs), tc.wantErr) {
				t.Fatalf("errors = %v, want fields %v", errs, tc.wantErr)
			}
			if tc.check != nil && !tc.check(q) {
				t.Fatalf("query = %+v", q)
			}
		})
	}
}

// Step 4 counts equal what url.ParseQuery yields for the same query, so
// counting raw occurrences cannot disagree with the parsed values.
func TestCountRawOccurrences_MatchesParseQuery(t *testing.T) {
	for _, q := range []string{
		"feature_name=a&feature_name=b&&metric_type=psi&",
		"feature%5Fname=a&feature_name=b%26c&metric_type=ks&x=1",
		"feature_name&feature_name=&metric_type=psi",
		"window=1d&window=2d&foo=%20",
	} {
		counts, ok := countRawOccurrences(q)
		vals, err := url.ParseQuery(q)
		if !ok || err != nil {
			t.Fatalf("%q: ok=%v err=%v", q, ok, err)
		}
		for k, vs := range vals {
			if counts[k] != len(vs) {
				t.Errorf("%q: key %q counted %d, ParseQuery has %d", q, k, counts[k], len(vs))
			}
		}
	}
}

// P-11…P-13, P-17…P-20, X2, X3: decoding and value validation.
func TestParseDriftQuery_ValuesAndEncoding(t *testing.T) {
	twoByte := strings.Repeat("é", 128) // exactly 256 bytes
	cases := []struct {
		name    string
		query   string
		wantErr []string
	}{
		{"P-11 256 bytes", "feature_name=" + url.QueryEscape(twoByte), nil},
		{"P-11 257 bytes", "feature_name=" + url.QueryEscape(twoByte+"a"), []string{"feature_name"}},
		{"P-11 255 bytes plus a 2-byte rune", "feature_name=" + url.QueryEscape(strings.Repeat("a", 255)+"é"), []string{"feature_name"}},
		{"P-12 invalid UTF-8", "feature_name=%FF%FE", []string{"feature_name"}},
		{"P-13 NUL", "feature_name=a%00b", []string{"feature_name"}},
		{"P-17 bad percent-encoding in value", "feature_name=%zz", []string{"query"}},
		{"P-17 bad percent-encoding in unknown param", "foo=%zz&window=1d", []string{"query"}},
		{"P-17 bad percent-encoding in key", "feat%zzure_name=a", []string{"query"}},
		{"P-18 raw semicolon", "feature_name=a;b", []string{"query"}},
		{"P-18 semicolon separator", "window=1d;feature_name=a", []string{"query"}},
		{"encoded semicolon is a value", "feature_name=" + url.QueryEscape("'; DROP TABLE drift_metrics;--"), nil},
		{"X3 empty window", "window=", []string{"window"}},
		{"X3 empty feature_name", "feature_name=", []string{"feature_name"}},
		{"X3 empty metric_type", "metric_type=", []string{"metric_type"}},
		{"key without value", "feature_name", []string{"feature_name"}},
		{"repeated window", "window=24h&window=24h", []string{"window"}},
		{"bad metric", "metric_type=PSI", []string{"metric_type"}},
		{"unknown metric", "metric_type=wasserstein", []string{"metric_type"}},
		{"p_value is not a metric", "metric_type=p_value", []string{"metric_type"}},
		{"P-20 errors in fixed order", "metric_type=x&feature_name=&window=%3Cscript%3E", []string{"window", "feature_name", "metric_type"}},
		{"plus is a space in values", "feature_name=a+b", nil},
		{"unknown params ignored", "foo=1&status=open&computed_by=batch&from=2020-01-01&to=2030-01-01&Window=7d&x%5B%5D=1", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, errs := parseDriftQuery(tc.query)
			if !reflect.DeepEqual(fieldsOf(errs), tc.wantErr) {
				t.Fatalf("errors = %+v, want fields %v", errs, tc.wantErr)
			}
			for _, e := range errs {
				if strings.Contains(e.Message, "script") || strings.Contains(e.Message, "DROP") || strings.Contains(e.Message, "zz") {
					t.Fatalf("message echoes input: %q", e.Message)
				}
			}
		})
	}
	// "Window" (wrong case) and other unknown parameters do not change
	// anything (I-1 at the parser level).
	q, _ := parseDriftQuery("Window=7d&computed_by=batch")
	if q.Window != 24*time.Hour {
		t.Fatalf("unknown parameter changed the window: %v", q.Window)
	}
}

func TestParseDriftQuery_Deterministic(t *testing.T) {
	q := "metric_type=bad&window=0h&feature_name=%FF"
	_, first := parseDriftQuery(q)
	for i := 0; i < 20; i++ {
		_, again := parseDriftQuery(q)
		if !reflect.DeepEqual(first, again) {
			t.Fatalf("non-deterministic errors: %v vs %v", first, again)
		}
	}
}

func TestIsValidUUID(t *testing.T) {
	for _, ok := range []string{tenantA, strings.ToUpper(versionA), "00000000-0000-0000-0000-000000000000"} {
		if !isValidUUID(ok) {
			t.Errorf("%q rejected", ok)
		}
	}
	for _, bad := range []string{"", "x';--", "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa", "{" + tenantA + "}", "urn:uuid:" + tenantA, tenantA + "\n"} {
		if isValidUUID(bad) {
			t.Errorf("%q accepted", bad)
		}
	}
}
