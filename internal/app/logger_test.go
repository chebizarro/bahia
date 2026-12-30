package app

import (
	"testing"

	"github.com/openagentsinc/bahia/internal/config"
	"go.uber.org/zap/zapcore"
)

func TestNewLoggerHonoursTheConfiguredLevel(t *testing.T) {
	cases := []struct {
		name      string
		cfg       config.LogConfig
		debugOn   bool
		infoOn    bool
		wantError bool
	}{
		{name: "json default is info", cfg: config.LogConfig{}, infoOn: true},
		{name: "json debug", cfg: config.LogConfig{Level: "debug"}, debugOn: true, infoOn: true},
		{name: "json warn", cfg: config.LogConfig{Level: "warn"}},
		{name: "console default is debug", cfg: config.LogConfig{Format: "console"}, debugOn: true, infoOn: true},
		{name: "console info", cfg: config.LogConfig{Format: "console", Level: "info"}, infoOn: true},
		{name: "unknown level", cfg: config.LogConfig{Level: "chatty"}, wantError: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logger, err := newLogger(tc.cfg)
			if tc.wantError {
				if err == nil {
					t.Fatal("expected an error for an unknown level")
				}
				return
			}
			if err != nil {
				t.Fatalf("newLogger: %v", err)
			}
			if got := logger.Core().Enabled(zapcore.DebugLevel); got != tc.debugOn {
				t.Errorf("debug enabled = %v, want %v", got, tc.debugOn)
			}
			if got := logger.Core().Enabled(zapcore.InfoLevel); got != tc.infoOn {
				t.Errorf("info enabled = %v, want %v", got, tc.infoOn)
			}
		})
	}
}
