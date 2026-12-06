// Package handler — handler.go: timesheet entries, weekly submit, and approval.
package handler

import (
	"math"
	"net/http"
	"time"

	"github.com/google/uuid"

	"timesheets/services"
)

// Handler bundles dependencies shared by every HTTP handler.
type Handler struct{ DB *services.Pool }

type entryRequest struct {
	ProjectID    uuid.UUID  `json:"project_id"`
	BeatTaskID   *uuid.UUID `json:"beat_task_id"`
	WorkDate     string     `json:"work_date"`
	Hours        float64    `json:"hours"`
	Description  string     `json:"description"`
	StartedAt    *time.Time `json:"started_at"`
	EndedAt      *time.Time `json:"ended_at"`
	BreakMinutes int        `json:"break_minutes"`
}

// calculateWorkedHours is the authoritative duration calculation. Clients may
// display an estimate, but the server always derives hours from exact instants.
func calculateWorkedHours(start, end time.Time, breakMinutes int) (float64, int, error) {
	if breakMinutes < 0 {
		return 0, 0, services.BadRequest("break minutes cannot be negative")
	}
	if !end.After(start) {
		return 0, 0, services.BadRequest("end time must be after start time")
	}
	elapsed := int(math.Round(end.Sub(start).Minutes()))
	minutes := elapsed - breakMinutes
	if minutes <= 0 {
		return 0, 0, services.BadRequest("break must be shorter than the elapsed time")
	}
	if minutes > 24*60 {
		return 0, 0, services.BadRequest("one timesheet entry cannot exceed 24 working hours")
	}
	hours := math.Round((float64(minutes)/60)*100) / 100
	return hours, minutes, nil
}

func (h *Handler) prepareEntry(r *http.Request, p services.Principal, req *entryRequest, excludeID string) error {
	if (req.StartedAt == nil) != (req.EndedAt == nil) {
		return services.BadRequest("both start and end times are required")
	}
	if req.StartedAt != nil {
		hours, _, err := calculateWorkedHours(*req.StartedAt, *req.EndedAt, req.BreakMinutes)
		if err != nil {
			return err
		}
		req.Hours = hours
		req.WorkDate = req.StartedAt.In(h.workspaceLocation(r, p.OrgID)).Format("2006-01-02")
	}
	if req.BeatTaskID != nil {
		var taskProject *uuid.UUID
		var assigned bool
		var title string
		err := h.DB.QueryRow(r.Context(), `SELECT t.project_id,EXISTS(SELECT 1 FROM beat_task_assignees a
			WHERE a.task_id=t.id AND a.user_id=$3),t.title FROM beat_tasks t
			WHERE t.id=$1 AND org_in_subtree(t.org_id,$2)`, *req.BeatTaskID, p.OrgID, p.UserID).Scan(&taskProject, &assigned, &title)
		if err != nil {
			return services.BadRequest("beat task was not found in your organization")
		}
		if p.Role.IsFieldStaff() && !assigned {
			return services.Forbidden("you can log time only for tasks assigned to you")
		}
		if req.ProjectID == uuid.Nil && taskProject != nil {
			req.ProjectID = *taskProject
		}
		if req.Description == "" {
			req.Description = "Beat task: " + title
		}
	}
	if req.ProjectID == uuid.Nil || req.WorkDate == "" || req.Hours <= 0 || req.Hours > 24 {
		return services.BadRequest("project and valid date/time or hours between 0 and 24 are required")
	}
	if err := h.validateEntry(r, p, req.ProjectID, req.WorkDate, req.Hours, req.Description, excludeID); err != nil {
		return err
	}
	cfg := h.policy(r, p.OrgID)
	if !cfg.AllowOverlap && req.StartedAt != nil {
		var overlap bool
		if err := h.DB.QueryRow(r.Context(), `SELECT EXISTS(SELECT 1 FROM timesheets WHERE user_id=$1
			AND status<>'rejected' AND started_at IS NOT NULL AND ended_at IS NOT NULL
			AND started_at<$3 AND ended_at>$2 AND ($4='' OR id<>$4::uuid))`,
			p.UserID, *req.StartedAt, *req.EndedAt, excludeID).Scan(&overlap); err != nil {
			return err
		}
		if overlap {
			return services.BadRequest("this time overlaps another timesheet entry")
		}
	}
	return nil
}

// UpsertEntry creates a timed entry. Legacy manual entries retain one row per
// project/day; Beat and exact-time entries allow multiple non-overlapping rows.
func (h *Handler) UpsertEntry(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	var req entryRequest
	if err := services.Decode(r, &req); err != nil {
		services.Error(w, r, err)
		return
	}
	if err := h.prepareEntry(r, p, &req, ""); err != nil {
		services.Error(w, r, err)
		return
	}
	var id uuid.UUID
	var status string
	err := h.DB.QueryRow(r.Context(), `
		INSERT INTO timesheets (org_id,user_id,project_id,work_date,hours,description,beat_task_id,started_at,ended_at,break_minutes)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
		ON CONFLICT (user_id,project_id,work_date) WHERE beat_task_id IS NULL AND started_at IS NULL DO UPDATE
		  SET hours=EXCLUDED.hours,description=EXCLUDED.description,updated_at=now()
		  WHERE timesheets.status='draft'
		RETURNING id,status::text`, p.OrgID, p.UserID, req.ProjectID, req.WorkDate, req.Hours, req.Description,
		req.BeatTaskID, req.StartedAt, req.EndedAt, req.BreakMinutes).Scan(&id, &status)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	services.JSON(w, http.StatusCreated, map[string]any{"id": id, "status": status, "hours": req.Hours, "work_date": req.WorkDate})
}

// ListEntries filters entries by range, user, project and status. Field staff
// see their own entries plus only weeks routed to them for approval.
func (h *Handler) ListEntries(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	pg := services.ParsePage(r)
	q := r.URL.Query()
	scopeOwn := p.Role.IsFieldStaff()
	legacyApprover := legacyTimesheetApprover(p.Role)
	rows, err := h.DB.Query(r.Context(), `
		SELECT t.id,t.user_id,u.name,t.project_id,pr.name,t.work_date,t.hours,
		       t.description,t.status::text,t.approved_by,t.approved_at,t.remarks,
		       t.submission_id,COALESCE(s.workflow_step,0),t.beat_task_id,bt.title,
		       t.started_at,t.ended_at,t.break_minutes,
		       (t.status='submitted' AND t.user_id<>$3 AND NOT EXISTS (
		         SELECT 1 FROM workflow_instance wi WHERE wi.workspace_id=client_workspace_id(t.org_id)
		           AND wi.subject='timesheet_week' AND wi.record_id=s.id AND wi.state IN ('pending','sent_back','escalated')
		       ) AND (
		         (COALESCE(s.workflow_step,0)>0 AND workflow_approver_matches(t.org_id,'timesheet',s.workflow_step,$3,t.user_id))
		         OR (COALESCE(s.workflow_step,0)=0 AND $11)
		       )) AS can_approve
		FROM timesheets t
		JOIN users u ON u.id=t.user_id
		JOIN projects pr ON pr.id=t.project_id
		LEFT JOIN timesheet_submissions s ON s.id=t.submission_id
		LEFT JOIN beat_tasks bt ON bt.id=t.beat_task_id
		WHERE org_in_subtree(t.org_id,$1)
		  AND (NOT $2 OR t.user_id=$3 OR (
		    t.status='submitted' AND t.user_id<>$3 AND (
		      (COALESCE(s.workflow_step,0)>0 AND workflow_approver_matches(t.org_id,'timesheet',s.workflow_step,$3,t.user_id))
		      OR (COALESCE(s.workflow_step,0)=0 AND $11)
		    )
		  ))
		  AND ($4::text='' OR t.user_id=$4::uuid)
		  AND ($5::text='' OR t.project_id=$5::uuid)
		  AND ($6::text='' OR t.status::text=$6)
		  AND ($7::text='' OR t.work_date>=$7::date)
		  AND ($8::text='' OR t.work_date<=$8::date)
		  AND ($12::text='' OR t.beat_task_id=$12::uuid)
		ORDER BY t.work_date DESC,t.started_at DESC NULLS LAST,u.name LIMIT $9 OFFSET $10`,
		p.OrgID, scopeOwn, p.UserID, q.Get("user_id"), q.Get("project_id"),
		q.Get("status"), q.Get("from"), q.Get("to"), pg.Limit, pg.Offset, legacyApprover, q.Get("beat_task_id"))
	if err != nil {
		services.Error(w, r, err)
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id, uid, projectID uuid.UUID
		var submissionID, taskID *uuid.UUID
		var uname, projectName, status string
		var taskTitle *string
		var workDate time.Time
		var hours float64
		var description, remarks *string
		var approvedBy *uuid.UUID
		var approvedAt, startedAt, endedAt *time.Time
		var step, breakMinutes int
		var canApprove bool
		if err := rows.Scan(&id, &uid, &uname, &projectID, &projectName, &workDate,
			&hours, &description, &status, &approvedBy, &approvedAt, &remarks, &submissionID, &step,
			&taskID, &taskTitle, &startedAt, &endedAt, &breakMinutes, &canApprove); err != nil {
			services.Error(w, r, err)
			return
		}
		durationMinutes := int(math.Round(hours * 60))
		if startedAt != nil && endedAt != nil {
			durationMinutes = int(math.Round(endedAt.Sub(*startedAt).Minutes())) - breakMinutes
		}
		out = append(out, map[string]any{"id": id, "user_id": uid, "user_name": uname,
			"project_id": projectID, "project_name": projectName, "work_date": workDate,
			"hours": hours, "description": description, "status": status,
			"approved_by": approvedBy, "approved_at": approvedAt, "remarks": remarks,
			"submission_id": submissionID, "workflow_step": step, "can_approve": canApprove,
			"beat_task_id": taskID, "task_title": taskTitle, "started_at": startedAt,
			"ended_at": endedAt, "break_minutes": breakMinutes, "duration_minutes": durationMinutes})
	}
	services.JSON(w, http.StatusOK, map[string]any{"data": out})
}

// PatchEntry edits a draft entry owned by the caller.
func (h *Handler) PatchEntry(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	id := services.IDFromPath(r, "id")
	var req struct {
		Hours        *float64   `json:"hours"`
		Description  *string    `json:"description"`
		StartedAt    *time.Time `json:"started_at"`
		EndedAt      *time.Time `json:"ended_at"`
		BreakMinutes *int       `json:"break_minutes"`
	}
	if err := services.Decode(r, &req); err != nil {
		services.Error(w, r, err)
		return
	}
	var current entryRequest
	var description *string
	if err := h.DB.QueryRow(r.Context(), `SELECT project_id,beat_task_id,work_date::text,hours,description,
		started_at,ended_at,break_minutes FROM timesheets
		WHERE id=$1 AND user_id=$2 AND org_id=$3 AND status='draft'`, id, p.UserID, p.OrgID).
		Scan(&current.ProjectID, &current.BeatTaskID, &current.WorkDate, &current.Hours, &description,
			&current.StartedAt, &current.EndedAt, &current.BreakMinutes); err != nil {
		services.Error(w, r, services.Conflict("entry not found or already submitted"))
		return
	}
	if description != nil {
		current.Description = *description
	}
	if req.Hours != nil {
		current.Hours = *req.Hours
	}
	if req.Description != nil {
		current.Description = *req.Description
	}
	if req.StartedAt != nil {
		current.StartedAt = req.StartedAt
	}
	if req.EndedAt != nil {
		current.EndedAt = req.EndedAt
	}
	if req.BreakMinutes != nil {
		current.BreakMinutes = *req.BreakMinutes
	}
	if err := h.prepareEntry(r, p, &current, id); err != nil {
		services.Error(w, r, err)
		return
	}
	tag, err := h.DB.Exec(r.Context(), `UPDATE timesheets SET work_date=$3,hours=$4,description=$5,
		started_at=$6,ended_at=$7,break_minutes=$8,updated_at=now()
		WHERE id=$1 AND user_id=$2 AND org_id=$9 AND status='draft'`, id, p.UserID, current.WorkDate,
		current.Hours, current.Description, current.StartedAt, current.EndedAt, current.BreakMinutes, p.OrgID)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	if tag.RowsAffected() == 0 {
		services.Error(w, r, services.Conflict("entry not found or already submitted"))
		return
	}
	services.JSON(w, http.StatusOK, map[string]any{"updated": true, "hours": current.Hours, "work_date": current.WorkDate})
}

// DeleteEntry removes a draft entry owned by the caller.
func (h *Handler) DeleteEntry(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	id := services.IDFromPath(r, "id")
	tag, err := h.DB.Exec(r.Context(), `
		DELETE FROM timesheets WHERE id = $1 AND user_id = $2 AND status = 'draft'`,
		id, p.UserID)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	if tag.RowsAffected() == 0 {
		services.Error(w, r, services.Conflict("entry not found or already submitted"))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type weekRequest struct {
	WeekStart string `json:"week_start"` // Monday of the week (YYYY-MM-DD)
}

// SubmitWeek moves the caller's draft entries in the Mon–Sun week to submitted.
func (h *Handler) submitWeekLegacy(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	var req weekRequest
	if err := services.Decode(r, &req); err != nil {
		services.Error(w, r, err)
		return
	}
	week, err := time.Parse("2006-01-02", req.WeekStart)
	if err != nil || week.Weekday() != time.Monday {
		services.Error(w, r, services.BadRequest("week_start must be a Monday in YYYY-MM-DD format"))
		return
	}
	rows, err := h.DB.Query(r.Context(), `SELECT id,project_id,work_date::text,hours,COALESCE(description,'') FROM timesheets
		WHERE user_id=$1 AND org_id=$2 AND status='draft' AND work_date>=$3::date AND work_date<$3::date+7 ORDER BY work_date`, p.UserID, p.OrgID, req.WeekStart)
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
	for rows.Next() {
		var e draftEntry
		if err := rows.Scan(&e.id, &e.projectID, &e.day, &e.hours, &e.desc); err != nil {
			rows.Close()
			services.Error(w, r, err)
			return
		}
		entries = append(entries, e)
	}
	rows.Close()
	if len(entries) == 0 {
		services.Error(w, r, services.Conflict("no draft entries found for that week"))
		return
	}
	for _, e := range entries {
		if err := h.validateEntry(r, p, e.projectID, e.day, e.hours, e.desc, e.id.String()); err != nil {
			services.Error(w, r, err)
			return
		}
	}
	cfg := h.policy(r, p.OrgID)
	if cfg.MinHours > 0 {
		totals, err := h.DB.Query(r.Context(), `SELECT work_date,sum(hours) FROM timesheets
			WHERE user_id=$1 AND org_id=$2 AND status<>'rejected' AND work_date>=$3::date AND work_date<$3::date+7 GROUP BY work_date`, p.UserID, p.OrgID, req.WeekStart)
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
	target := "submitted"
	if !cfg.ApprovalRequired {
		target = "approved"
	}
	var n int64
	err = h.DB.QueryRow(r.Context(), `
		WITH upd AS (
			UPDATE timesheets SET status=$4::entry_status,approved_at=CASE WHEN $4='approved' THEN now() ELSE approved_at END,updated_at=now()
			WHERE user_id=$1 AND org_id=$3 AND status='draft'
			  AND work_date>=$2::date AND work_date<$2::date+7 RETURNING id)
		SELECT count(*) FROM upd`, p.UserID, req.WeekStart, p.OrgID, target).Scan(&n)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	services.JSON(w, http.StatusOK, map[string]any{"submitted": n, "status": target})
}

type decideRequest struct {
	UserID    uuid.UUID `json:"user_id"`
	WeekStart string    `json:"week_start"`
	Action    string    `json:"action"` // approve | reject
	Remarks   string    `json:"remarks"`
}

// decideWeekLegacy is retained for source compatibility with older deployments.
func (h *Handler) decideWeekLegacy(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	var req decideRequest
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
	if req.WeekStart == "" {
		services.Error(w, r, services.BadRequest("week_start is required"))
		return
	}
	status := "approved"
	if req.Action == "reject" {
		status = "rejected"
	}
	var n int64
	err := h.DB.QueryRow(r.Context(), `
		WITH upd AS (
			UPDATE timesheets t SET status = $3::entry_status, approved_by = $4,
			       approved_at = now(), remarks = NULLIF($5, ''), updated_at = now()
			FROM users u
			WHERE t.user_id = u.id AND u.id = $1
			  AND org_in_subtree(u.org_id, $6)
			  AND t.status = 'submitted'
			  AND t.work_date >= $2::date AND t.work_date < $2::date + 7
			RETURNING t.id)
		SELECT count(*) FROM upd`,
		req.UserID, req.WeekStart, status, p.UserID, req.Remarks, p.OrgID).Scan(&n)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	if n == 0 {
		services.Error(w, r, services.Conflict("no submitted entries found for that user and week"))
		return
	}
	services.JSON(w, http.StatusOK, map[string]any{"decided": n, "status": status})
}
