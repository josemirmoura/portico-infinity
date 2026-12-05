package jobs

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/josemirmoura/mcp-vps-agent-gateway/internal/sandbox"
	"github.com/josemirmoura/mcp-vps-agent-gateway/internal/securefs"
	"github.com/josemirmoura/mcp-vps-agent-gateway/internal/sensitive"
	"golang.org/x/sys/unix"
)

// The systemd smoke workflow runs with sudo on an expendable GitHub runner.
// It exercises the exact file.mkdir(for_shell) ownership semantics followed
// by a real confined non-root systemd shell, not just a mocked policy check.
func TestShellWorkspaceRealSystemdSmoke(t *testing.T) {
	if os.Getenv("VPS_AGENT_SYSTEMD_JOB_SMOKE") != "1" {
		t.Skip("requires disposable privileged systemd runner")
	}
	if os.Geteuid() != 0 {
		t.Skip("needs root to prepare non-root owner")
	}
	if _, err := exec.LookPath("systemd-run"); err != nil {
		t.Skip("systemd-run unavailable")
	}
	account, err := user.Lookup("vps-agent-exec")
	if err != nil {
		t.Skip("disposable CI user vps-agent-exec not configured")
	}
	uid, _ := strconv.Atoi(account.Uid)
	gid, _ := strconv.Atoi(account.Gid)
	if uid <= 0 {
		t.Fatal("executor must be non-root")
	}

	parent := t.TempDir()
	if err := os.Chmod(parent, 0755); err != nil {
		t.Fatal(err)
	}
	workspace := filepath.Join(parent, "new-workspace")
	manager, err := securefs.New([]string{parent}, []string{parent}, 1024)
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.CreateShellWorkspace(workspace, uid, gid); err != nil {
		t.Fatal(err)
	}

	unit := fmt.Sprintf("vps-agent-ci-workspace-%d", os.Getpid())
	runner := SystemdRunner{}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	job, err := runner.Start(ctx, sandbox.Spec{
		Unit: unit, User: account.Username, CWD: workspace,
		Command:        "umask 077; printf 'CI_WORKSPACE_WRITE_OK\\n' > owner-marker.txt; id -u",
		ReadWritePaths: []string{workspace}, IsolateFilesystem: true,
		Runtime: 15 * time.Second, MemoryMaxBytes: 64 << 20, TasksMax: 16,
		NetworkMode: "blocked",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = exec.Command("systemctl", "stop", unit).Run()
		_ = exec.Command("systemctl", "reset-failed", unit).Run()
	})
	deadline := time.Now().Add(12 * time.Second)
	var terminal TerminalStatus
	for time.Now().Before(deadline) {
		terminal, err = runner.DetailedStatus(ctx, job)
		if err == nil && (terminal.State == "done" || terminal.State == "failed") {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err != nil || terminal.State != "done" || terminal.ExitCode == nil || *terminal.ExitCode != 0 {
		journal, _ := runner.Tail(ctx, job, 40)
		t.Fatalf("non-root workspace shell failed: state=%+v err=%v journal=%s", terminal, err, journal)
	}
	marker := filepath.Join(workspace, "owner-marker.txt")
	got, err := os.ReadFile(marker)
	if err != nil || strings.TrimSpace(string(got)) != "CI_WORKSPACE_WRITE_OK" {
		t.Fatalf("marker unreadable or corrupted: %q err=%v", got, err)
	}
	info, err := os.Stat(marker)
	if err != nil {
		t.Fatal(err)
	}
	if stat := info.Sys().(*syscall.Stat_t); int(stat.Uid) != uid {
		t.Fatalf("shell created file as UID %d, expected %d", stat.Uid, uid)
	}
}

// Real systemd regression: a root UID in the elevated workspace must remain
// confined, and IPC endpoints must not expose a host daemon.
func TestElevatedShellWorkspaceRealSystemdSmoke(t *testing.T) {
	if os.Getenv("VPS_AGENT_SYSTEMD_JOB_SMOKE") != "1" {
		t.Skip("requires disposable privileged systemd runner")
	}
	if os.Geteuid() != 0 {
		t.Fatal("needs privileged disposable runner")
	}
	parent := t.TempDir()
	workspace := filepath.Join(parent, "selected")
	sibling := filepath.Join(parent, "outside.txt")
	if err := os.Mkdir(workspace, 0700); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(workspace, ".env"), sibling} {
		if err := os.WriteFile(path, []byte("synthetic"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	listener, err := net.Listen("unix", filepath.Join(workspace, "app.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if err := unix.Mkfifo(filepath.Join(workspace, "queue"), 0600); err != nil {
		t.Fatal(err)
	}
	masks, err := sensitive.ProtectedAliasesStreaming("", []string{workspace})
	if err != nil {
		t.Fatal(err)
	}
	unit := fmt.Sprintf("vps-agent-ci-admin-workspace-%d", os.Getpid())
	runner := SystemdRunner{}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := fmt.Sprintf("set -e; test \"$(id -u)\" = 0; test \"$(cat .env 2>/dev/null || true)\" != synthetic; test ! -e %s; test ! -r /proc/1/status; test ! -r /proc/1/root%s; python3 -c 'import socket,os'; python3 -c 'import ctypes; L=ctypes.CDLL(\"libc.so.6\",use_errno=True); h=(ctypes.c_uint32*2)(0x20080522,0); d=(ctypes.c_uint32*6)(); assert L.capget(ctypes.byref(h),ctypes.byref(d))==0 and not any(d); assert L.prctl(39,0,0,0,0)==1; assert all(L.prctl(23,n,0,0,0)!=1 for n in range(64))'; python3 -c 'import socket; s=socket.socket(socket.AF_UNIX); s.connect(\"app.sock\")' >/dev/null 2>&1 && exit 71; python3 -c 'import os; os.open(\"queue\", os.O_RDONLY | os.O_NONBLOCK)' >/dev/null 2>&1 && exit 72; python3 -c 'import os; os.kill(1,0)' >/dev/null 2>&1 && exit 73; printf 'ADMIN_WORKSPACE_OK\\n' > marker.txt", sibling, sibling)
	job, err := runner.Start(ctx, sandbox.Spec{Unit: unit, User: "root", CWD: workspace, Command: cmd, ReadWritePaths: []string{workspace}, InaccessiblePaths: masks, IsolateFilesystem: true, Admin: true, Runtime: 15 * time.Second, MemoryMaxBytes: 64 << 20, TasksMax: 16, NetworkMode: "blocked"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = exec.Command("systemctl", "stop", unit).Run()
		_ = exec.Command("systemctl", "reset-failed", unit).Run()
	})
	var terminal TerminalStatus
	deadline := time.Now().Add(12 * time.Second)
	for time.Now().Before(deadline) {
		terminal, err = runner.DetailedStatus(ctx, job)
		if err == nil && (terminal.State == "done" || terminal.State == "failed") {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err != nil || terminal.State != "done" || terminal.ExitCode == nil || *terminal.ExitCode != 0 {
		journal, _ := runner.Tail(ctx, job, 40)
		t.Fatalf("elevated workspace failed: state=%+v err=%v journal=%s", terminal, err, journal)
	}
	marker, err := os.ReadFile(filepath.Join(workspace, "marker.txt"))
	if err != nil || strings.TrimSpace(string(marker)) != "ADMIN_WORKSPACE_OK" {
		t.Fatalf("marker=%q err=%v", marker, err)
	}
	// The socket and FIFO in the host are untouched after the confined job.
	if fi, err := os.Lstat(filepath.Join(workspace, "app.sock")); err != nil || fi.Mode()&os.ModeSocket == 0 {
		t.Fatal("host socket changed")
	}
	if fi, err := os.Lstat(filepath.Join(workspace, "queue")); err != nil || fi.Mode()&os.ModeNamedPipe == 0 {
		t.Fatal("host FIFO changed")
	}
}
