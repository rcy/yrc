package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadConfig(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	env := func(kv map[string]string) func(string) string {
		return func(k string) string { return kv[k] }
	}
	none := env(nil)

	// No file, nothing in the environment: token is required.
	if _, err := loadConfig("", none); err == nil || !strings.Contains(err.Error(), "token is required") {
		t.Fatalf("no config: err = %v", err)
	}
	// An explicit path must exist.
	if _, err := loadConfig("missing.json", env(map[string]string{"YRC_TOKEN": "t"})); err == nil {
		t.Fatal("explicit missing file should fail")
	}

	// Environment only (the container case).
	cfg, err := loadConfig("", env(map[string]string{
		"PORT":         "8080",
		"YRC_DB":       "/data/yrc.db",
		"YRC_TOKEN":    "secret",
		"YRC_NETWORKS": `[{"name":"libera","addr":"irc.libera.chat:6697","tls":true,"nick":"me","channels":["#a"]}]`,
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != ":8080" || cfg.DB != "/data/yrc.db" || cfg.Token != "secret" ||
		len(cfg.Networks) != 1 || cfg.Networks[0].Name != "libera" || !cfg.Networks[0].TLS || cfg.Networks[0].Channels[0] != "#a" {
		t.Fatalf("env config = %+v", cfg)
	}

	// yrc.json is picked up by default; env overrides it; YRC_LISTEN beats PORT.
	os.WriteFile(filepath.Join(dir, "yrc.json"), []byte(`{"listen":"127.0.0.1:1","db":"f.db","token":"file",
		"networks":[{"name":"n","addr":"a:1","nick":"x"}]}`), 0o600)
	cfg, err = loadConfig("", none)
	if err != nil || cfg.Token != "file" || cfg.DB != "f.db" || cfg.Listen != "127.0.0.1:1" {
		t.Fatalf("file config = %+v, %v", cfg, err)
	}
	cfg, err = loadConfig("", env(map[string]string{"YRC_TOKEN": "env", "PORT": "9", "YRC_LISTEN": "0.0.0.0:2"}))
	if err != nil || cfg.Token != "env" || cfg.Listen != "0.0.0.0:2" || cfg.DB != "f.db" || cfg.Networks[0].Name != "n" {
		t.Fatalf("env over file = %+v, %v", cfg, err)
	}

	if _, err := loadConfig("", env(map[string]string{"YRC_NETWORKS": "not json"})); err == nil || !strings.Contains(err.Error(), "YRC_NETWORKS") {
		t.Fatalf("bad YRC_NETWORKS: err = %v", err)
	}
	if _, err := loadConfig("", env(map[string]string{"YRC_NETWORKS": `[{"name":"x"}]`})); err == nil {
		t.Fatal("network without addr/nick should fail")
	}
}
