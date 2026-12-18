// poppie-monitor-local: one-shot health monitor for local development
// (env-var secrets, no GCP). Selects backend wiring, not an environment.
package main

import (
	"context"

	"go.uber.org/fx"

	"github.com/oku-trade/poppie/pkg/app"
	"github.com/oku-trade/poppie/pkg/monitor"
)

func main() {
	app.LoadDotEnv()
	var runner *monitor.Runner
	app.RunOneShot(
		fx.Options(app.MonitorLocal(), fx.Populate(&runner)),
		func(ctx context.Context) (any, error) { return runner.Run(ctx) },
	)
}
