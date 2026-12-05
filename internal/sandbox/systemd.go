package sandbox

import (
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type Spec struct {
	Unit           string
	User           string
	Command        string
	CWD            string
	ReadOnlyPaths  []string
	ReadWritePaths    []string
	InaccessiblePaths []string
	IsolateFilesystem bool
	Runtime           time.Duration
	MemoryMaxBytes int64
	TasksMax       int
	NetworkMode    string
	Admin          bool
}

func BuildSystemdRunArgs(s Spec) ([]string, error) {
	if s.Unit == "" || s.Command == "" || s.CWD == "" {
		return nil, errors.New("unit, command and cwd are required")
	}
	if !filepath.IsAbs(s.CWD) {
		return nil, errors.New("cwd must be absolute")
	}
	if strings.ContainsAny(s.Unit, "/ \t\n") {
		return nil, errors.New("invalid unit name")
	}
	if s.Runtime <= 0 {
		s.Runtime = 5 * time.Minute
	}
	if s.MemoryMaxBytes <= 0 {
		s.MemoryMaxBytes = 512 << 20
	}
	if s.TasksMax <= 0 {
		s.TasksMax = 100
	}
	if s.User == "" {
		s.User = "vps-agent-exec"
	}

	args := []string{
		"--unit=" + s.Unit,
		// Preserve the terminal systemd result until job.status persists it in
		// SQLite. --collect would erase fast-failing units before polling.
		"--no-block",
		"--quiet",
		"--uid=" + s.User,
		"--working-directory=" + s.CWD,
		"--property=Type=oneshot",
		"--property=RemainAfterExit=yes",
		"--property=TimeoutStartSec=" + strconv.FormatInt(int64(s.Runtime.Seconds())+1, 10),
		"--property=NoNewPrivileges=yes",
		"--property=ProtectHome=yes",
		"--property=ProtectProc=invisible",
		"--property=ProcSubset=pid",
		"--property=PrivateDevices=yes",
		"--property=ProtectKernelTunables=yes",
		"--property=ProtectControlGroups=yes",
		"--property=ProtectKernelModules=yes",
		"--property=RestrictSUIDSGID=yes",
		"--property=LockPersonality=yes",
		"--property=MemoryMax=" + strconv.FormatInt(s.MemoryMaxBytes, 10),
		"--property=TasksMax=" + strconv.Itoa(s.TasksMax),
	}
	if s.IsolateFilesystem {
		// Start from an empty read-only root and bind back only the runtime
		// toolchain plus paths explicitly delegated by policy.
		args = append(args,
			"--property=TemporaryFileSystem=/:ro",
			"--property=CapabilityBoundingSet=",
			"--property=AmbientCapabilities=",
			"--property=BindReadOnlyPaths=/usr",
			"--property=BindReadOnlyPaths=-/bin",
			"--property=BindReadOnlyPaths=-/sbin",
			"--property=BindReadOnlyPaths=-/lib",
			"--property=BindReadOnlyPaths=-/lib64",
			"--property=BindReadOnlyPaths=-/etc/passwd",
			"--property=BindReadOnlyPaths=-/etc/group",
			"--property=BindReadOnlyPaths=-/etc/nsswitch.conf",
			"--property=BindReadOnlyPaths=-/etc/hosts",
			"--property=BindReadOnlyPaths=-/etc/resolv.conf",
			"--property=BindReadOnlyPaths=-/etc/ssl",
			"--property=BindReadOnlyPaths=-/etc/ca-certificates",
			"--property=BindReadOnlyPaths=-/etc/localtime",
			"--property=BindReadOnlyPaths=-/etc/timezone",
		)
		if s.Admin {
			// systemd 255 configures PrivateUsers after the mount namespace,
			// requiring access to proc uid/gid maps. Do not expose host proc.
			// Use an empty host capability set, NoNewPrivileges, namespace
			// restrictions, private IPC and a host-process syscall fence.
			args = append(args,
				"--property=SystemCallArchitectures=native",
				"--property=RestrictNamespaces=yes",
				"--property=PrivateIPC=yes",
				// A tmpfs root may not contain proc at all. Mask it when present.
				"--property=InaccessiblePaths=-/proc",
				"--property=SystemCallFilter=~@privileged @debug @resources @mount @module @raw-io @reboot @swap kill tkill tgkill rt_sigqueueinfo rt_tgsigqueueinfo pidfd_send_signal ptrace process_vm_readv process_vm_writev pidfd_getfd kcmp io_uring_setup io_uring_enter io_uring_register keyctl add_key request_key",
			)
		}
	} else {
		args = append(args,
			"--property=PrivateTmp=yes",
			"--property=ProtectSystem=strict",
		)
	}
	for _, p := range s.InaccessiblePaths {
		if !filepath.IsAbs(p) {
			return nil, fmt.Errorf("inaccessible path must be absolute: %q", p)
		}
		if s.IsolateFilesystem {
			args = append(args, "--property=InaccessiblePaths=-"+p)
		} else {
			args = append(args, "--property=InaccessiblePaths="+p)
		}
	}
	writeSet := make(map[string]bool, len(s.ReadWritePaths))
	for _, p := range s.ReadWritePaths {
		if !filepath.IsAbs(p) {
			return nil, fmt.Errorf("read-write path must be absolute: %q", p)
		}
		p = filepath.Clean(p)
		writeSet[p] = true
		if s.IsolateFilesystem {
			args = append(args, "--property=BindPaths="+p)
		} else {
			args = append(args, "--property=ReadWritePaths="+p)
		}
	}
	for _, p := range s.ReadOnlyPaths {
		if !filepath.IsAbs(p) {
			return nil, fmt.Errorf("read-only path must be absolute: %q", p)
		}
		p = filepath.Clean(p)
		if writeSet[p] {
			continue
		}
		if s.IsolateFilesystem {
			args = append(args, "--property=BindReadOnlyPaths="+p)
		} else {
			args = append(args, "--property=ReadOnlyPaths="+p)
		}
	}
	switch s.NetworkMode {
	case "", "blocked":
		args = append(args, "--property=PrivateNetwork=yes")
	case "unrestricted":
		// Deliberate explicit policy choice.
	case "allowlist":
		return nil, errors.New("hostname/IP egress allowlist is not implemented; fail closed")
	default:
		return nil, fmt.Errorf("unsupported network mode %q", s.NetworkMode)
	}
	args = append(args, "--", "/usr/bin/sh", "-c", s.Command)
	return args, nil
}
