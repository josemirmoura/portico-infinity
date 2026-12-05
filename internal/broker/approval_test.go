package broker

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/josemirmoura/mcp-vps-agent-gateway/internal/jobs"
	"github.com/josemirmoura/mcp-vps-agent-gateway/internal/policy"
	"github.com/josemirmoura/mcp-vps-agent-gateway/internal/sandbox"
	"github.com/josemirmoura/mcp-vps-agent-gateway/internal/state"
	"github.com/josemirmoura/mcp-vps-agent-gateway/internal/wire"
)

func TestElevationRequiresOutOfBandOperatorDecision(t *testing.T) {
	store, err := state.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	cfg := &policy.Config{
		Version: 1,
		Mode:    "full",
		Enabled: true,
		Features: policy.Features{
			FullModeEnabled: true,
		},
		Capabilities: []string{"shell.admin", "systemd.admin"},
		Grant: policy.GrantPolicy{
			Required:          true,
			MaxTTLMinutes:     60,
			OutOfBandApproval: true,
			StepUpAuth:        true,
		},
		Network: policy.NetworkPolicy{
			Mode:                                 "blocked",
			UnrestrictedRequiresSeparateApproval: true,
		},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}

	b := &Broker{Policy: cfg, State: store, AdminToken: "operator-secret"}
	args, _ := json.Marshal(map[string]any{
		"capabilities": []string{"shell.admin"},
		"ttl_seconds":  60,
	})
	request := b.Handle(context.Background(), wire.Request{
		ID: "1", Subject: "alice", Tool: "permissions.request_elevation", Args: args,
	})
	if !request.OK {
		t.Fatalf("elevation request failed: %+v", request)
	}
	var pending struct {
		RequestID string `json:"request_id"`
		Status    string `json:"status"`
	}
	if err := json.Unmarshal(request.Result, &pending); err != nil {
		t.Fatal(err)
	}
	if pending.RequestID == "" || pending.Status != "pending" {
		t.Fatalf("unexpected pending response: %+v", pending)
	}

	approveArgs, _ := json.Marshal(map[string]any{"request_id": pending.RequestID})

	// The MCP caller does not possess an operator secret.
	wrong := b.Handle(context.Background(), wire.Request{
		ID: "2", Subject: "alice", Tool: "admin.approval.approve",
		AdminToken: "wrong", Args: approveArgs,
	})
	if wrong.OK || wrong.Error == nil || wrong.Error.Code != "permission_denied" {
		t.Fatalf("self/unauthorized approval succeeded: %+v", wrong)
	}

	approved := b.Handle(context.Background(), wire.Request{
		ID: "3", Tool: "admin.approval.approve",
		AdminToken: "operator-secret", Args: approveArgs,
	})
	if !approved.OK {
		t.Fatalf("operator approval failed: %+v", approved)
	}
	var result struct {
		GrantID string `json:"grant_id"`
		Subject string `json:"subject"`
	}
	if err := json.Unmarshal(approved.Result, &result); err != nil {
		t.Fatal(err)
	}
	if result.GrantID == "" || result.Subject != "alice" {
		t.Fatalf("unexpected grant: %+v", result)
	}
	ok, err := store.ValidateGrant(context.Background(), result.GrantID, "alice", "shell.admin")
	if err != nil || !ok {
		t.Fatalf("issued grant invalid: ok=%v err=%v", ok, err)
	}

	// A capability absent from the policy is denied before an approval is created.
	netArgs, _ := json.Marshal(map[string]any{
		"capabilities": []string{"network.unrestricted"},
		"ttl_seconds":  60,
	})
	netReq := b.Handle(context.Background(), wire.Request{
		ID: "4", Subject: "alice", Tool: "permissions.request_elevation", Args: netArgs,
	})
	if netReq.OK {
		t.Fatal("network.unrestricted was implicitly grantable")
	}

	// Expiry behavior remains server-side.
	short, err := store.IssueGrant(context.Background(), "alice", []string{"shell.admin"}, 2*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(4 * time.Millisecond)
	ok, err = store.ValidateGrant(context.Background(), short.ID, "alice", "shell.admin")
	if err != nil || ok {
		t.Fatalf("expired grant accepted: ok=%v err=%v", ok, err)
	}
}

type revokeTestRunner struct {
	cancelled []string
}

func (r *revokeTestRunner) Start(_ context.Context, spec sandbox.Spec) (jobs.Job, error) {
	return jobs.Job{ID: spec.Unit, Unit: spec.Unit, State: "running", Deadline: time.Now().Add(spec.Runtime)}, nil
}

func (r *revokeTestRunner) Status(context.Context, jobs.Job) (string, error) {
	return "active", nil
}

func (r *revokeTestRunner) Tail(context.Context, jobs.Job, int) (string, error) {
	return "", nil
}

func (r *revokeTestRunner) Cancel(_ context.Context, job jobs.Job) error {
	r.cancelled = append(r.cancelled, job.ID)
	return nil
}

func TestRevokeAllCancelsAlreadyRunningElevatedJobs(t *testing.T) {
	store, err := state.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	runner := &revokeTestRunner{}
	manager := &jobs.Manager{State: store, Runner: runner}

	grant, err := store.IssueGrant(ctx, "alice", []string{"shell.admin"}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	rec, err := manager.Start(ctx, "alice", "shell.exec_admin", "/srv/app", grant.ID, sandbox.Spec{
		Unit: "job-revoke-active", Command: "true", CWD: "/srv/app",
		Runtime: time.Minute, NetworkMode: "blocked",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Status(ctx, "alice", rec.ID); err != nil {
		t.Fatal(err)
	}
	rec, err = store.GetJob(ctx, rec.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rec.State != "active" {
		t.Fatalf("job state=%q, want active", rec.State)
	}

	b := &Broker{State: store, Jobs: manager, AdminToken: "operator-secret"}
	resp := b.Handle(ctx, wire.Request{
		ID: "revoke", Tool: "admin.revoke_all", AdminToken: "operator-secret",
	})
	if !resp.OK {
		t.Fatalf("revoke-all failed: %+v", resp)
	}
	var result struct {
		Revoked               bool `json:"revoked"`
		CancelledElevatedJobs int  `json:"cancelled_elevated_jobs"`
	}
	if err := json.Unmarshal(resp.Result, &result); err != nil {
		t.Fatal(err)
	}
	if !result.Revoked || result.CancelledElevatedJobs != 1 {
		t.Fatalf("unexpected revoke result: %+v", result)
	}
	if len(runner.cancelled) != 1 || runner.cancelled[0] != rec.ID {
		t.Fatalf("runner cancellations=%v, want [%s]", runner.cancelled, rec.ID)
	}
	valid, err := store.ValidateGrant(ctx, grant.ID, "alice", "shell.admin")
	if err != nil {
		t.Fatal(err)
	}
	if valid {
		t.Fatal("grant remained valid after revoke-all")
	}
	rec, err = store.GetJob(ctx, rec.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rec.State != "cancelled" {
		t.Fatalf("job state=%q, want cancelled", rec.State)
	}
}

func TestElevationPollReturnsOnlyLiveOwnGrant(t *testing.T) {
	ctx := context.Background()
	store, err := state.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	cfg := &policy.Config{Version: 1, Mode: "full", Enabled: true, Features: policy.Features{FullModeEnabled: true}, Capabilities: []string{"shell.admin"}}
	b := &Broker{State: store, Policy: cfg, AdminToken: "operator-secret"}
	a, err := store.CreateApproval(ctx, "alice", []string{"shell.admin"}, time.Minute, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	args, _ := json.Marshal(map[string]any{"request_id": a.ID})
	poll := func(subject string) (wire.Response, map[string]any) {
		resp := b.Handle(ctx, wire.Request{Subject: subject, Tool: "permissions.approval_status", Args: args})
		var out map[string]any
		if resp.OK {
			if err := json.Unmarshal(resp.Result, &out); err != nil {
				t.Fatal(err)
			}
		}
		return resp, out
	}
	if r, p := poll("alice"); !r.OK || p["status"] != "pending" || p["grant_id"] != nil {
		t.Fatalf("pending: %v", p)
	}
	if r, _ := poll("bob"); r.OK {
		t.Fatal("foreign approval disclosed")
	}
	resolved, err := store.ResolveApproval(ctx, a, "approved", state.AuditEvent{Subject: "owner"})
	if err != nil {
		t.Fatal(err)
	}
	if r, p := poll("alice"); !r.OK || p["status"] != "approved" || p["grant_id"] != resolved.Grant.ID || p["grant_expires_at"] == nil {
		t.Fatalf("approved: %v", p)
	}
	if r, _ := poll("bob"); r.OK {
		t.Fatal("foreign grant disclosed")
	}
	cfg.Capabilities = nil
	if r, p := poll("alice"); !r.OK || p["status"] != "unavailable" || p["grant_id"] != nil {
		t.Fatalf("policy removed: %v", p)
	}
	cfg.Capabilities = []string{"shell.admin"}
	if err := store.RevokeAll(ctx); err != nil {
		t.Fatal(err)
	}
	if r, p := poll("alice"); !r.OK || p["status"] != "revoked" || p["grant_id"] != nil {
		t.Fatalf("revoked: %v", p)
	}
	expired, err := store.CreateApproval(ctx, "alice", []string{"shell.admin"}, time.Nanosecond, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.ResolveApproval(ctx, expired, "approved", state.AuditEvent{Subject: "owner"}); err != nil {
		t.Fatal(err)
	}
	args, _ = json.Marshal(map[string]any{"request_id": expired.ID})
	if r, p := poll("alice"); !r.OK || p["status"] != "expired" || p["grant_id"] != nil {
		t.Fatalf("expired: %v", p)
	}
}

type elevatedWorkspaceTestRunner struct {
	revokeTestRunner
	spec   sandbox.Spec
	starts int
}

func (r *elevatedWorkspaceTestRunner) Start(ctx context.Context, spec sandbox.Spec) (jobs.Job, error) {
	r.spec = spec
	r.starts++
	return r.revokeTestRunner.Start(ctx, spec)
}

func TestInfinityElevationMountsOnlyApprovedWorkspace(t *testing.T) {
	ctx := context.Background()
	host := t.TempDir()
	t.Setenv("VPS_AGENT_HOST_ROOT", host)
	t.Setenv("VPS_AGENT_INFINITY_PROTECTED_ROOT", "/srv/portico-infinity")
	t.Setenv("VPS_AGENT_PHYSICAL_SCOPE_ROOT", "/opt")
	t.Setenv("VPS_AGENT_PHYSICAL_SCOPE_ROOTS", `["/opt","/home"]`)
	for _, p := range []string{"/opt/project", "/home/unrelated"} {
		if err := os.MkdirAll(filepath.Join(host, p), 0700); err != nil {
			t.Fatal(err)
		}
	}
	// Unrelated secret must not expand the elevated shell's scan or mounts.
	if err := os.WriteFile(filepath.Join(host, "/home/unrelated/.env"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(host, "/opt/project/.env"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	store, err := state.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	runner := &elevatedWorkspaceTestRunner{}
	b := &Broker{State: store, Jobs: &jobs.Manager{State: store, Runner: runner}, Policy: &policy.Config{
		Version: 1, Mode: "full", Enabled: true, Features: policy.Features{FullModeEnabled: true}, Capabilities: []string{"shell.admin"},
		Filesystem: policy.FilesystemPolicy{Read: []string{"/opt", "/home"}, Write: []string{"/opt", "/home"}},
		Shell:      policy.ShellPolicy{Enabled: true, CWDRoots: []string{"/opt"}},
		Network:    policy.NetworkPolicy{Mode: "blocked"},
	}}
	grant, err := store.IssueGrant(ctx, "alice", []string{"shell.admin"}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	call := func(cwd, id string) wire.Response {
		args, _ := json.Marshal(map[string]any{"command": "id -u", "cwd": cwd, "runtime_seconds": 5})
		return b.Handle(ctx, wire.Request{Subject: "alice", Tool: "shell.exec_admin", Resource: cwd, GrantID: grant.ID, InvocationID: id, Args: args})
	}
	if r := call("/opt", "broad"); r.OK {
		t.Fatal("broad root accepted")
	}
	if r := call("/opt/project", "valid"); !r.OK {
		t.Fatalf("workspace rejected: %+v", r.Error)
	}
	if runner.starts != 1 || !runner.spec.Admin || !runner.spec.IsolateFilesystem || runner.spec.User != "root" || !reflect.DeepEqual(runner.spec.ReadWritePaths, []string{"/opt/project"}) || !reflect.DeepEqual(runner.spec.InaccessiblePaths, []string{"/opt/project/.env"}) {
		t.Fatalf("unexpected elevated spec: %+v", runner.spec)
	}
	b.Policy.Capabilities = nil
	if r := call("/opt/project", "removed"); r.OK {
		t.Fatal("removed capability accepted")
	}
}
