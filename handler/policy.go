package handler

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"timesheets/services"
)

type timesheetPolicy struct {
	MinHours         float64 `json:"min_hours_per_day"`
	MaxHours         float64 `json:"max_hours_per_day"`
	AllowFuture      bool    `json:"allow_future"`
	AllowOverlap     bool    `json:"allow_overlap"`
	RequireDesc      bool    `json:"require_description"`
	ApprovalRequired bool    `json:"approval_required"`
}

func (h *Handler) policy(r *http.Request, orgID uuid.UUID) timesheetPolicy {
	p := timesheetPolicy{MaxHours: 24, RequireDesc: true, ApprovalRequired: true}
	var raw *string
	if err := h.DB.QueryRow(r.Context(), `SELECT value::text FROM org_settings WHERE org_id=$1 AND key='timesheet_policy'`, orgID).Scan(&raw); err == nil && raw != nil {
		_ = json.Unmarshal([]byte(*raw), &p)
	}
	if p.MaxHours <= 0 || p.MaxHours > 24 {
		p.MaxHours = 24
	}
	return p
}

func (h *Handler) workspaceLocation(r *http.Request, orgID uuid.UUID) *time.Location {
	zone := "Asia/Kolkata"
	var configured *string
	if err := h.DB.QueryRow(r.Context(), `
		SELECT cw.settings->>'timezone' FROM organizations o
		JOIN client_workspaces cw ON cw.id=o.workspace_id WHERE o.id=$1`, orgID).Scan(&configured); err == nil && configured != nil && strings.TrimSpace(*configured) != "" {
		zone = strings.TrimSpace(*configured)
	}
	if location, err := time.LoadLocation(zone); err == nil {
		return location
	}
	return time.FixedZone("Asia/Kolkata", 5*60*60+30*60)
}

func (h *Handler) validateEntry(r *http.Request, p services.Principal, projectID uuid.UUID, workDate string, hours float64, description string, excludeID string) error {
	cfg := h.policy(r, p.OrgID)
	day, err := time.Parse("2006-01-02", workDate)
	if err != nil {
		return services.BadRequest("work_date must be YYYY-MM-DD")
	}
	now := time.Now().In(h.workspaceLocation(r, p.OrgID))
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	day = day.UTC()
	if !cfg.AllowFuture && day.After(today) {
		return services.BadRequest("future timesheet entries are disabled by client policy")
	}
	if hours <= 0 || hours > cfg.MaxHours {
		return services.BadRequest("hours exceed the client's daily entry limit")
	}
	if cfg.RequireDesc && strings.TrimSpace(description) == "" {
		return services.BadRequest("description is required by client policy")
	}
	var valid bool
	// Assigned salespeople and participants may log time against opportunities
	// owned by another division in the same client workspace. A home-division
	// subtree check alone incorrectly rejects their valid project assignments.
	if err := h.DB.QueryRow(r.Context(), `
		SELECT EXISTS(
		  SELECT 1 FROM projects pr
		  JOIN organizations po ON po.id=pr.org_id AND po.workspace_id=client_workspace_id($2)
		  WHERE pr.id=$1 AND (
		    org_in_subtree(pr.org_id,$2)
		    OR pr.salesperson_id=$3 OR pr.lead_source_user_id=$3 OR pr.created_by=$3
		    OR EXISTS(SELECT 1 FROM project_members pm WHERE pm.project_id=pr.id AND pm.user_id=$3)
		  )
		)`, projectID, p.OrgID, p.UserID).Scan(&valid); err != nil || !valid {
		return services.BadRequest("project must belong to your workspace or be assigned to you")
	}
	var totalHours, otherProjectHours float64
	if err := h.DB.QueryRow(r.Context(), `SELECT COALESCE(sum(hours),0),
		COALESCE(sum(hours) FILTER (WHERE project_id<>$4),0) FROM timesheets
		WHERE user_id=$1 AND org_id=$2 AND work_date=$3::date
		  AND status<>'rejected' AND ($5='' OR id<>$5::uuid)`, p.UserID, p.OrgID, workDate, projectID, excludeID).
		Scan(&totalHours, &otherProjectHours); err != nil {
		return err
	}
	if totalHours+hours > cfg.MaxHours {
		return services.BadRequest("total hours for this day exceed the client limit")
	}
	if !cfg.AllowOverlap && otherProjectHours > 0 {
		return services.BadRequest("multiple project entries on one day are disabled by client policy")
	}
	return nil
}
