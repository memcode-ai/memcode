package autonomy

import (
	"fmt"
	"strings"

	"github.com/memcode-ai/memcode/internal/llm"
	"github.com/memcode-ai/memcode/internal/provider"
	"github.com/memcode-ai/memcode/internal/wire"
)

// NewBoundRunner builds the runner an unattended run executes on: exactly
// model on exactly source (or the single source that can serve model when
// source is empty — several is an ambiguity error, never a preference). A
// configured custom endpoint supplies its own configured model when model is
// empty. There is no default model and no credential fallback: an agent with
// no explicit selection refuses to run.
func NewBoundRunner(prov *provider.Lazy, model, source string) (*llm.Runner, error) {
	if prov == nil || !prov.Connected() {
		return nil, provider.ErrNotConnected()
	}
	model, source = strings.TrimSpace(model), strings.TrimSpace(source)
	if model == "" {
		if ep, on := prov.Endpoint(); on {
			model = ep.Model
		}
	}
	if model == "" {
		return nil, fmt.Errorf("no model selected for unattended runs — set the agent's model (agents.<id>.model) or select one with /model")
	}
	var (
		binding wire.ExecutionBinding
		err     error
	)
	if source != "" {
		binding, err = prov.NewExecutionBinding(model, source)
	} else {
		binding, err = prov.DefaultExecutionBinding(model)
	}
	if err != nil {
		return nil, fmt.Errorf("cannot bind %s for this run: %w", model, err)
	}
	r := llm.NewRunner(prov)
	r.SetPin(binding.Model)
	if err := r.SetExecutionBinding(binding); err != nil {
		return nil, err
	}
	return r, nil
}
