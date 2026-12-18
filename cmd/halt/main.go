// halt is the human lever for the keeper kill switch.
//
// Usage (requires POPPIE_CHAIN plus POPPIE_OPS_BUCKET or POPPIE_HALT_DIR;
// loads .env like the local binaries):
//
//	halt status
//	halt trip "reason for stopping pushes"
//	halt clear
//
// While tripped, every scheduled push run fast-fails with an ERROR log
// and the monitor emits an ERROR finding each cycle; `halt clear` is the
// only way to stop that.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"

	"go.uber.org/fx"

	"github.com/oku-trade/poppie/pkg/app"
	"github.com/oku-trade/poppie/pkg/halt"
)

func main() {
	app.LoadDotEnv()
	if len(os.Args) < 2 {
		usage()
	}

	var mgr *halt.Manager
	fxApp := fx.New(app.HaltCLI(), fx.Populate(&mgr))
	ctx := context.Background()
	if err := fxApp.Start(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "startup failed: %v\n", err)
		os.Exit(1)
	}
	defer func() { _ = fxApp.Stop(ctx) }()

	switch os.Args[1] {
	case "status":
		state, err := mgr.Status(ctx)
		fatal(err)
		out, _ := json.MarshalIndent(state, "", "  ")
		fmt.Println(string(out))
		if state.Halt != nil {
			os.Exit(3) // scriptable: non-zero while halted
		}
	case "trip":
		if len(os.Args) < 3 {
			fmt.Fprintln(os.Stderr, "a reason is required: halt trip \"why\"")
			os.Exit(2)
		}
		fatal(mgr.Trip(ctx, "cmd/halt", os.Args[2]))
		fmt.Println("halt latched: pushes will fast-fail until `halt clear`")
	case "clear":
		fatal(mgr.Clear(ctx))
		fmt.Println("halt cleared: pushes resume on the next scheduled run")
	default:
		usage()
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: halt status | trip <reason> | clear")
	os.Exit(2)
}

func fatal(err error) {
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}
