package config

import "go.uber.org/fx"

// Module provides the validated runtime *Config. Load fails fast on any
// misconfiguration, aborting fx startup.
var Module = fx.Module("config",
	fx.Provide(Load),
)
