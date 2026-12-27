package cli

import (
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestLoadConfigFile(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "arcanecli.yml")
	os.WriteFile(p, []byte("server_url: \"https://arcane.example/api/\"\napi_key: arc_abc123 # comment\nlog_level: info\n"), 0o600)
	t.Setenv("ARCANE_CLI_CONFIG", p)
	t.Setenv("ARCANE_URL", "")
	t.Setenv("ARCANE_API_KEY", "")
	t.Setenv("ARCANE_TOKEN", "")
	c, err := LoadConfig()
	if err != nil || c.URL != "https://arcane.example" || c.APIKey != "arc_abc123" || c.AuthHeader != "X-API-Key" {
		t.Fatalf("%+v %v", c, err)
	}
	t.Setenv("ARCANE_URL", "http://other:3552")
	if c, _ = LoadConfig(); c.URL != "http://other:3552" {
		t.Errorf("env should win: %+v", c)
	}
}

func TestFlags(t *testing.T) {
	f, err := parseFlags([]string{"-n", "--agent", "earth,pluto", "--no-auto-patch", "--patch-severity", "critical,high"}, io.Discard)
	if err != nil || !f.dryRun || f.agents != "earth,pluto" || !f.noAutoPatch || f.severity != "critical,high" {
		t.Fatalf("%+v %v", f, err)
	}
	if _, err := parseFlags([]string{"extra"}, io.Discard); err == nil {
		t.Error("extra argument accepted")
	}
}
