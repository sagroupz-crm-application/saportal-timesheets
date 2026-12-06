package handler

import (
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"timesheets/services"
)

type weekSubmissionRequest struct {
	WeekStart string `json:"week_start"`
}

type decideSubmissionRequest struct {
	UserID    uuid.UUID `json:"user_id"`
	WeekStart string    `json:"week_start"`
	Action    string    `json:"action"`
	Remarks   string    `json:"remarks"`
}

func legacyTimesheetApprover(role services.Role) bool {
	return role == services.RoleManager || role == services.RoleLead || role == services.RoleSuperAdmin
}

func validMonday(value string) error {
	week, err := time.Parse("2006-01-02", value)
	if err != nil || week.Weekday() != time.Monday {
		return services.BadRequest("week_start must be a Monday in YYYY-MM-DD format")
	}
	return nil
}

// SubmitWeek creates one workflow-aware submission for the Monday–Sunday week.
// Existing installations without timesheet rules retain manager/lead approval.
func (h *Handler) SubmitWeek(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	var req weekSubmissionRequest
	if err := services.Decode(r, &req); err != nil {
		services.Error(w, r, err)
		return
	}
	if err := validMonday(req.WeekStart); err != nil {
		services.Error(w, r, err)
		return
	}
	rows, err := h.DB.Query(r.Context(), `SELECT id,project_id,work_date::text,hours,COALESCE(description,'') FROM timesheets
		WHERE user_id=$1 AND org_id=$2 AND status='draft' AND work_date>=$3::date AND work_date<$3::date+7 ORDER BY work_date`,
		p.UserID, p.OrgID, req.WeekStart)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	type draftEntry struct {
		id, projectID uuid.UUID
		day, desc     string
		hours         float64
	}
	entries := []draftEntry{}
	var totalHours float64
	for rows.Next() {
		var entry draftEntry
		if err := rows.Scan(&entry.id, &entry.projectID, &entry.day, &entry.hours, &entry.desc); err != nil {
			rows.Close()
			services.Error(w, r, err)
			return
		}
		entries = append(entries, entry)
		totalHours += entry.hours
	}
	rows.Close()
	if len(entries) == 0 {
		services.Error(w, r, services.Conflict("no draft entries found for that week"))
		return
	}
	for _, entry := range entries {
		if err := h.validateEntry(r, p, entry.projectID, entry.day, entry.hours, entry.desc, entry.id.String()); err != nil {
			services.Error(w, r, err)
			return
		}
	}
	cfg := h.policy(r, p.OrgID)
	if cfg.MinHours > 0 {
		totals, err := h.DB.Query(r.Context(), `SELECT work_date,sum(hours) FROM timesheets
			WHERE user_id=$1 AND org_id=$2 AND status='draft' AND work_date>=$3::date AND work_date<$3::date+7 GROUP BY work_date`,
			p.UserID, p.OrgID, req.WeekStart)
		if err != nil {
			services.Error(w, r, err)
			return
		}
		for totals.Next() {
			var day time.Time
			var total float64
			if err := totals.Scan(&day, &total); err == nil && total < cfg.MinHours {
				totals.Close()
				services.Error(w, r, services.BadRequest("daily total for "+day.Format("2006-01-02")+" is below the client minimum"))
				return
			}
		}
		totals.Close()
	}
	target, step := "submitted", 0
	if !cfg.ApprovalRequired {
		target = "approved"
	} else {
		_ = h.DB.QueryRow(r.Context(), `SELECT min(step_order) FROM workflow_rules WHERE org_id=$1 AND request_type='timesheet' AND is_active`, p.OrgID).Scan(&step)
	}
	var submissionID uuid.UUID
	err = h.DB.OrgTx(r.Context(), p.OrgID, p.UserID, func(tx services.Querier) error {
		if err := tx.QueryRow(r.Context(), `INSERT INTO timesheet_submissions
			(workspace_id,org_id,user_id,week_start,status,workflow_step,total_hours,submitted_by,decided_by,decided_at)
			VALUES(client_workspace_id($1::uuid),$1::uuid,$2::uuid,$3::date,$4::text,$5::integer,$6::numeric,$2::uuid,
				CASE WHEN $4::text='approved' THEN $2::uuid ELSE NULL::uuid END,
				CASE WHEN $4::text='approved' THEN now() ELSE NULL::timestamptz END)
			ON CONFLICT (org_id,user_id,week_start) DO UPDATE SET status=EXCLUDED.status,workflow_step=EXCLUDED.workflow_step,
				total_hours=EXCLUDED.total_hours,submitted_by=EXCLUDED.submitted_by,submitted_at=now(),decided_by=EXCLUDED.decided_by,
				decided_at=EXCLUDED.decided_at,remarks=NULL,updated_at=now()
			RETURNING id`, p.OrgID, p.UserID, req.WeekStart, target, step, totalHours).Scan(&submissionID); err != nil {
			return err
		}
		tag, err := tx.Exec(r.Context(), `UPDATE timesheets SET status=$4::entry_status,submission_id=$5,
			approved_by=CASE WHEN $4='approved' THEN $1 ELSE approved_by END,approved_at=CASE WHEN $4='approved' THEN now() ELSE approved_at END,updated_at=now()
			WHERE user_id=$1 AND org_id=$2 AND status='draft' AND work_date>=$3::date AND work_date<$3::date+7`,
			p.UserID, p.OrgID, req.WeekStart, target, submissionID)
		if err != nil {
			return err
		}
		if int(tag.RowsAffected()) != len(entries) {
			return fmt.Errorf("timesheet entries changed during submission; please retry")
		}
		_, err = tx.Exec(r.Context(), `INSERT INTO approval_history(workspace_id,org_id,entity_type,entity_id,step_order,step_label,actor_id,action,remarks)
			VALUES(client_workspace_id($1),$1,'timesheet',$2,0,'Timesheet week submitted',$3,'submitted',$4)`,
			p.OrgID, submissionID, p.UserID, req.WeekStart)
		if err != nil || !cfg.ApprovalRequired {
			return err
		}
		_, err = startCentralWorkflow(r.Context(), tx, p.OrgID, "timesheet_week", submissionID, p.UserID)
		return err
	})
	if err != nil {
		services.Error(w, r, err)
		return
	}
	services.JSON(w, http.StatusOK, map[string]any{"submitted": len(entries), "status": target, "workflow_step": step, "submission_id": submissionID})
}

// DecideWeek advances a configured workflow or executes the legacy weekly
// manager/lead decision when no workflow rules exist.
func (h *Handler) DecideWeek(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	var req decideSubmissionRequest
	if err := services.Decode(r, &req); err != nil {
		services.Error(w, r, err)
		return
	}
	if req.Action != "approve" && req.Action != "reject" {
		services.Error(w, r, services.BadRequest("action must be approve|reject"))
		return
	}
	if req.UserID == p.UserID {
		services.Error(w, r, services.Forbidden("you cannot approve your own timesheets"))
		return
	}
	if err := validMonday(req.WeekStart); err != nil {
		services.Error(w, r, err)
		return
	}
	var submissionID, orgID uuid.UUID
	var step int
	err := h.DB.QueryRow(r.Context(), `SELECT id,org_id,workflow_step FROM timesheet_submissions
		WHERE user_id=$1 AND week_start=$2::date AND org_id=$3 AND status='submitted'`, req.UserID, req.WeekStart, p.OrgID).Scan(&submissionID, &orgID, &step)
	if errors.Is(err, pgx.ErrNoRows) {
		h.decideLegacyWeek(w, r, p, req)
		return
	}
	if err != nil {
		services.Error(w, r, err)
		return
	}
	managed, err := centralWorkflowOpen(r.Context(), h.DB, orgID, "timesheet_week", submissionID.String())
	if err != nil {
		services.Error(w, r, err)
		return
	}
	if managed {
		services.Error(w, r, services.Conflict("this timesheet week is managed by the central approval inbox"))
		return
	}
	allowed := false
	if step > 0 {
		_ = h.DB.QueryRow(r.Context(), `SELECT workflow_approver_matches($1,'timesheet',$2,$3,$4)`, orgID, step, p.UserID, req.UserID).Scan(&allowed)
	} else {
		allowed = legacyTimesheetApprover(p.Role)
	}
	if !allowed {
		services.Error(w, r, services.Forbidden("you are not the approver for the current workflow step"))
		return
	}
	status, nextStep := "rejected", 0
	if req.Action == "approve" {
		status = "approved"
		var next *int
		if step > 0 {
			_ = h.DB.QueryRow(r.Context(), `SELECT min(step_order) FROM workflow_rules WHERE org_id=$1 AND request_type='timesheet' AND is_active AND step_order>$2`, orgID, step).Scan(&next)
		}
		if next != nil {
			status, nextStep = "submitted", *next
		}
	}
	var label *string
	if step > 0 {
		_ = h.DB.QueryRow(r.Context(), `SELECT label FROM workflow_rules WHERE org_id=$1 AND request_type='timesheet' AND step_order=$2 AND is_active`, orgID, step).Scan(&label)
	}
	var decided int64
	err = h.DB.OrgTx(r.Context(), p.OrgID, p.UserID, func(tx services.Querier) error {
		tag, err := tx.Exec(r.Context(), `UPDATE timesheet_submissions SET status=$3,workflow_step=$4,decided_by=$5,decided_at=now(),remarks=NULLIF($6,''),updated_at=now()
			WHERE id=$1 AND org_id=$2 AND status='submitted' AND workflow_step=$7`, submissionID, orgID, status, nextStep, p.UserID, req.Remarks, step)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("timesheet week is no longer pending this workflow step")
		}
		tag, err = tx.Exec(r.Context(), `UPDATE timesheets SET status=$3::entry_status,approved_by=$4,approved_at=now(),remarks=NULLIF($5,''),updated_at=now()
			WHERE submission_id=$1 AND org_id=$2 AND status='submitted' RETURNING id`, submissionID, orgID, status, p.UserID, req.Remarks)
		if err != nil {
			return err
		}
		decided = tag.RowsAffected()
		_, err = tx.Exec(r.Context(), `INSERT INTO approval_history(workspace_id,org_id,entity_type,entity_id,step_order,step_label,actor_id,action,remarks)
			VALUES(client_workspace_id($1),$1,'timesheet',$2,$3,$4,$5,$6,NULLIF($7,''))`, orgID, submissionID, step, label, p.UserID,
			map[bool]string{true: "approved", false: "rejected"}[req.Action == "approve"], req.Remarks)
		return err
	})
	if err != nil {
		services.Error(w, r, err)
		return
	}
	_, _ = h.DB.Exec(r.Context(), `INSERT INTO audit_logs(org_id,entity,entity_id,action,actor_id,old_val,new_val,ip_address)
		VALUES($1,'timesheet_submission',$2,$3,$4,$5::jsonb,$6::jsonb,NULLIF($7,'')::inet)`, orgID, submissionID, "workflow_"+req.Action, p.UserID,
		fmt.Sprintf(`{"step":%d}`, step), fmt.Sprintf(`{"next":%d}`, nextStep), services.ClientIPFromContext(r.Context()))
	services.JSON(w, http.StatusOK, map[string]any{"decided": decided, "status": status, "completed_step": step, "next_step": nextStep})
}

func (h *Handler) decideLegacyWeek(w http.ResponseWriter, r *http.Request, p services.Principal, req decideSubmissionRequest) {
	if !legacyTimesheetApprover(p.Role) {
		services.Error(w, r, services.Forbidden("legacy timesheet approval requires manager or lead"))
		return
	}
	status := "approved"
	if req.Action == "reject" {
		status = "rejected"
	}
	var count int64
	err := h.DB.QueryRow(r.Context(), `WITH upd AS (
		UPDATE timesheets t SET status=$3::entry_status,approved_by=$4,approved_at=now(),remarks=NULLIF($5,''),updated_at=now()
		FROM users u WHERE t.user_id=u.id AND u.id=$1 AND org_in_subtree(u.org_id,$6) AND t.submission_id IS NULL
		AND t.status='submitted' AND t.work_date>=$2::date AND t.work_date<$2::date+7 RETURNING t.id)
		SELECT count(*) FROM upd`, req.UserID, req.WeekStart, status, p.UserID, req.Remarks, p.OrgID).Scan(&count)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	if count == 0 {
		services.Error(w, r, services.Conflict("no submitted entries found for that user and week"))
		return
	}
	services.JSON(w, http.StatusOK, map[string]any{"decided": count, "status": status})
}

// GetSubmission exposes one week's current state and complete approval trail.
func (h *Handler) GetSubmission(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	id := services.IDFromPath(r, "id")
	var submissionID, orgID, owner uuid.UUID
	var week time.Time
	var status string
	var step int
	var hours float64
	if err := h.DB.QueryRow(r.Context(), `SELECT id,org_id,user_id,week_start,status,workflow_step,total_hours FROM timesheet_submissions
		WHERE id=$1 AND org_in_subtree(org_id,$2)`, id, p.OrgID).Scan(&submissionID, &orgID, &owner, &week, &status, &step, &hours); err != nil {
		services.Error(w, r, services.NotFound("timesheet submission not found"))
		return
	}
	allowed := owner == p.UserID || legacyTimesheetApprover(p.Role)
	if !allowed && step > 0 {
		_ = h.DB.QueryRow(r.Context(), `SELECT workflow_approver_matches($1,'timesheet',$2,$3,$4)`, orgID, step, p.UserID, owner).Scan(&allowed)
	}
	if !allowed {
		services.Error(w, r, services.Forbidden("not your timesheet or approval"))
		return
	}
	history := []map[string]any{}
	rows, err := h.DB.Query(r.Context(), `SELECT ah.step_order,ah.step_label,u.name,ah.action,ah.remarks,ah.created_at
		FROM approval_history ah LEFT JOIN users u ON u.id=ah.actor_id WHERE ah.workspace_id=client_workspace_id($1)
		AND ah.entity_type='timesheet' AND ah.entity_id=$2 ORDER BY ah.created_at`, orgID, submissionID)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var stepOrder int
			var label, actor, remarks *string
			var action string
			var createdAt time.Time
			if rows.Scan(&stepOrder, &label, &actor, &action, &remarks, &createdAt) == nil {
				history = append(history, map[string]any{"step_order": stepOrder, "step_label": label, "actor_name": actor, "action": action, "remarks": remarks, "created_at": createdAt})
			}
		}
	}
	services.JSON(w, http.StatusOK, map[string]any{"id": submissionID, "user_id": owner, "week_start": week, "status": status, "workflow_step": step, "total_hours": hours, "approval_history": history})
}
