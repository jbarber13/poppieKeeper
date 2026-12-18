// poppie-pushv2-emu: one-shot v2 push (Arbitrum) using the production KMS
// signer against kms-emu (POPPIE_KMS_ENDPOINT) and env secrets. Never deploy.
package main

import (
	"context"

	"go.uber.org/fx"

	"github.com/oku-trade/poppie/pkg/app"
	"github.com/oku-trade/poppie/pkg/pushv2"
)

func main() {
	app.LoadDotEnv()
	var runner *pushv2.Runner
	app.RunOneShot(
		fx.Options(app.PushV2Emu(), fx.Populate(&runner)),
		func(ctx context.Context) (any, error) { return runner.Run(ctx) },
	)
}
