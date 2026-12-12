package main

import (
	"strings"
	"testing"
)

func TestLoadConfig(t *testing.T) {
	env := func(kv map[string]string) func(string) string {
		return func(k string) string { return kv[k] }
	}

	// Nothing in the environment: the token is required.
	if _, _, err := loadConfig(env(nil)); err == nil || !strings.Contains(err.Error(), "YRC_TOKEN") {
		t.Fatalf("no token: err = %v", err)
	}

	// Defaults.
	cfg, warnings, err := loadConfig(env(map[string]string{"YRC_TOKEN": "secret"}))
	if err != nil || cfg.Listen != "127.0.0.1:8080" || cfg.DB != "yrc.db" || cfg.Token != "secret" || len(warnings) != 0 {
		t.Fatalf("defaults = %+v, %v, %v", cfg, warnings, err)
	}

	// The container case: PORT and YRC_DB.
	cfg, _, err = loadConfig(env(map[string]string{"PORT": "8080", "YRC_DB": "/data/yrc.db", "YRC_TOKEN": "secret"}))
	if err != nil || cfg.Listen != ":8080" || cfg.DB != "/data/yrc.db" {
		t.Fatalf("env config = %+v, %v", cfg, err)
	}

	// YRC_LISTEN beats PORT.
	cfg, _, err = loadConfig(env(map[string]string{"YRC_TOKEN": "t", "PORT": "9", "YRC_LISTEN": "0.0.0.0:2"}))
	if err != nil || cfg.Listen != "0.0.0.0:2" {
		t.Fatalf("YRC_LISTEN = %+v, %v", cfg, err)
	}

	// YRC_NETWORKS isn't read any more, but a deployment that still sets it
	// keeps working (its networks are in the database) and is told why.
	_, warnings, err = loadConfig(env(map[string]string{"YRC_TOKEN": "t", "YRC_NETWORKS": `[{"name":"libera"}]`}))
	if err != nil || len(warnings) != 1 || !strings.Contains(warnings[0], "YRC_NETWORKS") {
		t.Fatalf("YRC_NETWORKS: %v, %v", warnings, err)
	}
}
