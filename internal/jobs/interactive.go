package jobs

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/josemirmoura/mcp-vps-agent-gateway/internal/hostexec"
	"github.com/josemirmoura/mcp-vps-agent-gateway/internal/sandbox"
)

const sessionOutputLimit = 64 * 1024
const sessionLimit = 16
const sessionRetention = 10 * time.Minute

// Session pipes are private to the Broker process. They are never exposed
// as filesystem objects, and are not reconstructed/replayed after restart.
type InteractiveRunner struct {
	SystemdRunner
	mu       sync.Mutex
	sessions map[string]*interactiveSession
}
type interactiveSession struct {
	mu       sync.Mutex
	inputMu  sync.Mutex
	input    *os.File
	cmd      *exec.Cmd
	deadline time.Time
	finished time.Time
	exit     int
	output   []byte
}

func NewInteractiveRunner() *InteractiveRunner {
	return &InteractiveRunner{sessions: make(map[string]*interactiveSession)}
}
func (s *interactiveSession) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(p) >= sessionOutputLimit {
		s.output = append(s.output[:0], p[len(p)-sessionOutputLimit:]...)
	} else {
		excess := len(s.output) + len(p) - sessionOutputLimit
		if excess > 0 {
			copy(s.output, s.output[excess:])
			s.output = s.output[:len(s.output)-excess]
		}
		s.output = append(s.output, p...)
	}
	return len(p), nil
}
func (r *InteractiveRunner) get(id string) *interactiveSession {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sessions[id]
}
func (r *InteractiveRunner) Start(ctx context.Context, spec sandbox.Spec) (Job, error) {
	if !spec.Interactive {
		return r.SystemdRunner.Start(ctx, spec)
	}
	if ctx.Err() != nil || hostexec.Root() != "" || spec.Runtime <= 0 || spec.Runtime > 5*time.Minute {
		return Job{}, errors.New("invalid interactive execution context")
	}
	args, err := sandbox.BuildSystemdRunArgs(spec)
	if err != nil {
		return Job{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	for id, s := range r.sessions {
		s.mu.Lock()
		expired := !s.finished.IsZero() && now.Sub(s.finished) > sessionRetention
		s.mu.Unlock()
		if expired {
			delete(r.sessions, id)
		}
	}
	if len(r.sessions) >= sessionLimit || r.sessions[spec.Unit] != nil {
		return Job{}, errors.New("interactive session capacity exceeded or duplicate")
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		return Job{}, err
	}
	life, cancel := context.WithTimeout(context.Background(), spec.Runtime+5*time.Second)
	cmd := hostexec.CommandContext(life, "systemd-run", args...)
	s := &interactiveSession{input: writer, cmd: cmd, deadline: now.Add(spec.Runtime)}
	cmd.Stdin = reader
	cmd.Stdout = s
	cmd.Stderr = s
	cmd.WaitDelay = 2 * time.Second
	if err = cmd.Start(); err != nil {
		cancel()
		return Job{}, errors.Join(errors.New("interactive process could not start"), reader.Close(), writer.Close())
	}
	if err := reader.Close(); err != nil {
		slog.Warn("interactive parent pipe close failed")
	}
	r.sessions[spec.Unit] = s
	go func() {
		defer cancel()
		err := cmd.Wait()
		closeErr := s.input.Close()
		code := 0
		if err != nil {
			code = 1
			var exit *exec.ExitError
			if errors.As(err, &exit) && exit.ExitCode() > 0 {
				code = exit.ExitCode()
			}
		}
		if life.Err() != nil || (closeErr != nil && !errors.Is(closeErr, os.ErrClosed)) {
			code = 1
		}
		s.mu.Lock()
		s.exit = code
		s.finished = time.Now()
		s.mu.Unlock()
	}()
	return Job{ID: spec.Unit, Unit: spec.Unit, State: "running", Deadline: s.deadline}, nil
}
func (r *InteractiveRunner) DetailedStatus(ctx context.Context, j Job) (TerminalStatus, error) {
	s := r.get(j.ID)
	if s == nil {
		return r.SystemdRunner.DetailedStatus(ctx, j)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.finished.IsZero() {
		return TerminalStatus{State: "running"}, nil
	}
	code := s.exit
	status := "failed"
	if code == 0 {
		status = "done"
	}
	return TerminalStatus{State: status, ExitCode: &code}, nil
}
func (r *InteractiveRunner) Status(ctx context.Context, j Job) (string, error) {
	s, err := r.DetailedStatus(ctx, j)
	return s.State, err
}
func (r *InteractiveRunner) Tail(ctx context.Context, j Job, lines int) (string, error) {
	s := r.get(j.ID)
	if s == nil {
		return r.SystemdRunner.Tail(ctx, j, lines)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if lines <= 0 {
		lines = 100
	}
	if lines > 1000 {
		lines = 1000
	}
	parts := strings.Split(string(s.output), "\n")
	if len(parts) > lines+1 {
		parts = parts[len(parts)-lines-1:]
	}
	return strings.Join(parts, "\n"), nil
}
func (r *InteractiveRunner) Cancel(ctx context.Context, j Job) error {
	// Stop the isolated unit before claiming cancellation. Do not rely on
	// killing the systemd-run client to terminate a systemd service.
	if err := r.SystemdRunner.Cancel(ctx, j); err != nil {
		return err
	}
	if s := r.get(j.ID); s != nil {
		if err := s.input.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
			return errors.New("unit stopped but input pipe cleanup failed")
		}
	}
	return nil
}
func (r *InteractiveRunner) Input(ctx context.Context, j Job, data string) (int, error) {
	s := r.get(j.ID)
	if s == nil {
		return 0, errors.New("interactive session unavailable")
	}
	return s.send(ctx, data)
}
func (s *interactiveSession) send(ctx context.Context, data string) (int, error) {
	if len(data) == 0 || len(data) > 4096 || strings.ContainsRune(data, 0) {
		return 0, errors.New("invalid input")
	}
	s.inputMu.Lock()
	defer s.inputMu.Unlock()
	s.mu.Lock()
	finished := !s.finished.IsZero()
	deadline := s.deadline
	s.mu.Unlock()
	now := time.Now()
	if finished || !now.Before(deadline) || ctx.Err() != nil {
		return 0, errors.New("interactive session expired or closed")
	}
	limit := now.Add(2 * time.Second)
	if deadline.Before(limit) {
		limit = deadline
	}
	if d, ok := ctx.Deadline(); ok && d.Before(limit) {
		limit = d
	}
	if err := s.input.SetWriteDeadline(limit); err != nil {
		return 0, err
	}
	n, err := io.WriteString(s.input, data)
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	return n, err
}
