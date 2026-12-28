package cli

import (
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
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
	for _, v := range []string{"-version", "--version"} {
		if f, err := parseFlags([]string{v}, io.Discard); err != nil || !f.version {
			t.Errorf("%s: %+v %v", v, f, err)
		}
	}
}

func TestLoadConfigKeyFile(t *testing.T) {
	dir := t.TempDir()
	key := filepath.Join(dir, "key")
	os.WriteFile(key, []byte("arc_secret\n"), 0o600)
	t.Setenv("ARCANE_CLI_CONFIG", filepath.Join(dir, "none.yml"))
	t.Setenv("ARCANE_URL", "https://arcane.example")
	t.Setenv("ARCANE_API_KEY", "")
	t.Setenv("ARCANE_TOKEN", "")
	t.Setenv("ARCANE_API_KEY_FILE", key)
	if c, err := LoadConfig(); err != nil || c.APIKey != "arc_secret" {
		t.Fatalf("%+v %v", c, err)
	}
	t.Setenv("ARCANE_API_KEY", "from-env")
	if c, _ := LoadConfig(); c.APIKey != "from-env" {
		t.Errorf("ARCANE_API_KEY should win over the file: %q", c.APIKey)
	}
	t.Setenv("ARCANE_API_KEY", "")
	t.Setenv("ARCANE_API_KEY_FILE", filepath.Join(dir, "missing"))
	if _, err := LoadConfig(); err == nil {
		t.Error("missing key file accepted")
	}
}

// Every flag and variable in --help is in the man page.
func TestManPageCoversUsage(t *testing.T) {
	b, err := os.ReadFile("../../man/arcane-update.1")
	if err != nil {
		t.Fatal(err)
	}
	man := strings.ReplaceAll(string(b), `\-`, "-")
	for _, w := range regexp.MustCompile(`--[a-z][a-z-]+|\b[A-Z][A-Z_]{3,}[A-Z]\b`).FindAllString(usageText, -1) {
		if !strings.Contains(man, w) {
			t.Errorf("man page lacks %s", w)
		}
	}
}
