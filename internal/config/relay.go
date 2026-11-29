package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"gopkg.in/yaml.v3"
)

type RelayConfig struct {
	TimeoutDuration time.Duration `yaml:"timeout"`

	Plugins RelayPluginsConfig `yaml:"plugins"`
}

type RelayPluginsConfig struct {
	Source []RelayPluginConfig `yaml:"source"`

	Transform []RelayPluginConfig `yaml:"transform"`

	Sink []RelayPluginConfig `yaml:"sink"`
}

type RelayPluginConfig struct {
	Wire string `yaml:"wire"`

	ID string `yaml:"id"`

	Command string `yaml:"command"`

	Args []string `yaml:"args"`

	Dir string `yaml:"dir"`

	Env map[string]string `yaml:"env"`
}

func (v RelayPluginConfig) GetWire() string {
	if v.Wire == "" {
		return "contract-v1"
	}
	return v.Wire
}

func (v *RelayPluginConfig) GetID() string {
	if v.ID == "" {
		return v.Command
	}
	return v.ID
}

func (v *RelayPluginConfig) GetEnv() []string {
	out := os.Environ()
	for k, v := range v.Env {
		out = append(out, k+"="+v)
	}
	return out
}

func LoadRelayConfig(name string) (*RelayConfig, error) {
	b, err := os.ReadFile(name)
	if err != nil {
		return nil, err
	}

	var out RelayConfig
	if err := yaml.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	if out.TimeoutDuration == 0 {
		out.TimeoutDuration = 5 * time.Minute
	}
	for i, plugin := range append(append(append([]RelayPluginConfig{}, out.Plugins.Source...), out.Plugins.Transform...), out.Plugins.Sink...) {
		if plugin.GetWire() != "contract-v1" && plugin.GetWire() != "legacy-relaydata-v1" {
			return nil, fmt.Errorf("unsupported plugin wire mode %q (plugin index %d)", plugin.GetWire(), i)
		}
	}
	return &out, nil
}

func LoadRelayConfigFromDir(dir string) (*RelayConfig, error) {
	names := []string{
		filepath.Join(dir, ".terraform-relay.yaml"),
		filepath.Join(dir, ".terraform-relay.yml"),
	}
	for _, name := range names {
		if _, err := os.Stat(name); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return nil, err
		}
		return LoadRelayConfig(name)
	}
	return nil, os.ErrNotExist
}
