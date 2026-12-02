package broker

import (
	"context"
	"encoding/json"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/josemirmoura/mcp-vps-agent-gateway/internal/jobs"
	"github.com/josemirmoura/mcp-vps-agent-gateway/internal/state"
	"github.com/josemirmoura/mcp-vps-agent-gateway/internal/wire"
)

type jobInputRunner interface {
	Input(context.Context, jobs.Job, string) (int, error)
}

func (b *Broker) inputInteractiveJob(ctx context.Context, req wire.Request) wire.Response {
	if b.Jobs == nil || b.State == nil || !b.Policy.Shell.InteractiveEnabled || b.Policy.ShellMayReadHost() || b.Policy.Network.Mode != "blocked" || req.InvocationID == "" || req.GrantID != "" {
		return deny(req.ID, "permission_denied", "interactive input unavailable")
	}
	var in struct {
		Data string `json:"data"`
	}
	if json.Unmarshal(req.Args, &in) != nil || len(in.Data) == 0 || len(in.Data) > 4096 || !utf8.ValidString(in.Data) || strings.ContainsRune(in.Data, 0) {
		return deny(req.ID, "invalid_args", "invalid interactive input")
	}
	rec, err := b.State.GetJob(ctx, req.Resource)
	if err != nil || rec.Subject != req.Subject || rec.Tool != "job.start" || !b.Policy.CanShellCWD(rec.Resource) || rec.GrantID != "" || !rec.Deadline.After(time.Now()) {
		return deny(req.ID, "permission_denied", "interactive job unavailable")
	}
	if rec.State != "starting" && rec.State != "running" && rec.State != "active" {
		return deny(req.ID, "job_error", "interactive job unavailable")
	}
	runner, okRunner := b.Jobs.Runner.(jobInputRunner)
	if !okRunner {
		return deny(req.ID, "job_error", "interactive runner unavailable")
	}
	h, err := state.HashRequest(map[string]any{"subject": req.Subject, "tool": req.Tool, "job": req.Resource, "data": in.Data})
	if err != nil {
		return deny(req.ID, "state_error", "input hash failed")
	}
	decision, cached, err := b.State.BeginOperation(ctx, req.InvocationID, req.Subject, req.Tool, h)
	if err != nil {
		return deny(req.ID, "state_error", "input journal unavailable")
	}
	switch decision {
	case state.OperationCached:
		return wire.Response{ID: req.ID, OK: true, Result: cached}
	case state.OperationConflict:
		return deny(req.ID, "idempotency_conflict", "input invocation conflict")
	case state.OperationReconcile:
		return deny(req.ID, "reconcile_required", "previous input delivery uncertain")
	}
	n, err := runner.Input(ctx, jobs.Job{ID: rec.ID, Unit: rec.UnitName, State: rec.State, Deadline: rec.Deadline}, in.Data)
	if err != nil || n != len(in.Data) {
		// No automatic retry, including after a partial write.
		return deny(req.ID, "reconcile_required", "input delivery not confirmed; inspect session before continuing")
	}
	out, _ := json.Marshal(map[string]any{"job_id": rec.ID, "bytes_written": n})
	if b.State.CompleteOperation(ctx, req.InvocationID, out) != nil {
		return deny(req.ID, "reconcile_required", "input written but receipt unavailable")
	}
	return wire.Response{ID: req.ID, OK: true, Result: out}
}
