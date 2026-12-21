package main

import (
	"encoding/json"
	"math"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
)

func mustJSON(t *testing.T, v interface{}) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestSuppressionWindowGrammar(t *testing.T) {
	for _, ok := range []string{"5m", "30m", "10080m", "1h", "24h", "168h"} {
		if !validSuppressionWindow(ok) {
			t.Errorf("%q rejected", ok)
		}
	}
	for _, bad := range []string{"", "0m", "3m", "7m", "10085m", "0h", "169h", "1d", "05m", "01h", "m", "5", "5M", " 5m", "5m ", "-5m", "+5m", "1.5h", "99999999m"} {
		if validSuppressionWindow(bad) {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestThresholdDomains(t *testing.T) {
	cases := []struct {
		metric string
		t      float64
		ok     bool
	}{
		{"psi", 0, true}, {"psi", -0.1, false}, {"psi", 1e6, true},
		{"chi_squared", 1e6, true}, {"chi_squared", -1, false},
		{"ks", 0, true}, {"ks", 1, true}, {"ks", 1.01, false}, {"ks", -0.01, false},
		{"js_divergence", 1.0, true}, {"js_divergence", 1.0000001, false},
		{"psi", math.Inf(1), false}, {"ks", math.NaN(), false}, {"kl", 0.5, false},
	}
	for _, c := range cases {
		if got := thresholdInDomain(c.metric, c.t); got != c.ok {
			t.Errorf("%s %v: got %v", c.metric, c.t, got)
		}
	}
}

func TestCheckFeature(t *testing.T) {
	schema := []byte(featureSchemaA)
	cases := []struct {
		feature, metric, field string
	}{
		{"age", "psi", ""}, {"age", "ks", ""}, {"age", "chi_squared", "metric_type"},
		{"country", "chi_squared", ""}, {"country", "js_divergence", ""}, {"country", "psi", "metric_type"},
		{"is_member", "chi_squared", ""}, {"is_member", "ks", "metric_type"},
		{"embedding", "psi", "feature_name"}, {"embedding", "chi_squared", "feature_name"},
		{"weird", "psi", "feature_name"}, {"absent", "psi", "feature_name"},
	}
	for _, c := range cases {
		fe := checkFeature(schema, c.feature, c.metric)
		got := ""
		if fe != nil {
			got = fe.Field
		}
		if got != c.field {
			t.Errorf("%s/%s: field %q, want %q", c.feature, c.metric, got, c.field)
		}
	}
	if fe := checkFeature([]byte(`{"x":1}`), "x", "psi"); fe == nil || fe.Field != "feature_name" {
		t.Error("non-string feature type accepted")
	}
}

// AC-03, AC-04 (static part), AC-06, AC-07.
func TestValidateCreate(t *testing.T) {
	good := validCreate()
	if r, errs := validateCreate(mustJSON(t, good)); errs != nil || r.FeatureName != "age" || !r.Enabled || r.SuppressionWindow != nil {
		t.Fatalf("valid create: %+v %v", r, errs)
	}
	if r, errs := validateCreate(mustJSON(t, with(good, "enabled", false, "suppression_window", "30m"))); errs != nil || r.Enabled || *r.SuppressionWindow != "30m" {
		t.Fatalf("enabled/suppression: %+v %v", r, errs)
	}
	if r, errs := validateCreate(mustJSON(t, with(good, "suppression_window", nil))); errs != nil || r.SuppressionWindow != nil {
		t.Fatalf("null suppression: %+v %v", r, errs)
	}
	bad := map[string]struct {
		body  string
		field string
	}{
		"missing feature":    {string(mustJSON(t, with(good, "feature_name", deleteKey))), "feature_name"},
		"missing metric":     {string(mustJSON(t, with(good, "metric_type", deleteKey))), "metric_type"},
		"missing threshold":  {string(mustJSON(t, with(good, "threshold", deleteKey))), "threshold"},
		"missing comparison": {string(mustJSON(t, with(good, "comparison", deleteKey))), "comparison"},
		"feature wrong type": {string(mustJSON(t, with(good, "feature_name", 5))), "feature_name"},
		"threshold string":   {string(mustJSON(t, with(good, "threshold", "0.2"))), "threshold"},
		"enabled string":     {string(mustJSON(t, with(good, "enabled", "yes"))), "enabled"},
		"psi negative":       {string(mustJSON(t, with(good, "threshold", -0.1))), "threshold"},
		"ks above 1":         {string(mustJSON(t, with(good, "metric_type", "ks", "threshold", 1.01))), "threshold"},
		"threshold 1e400":    {`{"feature_name":"age","metric_type":"psi","threshold":1e400,"comparison":"gt"}`, "threshold"},
		"comparison eq":      {string(mustJSON(t, with(good, "comparison", "eq"))), "comparison"},
		"metric kl":          {string(mustJSON(t, with(good, "metric_type", "kl"))), "metric_type"},
		"feature empty":      {string(mustJSON(t, with(good, "feature_name", ""))), "feature_name"},
		"feature 257 bytes":  {string(mustJSON(t, with(good, "feature_name", strings.Repeat("f", 257)))), "feature_name"},
		"feature NUL":        {`{"feature_name":"a\u0000b","metric_type":"psi","threshold":0.2,"comparison":"gt"}`, "feature_name"},
		"unknown tenant_id":  {string(mustJSON(t, with(good, "tenant_id", tenantB))), "tenant_id"},
		"unknown id":         {string(mustJSON(t, with(good, "id", tenantB))), "id"},
		"unknown other":      {string(mustJSON(t, with(good, "zq_colour_probe", "zq-red-probe"))), "body"},
		"two objects":        {string(mustJSON(t, good)) + string(mustJSON(t, good)), "body"},
		"trailing garbage":   {string(mustJSON(t, good)) + "]", "body"},
		"array":              {`[1,2]`, "body"},
		"null":               {`null`, "body"},
		"empty":              {``, "body"},
		"not json":           {`{"feature_name":`, "body"},
		"suppression 3m":     {string(mustJSON(t, with(good, "suppression_window", "3m"))), "suppression_window"},
		"suppression 7m":     {string(mustJSON(t, with(good, "suppression_window", "7m"))), "suppression_window"},
		"suppression 169h":   {string(mustJSON(t, with(good, "suppression_window", "169h"))), "suppression_window"},
		"suppression 1d":     {string(mustJSON(t, with(good, "suppression_window", "1d"))), "suppression_window"},
		"suppression empty":  {string(mustJSON(t, with(good, "suppression_window", ""))), "suppression_window"},
		"suppression 05m":    {string(mustJSON(t, with(good, "suppression_window", "05m"))), "suppression_window"},
		"suppression number": {string(mustJSON(t, with(good, "suppression_window", 30))), "suppression_window"},
	}
	for name, c := range bad {
		t.Run(name, func(t *testing.T) {
			_, errs := validateCreate([]byte(c.body))
			if len(errs) == 0 {
				t.Fatal("accepted")
			}
			found := false
			for _, e := range errs {
				if e.Field == c.field {
					found = true
				}
				if strings.Contains(e.Message, "zq-red-probe") || strings.Contains(e.Message, "zq_colour_probe") || strings.Contains(e.Message, tenantB) {
					t.Fatalf("message echoes a submitted value: %q", e.Message)
				}
			}
			if !found {
				t.Fatalf("errors %v do not name %q", errs, c.field)
			}
		})
	}
}

// AC-09 (static part), AC-08 shapes.
func TestValidateUpdate(t *testing.T) {
	p, errs := validateUpdate([]byte(`{"enabled":false}`))
	if errs != nil || p.Enabled == nil || *p.Enabled || p.SuppressionSet || p.Threshold != nil {
		t.Fatalf("enabled: %+v %v", p, errs)
	}
	p, errs = validateUpdate([]byte(`{"suppression_window":null}`))
	if errs != nil || !p.SuppressionSet || p.SuppressionWindow != nil {
		t.Fatalf("clear suppression: %+v %v", p, errs)
	}
	p, errs = validateUpdate([]byte(`{"threshold":0.5,"comparison":"lte","suppression_window":"2h"}`))
	if errs != nil || *p.Threshold != 0.5 || *p.Comparison != "lte" || *p.SuppressionWindow != "2h" {
		t.Fatalf("multi: %+v %v", p, errs)
	}
	for body, field := range map[string]string{
		`{}`:                           "body",
		`{"feature_name":"x"}`:         "feature_name",
		`{"metric_type":"ks"}`:         "metric_type",
		`{"tenant_id":"x"}`:            "tenant_id",
		`{"model_version_id":"x"}`:     "model_version_id",
		`{"other":1}`:                  "body",
		`{"threshold":null}`:           "threshold",
		`{"threshold":"1"}`:            "threshold",
		`{"threshold":1e400}`:          "threshold",
		`{"comparison":"eq"}`:          "comparison",
		`{"comparison":null}`:          "comparison",
		`{"enabled":null}`:             "enabled",
		`{"enabled":"false"}`:          "enabled",
		`{"suppression_window":"31d"}`: "suppression_window", // r40: 1d-30d is valid for concept rules; the stored metric decides (transaction)
		`{"enabled":true}{}`:           "body",
		`[]`:                           "body",
	} {
		_, errs := validateUpdate([]byte(body))
		if len(errs) == 0 || errs[0].Field != field {
			t.Errorf("%s: errors %v, want field %s", body, errs, field)
		}
	}
}

// AC-06 / AC-07: UTF-8 is checked on the raw bytes before decoding, and
// the body is bounded at 16 KiB.
func TestReadBody(t *testing.T) {
	raw := []byte("{\"feature_name\":\"ab\xffcd\",\"metric_type\":\"psi\",\"threshold\":0.2,\"comparison\":\"gt\"}")
	// Demonstrates why: encoding/json alone accepts this and yields U+FFFD.
	var probe map[string]any
	if err := json.Unmarshal(raw, &probe); err != nil || probe["feature_name"] != "ab�cd" {
		t.Fatalf("premise: json.Unmarshal = %v, %v", err, probe)
	}
	r := httptest.NewRequest("POST", "/", strings.NewReader(string(raw)))
	if _, fe := readBody(httptest.NewRecorder(), r); fe == nil || fe.Field != "body" || fe.Message != msgBodyUTF8 {
		t.Fatalf("invalid UTF-8 accepted: %v", fe)
	}
	exact := strings.Repeat(" ", int(maxBodyBytes))
	if _, fe := readBody(httptest.NewRecorder(), httptest.NewRequest("POST", "/", strings.NewReader(exact))); fe != nil {
		t.Fatalf("16 KiB body rejected: %v", fe)
	}
	over := exact + " "
	if _, fe := readBody(httptest.NewRecorder(), httptest.NewRequest("POST", "/", strings.NewReader(over))); fe == nil || fe.Field != "body" {
		t.Fatalf("16 KiB + 1 accepted: %v", fe)
	}
}

// AC-12 (unit): pagination parameters and the overflow-safe offset.
func TestParseListParams(t *testing.T) {
	ok := []struct {
		q             string
		limit, offset int64
	}{
		{"", 50, 0}, {"page=2", 50, 50}, {"page_size=200", 200, 0}, {"page=3&page_size=10", 10, 20},
		{"page_size=1&page=" + strconv.FormatInt(math.MaxInt64, 10), 1, math.MaxInt64 - 1},
		{"unknown=1", 50, 0},
	}
	for _, c := range ok {
		q, _ := url.ParseQuery(c.q)
		l, o, fe := parseListParams(q)
		if fe != nil || l != c.limit || o != c.offset || o < 0 {
			t.Errorf("%q: %d %d %v", c.q, l, o, fe)
		}
	}
	bad := map[string]string{
		"page_size=201": "page_size", "page_size=0": "page_size", "page_size=abc": "page_size", "page_size=1&page_size=2": "page_size",
		"page=0": "page", "page=-1": "page", "page=+1": "page", "page=1.5": "page", "page=1&page=2": "page", "page=": "page",
		"page=99999999999999999999": "page", "page=9223372036854775808": "page",
	}
	for qs, field := range bad {
		q, _ := url.ParseQuery(qs)
		if _, _, fe := parseListParams(q); fe == nil || fe.Field != field {
			t.Errorf("%q: %v, want field %s", qs, fe, field)
		}
	}
	for _, qs := range []string{"page=9223372036854775807&page_size=200", "page=9223372036854775807&page_size=2", "page=4611686018427387905&page_size=2"} {
		q, _ := url.ParseQuery(qs)
		if _, _, fe := parseListParams(q); fe == nil || fe.Message != msgPageTooLarge {
			t.Errorf("%q: %v, want page too large", qs, fe)
		}
	}
	// Largest valid page for page_size=2: offset = MaxInt64 - 1, no overflow.
	q, _ := url.ParseQuery("page=4611686018427387904&page_size=2")
	if _, o, fe := parseListParams(q); fe != nil || o != math.MaxInt64-1 {
		t.Errorf("boundary: %d %v", o, fe)
	}
}
