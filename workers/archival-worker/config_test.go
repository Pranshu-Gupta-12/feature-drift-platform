package main

import (
	"strings"
	"testing"
	"time"
)

func envOf(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func baseEnv() map[string]string {
	return map[string]string{"ARCHIVE_S3_ACCESS_KEY_ID": testAccessKey, "ARCHIVE_S3_SECRET_ACCESS_KEY": testSecretKey,
		"POSTGRES_PASSWORD": testDBPassword}
}

// r8: testDBPassword is the retention role's password in these tests.
const testDBPassword = "db-pw-SHOULD-NOT-LEAK"

func TestConfig_DefaultsAndValid(t *testing.T) {
	c, err := loadConfig(envOf(baseEnv()))
	if err != nil {
		t.Fatal(err)
	}
	if c.KafkaBootstrapServers[0] != "localhost:9092" || c.FlushMaxEvents != 10000 || c.FlushInterval != time.Minute ||
		c.Bucket != "fddp-raw-predictions" || c.S3Region != "us-east-1" || !c.ForcePathStyle || c.S3Endpoint != "" ||
		c.KafkaOperationTimeout != 10*time.Second || c.UploadTimeout != 30*time.Second {
		t.Fatalf("defaults = %+v", c)
	}
	env := baseEnv()
	env["KAFKA_BOOTSTRAP_SERVERS"] = "kafka:9092, b2:9092"
	env["ARCHIVE_FLUSH_MAX_EVENTS"] = "500"
	env["ARCHIVE_FLUSH_INTERVAL"] = "15s"
	env["ARCHIVE_S3_ENDPOINT"] = "http://localhost:9000/"
	env["ARCHIVE_BUCKET"] = "my-archive.bucket"
	env["ARCHIVE_S3_FORCE_PATH_STYLE"] = "false"
	c, err = loadConfig(envOf(env))
	if err != nil {
		t.Fatal(err)
	}
	if len(c.KafkaBootstrapServers) != 2 || c.FlushMaxEvents != 500 || c.FlushInterval != 15*time.Second ||
		c.S3Endpoint != "http://localhost:9000" || c.Bucket != "my-archive.bucket" || c.ForcePathStyle {
		t.Fatalf("parsed = %+v", c)
	}
}

func TestConfig_Invalid(t *testing.T) {
	cases := map[string]struct {
		set   map[string]string
		unset []string
		want  string
	}{
		"missing access key":      {unset: []string{"ARCHIVE_S3_ACCESS_KEY_ID"}, want: "ARCHIVE_S3_ACCESS_KEY_ID: required"},
		"missing secret key":      {unset: []string{"ARCHIVE_S3_SECRET_ACCESS_KEY"}, want: "ARCHIVE_S3_SECRET_ACCESS_KEY: required"},
		"zero max events":         {set: map[string]string{"ARCHIVE_FLUSH_MAX_EVENTS": "0"}, want: "ARCHIVE_FLUSH_MAX_EVENTS"},
		"non-int max events":      {set: map[string]string{"ARCHIVE_FLUSH_MAX_EVENTS": "lots"}, want: "not an integer"},
		"huge max events":         {set: map[string]string{"ARCHIVE_FLUSH_MAX_EVENTS": "5000000"}, want: "out of range"},
		"interval too small":      {set: map[string]string{"ARCHIVE_FLUSH_INTERVAL": "10ms"}, want: "ARCHIVE_FLUSH_INTERVAL"},
		"interval not duration":   {set: map[string]string{"ARCHIVE_FLUSH_INTERVAL": "60"}, want: "not a duration"},
		"bad endpoint scheme":     {set: map[string]string{"ARCHIVE_S3_ENDPOINT": "ftp://minio:9000"}, want: "scheme"},
		"endpoint without host":   {set: map[string]string{"ARCHIVE_S3_ENDPOINT": "http://"}, want: "host"},
		"endpoint with path":      {set: map[string]string{"ARCHIVE_S3_ENDPOINT": "http://minio:9000/bucket"}, want: "path"},
		"endpoint with userinfo":  {set: map[string]string{"ARCHIVE_S3_ENDPOINT": "http://user:pw@minio:9000"}, want: "user info"},
		"bad bucket (uppercase)":  {set: map[string]string{"ARCHIVE_BUCKET": "My_Bucket"}, want: "ARCHIVE_BUCKET"},
		"bad bucket (traversal)":  {set: map[string]string{"ARCHIVE_BUCKET": "a..b"}, want: "ARCHIVE_BUCKET"},
		"bad path-style bool":     {set: map[string]string{"ARCHIVE_S3_FORCE_PATH_STYLE": "maybe"}, want: "boolean"},
		"bad kafka timeout":       {set: map[string]string{"KAFKA_OPERATION_TIMEOUT": "0s"}, want: "KAFKA_OPERATION_TIMEOUT"},
		"empty bootstrap servers": {set: map[string]string{"KAFKA_BOOTSTRAP_SERVERS": " , "}, want: "no brokers"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			env := baseEnv()
			for k, v := range tc.set {
				env[k] = v
			}
			for _, k := range tc.unset {
				delete(env, k)
			}
			_, err := loadConfig(envOf(env))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want containing %q", err, tc.want)
			}
		})
	}
}

// Credentials never appear in validation errors or the loggable summary.
func TestConfig_CredentialsNeverInErrorsOrSummary(t *testing.T) {
	env := baseEnv()
	env["ARCHIVE_FLUSH_MAX_EVENTS"] = "-1"
	env["ARCHIVE_S3_ENDPOINT"] = "http://" + testAccessKey + ":" + testSecretKey + "@minio:9000"
	_, err := loadConfig(envOf(env))
	if err == nil {
		t.Fatal("expected error")
	}
	for _, s := range []string{testAccessKey, testSecretKey} {
		if strings.Contains(err.Error(), s) {
			t.Fatalf("error leaks credential: %v", err)
		}
	}
	c, _ := loadConfig(envOf(baseEnv()))
	sum := c.summary()
	if strings.Contains(sum, testAccessKey) || strings.Contains(sum, testSecretKey) {
		t.Fatalf("summary leaks credential: %s", sum)
	}
}
