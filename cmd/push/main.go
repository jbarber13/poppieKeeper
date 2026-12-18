// poppie-push: one-shot production price pusher (GCP KMS + Secret Manager).
package main

import (
	"context"

	"go.uber.org/fx"

	"github.com/oku-trade/poppie/pkg/app"
	"github.com/oku-trade/poppie/pkg/push"
)

func main() {
	var runner *push.Runner
	app.RunOneShot(
		fx.Options(app.PushProd(), fx.Populate(&runner)),
		func(ctx context.Context) (any, error) { return runner.Run(ctx) },
	)
}
