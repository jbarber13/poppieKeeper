package app

import (
	"log/slog"
	"os"

	"go.uber.org/fx"
	"go.uber.org/fx/fxevent"
)

// loggingModule provides a *slog.Logger and routes fx's own lifecycle
// logs through it. All output goes to stderr as single-line JSON shaped
// for GCP Cloud Logging (severity/message keys).
var loggingModule = fx.Module("logging",
	fx.Provide(NewLogger),
	fx.WithLogger(func(log *slog.Logger) fxevent.Logger {
		l := &fxevent.SlogLogger{Logger: log.With(slog.String("component", "fx"))}
		// only log fx errors/warns — suppress the noisy PROVIDE/INVOKE/RUN
		// lines that show up as multi-line plaintext in cloud logging
		l.UseLogLevel(slog.LevelWarn)
		l.UseErrorLevel(slog.LevelError)
		return l
	}),
)

// NewLogger constructs the process-wide structured logger. All output
// goes to stderr as single-line JSON so Cloud Run's log agent parses it
// as structured jsonPayload entries.
func NewLogger() *slog.Logger {
	level := slog.LevelInfo
	if v := os.Getenv("POPPIE_LOG_LEVEL"); v != "" {
		_ = level.UnmarshalText([]byte(v))
	}
	h := slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{
		Level: level,
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			// GCP Cloud Logging severity/message mapping.
			switch a.Key {
			case slog.LevelKey:
				a.Key = "severity"
				if lv, ok := a.Value.Any().(slog.Level); ok {
					a.Value = slog.StringValue(gcpSeverity(lv))
				}
			case slog.MessageKey:
				a.Key = "message"
			}
			return a
		},
	})
	return slog.New(h)
}

func gcpSeverity(l slog.Level) string {
	switch {
	case l >= slog.LevelError:
		return "ERROR"
	case l >= slog.LevelWarn:
		return "WARNING"
	case l >= slog.LevelInfo:
		return "INFO"
	default:
		return "DEBUG"
	}
}
