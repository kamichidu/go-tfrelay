package pipeline

import (
	"context"
	"encoding/json"
	"io"

	"github.com/kamichidu/go-tfrelay/internal/config"
)

type Pipeline struct {
	Config *config.RelayConfig

	ErrWriter io.Writer
}

func (p *Pipeline) Do(ctx context.Context) error {
	mode, err := pipelineWire(p.Config.Plugins)
	if err != nil {
		return err
	}
	if mode == "legacy-relaydata-v1" {
		return p.doLegacy(ctx)
	}
	return p.doContract(ctx)
}

func (p *Pipeline) doLegacy(ctx context.Context) error {
	return p.doLegacyConcurrent(ctx)
}

func decodeJSON(r io.Reader, v any) error {
	jd := json.NewDecoder(r)
	return jd.Decode(v)
}

func encodeJSON(w io.Writer, v any) error {
	je := json.NewEncoder(w)
	return je.Encode(v)
}
