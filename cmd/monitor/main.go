// poppie-monitor: one-shot production health monitor (GCP Secret Manager,
// read-only, no signer).
package main

import (
	"context"

	"go.uber.org/fx"

	"github.com/oku-trade/poppie/pkg/app"
	"github.com/oku-trade/poppie/pkg/monitor"
)

func main() {
	var runner *monitor.Runner
	app.RunOneShot(
		fx.Options(app.MonitorProd(), fx.Populate(&runner)),
		func(ctx context.Context) (any, error) { return runner.Run(ctx) },
	)
}
