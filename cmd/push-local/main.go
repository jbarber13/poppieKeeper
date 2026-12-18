// poppie-push-local: one-shot price pusher for local development on a
// laptop (env-var secrets + raw private key, no GCP). This selects backend
// wiring, not an environment: dev/staging/prod environments all run the
// production binary against different GCP projects. Never deploy this.
package main

import (
	"context"

	"go.uber.org/fx"

	"github.com/oku-trade/poppie/pkg/app"
	"github.com/oku-trade/poppie/pkg/push"
)

func main() {
	app.LoadDotEnv()
	var runner *push.Runner
	app.RunOneShot(
		fx.Options(app.PushLocal(), fx.Populate(&runner)),
		func(ctx context.Context) (any, error) { return runner.Run(ctx) },
	)
}
