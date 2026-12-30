package app

import (
	"fmt"
	"strings"

	"github.com/openagentsinc/bahia/internal/config"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// newLogger builds the process logger from the log settings. Format "console"
// selects the development encoder; anything else is JSON. Level is one of
// zap's level names; empty keeps the encoder's default (info for JSON, debug
// for console). An unknown level is an error rather than a silent default.
func newLogger(cfg config.LogConfig) (*zap.Logger, error) {
	logCfg := zap.NewProductionConfig()
	if cfg.Format == "console" {
		logCfg = zap.NewDevelopmentConfig()
	}
	if level := strings.TrimSpace(cfg.Level); level != "" {
		parsed, err := zapcore.ParseLevel(level)
		if err != nil {
			return nil, fmt.Errorf("log.level %q: %w", level, err)
		}
		logCfg.Level = zap.NewAtomicLevelAt(parsed)
	}
	return logCfg.Build()
}
