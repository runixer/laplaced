package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/runixer/laplaced/internal/projects"
	"github.com/runixer/laplaced/internal/storage"
)

// SetProjectService wires the project-card service. Required for the
// manage_project tool; without it the tool reports that it is unavailable.
func (e *ToolExecutor) SetProjectService(svc *projects.Service) {
	e.projectSvc = svc
}

// performManageProject runs one manage_project call. Rejections the model
// can act on (a missing reason, a provenance clash, a limit) come back as
// the tool result rather than an error, so the model reads the instruction
// and corrects itself within the same turn.
func (e *ToolExecutor) performManageProject(ctx context.Context, cc CallContext, arguments string) (*Result, error) {
	if e.projectSvc == nil {
		return nil, fmt.Errorf("project cards are not available")
	}
	var op projects.Operation
	if err := json.Unmarshal([]byte(arguments), &op); err != nil {
		return &Result{Content: "Invalid manage_project arguments: " + err.Error(), Rejected: true}, nil
	}
	action := strings.ToLower(strings.TrimSpace(op.Action))
	span := trace.SpanFromContext(ctx)
	span.SetAttributes(
		attribute.String("project.action", action),
		attribute.Int("project.set_count", len(op.Set)),
		attribute.Int("project.remove_count", len(op.Remove)),
	)

	if action == projects.ActionCreate || action == projects.ActionUpdate {
		// Do-not-store mode keeps this part of the conversation out of
		// long-term memory; a card write would smuggle it back in.
		if e.userRepo != nil {
			enabled, err := e.userRepo.GetPrivacyMode(cc.UserID)
			if err != nil {
				// Fail closed: an unknown privacy state must not let a write through.
				e.logger.Warn("manage_project: privacy mode lookup failed", "user_id", cc.UserID, "error", err)
				return &Result{Content: "Not saved: could not check the user's privacy setting. Tell the user the card was not updated this time."}, nil
			}
			if enabled {
				span.SetAttributes(attribute.Bool("project.privacy_blocked", true))
				return &Result{Content: "Not saved: privacy mode is on, so nothing from this part of the conversation goes into long-term memory, project cards included. Tell the user the card was not updated."}, nil
			}
		}
	}

	res, err := e.projectSvc.Apply(ctx, cc.UserID, storage.ProjectActorModel, op)
	if err != nil {
		var ue *projects.UserError
		if errors.As(err, &ue) {
			span.SetAttributes(attribute.Bool("project.rejected", true))
			e.logger.Info("manage_project rejected", "user_id", cc.UserID, "action", action, "reason", ue.Msg)
			prefix := "Rejected: "
			if action == projects.ActionCreate || action == projects.ActionUpdate {
				// Without this the model may tell the user the values were saved.
				prefix = "Rejected, NOTHING was saved (unless a corrected call succeeds, tell the user the card was not updated): "
			}
			return &Result{Content: prefix + ue.Msg, Rejected: true}, nil
		}
		return nil, fmt.Errorf("manage_project %s: %w", action, err)
	}
	span.SetAttributes(
		attribute.Int64("project.id", res.ProjectID),
		attribute.Int("project.changes", len(res.Changes)),
	)
	return &Result{Content: res.Text}, nil
}
