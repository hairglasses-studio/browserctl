package toolrun_test

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"strings"
	"testing"

	"github.com/hairglasses-studio/browserctl/toolrun"
)

// sentinel is a fixed error used in RunnerFunc tests.
var sentinel = errors.New("sentinel error")

func TestRunnerFunc(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		fn      func(context.Context, toolrun.Command) error
		wantErr error
	}{
		{
			name:    "returns nil on success",
			fn:      func(_ context.Context, _ toolrun.Command) error { return nil },
			wantErr: nil,
		},
		{
			name:    "propagates error",
			fn:      func(_ context.Context, _ toolrun.Command) error { return sentinel },
			wantErr: sentinel,
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var r toolrun.Runner = toolrun.RunnerFunc(tt.fn)
			err := r.Run(context.Background(), toolrun.Command{})
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("Run() error = %v, want %v", err, tt.wantErr)
			}
		})
	}
}

func TestRunnerFunc_ReceivesCommand(t *testing.T) {
	t.Parallel()

	want := toolrun.Command{
		Name: "mybin",
		Args: []string{"a", "b"},
		Env:  []string{"K=V"},
		Dir:  "/tmp",
	}

	var got toolrun.Command
	fn := toolrun.RunnerFunc(func(_ context.Context, cmd toolrun.Command) error {
		got = cmd
		return nil
	})

	if err := fn.Run(context.Background(), want); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if got.Name != want.Name {
		t.Errorf("Name: got %q, want %q", got.Name, want.Name)
	}
	if len(got.Args) != len(want.Args) {
		t.Fatalf("Args length: got %d, want %d", len(got.Args), len(want.Args))
	}
	for i, a := range want.Args {
		if got.Args[i] != a {
			t.Errorf("Args[%d]: got %q, want %q", i, got.Args[i], a)
		}
	}
	if len(got.Env) != len(want.Env) || got.Env[0] != want.Env[0] {
		t.Errorf("Env: got %v, want %v", got.Env, want.Env)
	}
	if got.Dir != want.Dir {
		t.Errorf("Dir: got %q, want %q", got.Dir, want.Dir)
	}
}

func TestExecRunner_TrueCommand(t *testing.T) {
	t.Parallel()

	r := toolrun.ExecRunner{}
	path, err := exec.LookPath("true")
	if err != nil {
		t.Fatal(err)
	}
	err = r.Run(context.Background(), toolrun.Command{Name: path})
	if err != nil {
		t.Fatalf("ExecRunner.Run(/bin/true) = %v, want nil", err)
	}
}

func TestExecRunner_FalseCommand(t *testing.T) {
	t.Parallel()

	r := toolrun.ExecRunner{}
	path, err := exec.LookPath("false")
	if err != nil {
		t.Fatal(err)
	}
	err = r.Run(context.Background(), toolrun.Command{Name: path})
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
		t.Fatalf("ExecRunner.Run(false) = %v, want exit status 1", err)
	}
}

func TestExecRunner_CapturesStdout(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	r := toolrun.ExecRunner{}
	err := r.Run(context.Background(), toolrun.Command{
		Name:   "/bin/echo",
		Args:   []string{"hello toolrun"},
		Stdout: &buf,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	got := strings.TrimSpace(buf.String())
	if got != "hello toolrun" {
		t.Errorf("stdout: got %q, want %q", got, "hello toolrun")
	}
}

func TestExecRunner_CapturesStderr(t *testing.T) {
	t.Parallel()

	var stderr bytes.Buffer
	r := toolrun.ExecRunner{}
	// Write to stderr via sh -c
	err := r.Run(context.Background(), toolrun.Command{
		Name:   "/bin/sh",
		Args:   []string{"-c", "echo errline >&2"},
		Stderr: &stderr,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	got := strings.TrimSpace(stderr.String())
	if got != "errline" {
		t.Errorf("stderr: got %q, want %q", got, "errline")
	}
}

func TestExecRunner_StdinPipe(t *testing.T) {
	t.Parallel()

	var stdout bytes.Buffer
	r := toolrun.ExecRunner{}
	err := r.Run(context.Background(), toolrun.Command{
		Name:   "/bin/cat",
		Stdin:  strings.NewReader("piped input"),
		Stdout: &stdout,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	got := stdout.String()
	if got != "piped input" {
		t.Errorf("stdout: got %q, want %q", got, "piped input")
	}
}

func TestExecRunner_ContextCancellation(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // cancel immediately

	r := toolrun.ExecRunner{}
	err := r.Run(ctx, toolrun.Command{
		Name: "/bin/sleep",
		Args: []string{"10"},
	})
	if err == nil {
		t.Fatal("expected error from cancelled context, got nil")
	}
}

func TestExecRunner_EnvVar(t *testing.T) {
	t.Parallel()

	var stdout bytes.Buffer
	r := toolrun.ExecRunner{}
	err := r.Run(context.Background(), toolrun.Command{
		Name:   "/bin/sh",
		Args:   []string{"-c", "echo $TOOLRUN_TEST_VAR"},
		Env:    []string{"TOOLRUN_TEST_VAR=expected_value"},
		Stdout: &stdout,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	got := strings.TrimSpace(stdout.String())
	if got != "expected_value" {
		t.Errorf("env var: got %q, want %q", got, "expected_value")
	}
}

func TestExecRunner_WorkingDir(t *testing.T) {
	t.Parallel()

	var stdout bytes.Buffer
	r := toolrun.ExecRunner{}
	err := r.Run(context.Background(), toolrun.Command{
		Name:   "/bin/sh",
		Args:   []string{"-c", "pwd"},
		Dir:    "/tmp",
		Stdout: &stdout,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	got := strings.TrimSpace(stdout.String())
	if got != "/tmp" {
		t.Errorf("working dir: got %q, want %q", got, "/tmp")
	}
}

func TestExecRunner_NonExistentBinary(t *testing.T) {
	t.Parallel()

	r := toolrun.ExecRunner{}
	err := r.Run(context.Background(), toolrun.Command{Name: "/nonexistent/binary/that/does/not/exist"})
	if err == nil {
		t.Fatal("expected error for nonexistent binary, got nil")
	}
}

// TestCommand_ZeroValue verifies that the zero value of Command is safe to pass around.
func TestCommand_ZeroValue(t *testing.T) {
	t.Parallel()

	var captured toolrun.Command
	fn := toolrun.RunnerFunc(func(_ context.Context, cmd toolrun.Command) error {
		captured = cmd
		return nil
	})

	var zero toolrun.Command
	if err := fn.Run(context.Background(), zero); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if captured.Name != "" || captured.Args != nil || captured.Env != nil {
		t.Errorf("zero Command mutated: %+v", captured)
	}
}

// TestExecRunner_ImplementsRunner ensures ExecRunner satisfies the Runner interface at compile time.
func TestExecRunner_ImplementsRunner(t *testing.T) {
	t.Parallel()
	var _ toolrun.Runner = toolrun.ExecRunner{}
}

// TestRunnerFunc_ImplementsRunner ensures RunnerFunc satisfies the Runner interface.
func TestRunnerFunc_ImplementsRunner(t *testing.T) {
	t.Parallel()
	var _ toolrun.Runner = toolrun.RunnerFunc(nil)
}
