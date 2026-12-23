package main

import (
	"strings"
	"testing"
	"time"
)

func validEnv() map[string]string {
	return map[string]string{
		"USAGE_METER_POSTGRES_PASSWORD": "meter-pw", "USAGE_API_POSTGRES_PASSWORD": "api-pw",
		"S3_ACCESS_KEY_ID": "key-id", "S3_SECRET_ACCESS_KEY": "s3-secret",
		"OIDC_ISSUER_URL": "http://issuer", "OIDC_CLIENT_ID": "fddp",
	}
}

func load(env map[string]string) (config, error) {
	return loadConfig(func(k string) string { return env[k] })
}

func TestConfig_Defaults(t *testing.T) {
	c, err := load(validEnv())
	if err != nil {
		t.Fatal(err)
	}
	if !c.MeterEnabled || !c.StorageEnabled || !c.APIEnabled || c.MeterDB.User != "fddp_usage_meter" || c.APIDB.User != "fddp_usage" ||
		c.Bucket != "fddp-raw-predictions" || c.StorageHour != 2 || c.StorageInterval != 0 || c.APIPort != "8080" {
		t.Fatalf("%s", c.summary())
	}
	for _, secret := range []string{"meter-pw", "api-pw", "key-id", "s3-secret"} {
		if strings.Contains(c.summary(), secret) {
			t.Fatalf("summary contains %q", secret)
		}
	}
}

func TestConfig_EachLoopNeedsOnlyItsOwnSettings(t *testing.T) {
	c, err := load(map[string]string{"USAGE_STORAGE_ENABLED": "false", "USAGE_API_ENABLED": "false", "USAGE_METER_POSTGRES_PASSWORD": "x"})
	if err != nil || !c.MeterEnabled {
		t.Fatalf("meter only: %v", err)
	}
	if _, err = load(map[string]string{"USAGE_METER_ENABLED": "false", "USAGE_STORAGE_ENABLED": "false",
		"USAGE_API_POSTGRES_PASSWORD": "x", "OIDC_ISSUER_URL": "http://i", "OIDC_CLIENT_ID": "c"}); err != nil {
		t.Fatalf("API only: %v", err)
	}
}

func TestConfig_Refusals(t *testing.T) {
	for name, tc := range map[string]struct{ key, value, want string }{
		"meter password":  {"USAGE_METER_POSTGRES_PASSWORD", "", "USAGE_METER_POSTGRES_PASSWORD: required"},
		"api password":    {"USAGE_API_POSTGRES_PASSWORD", "", "USAGE_API_POSTGRES_PASSWORD: required"},
		"s3 key":          {"S3_ACCESS_KEY_ID", "", "S3_ACCESS_KEY_ID: required"},
		"issuer":          {"OIDC_ISSUER_URL", "", "OIDC_ISSUER_URL: required"},
		"bucket":          {"ARCHIVE_BUCKET", "Not_A_Bucket", "ARCHIVE_BUCKET"},
		"endpoint":        {"S3_ENDPOINT", "http://user:pw-in-url@host", "S3_ENDPOINT: must not contain user info"},
		"hour":            {"USAGE_STORAGE_HOUR", "24", "USAGE_STORAGE_HOUR"},
		"interval":        {"USAGE_STORAGE_INTERVAL", "1ms", "USAGE_STORAGE_INTERVAL"},
		"boolean":         {"USAGE_API_ENABLED", "maybe", "USAGE_API_ENABLED"},
		"role name":       {"USAGE_API_POSTGRES_USER", "bad user", "USAGE_API_POSTGRES_USER"},
		"sslmode":         {"POSTGRES_SSLMODE", "off", "POSTGRES_SSLMODE"},
		"empty broker":    {"KAFKA_BOOTSTRAP_SERVERS", ",", "KAFKA_BOOTSTRAP_SERVERS"},
		"interval string": {"USAGE_STORAGE_INTERVAL", "daily", "USAGE_STORAGE_INTERVAL"},
	} {
		t.Run(name, func(t *testing.T) {
			env := validEnv()
			env[tc.key] = tc.value
			_, err := load(env)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v", err)
			}
			if strings.Contains(err.Error(), "pw-in-url") || strings.Contains(err.Error(), "s3-secret") {
				t.Fatalf("the error shows a credential: %v", err)
			}
		})
	}
	if _, err := load(map[string]string{"USAGE_METER_ENABLED": "false", "USAGE_STORAGE_ENABLED": "false", "USAGE_API_ENABLED": "false"}); err == nil {
		t.Fatal("nothing enabled was accepted")
	}
}

func TestConfig_Interval(t *testing.T) {
	env := validEnv()
	env["USAGE_STORAGE_INTERVAL"] = "2s"
	c, err := load(env)
	if err != nil || c.StorageInterval != 2*time.Second || !strings.Contains(c.summary(), "every 2s") {
		t.Fatalf("%v %s", err, c.summary())
	}
}
