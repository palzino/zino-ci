package logger

import (
	"log/slog"
	"runtime/debug"
)

var (
	// Log is the global structured logger, initialized by the observability package.
	Log *slog.Logger = slog.Default()
)

// SetDefault sets the global logger and slog default.
func SetDefault(l *slog.Logger) {
	if l == nil {
		return
	}
	Log = l
	slog.SetDefault(l)
}

// CatchPanic provides a defer-able panic catcher tagged with module name.
func CatchPanic(module string) {
	if r := recover(); r != nil {
		Log.Error("panic",
			"module", module,
			"error", r,
			"stack", string(debug.Stack()),
		)
	}
}
