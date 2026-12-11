package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	v1 "github.com/tmih06/nightshift/api/v1"
)

// rolesTimeout bounds one roles command's round trip.
const rolesTimeout = 30 * time.Second

// runRoles is `nightshift roles`: the user's own mapping from the roles a lead
// names to the agent, model, and effort that run them. A change applies to the
// next spawn, with nothing restarted.
func runRoles(o options, args []string) error {
	if len(args) == 0 {
		return errors.New("usage: nightshift roles list | set NAME --agent A --model M [--effort E] [--note N] [--first] | remove NAME")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	switch args[0] {
	case "list":
		return rolesList(ctx, o, args[1:])
	case "set":
		return rolesSet(ctx, o, args[1:])
	case "remove":
		return rolesRemove(ctx, o, args[1:])
	default:
		return fmt.Errorf("unknown roles command %q", args[0])
	}
}

func roleLine(r v1.Role) string {
	line := r.Name + ": " + r.Agent + " " + r.ModelID()
	if r.Effort != "" {
		line += " (effort " + r.Effort + ")"
	}
	if r.Note != "" {
		line += " - " + r.Note
	}
	return line + "\n"
}

func printRoles(roles []v1.Role) error {
	var b strings.Builder
	for i, r := range roles {
		b.WriteString(roleLine(r))
		if i == 0 {
			// The first role is the one a spawn that names none gets.
			b.WriteString("  (the default role)\n")
		}
	}
	return printOut(b.String())
}

func rolesList(ctx context.Context, o options, args []string) error {
	fs, w := newWorkerFlags("roles list", o)
	if _, err := splitWorkerArgs(fs, args); err != nil {
		return err
	}
	api, cleanup, err := workerClient(ctx, w)
	if err != nil {
		return err
	}
	defer cleanup()
	ctx, cancel := context.WithTimeout(ctx, rolesTimeout)
	defer cancel()
	roles, err := api.Roles(ctx)
	if err != nil {
		return fmt.Errorf("read the roles: %w", err)
	}
	return printRoles(roles)
}

func rolesSet(ctx context.Context, o options, args []string) error {
	fs, w := newWorkerFlags("roles set", o)
	var agent, model, effort, note string
	var first bool
	fs.StringVar(&agent, "agent", "", "agent that runs the role (required)")
	fs.StringVar(&model, "model", "", "model, or its family (required)")
	fs.StringVar(&effort, "effort", "", "reasoning effort, joined to the model as the CLI spells it")
	fs.StringVar(&note, "note", "", "what the role is for")
	fs.BoolVar(&first, "first", false, "make it the role a spawn that names none gets")
	positional, err := splitWorkerArgs(fs, args)
	if err != nil {
		return err
	}
	if len(positional) != 1 || agent == "" || model == "" {
		return errors.New("usage: nightshift roles set NAME --agent A --model M [--effort E] [--note N] [--first]")
	}
	api, cleanup, err := workerClient(ctx, w)
	if err != nil {
		return err
	}
	defer cleanup()
	ctx, cancel := context.WithTimeout(ctx, rolesTimeout)
	defer cancel()
	roles, err := api.Roles(ctx)
	if err != nil {
		return fmt.Errorf("read the roles: %w", err)
	}
	role := v1.Role{Name: v1.NormalRoleName(positional[0]), Agent: agent, Model: model, Effort: effort, Note: note}
	at := slices.IndexFunc(roles, func(r v1.Role) bool { return r.Name == role.Name })
	switch {
	case first:
		roles = slices.DeleteFunc(roles, func(r v1.Role) bool { return r.Name == role.Name })
		roles = slices.Insert(roles, 0, role)
	case at >= 0:
		roles[at] = role
	default:
		roles = append(roles, role)
	}
	kept, err := api.SetRoles(ctx, roles)
	if err != nil {
		return fmt.Errorf("set the role: %w", err)
	}
	return printRoles(kept)
}

func rolesRemove(ctx context.Context, o options, args []string) error {
	fs, w := newWorkerFlags("roles remove", o)
	positional, err := splitWorkerArgs(fs, args)
	if err != nil {
		return err
	}
	if len(positional) != 1 {
		return errors.New("usage: nightshift roles remove NAME")
	}
	api, cleanup, err := workerClient(ctx, w)
	if err != nil {
		return err
	}
	defer cleanup()
	ctx, cancel := context.WithTimeout(ctx, rolesTimeout)
	defer cancel()
	roles, err := api.Roles(ctx)
	if err != nil {
		return fmt.Errorf("read the roles: %w", err)
	}
	name := v1.NormalRoleName(positional[0])
	left := slices.DeleteFunc(slices.Clone(roles), func(r v1.Role) bool { return r.Name == name })
	if len(left) == len(roles) {
		return fmt.Errorf("there is no role %q", name)
	}
	kept, err := api.SetRoles(ctx, left)
	if err != nil {
		return fmt.Errorf("remove the role: %w", err)
	}
	return printRoles(kept)
}
