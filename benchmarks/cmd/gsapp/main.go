// Command gsapp is the benchmark server for the general (non-game) suite: the
// reference application (app.Main, same as cmd/example) plus one trivial
// AgentKit workflow, bench.three_steps, that performs three checkpointed steps
// without any external IO. It needs a config with kits: [agent] (see
// benchmarks/config/bench-general.yaml); app.Main refuses hook workflows
// otherwise. Not for production use.
package main

import (
	"context"
	"os"

	"github.com/pillar/gostack/app"
	"github.com/pillar/gostack/benchmarks/internal/benchdata"
	"github.com/pillar/gostack/kits/agent"
)

func threeSteps(ctx context.Context, r *agent.Run) error {
	for _, name := range []string{"plan", "act", "summarize"} {
		if _, err := r.Step(ctx, name, func(context.Context) (agent.Output, error) {
			return agent.Output{Data: []byte(`{"step":"` + name + `"}`), CostUnits: 1}, nil
		}); err != nil {
			return err
		}
	}
	return r.SetOutput(map[string]int{"steps": 3})
}

func main() {
	hooks := app.Hooks{Workflows: map[string]agent.Workflow{benchdata.Workflow: {Func: threeSteps}}}
	os.Exit(app.Main(os.Args[1:], hooks, app.Env{}))
}
