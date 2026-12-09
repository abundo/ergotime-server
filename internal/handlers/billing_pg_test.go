package handlers

import (
	"bytes"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/abundo/ergotime-server/internal/dto"
	"github.com/abundo/ergotime-server/internal/models"
)

func createBody(project int64, start, stop, comment, uuid string) map[string]any {
	body := map[string]any{
		"project_id": project,
		"start":      start,
		"stop":       stop,
		"comment":    comment,
		"lines": []map[string]any{
			{"project_id": project, "comment": comment},
		},
	}
	if uuid != "" {
		body["client_uuid"] = uuid
	}
	return body
}

func postCreate(t *testing.T, h *ReportsHandler, user int64, admin bool, body map[string]any) models.Report {
	t.Helper()
	rec := callAs(t, user, admin, http.MethodPost, "/api/reports", body, "", "", h.Create)
	mustStatus(t, rec, http.StatusCreated)
	var got models.Report
	decodeJSON(t, rec, &got)
	return got
}

func TestPG_CreateBelongsToTheSignedInUser(t *testing.T) {
	fx, reports, _ := requirePG(t)
	body := createBody(fx.projA, "2026-06-02T08:00:00Z", "2026-06-02T09:00:00Z", "desk", "uuid-1")
	body["user_id"] = fx.other
	got := postCreate(t, reports, fx.admin, true, body)
	if got.UserID != fx.admin {
		t.Fatalf("user_id %d, want the signed-in admin %d", got.UserID, fx.admin)
	}
}

func TestPG_BatchRollsBackWhenALaterReportOverlaps(t *testing.T) {
	fx, reports, _ := requirePG(t)
	rec := callAs(t, fx.user, false, http.MethodPost, "/api/reports/batch", BatchPushRequest{
		Creates: []BatchCreateItem{
			{ClientUUID: "ok", ProjectID: fx.projA, Start: "2026-06-02T08:00:00Z", Stop: "2026-06-02T09:00:00Z", Comment: "first"},
			{ClientUUID: "bad", ProjectID: fx.projA, Start: "2026-06-02T08:30:00Z", Stop: "2026-06-02T09:30:00Z", Comment: "overlap"},
		},
	}, "", "", reports.Batch)
	mustStatus(t, rec, http.StatusBadRequest)
	if msg := errorMessage(t, rec); !strings.Contains(msg, "overlap") {
		t.Fatalf("message %q", msg)
	}
	if n := reportCount(t); n != 0 {
		t.Fatalf("rolled-back batch left %d reports", n)
	}
}

func TestPG_AdjacentReportsAndAnOpenReportAreAllowed(t *testing.T) {
	fx, reports, _ := requirePG(t)
	postCreate(t, reports, fx.user, false, createBody(fx.projA, "2026-06-02T08:00:00Z", "2026-06-02T09:00:00Z", "one", "a"))
	postCreate(t, reports, fx.user, false, createBody(fx.projA, "2026-06-02T09:00:00Z", "2026-06-02T10:00:00Z", "next", "b"))
	postCreate(t, reports, fx.other, false, createBody(fx.projA, "2026-06-02T08:15:00Z", "2026-06-02T08:45:00Z", "other user", "c"))
	open := createBody(fx.projA, "2026-06-02T10:00:00Z", "", "still running", "d")
	postCreate(t, reports, fx.user, false, open)
	closed := createBody(fx.projA, "2026-06-02T10:30:00Z", "2026-06-02T11:00:00Z", "while another is open", "e")
	postCreate(t, reports, fx.user, false, closed)
	if n := reportCount(t); n != 5 {
		t.Fatalf("stored %d reports", n)
	}
}

func TestPG_SameClientUUIDInOneBatchIsOneRow(t *testing.T) {
	fx, reports, _ := requirePG(t)
	item := BatchCreateItem{
		ClientUUID: "same", ProjectID: fx.projA,
		Start: "2026-06-02T08:00:00Z", Stop: "2026-06-02T09:00:00Z", Comment: "once",
	}
	rec := callAs(t, fx.user, false, http.MethodPost, "/api/reports/batch", BatchPushRequest{
		Creates: []BatchCreateItem{item, item},
	}, "", "", reports.Batch)
	mustStatus(t, rec, http.StatusOK)
	if n := reportCount(t); n != 1 {
		t.Fatalf("stored %d reports", n)
	}
}

func TestPG_StaleSeqRefusesADifferentBodyAndAcceptsTheSameOne(t *testing.T) {
	fx, reports, _ := requirePG(t)
	made := postCreate(t, reports, fx.user, false, createBody(fx.projA, "2026-06-02T08:00:00Z", "2026-06-02T09:00:00Z", "first", "u"))
	changed := callAs(t, fx.user, false, http.MethodPut, "/api/reports/"+itoa(made.ID), map[string]any{
		"project_id": fx.projA,
		"start":      "2026-06-02T08:00:00Z",
		"stop":       "2026-06-02T09:00:00Z",
		"comment":    "second",
		"lines":      []map[string]any{{"project_id": fx.projA, "comment": "second"}},
		"seq":        made.Seq,
	}, "id", itoa(made.ID), reports.Update)
	mustStatus(t, changed, http.StatusOK)
	var after models.Report
	decodeJSON(t, changed, &after)
	if after.Seq == made.Seq {
		t.Fatal("a real edit did not advance seq")
	}

	stale := callAs(t, fx.user, false, http.MethodPost, "/api/reports/batch", BatchPushRequest{
		Updates: []BatchUpdateItem{{
			ID: made.ID, ProjectID: fx.projA, Seq: made.Seq,
			Start: "2026-06-02T08:00:00Z", Stop: "2026-06-02T09:00:00Z",
			Comment: "nope",
			Lines:   []models.ReportLine{{ProjectID: fx.projA, Comment: "nope"}},
		}},
	}, "", "", reports.Batch)
	mustStatus(t, stale, http.StatusConflict)
	kept := loadReport(t, made.ID)
	if kept.Comment != "second" || kept.Seq != after.Seq {
		t.Fatalf("conflict wrote the row: comment %q seq %d", kept.Comment, kept.Seq)
	}

	retry := callAs(t, fx.user, false, http.MethodPost, "/api/reports/batch", BatchPushRequest{
		Updates: []BatchUpdateItem{{
			ID: made.ID, ProjectID: fx.projA, Seq: made.Seq,
			Start: "2026-06-02T08:00:00Z", Stop: "2026-06-02T09:00:00Z",
			Comment: "second",
			Lines:   []models.ReportLine{{ProjectID: fx.projA, Comment: "second"}},
		}},
	}, "", "", reports.Batch)
	mustStatus(t, retry, http.StatusOK)
	same := loadReport(t, made.ID)
	if same.Seq != after.Seq {
		t.Fatalf("retry of the same body allocated seq %d, stored %d", same.Seq, after.Seq)
	}
}

func TestPG_StaleSeqAcceptsALaterStopOfTheSameReport(t *testing.T) {
	fx, reports, _ := requirePG(t)
	made := postCreate(t, reports, fx.user, false, createBody(fx.projA, "2026-06-02T08:00:00Z", "2026-06-02T08:10:00Z", "short", "same"))
	longer := callAs(t, fx.user, false, http.MethodPost, "/api/reports/batch", BatchPushRequest{
		Updates: []BatchUpdateItem{{
			ID: made.ID, ProjectID: fx.projA, Seq: made.Seq, ClientUUID: "same",
			Start: "2026-06-02T08:00:00Z", Stop: "2026-06-02T08:40:00Z",
			Comment: "kept going",
			Lines:   []models.ReportLine{{ProjectID: fx.projA, Comment: "kept going"}},
		}},
	}, "", "", reports.Batch)
	mustStatus(t, longer, http.StatusOK)
	stored := loadReport(t, made.ID)
	if stored.Stop == nil || !stored.Stop.UTC().Equal(time.Date(2026, 6, 2, 8, 40, 0, 0, time.UTC)) {
		t.Fatalf("stop %+v", stored.Stop)
	}
	if stored.Comment != "kept going" || stored.Seq == made.Seq {
		t.Fatalf("stored comment %q seq %d", stored.Comment, stored.Seq)
	}

	shorter := callAs(t, fx.user, false, http.MethodPost, "/api/reports/batch", BatchPushRequest{
		Updates: []BatchUpdateItem{{
			ID: made.ID, ProjectID: fx.projA, Seq: made.Seq, ClientUUID: "same",
			Start: "2026-06-02T08:00:00Z", Stop: "2026-06-02T08:20:00Z",
			Comment: "kept going",
			Lines:   []models.ReportLine{{ProjectID: fx.projA, Comment: "kept going"}},
		}},
	}, "", "", reports.Batch)
	mustStatus(t, shorter, http.StatusConflict)
	kept := loadReport(t, made.ID)
	if kept.Stop == nil || !kept.Stop.UTC().Equal(*stored.Stop) || kept.Seq != stored.Seq {
		t.Fatalf("shorter stale write changed the row: stop %+v seq %d", kept.Stop, kept.Seq)
	}
}

func TestPG_UpdateDoesNotUndelete(t *testing.T) {
	fx, reports, _ := requirePG(t)
	made := postCreate(t, reports, fx.user, false, createBody(fx.projA, "2026-06-02T08:00:00Z", "2026-06-02T09:00:00Z", "gone", "del"))
	rec := callAs(t, fx.user, false, http.MethodDelete, "/api/reports/"+itoa(made.ID), nil, "id", itoa(made.ID), reports.Delete)
	mustStatus(t, rec, http.StatusOK)
	var tomb models.Report
	decodeJSON(t, rec, &tomb)
	again := callAs(t, fx.user, false, http.MethodPost, "/api/reports/batch", BatchPushRequest{
		Updates: []BatchUpdateItem{{
			ID: made.ID, ProjectID: fx.projA, Seq: tomb.Seq,
			Start: "2026-06-02T08:00:00Z", Stop: "2026-06-02T09:00:00Z", Comment: "back",
			Lines: []models.ReportLine{{ProjectID: fx.projA, Comment: "back"}},
		}},
	}, "", "", reports.Batch)
	mustStatus(t, again, http.StatusBadRequest)
	if msg := errorMessage(t, again); !strings.Contains(msg, "deleted") {
		t.Fatalf("message %q", msg)
	}
	if !loadReport(t, made.ID).Deleted {
		t.Fatal("update cleared the delete")
	}
}

func TestPG_CommentKeepsTheSplitAndAShorterReportDropsANegativeShare(t *testing.T) {
	fx, reports, _ := requirePG(t)
	if err := testDB.Model(&models.User{}).Where("_id = ?", fx.user).Update("timezone", "Europe/Stockholm").Error; err != nil {
		t.Fatal(err)
	}
	// 22:30Z is 00:30 in Stockholm, so the worked day is both the UTC date and the local date.
	made := postCreate(t, reports, fx.user, false, createBody(fx.projA, "2026-06-15T22:30:00Z", "2026-06-15T23:30:00Z", "first", "share"))
	for _, day := range []string{"2026-06-15", "2026-06-16"} {
		if err := testDB.Create(&models.DayShare{
			UserID: fx.user, CustomerID: fx.customer, Day: day, ProjectID: fx.projA, Seconds: 600,
		}).Error; err != nil {
			t.Fatal(err)
		}
		if err := testDB.Create(&models.DayShare{
			UserID: fx.user, CustomerID: fx.customer, Day: day, ProjectID: fx.projB, Seconds: 3000,
		}).Error; err != nil {
			t.Fatal(err)
		}
	}
	comment := callAs(t, fx.user, false, http.MethodPut, "/api/reports/"+itoa(made.ID), map[string]any{
		"project_id": fx.projA,
		"start":      "2026-06-15T22:30:00Z",
		"stop":       "2026-06-15T23:30:00Z",
		"comment":    "only a note",
		"lines":      []map[string]any{{"project_id": fx.projA, "comment": "only a note"}},
	}, "id", itoa(made.ID), reports.Update)
	mustStatus(t, comment, http.StatusOK)
	if shareSeconds(t, fx.user, fx.customer, "2026-06-15", fx.projA) != 600 {
		t.Fatal("comment edit changed the split")
	}

	longer := callAs(t, fx.user, false, http.MethodPut, "/api/reports/"+itoa(made.ID), map[string]any{
		"project_id": fx.projA,
		"start":      "2026-06-15T22:30:00Z",
		"stop":       "2026-06-15T23:45:00Z",
		"comment":    "only a note",
		"lines":      []map[string]any{{"project_id": fx.projA, "comment": "only a note"}},
	}, "id", itoa(made.ID), reports.Update)
	mustStatus(t, longer, http.StatusOK)
	for _, day := range []string{"2026-06-15", "2026-06-16"} {
		if got := shareSeconds(t, fx.user, fx.customer, day, fx.projA); got != 1500 {
			t.Fatalf("day %s anchor seconds %d, want 1500", day, got)
		}
		if got := shareSeconds(t, fx.user, fx.customer, day, fx.projB); got != 3000 {
			t.Fatalf("day %s other project seconds %d", day, got)
		}
	}

	shorter := callAs(t, fx.user, false, http.MethodPut, "/api/reports/"+itoa(made.ID), map[string]any{
		"project_id": fx.projA,
		"start":      "2026-06-15T22:30:00Z",
		"stop":       "2026-06-15T23:00:00Z",
		"comment":    "only a note",
		"lines":      []map[string]any{{"project_id": fx.projA, "comment": "only a note"}},
	}, "id", itoa(made.ID), reports.Update)
	mustStatus(t, shorter, http.StatusOK)
	for _, day := range []string{"2026-06-15", "2026-06-16"} {
		if n := shareRows(t, fx.user, fx.customer, day); n != 0 {
			t.Fatalf("day %s still has %d share rows", day, n)
		}
	}
}

func TestPG_InvoicedMonthFreezesBilledTimeForThatUser(t *testing.T) {
	fx, reports, sheets := requirePG(t)
	made := postCreate(t, reports, fx.user, false, createBody(fx.projA, "2026-06-02T08:00:00Z", "2026-06-02T09:00:00Z", "anders-hours", "inv"))
	other := postCreate(t, reports, fx.other, false, createBody(fx.projB, "2026-06-02T08:00:00Z", "2026-06-02T09:00:00Z", "other-hours", "inv-other"))
	mark := callAs(t, fx.user, false, http.MethodPut, "/api/timesheets/invoiced", dto.TimesheetInvoiceRequest{
		CustomerID: fx.customer, Month: "2026-06", Invoiced: boolPtr(true), UserID: fx.other,
	}, "", "", sheets.MarkInvoiced)
	mustStatus(t, mark, http.StatusForbidden)
	if loadReport(t, other.ID).Invoiced {
		t.Fatal("a non-admin marked another user's report invoiced")
	}

	mark = callAs(t, fx.user, false, http.MethodPut, "/api/timesheets/invoiced", dto.TimesheetInvoiceRequest{
		CustomerID: fx.customer, Month: "2026-06", Invoiced: boolPtr(true),
	}, "", "", sheets.MarkInvoiced)
	mustStatus(t, mark, http.StatusOK)
	if !loadReport(t, made.ID).Invoiced || loadReport(t, other.ID).Invoiced {
		t.Fatal("invoice mark did not stay on the signed-in user")
	}

	blocked := callAs(t, fx.user, false, http.MethodPut, "/api/reports/"+itoa(made.ID), map[string]any{
		"project_id": fx.projA,
		"start":      "2026-06-02T08:00:00Z",
		"stop":       "2026-06-02T10:00:00Z",
		"comment":    "anders-hours",
		"lines":      []map[string]any{{"project_id": fx.projA, "comment": "anders-hours"}},
	}, "id", itoa(made.ID), reports.Update)
	mustStatus(t, blocked, http.StatusBadRequest)
	if msg := errorMessage(t, blocked); !strings.Contains(msg, "invoiced") {
		t.Fatalf("message %q", msg)
	}
	kept := loadReport(t, made.ID)
	if kept.Stop == nil || kept.Stop.Sub(kept.Start) != time.Hour {
		t.Fatal("rejected update changed the length")
	}

	note := callAs(t, fx.user, false, http.MethodPut, "/api/reports/"+itoa(made.ID), map[string]any{
		"project_id": fx.projA,
		"start":      "2026-06-02T08:00:00Z",
		"stop":       "2026-06-02T09:00:00Z",
		"comment":    "note after invoice",
		"lines":      []map[string]any{{"project_id": fx.projA, "comment": "note after invoice"}},
	}, "id", itoa(made.ID), reports.Update)
	mustStatus(t, note, http.StatusOK)

	extra := callAs(t, fx.user, false, http.MethodPost, "/api/reports", createBody(fx.projA, "2026-06-03T08:00:00Z", "2026-06-03T09:00:00Z", "more", "more"), "", "", reports.Create)
	mustStatus(t, extra, http.StatusBadRequest)
	del := callAs(t, fx.user, false, http.MethodDelete, "/api/reports/"+itoa(made.ID), nil, "id", itoa(made.ID), reports.Delete)
	mustStatus(t, del, http.StatusBadRequest)

	postCreate(t, reports, fx.other, false, createBody(fx.projB, "2026-06-04T08:00:00Z", "2026-06-04T09:00:00Z", "other still open", "other-ok"))
}

func TestPG_TimesheetListAndPDFStayOnTheSignedInUser(t *testing.T) {
	fx, reports, sheets := requirePG(t)
	postCreate(t, reports, fx.user, false, createBody(fx.projA, "2026-06-02T08:00:00Z", "2026-06-02T08:20:00Z", "anders-only", "p1"))
	postCreate(t, reports, fx.user, false, createBody(fx.projB, "2026-06-02T08:20:00Z", "2026-06-02T08:40:00Z", "anders-beta", "p2"))
	postCreate(t, reports, fx.user, false, createBody(fx.projC, "2026-06-02T08:40:00Z", "2026-06-02T09:00:00Z", "anders-gamma", "p3"))
	postCreate(t, reports, fx.other, false, createBody(fx.projA, "2026-06-02T10:00:00Z", "2026-06-02T12:00:00Z", "other-only", "p4"))

	list := callAs(t, fx.user, false, http.MethodGet, "/api/timesheets?month=2026-06&user_id="+itoa(fx.other), nil, "", "", sheets.List)
	mustStatus(t, list, http.StatusForbidden)

	list = callAs(t, fx.user, false, http.MethodGet, "/api/timesheets?month=2026-06", nil, "", "", sheets.List)
	mustStatus(t, list, http.StatusOK)
	var own dto.TimesheetListResponse
	decodeJSON(t, list, &own)
	if len(own.Customers) != 1 || own.Customers[0].EntryCount != 3 || own.Customers[0].TotalHM != "01:00" {
		t.Fatalf("own list: %+v", own.Customers)
	}

	list = callAs(t, fx.admin, true, http.MethodGet, "/api/timesheets?month=2026-06&user_id="+itoa(fx.other), nil, "", "", sheets.List)
	mustStatus(t, list, http.StatusOK)
	var theirs dto.TimesheetListResponse
	decodeJSON(t, list, &theirs)
	if len(theirs.Customers) != 1 || theirs.Customers[0].EntryCount != 1 || theirs.Customers[0].TotalHM != "02:00" {
		t.Fatalf("admin list: %+v", theirs.Customers)
	}

	pdf := callAs(t, fx.user, false, http.MethodGet,
		"/api/timesheets/pdf?month=2026-06&customer_id="+itoa(fx.customer), nil, "", "", sheets.PDF)
	mustStatus(t, pdf, http.StatusOK)
	plain := pdfStreams(t, pdf.Body.Bytes())
	if !bytes.Contains(plain, []byte("anders-only")) || bytes.Contains(plain, []byte("other-only")) {
		t.Fatal("PDF did not stay on the signed-in user's comments")
	}
	// 20 + 20 + 20 minutes round to 0.33, 0.33, and 0.34. The total is 1.00.
	// Parentheses are the PDF text operator, so a coordinate like 630.99 does not count.
	for _, s := range []string{"(0.33)", "(0.34)", "(1.00)"} {
		if !bytes.Contains(plain, []byte(s)) {
			t.Fatalf("PDF missing %s", s)
		}
	}
	if bytes.Contains(plain, []byte("(0.99)")) {
		t.Fatal("PDF decimal hours sum to 0.99")
	}
}

func TestPG_SyncReturnsRowsOlderThanMaxAge(t *testing.T) {
	fx, reports, _ := requirePG(t)
	made := postCreate(t, reports, fx.user, false, createBody(fx.projA, "2024-01-02T08:00:00Z", "2024-01-02T09:00:00Z", "old", "old"))
	past := time.Now().UTC().AddDate(-2, 0, 0)
	if err := testDB.Model(&models.Report{}).Where("_id = ?", made.ID).Update("modified", past).Error; err != nil {
		t.Fatal(err)
	}
	rec := callAs(t, fx.user, false, http.MethodGet, "/api/report/sync/0?limit=50&maxage=1", nil, "seq", "0", reports.Sync)
	mustStatus(t, rec, http.StatusOK)
	var page struct {
		Data []dto.LegacyReport `json:"data"`
	}
	decodeJSON(t, rec, &page)
	if len(page.Data) != 1 || page.Data[0].ID != made.ID {
		t.Fatalf("sync page: %+v", page.Data)
	}
}

func TestPG_DeleteShrinksTheDayShare(t *testing.T) {
	fx, reports, _ := requirePG(t)
	made := postCreate(t, reports, fx.user, false, createBody(fx.projA, "2026-06-02T08:00:00Z", "2026-06-02T09:00:00Z", "hour", "shrink"))
	if err := testDB.Create(&models.DayShare{
		UserID: fx.user, CustomerID: fx.customer, Day: "2026-06-02", ProjectID: fx.projA, Seconds: 3600,
	}).Error; err != nil {
		t.Fatal(err)
	}
	rec := callAs(t, fx.user, false, http.MethodDelete, "/api/reports/"+itoa(made.ID), nil, "id", itoa(made.ID), reports.Delete)
	mustStatus(t, rec, http.StatusOK)
	if n := shareRows(t, fx.user, fx.customer, "2026-06-02"); n != 0 {
		t.Fatalf("delete left %d share rows", n)
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func boolPtr(v bool) *bool { return &v }
