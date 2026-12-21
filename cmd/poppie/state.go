package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"time"

	"cloud.google.com/go/storage"

	"github.com/oku-trade/poppie/internal/config"
	"github.com/oku-trade/poppie/internal/profile"
	"github.com/oku-trade/poppie/internal/state"
)

// opArgs maps each operator command's flags to its operator-log arguments.
var opArgs = map[string][]string{
	state.OpHold: {"label"}, state.OpRelease: {"label"}, state.OpHalt: nil, state.OpUnhalt: nil,
	state.OpClearTrip: {"token"}, state.OpClearDelisted: {"token"},
	state.OpCalendarAdd: {"ticker", "type", "ex_date", "ratio", "amount", "note"},
	state.OpCalendarUse: {"key", "action"}, state.OpCalendarUnuse: {"key"},
}

// stateCmd is `poppie state ...`. Mutations append to the operator log; the
// running service applies them (it is the only writer of state.json).
func stateCmd(ctx context.Context, args []string, cfg *config.Config, p *profile.Profile, out io.Writer) error {
	if len(args) == 0 {
		return usageError{}
	}
	store, closeStore, err := openStore(ctx, cfg, p)
	if err != nil {
		return err
	}
	defer closeStore()
	op := args[0]
	fs := flag.NewFlagSet("state "+op, flag.ContinueOnError)
	operator := fs.String("operator", "", "who runs the command (required)")
	reason := fs.String("reason", "", "why (required)")
	switch op {
	case "show":
		if err := fs.Parse(args[1:]); err != nil {
			return usageError{}
		}
		st, err := store.Load()
		if err != nil {
			return err
		}
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(st)
	case "init":
		ack := fs.Bool("ack-bootstrap", false, "acknowledge that the first cycle accepts every current multiplier unchecked")
		if err := fs.Parse(args[1:]); err != nil {
			return usageError{}
		}
		st, err := store.Init(*ack, *operator, *reason, time.Now())
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "state initialised for %s in %s (generation %d)\n", st.Profile, store, st.Generation)
		return nil
	}
	keys, ok := opArgs[op]
	if !ok {
		return usageError{}
	}
	vals := map[string]*string{}
	for _, k := range keys {
		vals[k] = fs.String(flagName(k), "", k)
	}
	if err := fs.Parse(args[1:]); err != nil {
		return usageError{}
	}
	o := state.Op{Op: op, Operator: *operator, Reason: *reason, At: time.Now().UTC(), Args: map[string]string{}}
	for k, v := range vals {
		if *v != "" {
			o.Args[k] = *v
		}
	}
	labels := make([]string, len(p.Assets))
	for i, a := range p.Assets {
		labels[i] = a.Label
	}
	if err := store.AppendOp(o, labels); err != nil {
		return err
	}
	fmt.Fprintf(out, "%s appended to the operator log; the running keeper applies it within seconds\n", op)
	return nil
}

// openStore opens the profile's state store: POPPIE_STATE_DIR, or GCS with
// Application Default Credentials (GOOGLE_APPLICATION_CREDENTIALS).
func openStore(ctx context.Context, cfg *config.Config, p *profile.Profile) (state.Backend, func(), error) {
	if p.State.Store != profile.StoreGCS {
		return state.Open(cfg.StateDir, p.Name), func() {}, nil
	}
	c, err := storage.NewClient(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("gcs client: %w", err)
	}
	return state.NewGCS(c, p.State.Bucket, p.State.Prefix, p.Name), func() { c.Close() }, nil
}

func flagName(arg string) string {
	if arg == "ex_date" {
		return "ex-date"
	}
	return arg
}
