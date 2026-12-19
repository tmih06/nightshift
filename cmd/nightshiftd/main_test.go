package main

import (
	"flag"
	"testing"

	"github.com/tmih06/nightshift/internal/services/daemon"
)

func TestWorkspaceOriginFlagPrecedence(t *testing.T) {
	for _, tc := range []struct {
		name, env, want string
		args            []string
	}{
		{name: "disabled by default"},
		{name: "environment default", env: "https://env.example", want: "https://env.example"},
		{name: "flag overrides environment", env: "https://env.example", want: "https://flag.example",
			args: []string{"--workspace-origin", "https://flag.example"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("NIGHTSHIFT_WORKSPACE_ORIGIN", tc.env)
			flags := flag.NewFlagSet(t.Name(), flag.ContinueOnError)
			var cfg daemon.Config
			var hosts hostList
			registerConfigFlags(flags, &cfg, &hosts)
			if err := flags.Parse(tc.args); err != nil {
				t.Errorf("parse daemon flags: %v", err)
			}
			if cfg.WorkspaceOrigin != tc.want {
				t.Errorf("workspace origin = %q, want %q", cfg.WorkspaceOrigin, tc.want)
			}
		})
	}
}
