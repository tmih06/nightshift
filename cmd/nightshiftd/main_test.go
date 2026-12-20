package main

import (
	"flag"
	"testing"

	"github.com/tmih06/nightshift/internal/services/daemon"
)

func TestWebDirFlagPrecedence(t *testing.T) {
	for _, tc := range []struct {
		name, env, want string
		args            []string
	}{
		{name: "disabled by default"},
		{name: "environment default", env: "/srv/env-web", want: "/srv/env-web"},
		{name: "flag overrides environment", env: "/srv/env-web", want: "/srv/flag-web",
			args: []string{"--web-dir", "/srv/flag-web"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("NIGHTSHIFT_WEB_DIR", tc.env)
			flags := flag.NewFlagSet(t.Name(), flag.ContinueOnError)
			var cfg daemon.Config
			var hosts hostList
			registerConfigFlags(flags, &cfg, &hosts)
			if err := flags.Parse(tc.args); err != nil {
				t.Errorf("parse daemon flags: %v", err)
			}
			if cfg.WebDir != tc.want {
				t.Errorf("web dir = %q, want %q", cfg.WebDir, tc.want)
			}
		})
	}
}
