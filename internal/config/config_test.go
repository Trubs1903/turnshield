package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func write(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestDuplicateKeyErrorDoesNotLeakSecret(t *testing.T) {
	secret := "shk_super_secret_value_123"
	body := `{"upstream":"http://example.test/v1","tenants":[
	  {"name":"a","keys":["` + secret + `"],"upstream_key":"k1"},
	  {"name":"b","keys":["` + secret + `"],"upstream_key":"k2"}]}`
	_, err := Load(write(t, body))
	if err == nil {
		t.Fatal("expected duplicate key error")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("error leaks the key: %v", err)
	}
	if !strings.Contains(err.Error(), "duplicates a key") {
		t.Fatalf("unexpected message: %v", err)
	}
}

func TestDefaultListenIsLoopback(t *testing.T) {
	cfg, err := Load(write(t, `{"upstream":"http://example.test/v1","tenants":[
	  {"name":"a","keys":["k"],"upstream_key":"x"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(cfg.Listen, "127.0.0.1:") {
		t.Fatalf("default listen = %q, want loopback", cfg.Listen)
	}
}

func TestLookupIsConstantTimeSafe(t *testing.T) {
	cfg, err := Load(write(t, `{"upstream":"http://example.test/v1","tenants":[
	  {"name":"a","keys":["shk_one"],"upstream_key":"x"},
	  {"name":"b","keys":["shk_two"],"upstream_key":"y"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if tenant, ok := cfg.Lookup("shk_two"); !ok || tenant.Name != "b" {
		t.Fatalf("lookup failed: %v %v", tenant, ok)
	}
	if _, ok := cfg.Lookup("shk_twoX"); ok {
		t.Fatal("near-miss key must not match")
	}
	for i := 0; i < 100; i++ {
		if _, ok := cfg.Lookup("shk_nope"); ok {
			t.Fatal("unknown key matched")
		}
	}
}

func TestDefaultUserAgentIsEmpty(t *testing.T) {
	cfg, err := Load(write(t, `{"upstream":"http://example.test/v1","tenants":[
	  {"name":"a","keys":["k"],"upstream_key":"x"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Tenants[0].UserAgent != "" {
		t.Fatalf("user_agent must default to empty (pass-through), got %q", cfg.Tenants[0].UserAgent)
	}
}
