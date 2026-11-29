package pipeline

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"syscall"

	tfrelay "github.com/kamichidu/go-tfrelay"
	"github.com/kamichidu/go-tfrelay/internal/config"
	"github.com/kamichidu/go-tfrelay/internal/wire"
)

func pipelineWire(plugins config.RelayPluginsConfig) (string, error) {
	mode := "contract-v1"
	seen := false
	for _, group := range [][]config.RelayPluginConfig{plugins.Source, plugins.Transform, plugins.Sink} {
		for _, plugin := range group {
			current := plugin.GetWire()
			if current != "contract-v1" && current != "legacy-relaydata-v1" {
				return "", fmt.Errorf("unsupported plugin wire mode %q", current)
			}
			if !seen {
				mode, seen = current, true
			} else if mode != current {
				return "", fmt.Errorf("cannot mix contract-v1 and legacy-relaydata-v1 plugins in one pipeline")
			}
		}
	}
	return mode, nil
}

type sourceProcess struct {
	cmd    *exec.Cmd
	stdout io.ReadCloser
	cfg    config.RelayPluginConfig
	proc   *managedProcess
}

type managedProcess struct {
	cmd  *exec.Cmd
	name string
	done chan struct{}
	err  error
}

type processMonitor struct {
	cancel context.CancelFunc
	mu     sync.Mutex
	all    []*managedProcess
}

func newProcessMonitor(cancel context.CancelFunc) *processMonitor {
	return &processMonitor{cancel: cancel}
}
func (m *processMonitor) watch(cmd *exec.Cmd, name string) *managedProcess {
	p := &managedProcess{cmd: cmd, name: name, done: make(chan struct{})}
	m.mu.Lock()
	m.all = append(m.all, p)
	m.mu.Unlock()
	go func() {
		p.err = cmd.Wait()
		close(p.done)
		if p.err != nil {
			m.cancel()
		}
	}()
	return p
}
func (p *managedProcess) wait() error {
	<-p.done
	if p.err != nil {
		return fmt.Errorf("%s: %w", p.name, p.err)
	}
	return nil
}
func (m *processMonitor) waitAll() error {
	m.mu.Lock()
	all := append([]*managedProcess(nil), m.all...)
	m.mu.Unlock()
	var first error
	for _, p := range all {
		if err := p.wait(); err != nil && first == nil {
			first = err
		}
	}
	return first
}

type sinkProcess struct {
	cmd   *exec.Cmd
	stdin io.WriteCloser
	proc  *managedProcess
}

func (p *Pipeline) doLegacyConcurrent(parent context.Context) error {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	monitor := newProcessMonitor(cancel)
	if p.Config == nil {
		return fmt.Errorf("missing pipeline configuration")
	}
	sources := make([]sourceProcess, 0, len(p.Config.Plugins.Source))
	defer func() {
		for _, source := range sources {
			_ = source.stdout.Close()
		}
	}()
	for _, cfg := range p.Config.Plugins.Source {
		cmd := pluginCommand(ctx, cfg)
		stdout, stdoutW, err := os.Pipe()
		if err != nil {
			cancel()
			_ = monitor.waitAll()
			return err
		}
		cmd.Stdout, cmd.Stderr = stdoutW, p.ErrWriter
		if err := cmd.Start(); err != nil {
			_ = stdout.Close()
			_ = stdoutW.Close()
			cancel()
			_ = monitor.waitAll()
			return fmt.Errorf("start legacy Source %s: %w", cfg.GetID(), err)
		}
		_ = stdoutW.Close()
		sources = append(sources, sourceProcess{cmd: cmd, stdout: stdout, cfg: cfg, proc: monitor.watch(cmd, "legacy source "+cfg.GetID())})
	}
	inputReader, inputWriter := io.Pipe()
	_, finalReader, err := startTransformChain(ctx, p.Config.Plugins.Transform, inputReader, p.ErrWriter, monitor, false)
	if err != nil {
		cancel()
		_ = inputReader.Close()
		_ = inputWriter.Close()
		_ = monitor.waitAll()
		return err
	}
	sinks, sinkWriters, err := p.startSinks(ctx, monitor)
	if err != nil {
		cancel()
		_ = finalReader.Close()
		_ = inputReader.Close()
		_ = inputWriter.Close()
		_ = monitor.waitAll()
		return err
	}
	producerResult := make(chan error, 1)
	go func() {
		err := mergeLegacySources(sources, inputWriter)
		_ = inputWriter.CloseWithError(err)
		if err != nil {
			cancel()
		}
		producerResult <- err
	}()
	writers := make([]io.Writer, len(sinkWriters))
	for i, writer := range sinkWriters {
		writers[i] = writer
	}
	_, copyErr := io.Copy(io.MultiWriter(writers...), finalReader)
	_ = finalReader.Close()
	_ = inputReader.Close()
	_ = inputWriter.Close()
	if copyErr != nil {
		cancel()
	}
	producerErr := <-producerResult
	sinkErr := reapSinks(sinks, cancel)
	processErr := monitor.waitAll()
	if copyErr != nil {
		return fmt.Errorf("legacy pipeline stream: %w", copyErr)
	}
	if producerErr != nil {
		return producerErr
	}
	if sinkErr != nil {
		return sinkErr
	}
	if processErr != nil {
		return processErr
	}
	return nil
}

func mergeLegacySources(sources []sourceProcess, w io.Writer) error {
	if len(sources) == 0 {
		_, err := io.WriteString(w, `{"ir_version":1,"snapshot_kind":"state","resources":[]}`+"\n")
		return err
	}
	var snapshotKind string
	firstResource := true
	for i, source := range sources {
		body, err := io.ReadAll(source.stdout)
		if err != nil {
			return fmt.Errorf("read legacy Source %s: %w", source.cfg.GetID(), err)
		}
		if err := source.proc.wait(); err != nil {
			return err
		}
		var data tfrelay.RelayData
		if err := json.Unmarshal(body, &data); err != nil {
			return fmt.Errorf("decode legacy Source %s: %w", source.cfg.GetID(), err)
		}
		if data.IRVersion != 1 || (data.SnapshotKind != "planned" && data.SnapshotKind != "state") {
			return fmt.Errorf("legacy Source %s emitted unsupported RelayData contract: ir_version=%d snapshot_kind=%q", source.cfg.GetID(), data.IRVersion, data.SnapshotKind)
		}
		if i == 0 {
			snapshotKind = data.SnapshotKind
			kindJSON, err := json.Marshal(snapshotKind)
			if err != nil {
				return err
			}
			if _, err := fmt.Fprintf(w, `{"ir_version":1,"snapshot_kind":%s,"resources":[`, kindJSON); err != nil {
				return err
			}
		} else if snapshotKind != data.SnapshotKind {
			return fmt.Errorf("cannot merge sources with different RelayData contracts: snapshot_kind=%s and snapshot_kind=%s", snapshotKind, data.SnapshotKind)
		}
		for _, resource := range data.Resources {
			if !firstResource {
				if _, err := io.WriteString(w, ","); err != nil {
					return err
				}
			}
			encoded, err := json.Marshal(resource)
			if err != nil {
				return err
			}
			if _, err := w.Write(encoded); err != nil {
				return err
			}
			firstResource = false
		}
	}
	_, err := io.WriteString(w, "]}\n")
	return err
}

func (p *Pipeline) doContract(parent context.Context) error {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	monitor := newProcessMonitor(cancel)
	if p.Config == nil {
		return fmt.Errorf("missing pipeline configuration")
	}

	for i, cfg := range p.Config.Plugins.Source {
		id := sourceIdentity(cfg, i)
		if id == "" {
			return fmt.Errorf("source %d has empty identity", i)
		}
	}

	// Start every source before consuming any source output. Their stdout pipes
	// provide bounded backpressure while configuration order is preserved below.
	sources := make([]sourceProcess, 0, len(p.Config.Plugins.Source))
	for _, cfg := range p.Config.Plugins.Source {
		cmd := pluginCommand(ctx, cfg)
		stdout, stdoutW, err := os.Pipe()
		if err != nil {
			cancel()
			reapSources(sources)
			return fmt.Errorf("source %s stdout: %w", cfg.GetID(), err)
		}
		cmd.Stdout, cmd.Stderr = stdoutW, p.ErrWriter
		if err := cmd.Start(); err != nil {
			_ = stdout.Close()
			_ = stdoutW.Close()
			cancel()
			reapSources(sources)
			return fmt.Errorf("start source %s: %w", cfg.GetID(), err)
		}
		_ = stdoutW.Close()
		sources = append(sources, sourceProcess{cmd: cmd, stdout: stdout, cfg: cfg, proc: monitor.watch(cmd, "source "+cfg.GetID())})
	}
	defer func() {
		for _, source := range sources {
			_ = source.stdout.Close()
		}
	}()

	inputReader, inputWriter := io.Pipe()
	_, finalReader, err := startTransformChain(ctx, p.Config.Plugins.Transform, inputReader, p.ErrWriter, monitor, true)
	if err != nil {
		cancel()
		_ = inputReader.Close()
		_ = inputWriter.Close()
		_ = monitor.waitAll()
		return err
	}
	sinks, sinkWriters, err := p.startSinks(ctx, monitor)
	if err != nil {
		cancel()
		_ = finalReader.Close()
		_ = inputReader.Close()
		_ = inputWriter.Close()
		_ = monitor.waitAll()
		return err
	}
	producerResult := make(chan error, 1)
	go func() {
		err := projectSources(sources, inputWriter)
		_ = inputWriter.CloseWithError(err)
		if err != nil {
			cancel()
		}
		producerResult <- err
	}()
	writers := make([]io.Writer, len(sinkWriters))
	for i, writer := range sinkWriters {
		writers[i] = writer
	}
	copyErr := wire.CopyConvertedFrame(finalReader, io.MultiWriter(writers...))
	_ = finalReader.Close()
	_ = inputReader.Close()
	_ = inputWriter.Close()
	if copyErr != nil {
		cancel()
	}
	producerErr := <-producerResult
	sinkErr := reapSinks(sinks, cancel)
	transformErr := monitor.waitAll()
	if copyErr != nil {
		return fmt.Errorf("transform stream to sinks: %w", copyErr)
	}
	if producerErr != nil {
		return producerErr
	}
	if transformErr != nil {
		return transformErr
	}
	if sinkErr != nil {
		return sinkErr
	}
	return nil
}

func sourceIdentity(cfg config.RelayPluginConfig, ordinal int) string {
	return fmt.Sprintf("%s#%d", cfg.GetID(), ordinal)
}

func pluginCommand(ctx context.Context, cfg config.RelayPluginConfig) *exec.Cmd {
	cmd := exec.CommandContext(ctx, cfg.Command, cfg.Args...)
	cmd.Dir, cmd.Env = cfg.Dir, cfg.GetEnv()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return os.ErrProcessDone
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	return cmd
}

func reapSources(sources []sourceProcess) {
	for _, source := range sources {
		_ = source.stdout.Close()
		if source.proc != nil {
			_ = source.proc.wait()
		}
	}
}

func (p *Pipeline) startSinks(ctx context.Context, monitor *processMonitor) ([]sinkProcess, []io.WriteCloser, error) {
	children := make([]sinkProcess, 0, len(p.Config.Plugins.Sink))
	for _, cfg := range p.Config.Plugins.Sink {
		cmd := pluginCommand(ctx, cfg)
		stdinR, stdinW, err := os.Pipe()
		if err != nil {
			monitor.cancel()
			stopChildren(children)
			return nil, nil, fmt.Errorf("sink %s stdin: %w", cfg.GetID(), err)
		}
		cmd.Stdin, cmd.Stdout, cmd.Stderr = stdinR, io.Discard, p.ErrWriter
		if err := cmd.Start(); err != nil {
			_ = stdinR.Close()
			_ = stdinW.Close()
			monitor.cancel()
			stopChildren(children)
			return nil, nil, fmt.Errorf("start sink %s: %w", cfg.GetID(), err)
		}
		_ = stdinR.Close()
		proc := monitor.watch(cmd, "sink "+cfg.GetID())
		children = append(children, sinkProcess{cmd: cmd, stdin: stdinW, proc: proc})
	}
	var writers []io.WriteCloser
	for _, child := range children {
		writers = append(writers, child.stdin)
	}
	return children, writers, nil
}

func reapSinks(children []sinkProcess, cancel context.CancelFunc) error {
	for _, child := range children {
		_ = child.stdin.Close()
	}
	var waitErr error
	for _, child := range children {
		if err := child.proc.wait(); err != nil && waitErr == nil {
			waitErr = err
			cancel()
		}
	}
	return waitErr
}

func stopChildren(children []sinkProcess) {
	for _, child := range children {
		_ = child.stdin.Close()
		if child.cmd.Process != nil && child.proc == nil {
			if child.cmd.Cancel != nil {
				_ = child.cmd.Cancel()
			} else {
				_ = child.cmd.Process.Kill()
			}
		}
	}
	for _, child := range children {
		if child.proc != nil {
			_ = child.proc.wait()
		} else if child.cmd.Process != nil {
			_ = child.cmd.Wait()
		}
	}
}

func projectSources(sources []sourceProcess, w io.Writer) error {
	defer func() {
		for _, source := range sources {
			_ = source.stdout.Close()
		}
	}()
	if err := writeFrameHeader(w, wire.Transform); err != nil {
		return err
	}
	for i, source := range sources {
		frame, err := wire.ReadFrame(source.stdout, wire.Source)
		if err == nil {
			err = source.proc.wait()
		}
		_ = source.stdout.Close()
		if err != nil {
			return fmt.Errorf("source %s: %w", sourceIdentity(source.cfg, i), err)
		}
		data, err := decodeSource(frame.Body)
		if err != nil {
			return fmt.Errorf("decode source %s: %w", sourceIdentity(source.cfg, i), err)
		}
		for _, resource := range data.Resources {
			for _, instance := range resource.Instances {
				record := map[string]any{"metadata": map[string]any{"source": sourceIdentity(source.cfg, i), "snapshot_kind": data.SnapshotKind}, "data": map[string]any{"resource": resource.projection(), "instance": instance.projection()}}
				encoded, err := json.Marshal(record)
				if err != nil {
					return err
				}
				if _, err := w.Write(encoded); err != nil {
					return err
				}
				if _, err := io.WriteString(w, "\n"); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

type sourceDocument struct {
	IRVersion    int              `json:"ir_version"`
	SnapshotKind string           `json:"snapshot_kind"`
	Resources    []sourceResource `json:"resources"`
}
type sourceResource struct {
	Type      string           `json:"type"`
	Name      string           `json:"name"`
	Provider  json.RawMessage  `json:"provider"`
	Instances []sourceInstance `json:"instances"`
}
type sourceInstance struct {
	Address             string          `json:"address"`
	IndexKey            json.RawMessage `json:"index_key"`
	Attributes          json.RawMessage `json:"attributes"`
	SensitiveAttributes json.RawMessage `json:"sensitive_attributes"`
}

func decodeSource(body []byte) (sourceDocument, error) {
	var doc sourceDocument
	var root map[string]json.RawMessage
	if err := json.Unmarshal(body, &root); err != nil {
		return doc, err
	}
	for _, key := range []string{"ir_version", "snapshot_kind", "resources"} {
		if _, ok := root[key]; !ok {
			return doc, fmt.Errorf("source-v1 missing %q", key)
		}
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return doc, err
	}
	if doc.IRVersion != 1 || (doc.SnapshotKind != "planned" && doc.SnapshotKind != "state") {
		return doc, fmt.Errorf("unsupported source-v1: ir_version=%d snapshot_kind=%q", doc.IRVersion, doc.SnapshotKind)
	}
	if doc.Resources == nil {
		return doc, fmt.Errorf("source-v1 resources must be an array")
	}
	var rawResources []json.RawMessage
	_ = json.Unmarshal(root["resources"], &rawResources)
	for ri, resource := range doc.Resources {
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(rawResources[ri], &raw); err != nil {
			return doc, err
		}
		for _, key := range []string{"type", "name", "instances"} {
			if _, ok := raw[key]; !ok {
				return doc, fmt.Errorf("resource %d missing %q", ri, key)
			}
		}
		if resource.Type == "" || resource.Name == "" || resource.Instances == nil {
			return doc, fmt.Errorf("resource %d has invalid required fields", ri)
		}
		if len(resource.Provider) > 0 {
			var provider string
			if err := json.Unmarshal(resource.Provider, &provider); err != nil {
				return doc, fmt.Errorf("resource %d provider must be a string", ri)
			}
		}
		for ii, instance := range resource.Instances {
			var rawInstances []json.RawMessage
			_ = json.Unmarshal(raw["instances"], &rawInstances)
			var iraw map[string]json.RawMessage
			if err := json.Unmarshal(rawInstances[ii], &iraw); err != nil {
				return doc, err
			}
			for _, key := range []string{"address", "attributes", "sensitive_attributes"} {
				if _, ok := iraw[key]; !ok {
					return doc, fmt.Errorf("resource %d instance %d missing %q", ri, ii, key)
				}
			}
			if instance.Address == "" {
				return doc, fmt.Errorf("resource %d instance %d has empty address", ri, ii)
			}
			var attrs map[string]json.RawMessage
			if err := json.Unmarshal(instance.Attributes, &attrs); err != nil || attrs == nil {
				return doc, fmt.Errorf("resource %d instance %d attributes must be an object", ri, ii)
			}
			var sensitive map[string]json.RawMessage
			if !bytes.Equal(bytes.TrimSpace(instance.SensitiveAttributes), []byte("null")) {
				if err := json.Unmarshal(instance.SensitiveAttributes, &sensitive); err != nil || sensitive == nil {
					return doc, fmt.Errorf("resource %d instance %d sensitive_attributes must be an object or null", ri, ii)
				}
			}
			if len(instance.IndexKey) > 0 && !jsonScalar(instance.IndexKey) {
				return doc, fmt.Errorf("resource %d instance %d index_key must be a string or number", ri, ii)
			}
		}
	}
	return doc, nil
}

func jsonScalar(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return false
	}
	switch raw[0] {
	case '"', '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		return true
	}
	return false
}
func (r sourceResource) projection() map[string]json.RawMessage {
	typeRaw, _ := json.Marshal(r.Type)
	nameRaw, _ := json.Marshal(r.Name)
	out := map[string]json.RawMessage{"type": typeRaw, "name": nameRaw}
	if len(r.Provider) > 0 {
		out["provider"] = r.Provider
	}
	return out
}
func (i sourceInstance) projection() map[string]json.RawMessage {
	addressRaw, _ := json.Marshal(i.Address)
	out := map[string]json.RawMessage{"address": addressRaw, "attributes": i.Attributes, "sensitive_attributes": i.SensitiveAttributes}
	if len(i.IndexKey) > 0 {
		out["index_key"] = i.IndexKey
	}
	return out
}

func writeFrameHeader(w io.Writer, c wire.Contract) error {
	ct := "application/x-ndjson"
	if c == wire.Source {
		ct = "application/json"
	}
	_, err := fmt.Fprintf(w, "Contract-ID: %s\nContract-Version: 1\nContent-Type: %s\n\n", c, ct)
	return err
}

func startTransformChain(ctx context.Context, configs []config.RelayPluginConfig, firstInput io.Reader, stderr io.Writer, monitor *processMonitor, validate bool) ([]*managedProcess, io.ReadCloser, error) {
	if len(configs) == 0 {
		reader, ok := firstInput.(io.ReadCloser)
		if !ok {
			return nil, nil, fmt.Errorf("transform input is not closable")
		}
		return nil, reader, nil
	}
	current := firstInput
	var processes []*managedProcess
	for i, cfg := range configs {
		cmd := pluginCommand(ctx, cfg)
		cmd.Stdin, cmd.Stderr = current, stderr
		var outR, outW *os.File
		var final io.ReadCloser
		var err error
		outR, outW, err = os.Pipe()
		if err != nil {
			if closer, ok := current.(io.Closer); ok {
				_ = closer.Close()
			}
			return processes, nil, err
		}
		cmd.Stdout = outW
		if err := cmd.Start(); err != nil {
			_ = outR.Close()
			_ = outW.Close()
			if closer, ok := current.(io.Closer); ok {
				_ = closer.Close()
			}
			return processes, nil, fmt.Errorf("start transform %s: %w", cfg.GetID(), err)
		}
		processes = append(processes, monitor.watch(cmd, "transform "+cfg.GetID()))
		if previous, ok := current.(*os.File); ok {
			_ = previous.Close()
		}
		_ = outW.Close()
		if i == len(configs)-1 {
			final = outR
			return processes, final, nil
		}
		if !validate {
			current = outR
			continue
		}
		relayR, relayW := io.Pipe()
		relayDone := make(chan struct{})
		go func(reader *os.File, output *io.PipeWriter, input *io.PipeReader, done chan struct{}) {
			defer close(done)
			watchDone := make(chan struct{})
			go func() {
				select {
				case <-ctx.Done():
					_ = input.CloseWithError(ctx.Err())
					_ = output.CloseWithError(ctx.Err())
				case <-watchDone:
				}
			}()
			err := wire.CopyValidatedFrame(reader, output, wire.Transform)
			_ = reader.Close()
			_ = output.CloseWithError(err)
			close(watchDone)
			if err != nil {
				monitor.cancel()
			}
		}(outR, relayW, relayR, relayDone)
		_ = relayDone
		current = relayR
	}
	return processes, nil, fmt.Errorf("transform chain has no output")
}
