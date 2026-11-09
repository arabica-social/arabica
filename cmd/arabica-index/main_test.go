package main

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

func TestTabEnvEmitsAllAppCollections(t *testing.T) {
	collections := tabCollections()
	if len(collections) != 8 || !sort.StringsAreSorted(collections) {
		t.Fatalf("unexpected collections: %v", collections)
	}
	required := map[string]bool{}
	for _, collection := range collections {
		required[collection] = true
	}
	for _, collection := range []string{"social.arabica.alpha.bean", "social.arabica.alpha.brew", "social.arabica.alpha.brewer", "social.arabica.alpha.comment", "social.arabica.alpha.grinder", "social.arabica.alpha.like", "social.arabica.alpha.recipe", "social.arabica.alpha.roaster"} {
		if !required[collection] {
			t.Fatalf("missing collection %s", collection)
		}
	}
}

func TestConfigRuntimeCredentialsAndLimits(t *testing.T) {
	file := filepath.Join(t.TempDir(), "password")
	if err := os.WriteFile(file, []byte("test-password\n"), 0600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"ARABICA_INDEX_PASSWORD_FILE": file, "ARABICA_INDEX_TAB_PASSWORD_FILE": file}
	lookup := func(key string) string { return env[key] }
	cfg, err := loadConfig(lookup)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.listen != "127.0.0.1:2481" || cfg.retention != 100000 || cfg.password != "test-password" {
		t.Fatalf("unexpected config: listen=%s retention=%d", cfg.listen, cfg.retention)
	}
	for _, raw := range []string{"0", "-1", "abc", "10000001"} {
		env["ARABICA_INDEX_RETENTION_EVENTS"] = raw
		if _, err := loadConfig(lookup); err == nil {
			t.Fatalf("accepted retention %q", raw)
		}
	}
	delete(env, "ARABICA_INDEX_RETENTION_EVENTS")
	env["ARABICA_INDEX_LISTEN"] = "missing-port"
	if _, err := loadConfig(lookup); err == nil {
		t.Fatal("accepted invalid listener")
	}
	delete(env, "ARABICA_INDEX_LISTEN")
	env["ARABICA_INDEX_PASSWORD_FILE"] = ""
	if _, err := loadConfig(lookup); err == nil {
		t.Fatal("accepted missing credential")
	}
}

func TestCredentialErrorsDoNotExposeContents(t *testing.T) {
	file := filepath.Join(t.TempDir(), "password")
	secret := "do-not-log-this"
	if err := os.WriteFile(file, []byte(secret+"\nsecond-line"), 0600); err != nil {
		t.Fatal(err)
	}
	_, err := loadConfig(func(key string) string {
		if key == "ARABICA_INDEX_PASSWORD_FILE" {
			return file
		}
		return ""
	})
	if err == nil || strings.Contains(err.Error(), secret) {
		t.Fatalf("unsafe error: %v", err)
	}
}
