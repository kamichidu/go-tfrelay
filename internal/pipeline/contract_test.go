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
	"github.com/kamichidu/go-tfrelay/internal/wire"
)

func TestContractPipelineOrdersConcurrentSourcesAndFansOut(t *testing.T) {
	dir := t.TempDir()
	out1, out2 := filepath.Join(dir, "one"), filepath.Join(dir, "two")
	marker := filepath.Join(dir, "fast-source-started")
	p := &Pipeline{Config: &config.RelayConfig{Plugins: config.RelayPluginsConfig{
		Source: []config.RelayPluginConfig{
			framedSource("slow", "for i in $(seq 1 100); do [ -f '"+marker+"' ] && break; sleep 0.01; done; [ -f '"+marker+"' ] || exit 4; printf '%s' '"+sourceBody("one")+"'"),
			framedSource("fast", "touch '"+marker+"'; printf '%s' '"+sourceBody("two")+"'"),
		},
		Transform: []config.RelayPluginConfig{{Command: "cat"}, {Command: "cat"}},
		Sink: []config.RelayPluginConfig{
			{Command: "sh", Args: []string{"-c", "cat > " + out1}},
			{Command: "sh", Args: []string{"-c", "cat > " + out2}},
		},
	}}}
	if err := p.Do(context.Background()); err != nil {
		t.Fatal(err)
	}
	b1, err := os.ReadFile(out1)
	if err != nil {
		t.Fatal(err)
	}
	b2, err := os.ReadFile(out2)
	if err != nil {
		t.Fatal(err)
	}
	if string(b1) != string(b2) {
		t.Fatalf("fanout differs: %q / %q", b1, b2)
	}
	frame, err := wire.ReadFrame(strings.NewReader(string(b1)), wire.Sink)
	if err != nil {
		t.Fatal(err)
	}
	if first, second := strings.Index(string(frame.Body), `"source":"slow#0"`), strings.Index(string(frame.Body), `"source":"fast#1"`); first < 0 || second < first {
		t.Fatalf("source order not preserved: %s", frame.Body)
	}
}

func TestContractPipelineEmptyStreamAndFailures(t *testing.T) {
	t.Run("empty", func(t *testing.T) {
		out := filepath.Join(t.TempDir(), "sink")
		p := &Pipeline{Config: &config.RelayConfig{Plugins: config.RelayPluginsConfig{
			Sink: []config.RelayPluginConfig{{Command: "sh", Args: []string{"-c", "cat > " + out}}},
		}}}
		if err := p.Do(context.Background()); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(out)
		if err != nil {
			t.Fatal(err)
		}
		frame, err := wire.ReadFrame(strings.NewReader(string(data)), wire.Sink)
		if err != nil {
			t.Fatal(err)
		}
		if len(frame.Body) != 0 {
			t.Fatalf("empty pipeline produced %q", frame.Body)
		}
	})
	t.Run("source failure cancels peers", func(t *testing.T) {
		p := &Pipeline{Config: &config.RelayConfig{Plugins: config.RelayPluginsConfig{
			Source: []config.RelayPluginConfig{
				{ID: "bad", Command: "sh", Args: []string{"-c", "exit 9"}},
				{ID: "blocked", Command: "sh", Args: []string{"-c", "sleep 30"}},
			},
		}}}
		start := time.Now()
		if err := p.Do(context.Background()); err == nil {
			t.Fatal("source failure was ignored")
		}
		if elapsed := time.Since(start); elapsed > 3*time.Second {
			t.Fatalf("peer was not canceled promptly: %s", elapsed)
		}
	})
	t.Run("later source failure cancels stalled earlier source", func(t *testing.T) {
		p := &Pipeline{Config: &config.RelayConfig{Plugins: config.RelayPluginsConfig{
			Source: []config.RelayPluginConfig{
				{ID: "stalled", Command: "sh", Args: []string{"-c", "sleep 30"}},
				{ID: "failed", Command: "sh", Args: []string{"-c", "exit 9"}},
			},
		}}}
		start := time.Now()
		if err := p.Do(context.Background()); err == nil {
			t.Fatal("later Source failure was ignored")
		}
		if elapsed := time.Since(start); elapsed > 3*time.Second {
			t.Fatalf("stalled earlier Source was not canceled: %s", elapsed)
		}
	})
	t.Run("transform failure", func(t *testing.T) {
		p := &Pipeline{Config: &config.RelayConfig{Plugins: config.RelayPluginsConfig{
			Source:    []config.RelayPluginConfig{framedSource("one", "printf '%s' '"+sourceBody("one")+"'")},
			Transform: []config.RelayPluginConfig{{Command: "sh", Args: []string{"-c", "exit 7"}}},
		}}}
		if err := p.Do(context.Background()); err == nil || !strings.Contains(err.Error(), "transform") {
			t.Fatalf("transform failure = %v", err)
		}
	})
	t.Run("intermediate transform failure cancels stalled peer", func(t *testing.T) {
		p := &Pipeline{Config: &config.RelayConfig{Plugins: config.RelayPluginsConfig{
			Source: []config.RelayPluginConfig{framedSource("one", "printf '%s' '"+sourceBody("one")+"'")},
			Transform: []config.RelayPluginConfig{
				{ID: "stalled", Command: "sh", Args: []string{"-c", "sleep 30; cat"}},
				{ID: "failed", Command: "sh", Args: []string{"-c", "exit 7"}},
			},
		}}}
		start := time.Now()
		if err := p.Do(context.Background()); err == nil {
			t.Fatal("intermediate Transform failure was ignored")
		}
		if elapsed := time.Since(start); elapsed > 3*time.Second {
			t.Fatalf("stalled Transform was not canceled: %s", elapsed)
		}
	})
	t.Run("sink failure", func(t *testing.T) {
		p := &Pipeline{Config: &config.RelayConfig{Plugins: config.RelayPluginsConfig{
			Sink: []config.RelayPluginConfig{
				{ID: "blocked", Command: "sh", Args: []string{"-c", "sleep 30"}},
				{ID: "failed", Command: "sh", Args: []string{"-c", "exit 8"}},
			},
		}}}
		start := time.Now()
		if err := p.Do(context.Background()); err == nil {
			t.Fatal("sink failure was ignored")
		}
		if elapsed := time.Since(start); elapsed > 3*time.Second {
			t.Fatalf("failed Sink did not cancel blocked peer: %s", elapsed)
		}
	})
	t.Run("canceled blocked sink is reaped", func(t *testing.T) {
		p := &Pipeline{Config: &config.RelayConfig{Plugins: config.RelayPluginsConfig{
			Sink: []config.RelayPluginConfig{{Command: "sh", Args: []string{"-c", "sleep 30"}}},
		}}}
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		start := time.Now()
		if err := p.Do(ctx); err == nil {
			t.Fatal("canceled sink was reported successful")
		}
		if elapsed := time.Since(start); elapsed > 3*time.Second {
			t.Fatalf("blocked sink was not reaped promptly: %s", elapsed)
		}
	})
}

func TestContractPipelinePreservesJSONNumberTokensInProjection(t *testing.T) {
	large := "123456789012345678901234567890123456789"
	body := `{"ir_version":1,"snapshot_kind":"state","resources":[{"type":"test","name":"n","instances":[{"address":"test.n[123]","index_key":` + large + `,"attributes":{"n":{"state":"known","type":"number","value":` + large + `}},"sensitive_attributes":{}}]}]}`
	out := filepath.Join(t.TempDir(), "sink")
	p := &Pipeline{Config: &config.RelayConfig{Plugins: config.RelayPluginsConfig{
		Source: []config.RelayPluginConfig{framedSource("n", "printf '%s' '"+sourceFrame(body)+"'")},
		Sink:   []config.RelayPluginConfig{{Command: "sh", Args: []string{"-c", "cat > " + out}}},
	}}}
	if err := p.Do(context.Background()); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	frame, err := wire.ReadFrame(strings.NewReader(string(got)), wire.Sink)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(frame.Body), large) != 2 {
		t.Fatalf("number tokens changed: %s", frame.Body)
	}
}

func TestSourceIndexKeyAcceptsOnlyStringOrNumber(t *testing.T) {
	for _, key := range []string{`"text"`, `123456789012345678901234567890`} {
		body := `{"ir_version":1,"snapshot_kind":"state","resources":[{"type":"t","name":"n","instances":[{"address":"t.n","index_key":` + key + `,"attributes":{},"sensitive_attributes":{}}]}]}`
		if _, err := decodeSource([]byte(body)); err != nil {
			t.Fatalf("index_key %s rejected: %v", key, err)
		}
	}
	for _, key := range []string{"true", "false", "null", "{}", "[]"} {
		body := `{"ir_version":1,"snapshot_kind":"state","resources":[{"type":"t","name":"n","instances":[{"address":"t.n","index_key":` + key + `,"attributes":{},"sensitive_attributes":{}}]}]}`
		if _, err := decodeSource([]byte(body)); err == nil {
			t.Fatalf("index_key %s accepted", key)
		}
	}
}

func TestNullSensitiveAttributesArePreserved(t *testing.T) {
	body := `{"ir_version":1,"snapshot_kind":"state","resources":[{"type":"t","name":"n","instances":[{"address":"t.n","attributes":{},"sensitive_attributes":null}]}]}`
	out := filepath.Join(t.TempDir(), "sink")
	p := &Pipeline{Config: &config.RelayConfig{Plugins: config.RelayPluginsConfig{
		Source: []config.RelayPluginConfig{framedSource("n", "printf '%s' '"+sourceFrame(body)+"'")},
		Sink:   []config.RelayPluginConfig{{Command: "sh", Args: []string{"-c", "cat > " + out}}},
	}}}
	if err := p.Do(context.Background()); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	frame, err := wire.ReadFrame(strings.NewReader(string(data)), wire.Sink)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(frame.Body), `"sensitive_attributes":null`) {
		t.Fatalf("null sensitivity mask changed: %s", frame.Body)
	}
}

func TestProjectionFailureClosesUnconsumedSourcePipes(t *testing.T) {
	bad := framedSource("bad", "printf '%s' '"+sourceFrame(`{}`)+"'")
	stream := framedSource("stream", "printf '%s' 'Contract-ID: source\nContract-Version: 1\nContent-Type: application/json\n\n'; yes x")
	p := &Pipeline{Config: &config.RelayConfig{Plugins: config.RelayPluginsConfig{Source: []config.RelayPluginConfig{bad, stream}}}}
	start := time.Now()
	if err := p.Do(context.Background()); err == nil {
		t.Fatal("malformed Source was accepted")
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("unconsumed Source pipe/process was not released: %s", elapsed)
	}
}

func TestTransformStartupFailureClosesStartedSourcePipes(t *testing.T) {
	stream := framedSource("stream", "printf '%s' 'Contract-ID: source\nContract-Version: 1\nContent-Type: application/json\n\n'; yes x")
	p := &Pipeline{Config: &config.RelayConfig{Plugins: config.RelayPluginsConfig{
		Source:    []config.RelayPluginConfig{stream},
		Transform: []config.RelayPluginConfig{{Command: filepath.Join(t.TempDir(), "missing-transform")}},
	}}}
	start := time.Now()
	if err := p.Do(context.Background()); err == nil {
		t.Fatal("missing Transform command was accepted")
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("Source process or pipe was not cleaned up: %s", elapsed)
	}
}

func TestMalformedIntermediateTransformOutputIsNotForwarded(t *testing.T) {
	dir := t.TempDir()
	secondInput := filepath.Join(dir, "second-input")
	badBody := `{"metadata":{},"data":{},"extra":true}` + "\n"
	badFrame := "Contract-ID: transform\nContract-Version: 1\nContent-Type: application/x-ndjson\n\n" + badBody
	p := &Pipeline{Config: &config.RelayConfig{Plugins: config.RelayPluginsConfig{
		Source: []config.RelayPluginConfig{framedSource("one", "printf '%s' '"+sourceBody("one")+"'")},
		Transform: []config.RelayPluginConfig{
			{ID: "malformed", Command: "sh", Args: []string{"-c", "printf '%s' '" + badFrame + "'"}},
			{ID: "later", Command: "sh", Args: []string{"-c", "cat > " + secondInput}},
		},
	}}}
	if err := p.Do(context.Background()); err == nil {
		t.Fatal("malformed intermediate Transform output was accepted")
	}
	data, err := os.ReadFile(secondInput)
	if os.IsNotExist(err) {
		return // validation failed before the later process could start
	}
	if err != nil {
		t.Fatalf("read later Transform input: %v", err)
	}
	if len(data) != 0 {
		t.Fatalf("later Transform received unvalidated bytes: %q", data)
	}
}

func TestStartupFailuresCloseTransformPipes(t *testing.T) {
	for _, mode := range []string{"contract-v1", "legacy-relaydata-v1"} {
		t.Run(mode+" transform-N-start", func(t *testing.T) {
			missing := filepath.Join(t.TempDir(), "missing-transform")
			p := &Pipeline{Config: &config.RelayConfig{Plugins: config.RelayPluginsConfig{
				Transform: []config.RelayPluginConfig{{Wire: mode, Command: "cat"}, {Wire: mode, Command: missing}},
			}}}
			start := time.Now()
			if err := p.Do(context.Background()); err == nil {
				t.Fatal("missing later Transform was accepted")
			}
			if elapsed := time.Since(start); elapsed > 3*time.Second {
				t.Fatalf("earlier Transform pipe was not closed: %s", elapsed)
			}
		})
		t.Run(mode+" sink-start", func(t *testing.T) {
			missing := filepath.Join(t.TempDir(), "missing-sink")
			p := &Pipeline{Config: &config.RelayConfig{Plugins: config.RelayPluginsConfig{
				Transform: []config.RelayPluginConfig{{Wire: mode, Command: "cat"}},
				Sink:      []config.RelayPluginConfig{{Wire: mode, Command: missing}},
			}}}
			start := time.Now()
			if err := p.Do(context.Background()); err == nil {
				t.Fatal("missing Sink was accepted")
			}
			if elapsed := time.Since(start); elapsed > 3*time.Second {
				t.Fatalf("final Transform pipe was not closed: %s", elapsed)
			}
		})
	}
}

func framedSource(id, script string) config.RelayPluginConfig {
	return config.RelayPluginConfig{ID: id, Command: "sh", Args: []string{"-c", script}}
}

func sourceBody(name string) string {
	return sourceFrame(fmt.Sprintf("{\"ir_version\":1,\"snapshot_kind\":\"state\",\"resources\":[{\"type\":\"test\",\"name\":%q,\"instances\":[{\"address\":\"test.%s\",\"attributes\":{},\"sensitive_attributes\":{}}]}]}", name, name))
}

func sourceFrame(body string) string {
	return "Contract-ID: source\nContract-Version: 1\nContent-Type: application/json\n\n" + body
}
