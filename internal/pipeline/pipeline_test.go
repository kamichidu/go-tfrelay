package pipeline

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kamichidu/go-tfrelay/internal/config"
)

func TestPipelineAcceptsFirstSourceSnapshotKind(t *testing.T) {
	for _, kind := range []string{"planned", "state"} {
		t.Run(kind, func(t *testing.T) {
			got := runPipeline(t, []config.RelayPluginConfig{sourceConfig(`{"ir_version":1,"snapshot_kind":"` + kind + `","resources":[]}`)})
			if !strings.Contains(got, `"snapshot_kind":"`+kind+`"`) || !strings.Contains(got, `"ir_version":1`) {
				t.Fatalf("pipeline output did not preserve v1 %s source: %s", kind, got)
			}
		})
	}
}

func TestLegacyPipelineStartsSourcesConcurrentlyAndMergesInOrder(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "source-two-started")
	out1, out2 := filepath.Join(dir, "sink-one"), filepath.Join(dir, "sink-two")
	first := legacySourceScript("first", "i=0; while [ $i -lt 100 ]; do [ -f '"+marker+"' ] && break; sleep 0.01; i=$((i+1)); done; [ -f '"+marker+"' ] || exit 4; printf '%s' '"+legacyBody("first")+"'")
	second := legacySourceScript("second", "touch '"+marker+"'; printf '%s' '"+legacyBody("second")+"'")
	p := &Pipeline{Config: &config.RelayConfig{Plugins: config.RelayPluginsConfig{
		Source:    []config.RelayPluginConfig{first, second},
		Transform: []config.RelayPluginConfig{{Wire: "legacy-relaydata-v1", Command: "cat"}},
		Sink: []config.RelayPluginConfig{
			{Wire: "legacy-relaydata-v1", Command: "sh", Args: []string{"-c", "cat > " + out1}},
			{Wire: "legacy-relaydata-v1", Command: "sh", Args: []string{"-c", "cat > " + out2}},
		},
	}}}
	if err := p.Do(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{out1, out2} {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if a, b := strings.Index(string(data), `"name":"first"`), strings.Index(string(data), `"name":"second"`); a < 0 || b < a {
			t.Fatalf("legacy source order changed: %s", data)
		}
	}
}

func TestLegacyMergeStreamsResourcesBeforeReadingNextSource(t *testing.T) {
	dir := t.TempDir()
	marker, output := filepath.Join(dir, "first-resource-forwarded"), filepath.Join(dir, "sink")
	first := legacySourceScript("first", "printf '%s' '"+legacyBody("first")+"'")
	second := legacySourceScript("second", "i=0; while [ ! -f '"+marker+"' ] && [ $i -lt 200 ]; do sleep 0.01; i=$((i+1)); done; [ -f '"+marker+"' ] || exit 4; printf '%s' '"+legacyBody("second")+"'")
	python := "import sys; marker=sys.argv[1]; window=b''; done=False; out=sys.stdout.buffer\n" +
		"while True:\n b=sys.stdin.buffer.read(1)\n if not b: break\n out.write(b); out.flush(); window=(window+b)[-64:]\n if not done and b'\\\"name\\\":\\\"first\\\"' in window: open(marker,'w').close(); done=True\n"
	p := &Pipeline{Config: &config.RelayConfig{Plugins: config.RelayPluginsConfig{
		Source:    []config.RelayPluginConfig{first, second},
		Transform: []config.RelayPluginConfig{{Wire: "legacy-relaydata-v1", Command: "python3", Args: []string{"-c", python, marker}}},
		Sink:      []config.RelayPluginConfig{{Wire: "legacy-relaydata-v1", Command: "sh", Args: []string{"-c", "cat > " + output}}},
	}}}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	if err := p.Do(ctx); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	if a, b := strings.Index(string(data), `"name":"first"`), strings.Index(string(data), `"name":"second"`); a < 0 || b < a {
		t.Fatalf("legacy Resource order changed: %s", data)
	}
}

func TestLegacySinkFailureCancelsBlockedSink(t *testing.T) {
	p := &Pipeline{Config: &config.RelayConfig{Plugins: config.RelayPluginsConfig{
		Source: []config.RelayPluginConfig{legacySourceScript("one", "printf '%s' '"+legacyBody("one")+"'")},
		Sink: []config.RelayPluginConfig{
			{Wire: "legacy-relaydata-v1", ID: "blocked", Command: "sh", Args: []string{"-c", "sleep 30"}},
			{Wire: "legacy-relaydata-v1", ID: "failed", Command: "sh", Args: []string{"-c", "exit 9"}},
		},
	}}}
	start := time.Now()
	if err := p.Do(context.Background()); err == nil {
		t.Fatal("legacy Sink failure was ignored")
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("legacy blocked Sink was not canceled: %s", elapsed)
	}
}

func TestLegacyLaterSourceStartFailureClosesEarlierSourcePipe(t *testing.T) {
	p := &Pipeline{Config: &config.RelayConfig{Plugins: config.RelayPluginsConfig{
		Source: []config.RelayPluginConfig{
			legacySourceScript("stream", "yes x"),
			{Wire: "legacy-relaydata-v1", ID: "missing", Command: filepath.Join(t.TempDir(), "missing-source")},
		},
	}}}
	start := time.Now()
	if err := p.Do(context.Background()); err == nil {
		t.Fatal("later legacy Source start failure was ignored")
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("earlier legacy Source reader/process was not cleaned: %s", elapsed)
	}
}

func legacySourceScript(id, command string) config.RelayPluginConfig {
	return config.RelayPluginConfig{Wire: "legacy-relaydata-v1", ID: id, Command: "sh", Args: []string{"-c", command}}
}
func legacyBody(name string) string {
	return fmt.Sprintf(`{"ir_version":1,"snapshot_kind":"state","resources":[{"type":"t","name":%q,"instances":[]}]}`, name)
}

func TestPipelineRejectsMixedSourceSnapshotKinds(t *testing.T) {
	first := sourceConfig(`{"ir_version":1,"snapshot_kind":"planned","resources":[]}`)
	second := sourceConfig(`{"ir_version":1,"snapshot_kind":"state","resources":[]}`)
	first.ID, second.ID = "first", "second"
	output := filepath.Join(t.TempDir(), "sink.json")
	p := &Pipeline{Config: &config.RelayConfig{Plugins: config.RelayPluginsConfig{
		Source: []config.RelayPluginConfig{first, second},
		Sink:   []config.RelayPluginConfig{{Wire: "legacy-relaydata-v1", Command: "sh", Args: []string{"-c", "cat > " + output}}},
	}}}
	if err := p.Do(context.Background()); err == nil || !strings.Contains(err.Error(), "different RelayData contracts") {
		t.Fatalf("mixed source kinds should fail, got %v", err)
	}
}

func TestPipelineZeroSourcesProduceEmptyStateSnapshot(t *testing.T) {
	got := runPipeline(t, nil)
	if got != `{"ir_version":1,"snapshot_kind":"state","resources":[]}` {
		t.Fatalf("zero-source output = %s", got)
	}
}

func runPipeline(t *testing.T, sources []config.RelayPluginConfig) string {
	t.Helper()
	output := filepath.Join(t.TempDir(), "sink.json")
	p := &Pipeline{Config: &config.RelayConfig{Plugins: config.RelayPluginsConfig{
		Source: sources,
		Sink:   []config.RelayPluginConfig{{Wire: "legacy-relaydata-v1", Command: "sh", Args: []string{"-c", "cat > " + output}}},
	}}}
	if err := p.Do(context.Background()); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(data))
}

func sourceConfig(data string) config.RelayPluginConfig {
	return config.RelayPluginConfig{Wire: "legacy-relaydata-v1", Command: "sh", Args: []string{"-c", "printf '%s' '" + data + "'"}}
}
