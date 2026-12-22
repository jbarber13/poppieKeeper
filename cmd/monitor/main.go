// Command monitor is the reference security watcher (Monitor.md; POP-125,
// POP-126) and, with freeze keys, the D21 freeze service (POP-127). It never
// holds the keeper key.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/oku-trade/poppie/internal/alert"
	"github.com/oku-trade/poppie/internal/chain"
	"github.com/oku-trade/poppie/internal/config"
	"github.com/oku-trade/poppie/internal/freeze"
	"github.com/oku-trade/poppie/internal/monitor"
	"github.com/oku-trade/poppie/internal/profile"
	"github.com/oku-trade/poppie/internal/state"
)

var version = "dev"

const usage = `usage:
  monitor run
  monitor status
  monitor state show | init (--from-deploy | --from-head --ack-bootstrap) --operator NAME --reason WHY
  monitor version

Environment: POPPIE_PROFILE, POPPIE_RPC_URLS (or POPPIE_RPC_URL), POPPIE_LOG_RPC_URL, POPPIE_STATE_DIR (/data; monitor.json),
POPPIE_DISCORD_WEBHOOK, POPPIE_LISTEN (:8080), POPPIE_LOG_LEVEL (INFO), MONITOR_HEARTBEAT_URL (dead-man ping; off when unset).
A keeper key (KEEPER_PRIVATE_KEY, POPPIE_KMS_KEY_NAME) refuses start-up: the monitor holds none.
ALPACA_KEY and ALPACA_SECRET (both or neither) fetch the market calendar for the priced session (M-22, M-23); without them
the weekday 09:30-16:00 ET rule applies and holidays false-page.
Freeze service (D21): POPPIE_FREEZE_GUARDIAN_KEY (P1 GUARDIAN_ROLE) and, with a governor in the monitor
configuration, POPPIE_FREEZE_CAPS_KEY (CAPS_EMERGENCY_ROLE); hex. Without them the monitor only watches.
`

func main() {
	if err := run(context.Background(), os.Args[1:], os.Stdout); err != nil {
		if errors.Is(err, errUsage) {
			fmt.Fprint(os.Stderr, usage)
			os.Exit(2)
		}
		fmt.Fprintln(os.Stderr, "monitor:", err)
		os.Exit(1)
	}
}

var errUsage = errors.New("usage")

func run(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 {
		return errUsage
	}
	switch args[0] {
	case "version":
		fmt.Fprintln(out, version)
		return nil
	case "run", "status", "state":
	default:
		return errUsage
	}
	heartbeat := strings.TrimSpace(os.Getenv("MONITOR_HEARTBEAT_URL"))
	guardianKey, capsKey := strings.TrimSpace(os.Getenv("POPPIE_FREEZE_GUARDIAN_KEY")), strings.TrimSpace(os.Getenv("POPPIE_FREEZE_CAPS_KEY"))
	for _, k := range []string{"MONITOR_HEARTBEAT_URL", "POPPIE_FREEZE_GUARDIAN_KEY", "POPPIE_FREEZE_CAPS_KEY"} {
		if err := os.Unsetenv(k); err != nil {
			return err
		}
	}
	cfg, err := config.Load(os.Getenv, os.Unsetenv)
	if err != nil {
		return err
	}
	if cfg.PrivateKey != "" || cfg.KMSKeyName != "" {
		return errors.New("a keeper key is set: the monitor must not hold one (Monitor.md 2.1)")
	}
	if (cfg.AlpacaKey == "") != (cfg.AlpacaSecret == "") {
		return errors.New("set both ALPACA_KEY and ALPACA_SECRET, or neither")
	}
	p, err := profile.Load(cfg.Profile)
	if err != nil {
		return err
	}
	exp, err := monitor.Load(p)
	if err != nil {
		return err
	}
	store := monitor.OpenStore(cfg.StateDir, p.Name)
	switch args[0] {
	case "status":
		st, err := store.Load()
		if err != nil && !errors.Is(err, monitor.ErrMissing) {
			return err
		}
		return show(out, monitor.StatusOf(p.Name, st, 0, 0, nil, time.Now()))
	case "state":
		return stateCmd(ctx, args[1:], cfg, p, exp, store, out)
	}
	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: cfg.LogLevel}))
	if len(cfg.RPCURLs) == 0 {
		return errors.New("POPPIE_RPC_URLS (or POPPIE_RPC_URL) is required")
	}
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	client, err := chain.Dial(ctx, chain.Endpoints{Reads: cfg.RPCURLs, Logs: cfg.LogRPCURL}, p)
	if err != nil {
		return err
	}
	defer client.Close()
	client.SetReadTimeout(monitor.ReadTimeout)
	client.SetLog(log)
	var send func(string)
	if cfg.Discord != "" {
		d := alert.NewDiscord(cfg.Discord, log)
		defer d.Start()() // a fatal error's page goes out before the process ends
		send = d.Send
	}
	router := monitor.NewRouter(log, p.Name, send, time.Now)
	cal := monitor.NewCalendar(cfg.AlpacaKey, cfg.AlpacaSecret)
	if cfg.AlpacaKey != "" {
		log.Info("market calendar from Alpaca", "event", "calendar")
		go cal.Run(ctx, log)
	} else {
		log.Warn("no market calendar: ALPACA_KEY and ALPACA_SECRET are unset, so the weekday rule applies (holiday false pages possible)", "event", "calendar")
	}
	deps := monitor.Deps{Exp: exp, Client: client, Store: store, Router: router, Log: log, Listen: cfg.Listen, Heartbeat: heartbeat, Calendar: cal, Now: time.Now}
	var frz *freeze.Service
	if guardianKey != "" || capsKey != "" {
		if frz, err = newFreeze(ctx, guardianKey, capsKey, p, exp, client, router, log); err != nil {
			log.Error("freeze service refuses to start", "event", "freeze_refused", "error", err.Error())
			return err
		}
		deps.Freezer = frz
	}
	w, err := monitor.New(ctx, deps)
	if err != nil {
		log.Error("monitor refuses to start", "event", "state_unavailable", "error", err.Error())
		return err
	}
	if frz != nil {
		frz.Resume(w.State().Freeze)
		go frz.Run(ctx)
	}
	return w.Run(ctx)
}

// newFreeze builds the D21 freeze service (POP-127) from the freeze keys.
// The keys are local here; production signs with KMS (Monitor.md 5.5).
func newFreeze(ctx context.Context, guardianKey, capsKey string, p *profile.Profile, exp *monitor.Expect, client *chain.Client,
	router *monitor.Router, log *slog.Logger) (*freeze.Service, error) {
	if guardianKey == "" {
		return nil, errors.New("POPPIE_FREEZE_CAPS_KEY without POPPIE_FREEZE_GUARDIAN_KEY")
	}
	g, err := chain.NewLocal(guardianKey)
	if err != nil {
		return nil, fmt.Errorf("POPPIE_FREEZE_GUARDIAN_KEY: %w", err)
	}
	signers := []*chain.Local{g}
	if capsKey != "" {
		c, err := chain.NewLocal(capsKey)
		if err != nil {
			return nil, fmt.Errorf("POPPIE_FREEZE_CAPS_KEY: %w", err)
		}
		signers = append(signers, c)
	}
	var keys []common.Address
	for _, s := range signers {
		keys = append(keys, s.Address())
	}
	// Three broadcasts of 10 s: no receipt within 30 s pages M-87.
	sp := *p
	sp.Sender.ConfirmTimeout = profile.Duration{Duration: 10 * time.Second}
	var senders []freeze.Sender
	for _, s := range signers {
		x, err := chain.NewBroadcastSender(ctx, client, s, &sp)
		if err != nil {
			return nil, err
		}
		senders = append(senders, x)
	}
	var caps freeze.Sender
	if len(senders) == 2 {
		caps = senders[1]
	}
	s, err := freeze.New(ctx, freeze.ConfigOf(exp, p.ExpectedKeeper), client, senders[0], caps, router.Events, log, time.Now)
	if err != nil {
		return nil, err
	}
	for _, k := range keys {
		if !exp.FreezeKey(k) {
			exp.C.FreezeKeys = append(exp.C.FreezeKeys, k)
		}
	}
	exp.C.GuardianKeys = append(exp.C.GuardianKeys, keys[0])
	return s, nil
}

func stateCmd(ctx context.Context, args []string, cfg *config.Config, p *profile.Profile, exp *monitor.Expect, store *monitor.Store, out io.Writer) error {
	if len(args) == 0 {
		return errUsage
	}
	switch args[0] {
	case "show":
		st, err := store.Load()
		if err != nil {
			return err
		}
		return show(out, st)
	case "init":
	default:
		return errUsage
	}
	fs := flag.NewFlagSet("state init", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	deploy := fs.Bool("from-deploy", false, "scan from the manifest's deployment block")
	head := fs.Bool("from-head", false, "start at the current safe block, skipping history")
	ack := fs.Bool("ack-bootstrap", false, "acknowledge that --from-head skips every earlier event")
	operator := fs.String("operator", "", "who")
	reason := fs.String("reason", "", "why")
	if err := fs.Parse(args[1:]); err != nil {
		return errUsage
	}
	var c state.Cursor
	switch {
	case *deploy == *head:
		return errors.New("state init needs exactly one of --from-deploy and --from-head")
	case *deploy:
		c.Number = exp.M.Deployment.DeployBlock - 1
	case !*ack:
		return errors.New("--from-head needs --ack-bootstrap: events before the head are never scanned")
	default:
		if len(cfg.RPCURLs) == 0 {
			return errors.New("--from-head needs POPPIE_RPC_URLS")
		}
		client, err := chain.Dial(ctx, chain.Endpoints{Reads: cfg.RPCURLs, Logs: cfg.LogRPCURL}, p)
		if err != nil {
			return err
		}
		defer client.Close()
		b, err := client.Safe(ctx)
		if err != nil {
			return err
		}
		c = state.Cursor{Number: b.Number, Hash: b.Hash}
	}
	st, err := store.Init(c, *operator, *reason, time.Now())
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "monitor state initialised for %s in %s: cursor %d\n", st.Profile, store, st.Cursor.Number)
	return nil
}

func show(out io.Writer, v any) error {
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}
