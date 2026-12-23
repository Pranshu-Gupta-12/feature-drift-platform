package main

import (
	"strings"
	"testing"
)

func TestReferencePointer_Valid(t *testing.T) {
	for _, p := range []string{
		"s3://tenant-a-datasets/train.parquet",
		"s3://my.bucket-01/baselines/2026/q3/part-0001.parquet",
		"s3://abc/k",
		"s3://tenant-a-datasets/datasets/train/",           // dataset prefix (trailing slash)
		"s3://tenant-a-datasets/a_b-c.d/e!f*g'h(i)j/k@l=m", // S3 "safe" + some special chars
		"s3://tenant-a-datasets/données/été.parquet",       // UTF-8 key
		"s3://" + "b" + strings.Repeat("x", 61) + "c/" + "k",
	} {
		if err := validateReferencePointer(p); err != nil {
			t.Errorf("%q rejected: %v", p, err)
		}
	}
}

func TestReferencePointer_Invalid(t *testing.T) {
	long := "s3://tenant-a-datasets/" + strings.Repeat("k", 1100)
	cases := map[string]string{
		"":                           "s3://",
		"tenant-a-datasets/key":      "s3://",
		"S3://tenant-a-datasets/key": "s3://",
		"s3:/tenant-a-datasets/key":  "s3://",
		"gs://tenant-a-datasets/key": "s3://",
		"https://tenant-a-datasets.s3.amazonaws.com/k": "s3://",
		"file:///etc/passwd":                           "s3://",
		"/etc/passwd":                                  "s3://",
		"s3://tenant-a-datasets":                       "object key",
		"s3://tenant-a-datasets/":                      "missing the object key",
		"s3:///key":                                    "bucket",
		"s3://user:pass@tenant-a-datasets/key":         "credentials",
		"s3://user@tenant-a-datasets/key":              "credentials",
		"s3://tenant-a-datasets:9000/key":              "credentials or a port",
		"s3://tenant-a-datasets/key?versionId=1":       "query",
		"s3://tenant-a-datasets/key#frag":              "fragment",
		"s3://tenant-a-datasets/a b":                   "whitespace",
		"s3://tenant-a-datasets/a\tb":                  "whitespace",
		"s3://tenant-a-datasets/a\nb":                  "whitespace",
		"s3://tenant-a-datasets/a\x00b":                "control",
		"s3://tenant-a-datasets/a\x7fb":                "control",
		"s3://tenant-a-datasets/a\u200bb":              "control",
		"s3://tenant-a-datasets/../other/key":          "'..'",
		"s3://tenant-a-datasets/a/../../b":             "'..'",
		"s3://tenant-a-datasets/./key":                 "'.'",
		"s3://tenant-a-datasets/a//b":                  "empty path segments",
		"s3://tenant-a-datasets//key":                  "empty path segments",
		"s3://tenant-a-datasets/%2e%2e/key":            "'%'",
		"s3://tenant-a-datasets/a\\..\\b":              `'\\'`,
		"s3://tenant-a-datasets/evil\u202egpj.parquet": "control",
		"s3://Tenant-A/key":                            "bucket name",
		"s3://ab/key":                                  "bucket name",
		"s3://-bucket/key":                             "bucket name",
		"s3://bad..bucket/key":                         "bucket name",
		"s3://10.0.0.1/key":                            "bucket name",
		"s3://../key":                                  "bucket name",
		long:                                           "exceeds",
		"s3://tenant-a-datasets/\xff\xfe":              "UTF-8",
	}
	for p, want := range cases {
		err := validateReferencePointer(p)
		if err == nil {
			t.Errorf("%q accepted", p)
			continue
		}
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%q: error %q does not mention %q", p, err, want)
		}
	}
}

// Zero-width space is Unicode category Cf (format), which IsControl
// does not cover — make sure it is still rejected by some rule.
func TestReferencePointer_FormatCharactersRejected(t *testing.T) {
	if validateReferencePointer("s3://tenant-a-datasets/a\u200bb") == nil {
		t.Fatal("zero-width space accepted")
	}
}

func TestDecodeCreateRequest_Outcomes(t *testing.T) {
	cases := []struct {
		body    string
		outcome requestOutcome
	}{
		{`{"type":"static","reference_pointer":"s3://abc/k"}`, outcomeStatic},
		{`{"type":"static","reference_pointer":"s3://abc/k","rolling_window_config":null}`, outcomeInvalid},
		{`{"type":"static","reference_pointer":"s3://abc/k","rolling_window_config":{}}`, outcomeInvalid},
		{`{"type":"static","reference_pointer":"s3://abc/k","rolling_window_config":{"days":7}}`, outcomeInvalid},
		{` {"type":"static","reference_pointer":"s3://abc/k"} ` + "\n", outcomeStatic},
		{`{"type":"rolling"}`, outcomeInvalid},
		{`{"type":"rolling","rolling_window_config":{"days":7}}`, outcomeRolling},
		{`{"type":"rolling","computed_stats":{}}`, outcomeInvalid}, // forbidden fields are rejected first
		{`{"type":"static"}`, outcomeInvalid},
		{`{"type":"STATIC","reference_pointer":"s3://abc/k"}`, outcomeInvalid},
	}
	for _, c := range cases {
		got, _, errs := decodeCreateRequest(strings.NewReader(c.body))
		if got != c.outcome {
			t.Errorf("%s: outcome %v (errs %+v), want %v", c.body, got, errs, c.outcome)
		}
	}
}

func TestIsValidUUID(t *testing.T) {
	if !isValidUUID(tenantA) || isValidUUID("'; DROP TABLE baselines; --") || isValidUUID(tenantA+"x") || isValidUUID("") {
		t.Fatal("UUID validation wrong")
	}
}
