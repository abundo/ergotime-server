package handlers

import (
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/abundo/ergotime-server/internal/database"
	"github.com/abundo/ergotime-server/internal/dto"
	"github.com/abundo/ergotime-server/internal/middleware"
	"github.com/abundo/ergotime-server/internal/models"
	"github.com/labstack/echo/v4"
	"gorm.io/gorm"
)

// ReportsHandler manages time reports and client sync.
type ReportsHandler struct {
	DB *gorm.DB
}

// scopeReportsForUser forces non-admins to only see their own reports.
// Admins may filter by user_id query param; if omitted they see all.
func scopeReportsForUser(c echo.Context, q *gorm.DB) *gorm.DB {
	selfID := middleware.UserIDFromContext(c)
	isAdmin := middleware.IsAdminFromContext(c)

	if uid := c.QueryParam("user_id"); uid != "" {
		id, err := strconv.ParseInt(uid, 10, 64)
		if err != nil {
			return q.Where("1 = 0") // invalid → empty
		}
		if !isAdmin && id != selfID {
			return q.Where("1 = 0")
		}
		return q.Where("user_id = ?", id)
	}
	if !isAdmin {
		return q.Where("user_id = ?", selfID)
	}
	return q
}

func (h *ReportsHandler) List(c echo.Context) error {
	q := h.DB.Model(&models.Report{}).Order("start DESC")
	q = scopeReportsForUser(c, q)

	if pid := c.QueryParam("project_id"); pid != "" {
		id, err := strconv.ParseInt(pid, 10, 64)
		if err != nil {
			return badRequest(c, "invalid project_id")
		}
		q = q.Where("project_id = ? OR _id IN (SELECT report_id FROM report_line WHERE project_id = ?)", id, id)
	}
	if cid := c.QueryParam("customer_id"); cid != "" {
		id, err := strconv.ParseInt(cid, 10, 64)
		if err != nil {
			return badRequest(c, "invalid customer_id")
		}
		q = q.Where(
			"customer_id = ? OR project_id IN (?)",
			id,
			h.DB.Model(&models.Project{}).Select("_id").Where("customer_id = ?", id),
		)
	}
	if c.QueryParam("include_deleted") != "1" && c.QueryParam("include_deleted") != "true" {
		q = q.Where("deleted = ?", false)
	}
	if from := c.QueryParam("from"); from != "" {
		t, err := dto.ParseTime(from)
		if err != nil {
			return badRequest(c, "invalid from datetime")
		}
		q = q.Where("start >= ?", t)
	}
	if to := c.QueryParam("to"); to != "" {
		t, err := dto.ParseTime(to)
		if err != nil {
			return badRequest(c, "invalid to datetime")
		}
		q = q.Where("start <= ?", t)
	}
	if limit := c.QueryParam("limit"); limit != "" {
		n, err := strconv.Atoi(limit)
		if err != nil || n < 1 || n > 10000 {
			return badRequest(c, "invalid limit")
		}
		q = q.Limit(n)
	}
	if offset := c.QueryParam("offset"); offset != "" {
		n, err := strconv.Atoi(offset)
		if err != nil || n < 0 {
			return badRequest(c, "invalid offset")
		}
		q = q.Offset(n)
	}

	var items []models.Report
	if err := q.Find(&items).Error; err != nil {
		return internal(c, "failed to list reports")
	}
	if err := attachLines(h.DB, items); err != nil {
		return internal(c, "failed to load report lines")
	}

	if acceptsLegacy(c) {
		out := make([]dto.LegacyReport, 0, len(items))
		for i := range items {
			out = append(out, dto.LegacyReportFrom(&items[i]))
		}
		return okData(c, out)
	}
	return okData(c, items)
}

func (h *ReportsHandler) Get(c echo.Context) error {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		return badRequest(c, "invalid id")
	}
	var item models.Report
	if err := h.DB.First(&item, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return notFound(c, "report not found")
		}
		return internal(c, "database error")
	}
	if !canAccessReport(c, &item) {
		return notFound(c, "report not found")
	}
	loaded := []models.Report{item}
	if err := attachLines(h.DB, loaded); err != nil {
		return internal(c, "failed to load report lines")
	}
	item = loaded[0]
	if acceptsLegacy(c) {
		return okData(c, dto.LegacyReportFrom(&item))
	}
	return ok(c, item)
}

// Sync returns reports with seq > :seq for desktop client incremental sync.
// Always scoped to the authenticated user (desktop is multiuser per account).
func (h *ReportsHandler) Sync(c echo.Context) error {
	seq, err := strconv.ParseInt(c.Param("seq"), 10, 64)
	if err != nil {
		return badRequest(c, "invalid seq")
	}

	selfID := middleware.UserIDFromContext(c)
	q := h.DB.Model(&models.Report{}).
		Where("seq > ? AND user_id = ?", seq, selfID).
		Order("seq ASC")

	if maxage := c.QueryParam("maxage"); maxage != "" {
		days, err := strconv.Atoi(maxage)
		if err != nil || days < 0 {
			return badRequest(c, "invalid maxage")
		}
		// The cursor is the sequence number. Filtering on modified as well
		// skips a row and the client then moves the cursor past it, so a
		// delete or a correction older than maxage never arrives. A later
		// edit of the stale local copy can put that report back on the invoice.
		_ = days
	}
	if limit := c.QueryParam("limit"); limit != "" {
		n, err := strconv.Atoi(limit)
		if err != nil || n < 1 {
			return badRequest(c, "invalid limit")
		}
		q = q.Limit(n)
	}
	if offset := c.QueryParam("offset"); offset != "" {
		n, err := strconv.Atoi(offset)
		if err != nil || n < 0 {
			return badRequest(c, "invalid offset")
		}
		q = q.Offset(n)
	}

	var items []models.Report
	if err := q.Find(&items).Error; err != nil {
		return internal(c, "failed to sync reports")
	}
	if err := attachLines(h.DB, items); err != nil {
		return internal(c, "failed to load report lines")
	}

	out := make([]dto.LegacyReport, 0, len(items))
	for i := range items {
		out = append(out, dto.LegacyReportFrom(&items[i]))
	}
	return okData(c, out)
}

func (h *ReportsHandler) Create(c echo.Context) error {
	item, err := h.bindReport(c, nil)
	if err != nil {
		return err
	}

	// The row belongs to the signed-in user. A desktop client used to send
	// user_id 1, and an admin account kept it, so the hours never showed
	// on that person's monthly report.
	selfID := middleware.UserIDFromContext(c)
	item.UserID = selfID
	if item.Start.IsZero() {
		return badRequest(c, "start is required")
	}

	// Idempotent create: if client_uuid already exists for this user, return it.
	if item.ClientUUID != nil && *item.ClientUUID != "" {
		var existing models.Report
		err := h.DB.Where("client_uuid = ? AND user_id = ?", *item.ClientUUID, item.UserID).
			First(&existing).Error
		if err == nil {
			loaded := []models.Report{existing}
			_ = attachLines(h.DB, loaded)
			existing = loaded[0]
			return h.respondReport(c, &existing, false)
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return internal(c, "database error")
		}
	}

	seq, err := database.NextReportSeq(h.DB)
	if err != nil {
		return internal(c, "failed to allocate seq")
	}
	item.Seq = seq
	item.Modified = time.Now().UTC()

	err = h.DB.Transaction(func(tx *gorm.DB) error {
		return writeReport(tx, nil, item, true)
	})
	if err != nil {
		if msg, ok := lineError(err); ok {
			return badRequest(c, msg)
		}
		if item.ClientUUID != nil && *item.ClientUUID != "" {
			var existing models.Report
			if err2 := h.DB.Where("client_uuid = ? AND user_id = ?", *item.ClientUUID, item.UserID).
				First(&existing).Error; err2 == nil {
				loaded := []models.Report{existing}
				_ = attachLines(h.DB, loaded)
				existing = loaded[0]
				return h.respondReport(c, &existing, false)
			}
		}
		return internal(c, "failed to create report")
	}

	return h.respondReport(c, item, true)
}

func (h *ReportsHandler) respondReport(c echo.Context, item *models.Report, isNew bool) error {
	if acceptsLegacy(c) || c.Request().Header.Get("Content-Type") == "application/x-www-form-urlencoded" {
		return ok(c, map[string]int64{"_id": item.ID})
	}
	if isNew {
		return created(c, item)
	}
	return ok(c, item)
}

func (h *ReportsHandler) Update(c echo.Context) error {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		return badRequest(c, "invalid id")
	}
	var existing models.Report
	if err := h.DB.First(&existing, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return notFound(c, "report not found")
		}
		return internal(c, "database error")
	}
	if !canAccessReport(c, &existing) {
		return notFound(c, "report not found")
	}
	loaded := []models.Report{existing}
	if err := attachLines(h.DB, loaded); err != nil {
		return internal(c, "failed to load report lines")
	}
	before := loaded[0]
	before.Lines = append([]models.ReportLine(nil), loaded[0].Lines...)

	updated, err := h.bindReport(c, &before)
	if err != nil {
		return err
	}

	// Non-admins cannot reassign ownership
	if !middleware.IsAdminFromContext(c) {
		updated.UserID = existing.UserID
	}
	// A desktop retry sends the sequence it stored. The same body is the
	// lost response, not a second edit. A different body is a conflict:
	// the server row stays as it is.
	if updated.SeenSeq > 0 && updated.SeenSeq != before.Seq {
		if samePushedWork(&before, updated.ProjectID, updated.Start, updated.Stop, updated.Comment, updated.Lines) {
			return h.respondReport(c, &before, false)
		}
		uuid := ""
		if updated.ClientUUID != nil {
			uuid = *updated.ClientUUID
		}
		if !laterMinuteOfSameReport(&before, updated.Start, updated.Stop, uuid) {
			return reportWriteError(c, errSyncConflict, "")
		}
	}
	seq, err := database.NextReportSeq(h.DB)
	if err != nil {
		return internal(c, "failed to allocate seq")
	}
	updated.Seq = seq
	updated.Modified = time.Now().UTC()
	updated.ID = id

	err = h.DB.Transaction(func(tx *gorm.DB) error {
		return writeReport(tx, &before, updated, false)
	})
	if err != nil {
		return reportWriteError(c, err, "")
	}

	if acceptsLegacy(c) || c.Request().Header.Get("Content-Type") == "application/x-www-form-urlencoded" {
		return ok(c, map[string]int64{"id": updated.ID})
	}
	return ok(c, updated)
}

// Delete soft-deletes a report (sets deleted=true) and bumps seq for sync.
func (h *ReportsHandler) Delete(c echo.Context) error {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		return badRequest(c, "invalid id")
	}
	var item models.Report
	if err := h.DB.First(&item, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return notFound(c, "report not found")
		}
		return internal(c, "database error")
	}
	if !canAccessReport(c, &item) {
		return notFound(c, "report not found")
	}
	if err := rejectIfInvoiced(h.DB, &item); err != nil {
		return reportWriteError(c, err, "")
	}

	seq, err := database.NextReportSeq(h.DB)
	if err != nil {
		return internal(c, "failed to allocate seq")
	}
	before := item
	item.Deleted = true
	item.Seq = seq
	item.Modified = time.Now().UTC()

	if err := h.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Save(&item).Error; err != nil {
			return err
		}
		return rebaseDayShares(tx, &before, nil)
	}); err != nil {
		return reportWriteError(c, err, "")
	}
	return ok(c, item)
}

func reportWriteError(c echo.Context, err error, prefix string) error {
	if msg, ok := lineError(err); ok {
		status := http.StatusBadRequest
		if errors.Is(err, errSyncConflict) {
			status = http.StatusConflict
		}
		return fail(c, status, prefix+msg)
	}
	return internal(c, "failed to save report")
}

// BatchPushRequest is the body for POST /api/reports/batch (desktop client).
// Ops are applied in order: deletes, then creates, then updates.
type BatchPushRequest struct {
	Deletes []int64           `json:"deletes"`
	Creates []BatchCreateItem `json:"creates"`
	Updates []BatchUpdateItem `json:"updates"`
}

// BatchCreateItem is one new report in a batch push.
type BatchCreateItem struct {
	ClientUUID string              `json:"client_uuid"`
	ProjectID  int64               `json:"project_id"`
	Start      string              `json:"start"`
	Stop       string              `json:"stop"`
	Comment    string              `json:"comment"`
	Lines      []models.ReportLine `json:"lines"`
	UserID     int64               `json:"user_id"`
}

// BatchUpdateItem is one existing report update in a batch push.
type BatchUpdateItem struct {
	ID         int64               `json:"id"`
	ProjectID  int64               `json:"project_id"`
	Start      string              `json:"start"`
	Stop       string              `json:"stop"`
	Comment    string              `json:"comment"`
	Lines      []models.ReportLine `json:"lines"`
	ClientUUID string              `json:"client_uuid"`
	// Seq is the server sequence the client last stored. When it does not
	// match, the server report changed and this update is refused.
	Seq int64 `json:"seq"`
}

// BatchPushResponse returns server state after each op.
type BatchPushResponse struct {
	Deleted []BatchDeletedItem `json:"deleted"`
	Created []models.Report    `json:"created"`
	Updated []models.Report    `json:"updated"`
}

// BatchDeletedItem confirms a soft-delete.
type BatchDeletedItem struct {
	ID  int64 `json:"id"`
	Seq int64 `json:"seq"`
}

// Batch applies deletes, creates, and updates in one transaction.
// Create is idempotent on client_uuid. Any failure rolls the whole request
// back, so a later invalid report cannot leave an earlier create on the server.
func (h *ReportsHandler) Batch(c echo.Context) error {
	var req BatchPushRequest
	if err := c.Bind(&req); err != nil {
		return badRequest(c, "invalid request body")
	}

	selfID := middleware.UserIDFromContext(c)
	var out BatchPushResponse
	err := h.DB.Transaction(func(tx *gorm.DB) error {
		var err error
		out, err = applyBatch(c, tx, selfID, req)
		return err
	})
	if err != nil {
		var he *batchHTTPError
		if errors.As(err, &he) {
			return fail(c, he.status, he.msg)
		}
		return reportWriteError(c, err, "")
	}
	return ok(c, out)
}

type batchHTTPError struct {
	status int
	msg    string
}

func (e *batchHTTPError) Error() string { return e.msg }

func applyBatch(c echo.Context, tx *gorm.DB, selfID int64, req BatchPushRequest) (BatchPushResponse, error) {
	out := BatchPushResponse{
		Deleted: make([]BatchDeletedItem, 0, len(req.Deletes)),
		Created: make([]models.Report, 0, len(req.Creates)),
		Updated: make([]models.Report, 0, len(req.Updates)),
	}

	for _, id := range req.Deletes {
		if id <= 0 {
			continue
		}
		var item models.Report
		if err := tx.First(&item, id).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				out.Deleted = append(out.Deleted, BatchDeletedItem{ID: id, Seq: 0})
				continue
			}
			return out, err
		}
		if !canAccessReport(c, &item) {
			return out, &batchHTTPError{status: http.StatusNotFound, msg: fmt.Sprintf("report %d not found", id)}
		}
		if item.Deleted {
			out.Deleted = append(out.Deleted, BatchDeletedItem{ID: item.ID, Seq: item.Seq})
			continue
		}
		if err := rejectIfInvoiced(tx, &item); err != nil {
			return out, err
		}
		seq, err := database.NextReportSeq(tx)
		if err != nil {
			return out, err
		}
		before := item
		item.Deleted = true
		item.Seq = seq
		item.Modified = time.Now().UTC()
		if err := tx.Save(&item).Error; err != nil {
			return out, err
		}
		if err := rebaseDayShares(tx, &before, nil); err != nil {
			return out, err
		}
		out.Deleted = append(out.Deleted, BatchDeletedItem{ID: item.ID, Seq: item.Seq})
	}

	for _, in := range req.Creates {
		item := &models.Report{
			ProjectID: in.ProjectID,
			Comment:   in.Comment,
			// Desktop sync files time for the signed-in user. An admin
			// client used to send user_id 1, and the server kept it, so
			// the row never appeared on that person's monthly report.
			UserID:   selfID,
			Lines:    in.Lines,
			LinesSet: in.Lines != nil,
		}
		start, err := dto.ParseTime(in.Start)
		if err != nil || start.IsZero() {
			return out, &batchHTTPError{status: http.StatusBadRequest, msg: "create: invalid start time"}
		}
		item.Start = start
		if strings.TrimSpace(in.Stop) != "" {
			stop, err := dto.ParseTime(in.Stop)
			if err != nil {
				return out, &batchHTTPError{status: http.StatusBadRequest, msg: "create: invalid stop time"}
			}
			item.Stop = &stop
		}
		if cu := strings.TrimSpace(in.ClientUUID); cu != "" {
			item.ClientUUID = &cu
			var existing models.Report
			err := tx.Where("client_uuid = ? AND user_id = ?", cu, item.UserID).First(&existing).Error
			if err == nil {
				loaded := []models.Report{existing}
				_ = attachLines(tx, loaded)
				out.Created = append(out.Created, loaded[0])
				continue
			}
			if !errors.Is(err, gorm.ErrRecordNotFound) {
				return out, err
			}
		}
		seq, err := database.NextReportSeq(tx)
		if err != nil {
			return out, err
		}
		item.Seq = seq
		item.Modified = time.Now().UTC()
		if err := writeReport(tx, nil, item, true); err != nil {
			if item.ClientUUID != nil {
				var existing models.Report
				if err2 := tx.Where("client_uuid = ? AND user_id = ?", *item.ClientUUID, item.UserID).
					First(&existing).Error; err2 == nil {
					loaded := []models.Report{existing}
					_ = attachLines(tx, loaded)
					out.Created = append(out.Created, loaded[0])
					continue
				}
			}
			if msg, ok := lineError(err); ok {
				return out, &batchHTTPError{status: http.StatusBadRequest, msg: "create: " + msg}
			}
			return out, err
		}
		out.Created = append(out.Created, *item)
	}

	for _, in := range req.Updates {
		if in.ID <= 0 {
			return out, &batchHTTPError{status: http.StatusBadRequest, msg: "update: id is required"}
		}
		var existing models.Report
		if err := tx.First(&existing, in.ID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return out, &batchHTTPError{status: http.StatusNotFound, msg: fmt.Sprintf("report %d not found", in.ID)}
			}
			return out, err
		}
		if !canAccessReport(c, &existing) {
			return out, &batchHTTPError{status: http.StatusNotFound, msg: fmt.Sprintf("report %d not found", in.ID)}
		}
		loaded := []models.Report{existing}
		if err := attachLines(tx, loaded); err != nil {
			return out, err
		}
		before := loaded[0]
		before.Lines = append([]models.ReportLine(nil), loaded[0].Lines...)
		updated := before
		updated.Lines = append([]models.ReportLine(nil), before.Lines...)
		if in.ProjectID > 0 {
			updated.ProjectID = in.ProjectID
		}
		if in.Lines != nil {
			updated.Lines = in.Lines
			updated.LinesSet = true
		}
		if in.Start != "" {
			t, err := dto.ParseTime(in.Start)
			if err != nil {
				return out, &batchHTTPError{status: http.StatusBadRequest, msg: "update: invalid start time"}
			}
			updated.Start = t
		}
		if in.Stop == "" {
			updated.Stop = nil
		} else {
			t, err := dto.ParseTime(in.Stop)
			if err != nil {
				return out, &batchHTTPError{status: http.StatusBadRequest, msg: "update: invalid stop time"}
			}
			updated.Stop = &t
		}
		updated.Comment = in.Comment
		if cu := strings.TrimSpace(in.ClientUUID); cu != "" {
			updated.ClientUUID = &cu
		}
		if in.Seq > 0 && in.Seq != before.Seq {
			if samePushedWork(&before, updated.ProjectID, updated.Start, updated.Stop, updated.Comment, updated.Lines) {
				out.Updated = append(out.Updated, before)
				continue
			}
			if !laterMinuteOfSameReport(&before, updated.Start, updated.Stop, in.ClientUUID) {
				return out, errSyncConflict
			}
		}
		seq, err := database.NextReportSeq(tx)
		if err != nil {
			return out, err
		}
		updated.Seq = seq
		updated.Modified = time.Now().UTC()
		if err := writeReport(tx, &before, &updated, false); err != nil {
			if msg, ok := lineError(err); ok {
				status := http.StatusBadRequest
				if errors.Is(err, errSyncConflict) {
					status = http.StatusConflict
				}
				return out, &batchHTTPError{status: status, msg: "update: " + msg}
			}
			return out, err
		}
		out.Updated = append(out.Updated, updated)
	}
	return out, nil
}

// scopedUserID is the signed-in user, or an admin's requested user.
// Monthly reports, PDFs, and invoice marks all use it so they describe the same hours.
func scopedUserID(c echo.Context, requested int64) (int64, error) {
	selfID := middleware.UserIDFromContext(c)
	if requested <= 0 || requested == selfID {
		return selfID, nil
	}
	if !middleware.IsAdminFromContext(c) {
		// A real error, not a response already written. Callers return it,
		// and Echo writes the 403 once. Writing here returned nil and the
		// handler continued with user id 0.
		return 0, echo.NewHTTPError(http.StatusForbidden, "cannot view other users' reports")
	}
	return requested, nil
}

// Monthly returns aggregated monthly report data for the SPA.
func (h *ReportsHandler) Monthly(c echo.Context) error {
	selfID := middleware.UserIDFromContext(c)
	isAdmin := middleware.IsAdminFromContext(c)

	userID, _ := strconv.ParseInt(c.QueryParam("user_id"), 10, 64)
	if userID == 0 {
		userID = selfID
	} else if !isAdmin && userID != selfID {
		return forbidden(c, "cannot view other users' reports")
	}

	customerID, _ := strconv.ParseInt(c.QueryParam("customer_id"), 10, 64)
	projectID, _ := strconv.ParseInt(c.QueryParam("project_id"), 10, 64)
	loc, err := viewerLocation(h.DB, c)
	if err != nil {
		return badRequest(c, err.Error())
	}
	monthStr, start, end, err := parseMonthParam(c.QueryParam("month"), loc)
	if err != nil {
		return badRequest(c, err.Error())
	}

	q := h.DB.Where(
		"user_id = ? AND deleted = ? AND stop IS NOT NULL AND start >= ? AND start < ?",
		userID, false, start, end,
	)
	if customerID > 0 {
		q = q.Where(
			`(customer_id = ? OR project_id IN (SELECT _id FROM project WHERE customer_id = ?))`,
			customerID, customerID,
		)
	}
	if projectID > 0 {
		q = q.Where(
			`(project_id = ? OR _id IN (SELECT report_id FROM report_line WHERE project_id = ?))`,
			projectID, projectID,
		)
	}
	var reports []models.Report
	if err := q.Order("start ASC").Find(&reports).Error; err != nil {
		return internal(c, "failed to load reports")
	}
	if err := attachLines(h.DB, reports); err != nil {
		return internal(c, "failed to load report lines")
	}

	projectsByID, err := loadReportProjects(h.DB, reports)
	if err != nil {
		return internal(c, "failed to load projects")
	}
	customersByID, err := loadReportCustomers(h.DB, reports, projectsByID)
	if err != nil {
		return internal(c, "failed to load customers")
	}

	catalog, err := loadCustomerProjects(h.DB, customerIDsInReports(reports, projectsByID, customerID))
	if err != nil {
		return internal(c, "failed to load projects")
	}

	shareUsers := distinctIDs(reports, func(r models.Report) int64 { return r.UserID })
	shareCustomers := distinctIDs(reports, func(r models.Report) int64 { return r.CustomerID })
	shares, err := loadDayShares(h.DB, shareUsers, shareCustomers)
	if err != nil {
		return internal(c, "failed to load billing splits")
	}

	customers, grandTotal := buildMonthlyCustomers(reports, projectsByID, customersByID, catalog, customerID, projectID, loc, shares)
	resp := dto.MonthlyReportResponse{
		Month:      monthStr,
		UserID:     userID,
		CustomerID: customerID,
		ProjectID:  projectID,
		TotalHours: grandTotal.Hours(),
		TotalHM:    formatHM(grandTotal),
		Customers:  customers,
	}
	return ok(c, resp)
}

func loadReportProjects(db *gorm.DB, reports []models.Report) (map[int64]models.Project, error) {
	ids := map[int64]struct{}{}
	for _, r := range reports {
		if r.ProjectID > 0 {
			ids[r.ProjectID] = struct{}{}
		}
		for _, ln := range r.Lines {
			if ln.ProjectID > 0 {
				ids[ln.ProjectID] = struct{}{}
			}
		}
	}
	out := map[int64]models.Project{}
	if len(ids) == 0 {
		return out, nil
	}
	list := make([]int64, 0, len(ids))
	for id := range ids {
		list = append(list, id)
	}
	var projects []models.Project
	if err := db.Where("_id IN ?", list).Find(&projects).Error; err != nil {
		return nil, err
	}
	for _, p := range projects {
		out[p.ID] = p
	}
	return out, nil
}

func customerIDsInReports(reports []models.Report, projectsByID map[int64]models.Project, filterCustomerID int64) []int64 {
	if filterCustomerID > 0 {
		return []int64{filterCustomerID}
	}
	seen := map[int64]bool{}
	var ids []int64
	for _, r := range reports {
		id := reportCustomerID(r, projectsByID)
		if id <= 0 || seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}
	return ids
}

// loadCustomerProjects loads every project of the customers in a monthly report,
// including active projects that have no time in the month.
func loadCustomerProjects(db *gorm.DB, customerIDs []int64) ([]models.Project, error) {
	if len(customerIDs) == 0 {
		return nil, nil
	}
	var projects []models.Project
	if err := db.Where("customer_id IN ?", customerIDs).Find(&projects).Error; err != nil {
		return nil, err
	}
	return projects, nil
}

func loadReportCustomers(db *gorm.DB, reports []models.Report, projectsByID map[int64]models.Project) (map[int64]models.Customer, error) {
	ids := map[int64]struct{}{}
	for _, r := range reports {
		if id := reportCustomerID(r, projectsByID); id > 0 {
			ids[id] = struct{}{}
		}
	}
	out := map[int64]models.Customer{}
	if len(ids) == 0 {
		return out, nil
	}
	list := make([]int64, 0, len(ids))
	for id := range ids {
		list = append(list, id)
	}
	var customers []models.Customer
	if err := db.Where("_id IN ?", list).Find(&customers).Error; err != nil {
		return nil, err
	}
	for _, cu := range customers {
		out[cu.ID] = cu
	}
	return out, nil
}

func reportCustomerID(r models.Report, projectsByID map[int64]models.Project) int64 {
	if r.CustomerID > 0 {
		return r.CustomerID
	}
	pid, shared := models.AttributedProject(r)
	if !shared {
		if p, ok := projectsByID[pid]; ok && p.CustomerID > 0 {
			return p.CustomerID
		}
	}
	if len(r.Lines) > 0 {
		if p, ok := projectsByID[r.Lines[0].ProjectID]; ok && p.CustomerID > 0 {
			return p.CustomerID
		}
	}
	if p, ok := projectsByID[r.ProjectID]; ok {
		return p.CustomerID
	}
	return 0
}

// buildMonthlyCustomers groups a month the same way as the timesheet PDF:
// one customer, then each day, and on each interval the project followed by
// that project's comment. Several projects stay on the one interval.
// filterCustomerID drops other customers when the request named one.
// catalog is every project of those customers. The summary lists each active
// one, including projects with no time in the month.
// filterProjectID limits that summary to one project when the request named one.
func buildMonthlyCustomers(
	reports []models.Report,
	projectsByID map[int64]models.Project,
	customersByID map[int64]models.Customer,
	catalog []models.Project,
	filterCustomerID int64,
	filterProjectID int64,
	loc *time.Location,
	shares dayShares,
) ([]dto.MonthlyCustomer, time.Duration) {
	for _, p := range catalog {
		if _, ok := projectsByID[p.ID]; !ok {
			projectsByID[p.ID] = p
		}
	}
	byCust := map[int64][]models.Report{}
	var custIDs []int64
	seen := map[int64]bool{}
	for _, r := range reports {
		cid := reportCustomerID(r, projectsByID)
		if filterCustomerID > 0 && cid != filterCustomerID {
			continue
		}
		if !seen[cid] {
			seen[cid] = true
			custIDs = append(custIDs, cid)
		}
		byCust[cid] = append(byCust[cid], r)
	}

	sort.Slice(custIDs, func(i, j int) bool {
		ni, nj := customerSortName(custIDs[i], customersByID), customerSortName(custIDs[j], customersByID)
		if ni == nj {
			return custIDs[i] < custIDs[j]
		}
		return ni < nj
	})

	names := map[int64]string{}
	for id, p := range projectsByID {
		names[id] = p.Name
	}

	out := make([]dto.MonthlyCustomer, 0, len(custIDs))
	var grand time.Duration
	for _, cid := range custIDs {
		reps := byCust[cid]
		days, total := groupReportsByDay(reps, names, loc)
		if len(days) == 0 {
			continue
		}
		cu := customersByID[cid]
		mc := dto.MonthlyCustomer{
			CustomerID:  cid,
			Name:        strings.TrimSpace(cu.Name),
			Description: cu.Description,
			TotalHours:  total.Hours(),
			TotalHM:     formatHM(total),
			Invoiced:    allReportsInvoiced(reps),
			Days:        monthlyDays(days, reportsByLocalDate(reps, loc), projectsByID, cid, shares),
			Projects:    monthlyProjectSummaries(reps, projectsByID, projectsForCustomer(catalog, cid, filterProjectID), loc, shares),
		}
		if mc.Name == "" {
			if cid > 0 {
				mc.Name = fmt.Sprintf("Customer #%d", cid)
			} else {
				mc.Name = "Unknown customer"
			}
		}
		grand += total
		out = append(out, mc)
	}
	return out, grand
}

func customerSortName(id int64, customersByID map[int64]models.Customer) string {
	if cu, ok := customersByID[id]; ok {
		if name := strings.ToLower(strings.TrimSpace(cu.Name)); name != "" {
			return name
		}
	}
	return fmt.Sprintf("customer #%d", id)
}

func reportsByLocalDate(reports []models.Report, loc *time.Location) map[string][]models.Report {
	if loc == nil {
		loc = time.UTC
	}
	out := map[string][]models.Report{}
	for _, r := range reports {
		if r.Stop == nil || r.Stop.Sub(r.Start) < 0 {
			continue
		}
		dateStr := r.Start.In(loc).Format("2006-01-02")
		out[dateStr] = append(out[dateStr], r)
	}
	return out
}

func monthlyDays(days []timesheetDay, byDate map[string][]models.Report, projectsByID map[int64]models.Project, customerID int64, shares dayShares) []dto.MonthlyDay {
	out := make([]dto.MonthlyDay, 0, len(days))
	for _, day := range days {
		dayReports := byDate[day.Date]
		var userID int64
		if len(dayReports) > 0 {
			userID = dayReports[0].UserID
		}
		billing := dayBilling(dayReports, shares[dayShareKey(userID, customerID, day.Date)])
		md := dto.MonthlyDay{
			Date:       day.Date,
			TotalHours: day.Total.Hours(),
			TotalHM:    formatHM(day.Total),
			Entries:    make([]dto.MonthlyEntry, 0, len(day.Entries)),
			Projects:   dayProjectRows(dayReports, projectsByID, billing),
		}
		// One project order for the day, first appearance across the reports.
		// Each report then lists that whole set. Comments stay on the report
		// that wrote them; a project the report did not name has an empty comment.
		dayProjects := projectsInDayOrder(day.Entries)
		seenProject := map[int64]bool{}
		for _, e := range day.Entries {
			notes := notesForDayProjects(e.Notes, dayProjects, billing, seenProject)
			if len(notes) == 0 {
				notes = []dto.MonthlyNote{{}}
			}
			md.Entries = append(md.Entries, dto.MonthlyEntry{
				ID:        e.ID,
				ProjectID: e.ProjectID,
				Start:     e.Start,
				Stop:      e.Stop,
				StartAt:   e.StartAt.Format(time.RFC3339),
				StopAt:    e.StopAt.Format(time.RFC3339),
				Hours:     e.Duration.Hours(),
				HM:        e.Length,
				Notes:     notes,
			})
		}
		out = append(out, md)
	}
	return out
}

// projectsInDayOrder is the projects named on this day, in the order they
// first appear. Reports are already in start-time order.
func projectsInDayOrder(entries []timesheetDayEntry) []timesheetNote {
	var order []timesheetNote
	seen := map[int64]bool{}
	for _, e := range entries {
		for _, n := range e.Notes {
			if n.ProjectID <= 0 || seen[n.ProjectID] {
				continue
			}
			seen[n.ProjectID] = true
			order = append(order, timesheetNote{ProjectID: n.ProjectID, Project: n.Project})
		}
	}
	return order
}

// notesForDayProjects lists every project named that day on this report.
// own holds the comments written on this report. A project this report did
// not name is listed with an empty comment and no length. Length is the
// day's share, written once, on the first report that actually names the project.
func notesForDayProjects(own []timesheetNote, dayProjects []timesheetNote, billing map[int64]int64, seenProject map[int64]bool) []dto.MonthlyNote {
	byID := map[int64][]timesheetNote{}
	var unnamed []timesheetNote
	for _, n := range own {
		if n.ProjectID <= 0 {
			unnamed = append(unnamed, n)
			continue
		}
		byID[n.ProjectID] = append(byID[n.ProjectID], n)
	}
	notes := make([]dto.MonthlyNote, 0, len(dayProjects)+len(unnamed))
	for _, p := range dayProjects {
		rows := byID[p.ProjectID]
		namedHere := len(rows) > 0
		if !namedHere {
			rows = []timesheetNote{{ProjectID: p.ProjectID, Project: p.Project}}
		}
		for _, n := range rows {
			project := n.Project
			if project == "" {
				project = p.Project
			}
			note := dto.MonthlyNote{
				ProjectID: n.ProjectID,
				Project:   project,
				Comment:   n.Comment,
				Owned:     namedHere,
				Position:  n.Position,
			}
			if namedHere && !seenProject[n.ProjectID] {
				seenProject[n.ProjectID] = true
				note.LengthHM = formatHM(time.Duration(billing[n.ProjectID]) * time.Second)
			}
			notes = append(notes, note)
		}
	}
	for _, n := range unnamed {
		notes = append(notes, dto.MonthlyNote{Project: n.Project, Comment: n.Comment})
	}
	return notes
}

// dayProjectRows is every project named that day, with its share of the day's time.
func dayProjectRows(reports []models.Report, projectsByID map[int64]models.Project, billing map[int64]int64) []dto.MonthlyProject {
	ids := map[int64]bool{}
	for id := range billing {
		if id > 0 {
			ids[id] = true
		}
	}
	for id := range projectsNamedOnReports(reports) {
		ids[id] = true
	}
	out := make([]dto.MonthlyProject, 0, len(ids))
	for id := range ids {
		sec := billing[id]
		row := dto.MonthlyProject{
			ProjectID:  id,
			Name:       fmt.Sprintf("Project #%d", id),
			Unit:       "hours",
			TotalHours: time.Duration(sec).Seconds() / 3600,
			TotalHM:    formatHM(time.Duration(sec) * time.Second),
		}
		if p, ok := projectsByID[id]; ok {
			if name := strings.TrimSpace(p.Name); name != "" {
				row.Name = name
			}
			if unit := strings.TrimSpace(p.Unit); unit != "" {
				row.Unit = unit
			}
			row.CostCenter = p.CostCenter
		}
		out = append(out, row)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name == out[j].Name {
			return out[i].ProjectID < out[j].ProjectID
		}
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	return out
}

func projectsForCustomer(catalog []models.Project, customerID, filterProjectID int64) []models.Project {
	out := make([]models.Project, 0, len(catalog))
	for _, p := range catalog {
		if p.CustomerID != customerID {
			continue
		}
		if filterProjectID > 0 && p.ID != filterProjectID {
			continue
		}
		out = append(out, p)
	}
	return out
}

func allReportsInvoiced(reports []models.Report) bool {
	if len(reports) == 0 {
		return false
	}
	for _, r := range reports {
		if !r.Invoiced {
			return false
		}
	}
	return true
}

// projectSummariesForCustomer is the summary table shared by the monthly report
// and the timesheet PDF. An interval is billed on its own project until time
// is moved; a move stores the split and leaves the interval itself unchanged.
// Every active project is listed, with zero time when it has none. An inactive
// project is listed only when it has time.
func projectSummariesForCustomer(reports []models.Report, projectsByID map[int64]models.Project, catalog []models.Project, loc *time.Location, shares dayShares) []timesheetProjectSummary {
	sums := summarizeReportsByProject(reports, projectsByID, loc, shares)
	out := make([]timesheetProjectSummary, 0, len(sums)+len(catalog))
	seen := map[int64]bool{}
	for _, s := range sums {
		if s.ProjectID == 0 {
			continue
		}
		out = append(out, s)
		seen[s.ProjectID] = true
	}
	for _, p := range catalog {
		if !p.Active || seen[p.ID] {
			continue
		}
		unit := strings.TrimSpace(p.Unit)
		if unit == "" {
			unit = "hours"
		}
		name := strings.TrimSpace(p.Name)
		if name == "" {
			name = fmt.Sprintf("Project #%d", p.ID)
		}
		out = append(out, timesheetProjectSummary{
			ProjectID: p.ID,
			Name:      name,
			Unit:      unit,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		ni, nj := strings.ToLower(out[i].Name), strings.ToLower(out[j].Name)
		if ni == nj {
			return out[i].ProjectID < out[j].ProjectID
		}
		return ni < nj
	})
	return out
}

// monthlyProjectSummaries is the customer's "Summary by project".
func monthlyProjectSummaries(reports []models.Report, projectsByID map[int64]models.Project, catalog []models.Project, loc *time.Location, shares dayShares) []dto.MonthlyProject {
	lookup := make(map[int64]models.Project, len(projectsByID)+len(catalog))
	for id, p := range projectsByID {
		lookup[id] = p
	}
	for _, p := range catalog {
		lookup[p.ID] = p
	}
	sums := projectSummariesForCustomer(reports, projectsByID, catalog, loc, shares)
	out := make([]dto.MonthlyProject, 0, len(sums))
	for _, s := range sums {
		row := dto.MonthlyProject{
			ProjectID:  s.ProjectID,
			Name:       s.Name,
			Unit:       s.Unit,
			TotalHours: s.Duration.Hours(),
			TotalHM:    formatHM(s.Duration),
		}
		if p, ok := lookup[s.ProjectID]; ok {
			row.CostCenter = p.CostCenter
		}
		out = append(out, row)
	}
	return out
}

func formatHM(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	totalMin := int(d.Minutes())
	h := totalMin / 60
	m := totalMin % 60
	return fmt.Sprintf("%02d:%02d", h, m)
}

// decimalHourHundredths is reported time rounded to 0.01 hour from whole
// minutes, the same minutes formatHM prints. 90 minutes is 150 (1.50).
// 20 minutes is 33 (0.33) and 40 minutes is 67 (0.67), which add to 1.00.
func decimalHourHundredths(d time.Duration) int64 {
	if d < 0 {
		d = 0
	}
	minutes := int64(d / time.Minute)
	return (minutes*100 + 30) / 60
}

func formatHundredths(h int64) string {
	if h < 0 {
		h = 0
	}
	return fmt.Sprintf("%d.%02d", h/100, h%100)
}

// formatDecimalHours is reported time in hours with two decimals, the quantity
// an invoice multiplies by the hourly cost. 90 minutes is 1.50.
func formatDecimalHours(d time.Duration) string {
	return formatHundredths(decimalHourHundredths(d))
}

// reconcileHourHundredths makes the project figures add up to the rounded
// total. The last row absorbs the hundredths that per-row rounding gained or lost.
func reconcileHourHundredths(parts []int64, total time.Duration) []int64 {
	if len(parts) == 0 {
		return parts
	}
	out := append([]int64(nil), parts...)
	var sum int64
	for _, h := range out {
		sum += h
	}
	out[len(out)-1] += decimalHourHundredths(total) - sum
	if out[len(out)-1] < 0 {
		out[len(out)-1] = 0
	}
	return out
}

func canAccessReport(c echo.Context, r *models.Report) bool {
	if middleware.IsAdminFromContext(c) {
		return true
	}
	return r.UserID == middleware.UserIDFromContext(c)
}

func (h *ReportsHandler) projectExists(projectID int64) bool {
	var n int64
	if err := h.DB.Model(&models.Project{}).Where("_id = ?", projectID).Count(&n).Error; err != nil {
		return false
	}
	return n > 0
}

// bindReport parses JSON or form body into a report model.
func (h *ReportsHandler) bindReport(c echo.Context, base *models.Report) (*models.Report, error) {
	item := &models.Report{}
	if base != nil {
		*item = *base
	}

	ct := c.Request().Header.Get(echo.HeaderContentType)
	if strings.Contains(ct, "application/json") {
		var raw map[string]any
		if err := c.Bind(&raw); err != nil {
			return nil, badRequest(c, "invalid request body")
		}

		if v, ok := asInt64(raw["user_id"]); ok {
			item.UserID = v
		}
		if v, ok := asInt64(raw["project_id"]); ok {
			item.ProjectID = v
		}
		if s, ok := raw["start"].(string); ok && s != "" {
			t, err := dto.ParseTime(s)
			if err != nil {
				return nil, badRequest(c, "invalid start time")
			}
			item.Start = t
		}
		if s, ok := raw["stop"].(string); ok {
			if s == "" {
				item.Stop = nil
			} else {
				t, err := dto.ParseTime(s)
				if err != nil {
					return nil, badRequest(c, "invalid stop time")
				}
				item.Stop = &t
			}
		}
		if s, ok := raw["comment"].(string); ok {
			item.Comment = s
		} else if s, ok := raw["commment"].(string); ok { // legacy typo
			item.Comment = s
		}
		if rawLines, ok := raw["lines"].([]any); ok {
			item.LinesSet = true
			item.Lines = nil
			for _, rawLn := range rawLines {
				m, ok := rawLn.(map[string]any)
				if !ok {
					continue
				}
				pid, _ := asInt64(m["project_id"])
				comment, _ := m["comment"].(string)
				item.Lines = append(item.Lines, models.ReportLine{
					ProjectID: pid,
					Comment:   comment,
				})
			}
		}
		if v, ok := asBool(raw["deleted"]); ok {
			item.Deleted = v
		}
		if s, ok := raw["client_uuid"].(string); ok {
			s = strings.TrimSpace(s)
			if s != "" {
				item.ClientUUID = &s
			}
		}
		if v, ok := asInt64(raw["seq"]); ok {
			item.SeenSeq = v
		}
		return item, nil
	}

	// form-urlencoded
	if err := c.Request().ParseForm(); err != nil {
		return nil, badRequest(c, "invalid form body")
	}
	form := c.Request().PostForm
	if v := form.Get("user_id"); v != "" {
		id, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return nil, badRequest(c, "invalid user_id")
		}
		item.UserID = id
	}
	if v := form.Get("project_id"); v != "" {
		id, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return nil, badRequest(c, "invalid project_id")
		}
		item.ProjectID = id
	}
	if v := form.Get("start"); v != "" {
		t, err := dto.ParseTime(v)
		if err != nil {
			return nil, badRequest(c, "invalid start time")
		}
		item.Start = t
	}
	if v := form.Get("stop"); v != "" {
		t, err := dto.ParseTime(v)
		if err != nil {
			return nil, badRequest(c, "invalid stop time")
		}
		item.Stop = &t
	}
	if v, ok := form["comment"]; ok {
		item.Comment = v[0]
	} else if v, ok := form["commment"]; ok {
		item.Comment = v[0]
	}
	if v := form.Get("deleted"); v != "" {
		item.Deleted = v == "1" || strings.EqualFold(v, "true")
	}
	if v := strings.TrimSpace(form.Get("client_uuid")); v != "" {
		item.ClientUUID = &v
	}
	if v := form.Get("_id"); v != "" && item.ID == 0 {
		id, err := strconv.ParseInt(v, 10, 64)
		if err == nil {
			item.ID = id
		}
	}
	return item, nil
}

func asInt64(v any) (int64, bool) {
	switch t := v.(type) {
	case float64:
		return int64(t), true
	case int64:
		return t, true
	case int:
		return int64(t), true
	case string:
		n, err := strconv.ParseInt(t, 10, 64)
		return n, err == nil
	default:
		return 0, false
	}
}

func asBool(v any) (bool, bool) {
	switch t := v.(type) {
	case bool:
		return t, true
	case float64:
		return t != 0, true
	case string:
		return t == "1" || strings.EqualFold(t, "true"), true
	default:
		return false, false
	}
}
