package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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

func TestRedactSecretsConfigField(t *testing.T) {
	cfg, err := Load(write(t, `{"upstream":"http://example.test/v1","tenants":[
	  {"name":"a","keys":["k"],"upstream_key":"x","redact_secrets":true}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Tenants[0].RedactSecrets {
		t.Fatal("redact_secrets must load")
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

func TestTenantModelChainAndNewFields(t *testing.T) {
	cfg, err := Load(write(t, `{"upstream":"http://example.test/v1","tenants":[{
	  "name":"a","keys":["k"],"upstream_key":"x",
	  "model":"test-model",
	  "models":[" test-model ","alt-model","alt-model",""],
	  "model_park_seconds":120,
	  "session_affinity":false,
	  "loop_guard_requests":3,
	  "loop_guard_window_seconds":15
	}]}`))
	if err != nil {
		t.Fatal(err)
	}
	tenant := &cfg.Tenants[0]
	if len(tenant.Models) != 2 || tenant.Models[0] != "test-model" || tenant.Models[1] != "alt-model" {
		t.Fatalf("models = %v, want trimmed and deduplicated order", tenant.Models)
	}
	chain := tenant.ModelChain("client-model")
	want := []string{"test-model", "alt-model"}
	if len(chain) != len(want) || chain[0] != want[0] || chain[1] != want[1] {
		t.Fatalf("chain = %v, want %v", chain, want)
	}
	if tenant.AffinityEnabled() {
		t.Fatal("session_affinity:false must disable affinity")
	}
	if tenant.ModelParkDuration() != 120*time.Second {
		t.Fatalf("park duration = %v", tenant.ModelParkDuration())
	}
	if tenant.LoopGuardWindow() != 15*time.Second {
		t.Fatalf("loop guard window = %v", tenant.LoopGuardWindow())
	}

	fallbackOnly := Tenant{Models: []string{"m2"}}
	if got := fallbackOnly.ModelChain("m1"); len(got) != 2 || got[0] != "m1" || got[1] != "m2" {
		t.Fatalf("chain without pin = %v, want [m1 m2]", got)
	}
	if !fallbackOnly.AffinityEnabled() {
		t.Fatal("nil session_affinity must mean enabled")
	}
	if fallbackOnly.ModelParkDuration() != 5*time.Minute {
		t.Fatalf("default park duration = %v", fallbackOnly.ModelParkDuration())
	}
	if fallbackOnly.LoopGuardWindow() != 10*time.Second {
		t.Fatalf("default loop window = %v", fallbackOnly.LoopGuardWindow())
	}
	var nilTenant *Tenant
	if got := nilTenant.ModelChain("m"); len(got) != 1 || got[0] != "m" {
		t.Fatalf("nil tenant chain = %v", got)
	}
}
