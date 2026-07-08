// Package toolrun provides a typed interface for running shell commands within MCP tool handlers.
package toolrun

import (
	"context"
	"io"
	"os/exec"
)

// Command is the complete external process contract for native helpers that
// replace shell launchers.
type Command struct {
	Name   string
	Args   []string
	Env    []string
	Dir    string
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
}

// Runner runs a command. Tests inject this seam to verify external side effects
// without starting real services or browser processes.
type Runner interface {
	Run(ctx context.Context, cmd Command) error
}

// RunnerFunc adapts a function into a Runner.
type RunnerFunc func(context.Context, Command) error

func (fn RunnerFunc) Run(ctx context.Context, cmd Command) error {
	return fn(ctx, cmd)
}

// ExecRunner runs commands through os/exec.
type ExecRunner struct{}

func (ExecRunner) Run(ctx context.Context, spec Command) error {
	cmd := exec.CommandContext(ctx, spec.Name, spec.Args...)
	cmd.Env = spec.Env
	cmd.Dir = spec.Dir
	cmd.Stdin = spec.Stdin
	cmd.Stdout = spec.Stdout
	cmd.Stderr = spec.Stderr
	return cmd.Run()
}
