package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPluginWireModeDefaultsAndLegacySelection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "relay.yaml")
	if err := os.WriteFile(path, []byte("plugins:\n  source:\n    - command: source\n  transform:\n    - command: old-transform\n      wire: legacy-relaydata-v1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadRelayConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Plugins.Source[0].GetWire(); got != "contract-v1" {
		t.Fatalf("default wire = %q", got)
	}
	if got := cfg.Plugins.Transform[0].GetWire(); got != "legacy-relaydata-v1" {
		t.Fatalf("legacy wire = %q", got)
	}
}

func TestLoadRelayConfigRejectsUnknownWireMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "relay.yaml")
	if err := os.WriteFile(path, []byte("plugins:\n  sink:\n    - command: sink\n      wire: v2\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadRelayConfig(path); err == nil {
		t.Fatal("unsupported wire mode accepted")
	}
}
