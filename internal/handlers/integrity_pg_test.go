package handlers

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/abundo/ergotime-server/internal/database"
	"github.com/abundo/ergotime-server/internal/dto"
	"github.com/abundo/ergotime-server/internal/middleware"
	"github.com/abundo/ergotime-server/internal/models"
	"github.com/labstack/echo/v4"
)

func TestPG_ConcurrentClosedReportsCannotBothCommit(t *testing.T) {
	fx, reports, _ := requirePG(t)
	start := time.Date(2026, 6, 2, 8, 0, 0, 0, time.UTC)
	stop := start.Add(time.Hour)
	tx := testDB.Begin()
	if tx.Error != nil {
		t.Fatal(tx.Error)
	}
	seq, err := database.NextReportSeq(tx)
	if err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	item := &models.Report{
		UserID: fx.user, ProjectID: fx.projA, Start: start, Stop: &stop,
		Comment: "held open", Modified: time.Now().UTC(), Seq: seq, LinesSet: true,
		Lines: []models.ReportLine{{ProjectID: fx.projA, Comment: "held open"}},
	}
	if err := writeReport(tx, nil, item, true); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}

	done := make(chan int, 1)
	go func() {
		// The request runs beside the open transaction. Do not touch t here.
		e := echo.New()
		raw, err := json.Marshal(createBody(fx.projA, "2026-06-02T08:00:00Z", "2026-06-02T09:00:00Z", "second", "race"))
		if err != nil {
			done <- -1
			return
		}
		req := httptest.NewRequest(http.MethodPost, "/api/reports", bytes.NewReader(raw))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)
		c.Set(middleware.ContextUserID, fx.user)
		c.Set(middleware.ContextIsAdmin, false)
		if err := reports.Create(c); err != nil {
			e.HTTPErrorHandler(err, c)
		}
		done <- rec.Code
	}()
	deadline := time.Now().Add(2 * time.Second)
	for {
		select {
		case code := <-done:
			tx.Rollback()
			t.Fatalf("the second create finished while the first transaction was still open (status %d)", code)
		default:
		}
		var waiting int64
		if err := testDB.Raw(
			`SELECT COUNT(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted AND classid = 1001 AND objid = ?`,
			int32(fx.user),
		).Scan(&waiting).Error; err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if waiting > 0 {
			break
		}
		if time.Now().After(deadline) {
			tx.Rollback()
			t.Fatal("the second create did not wait on the user lock")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := tx.Commit().Error; err != nil {
		t.Fatal(err)
	}
	select {
	case code := <-done:
		if code != http.StatusBadRequest {
			t.Fatalf("second create status %d, want 400", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("second create did not finish after the first transaction committed")
	}
	if n := reportCount(t); n != 1 {
		t.Fatalf("stored %d reports", n)
	}
}

func TestPG_PDFPageBreakMovedTimeAndMonthBoundary(t *testing.T) {
	fx, reports, sheets := requirePG(t)
	if err := testDB.Model(&models.User{}).Where("_id = ?", fx.user).Update("timezone", "Europe/Stockholm").Error; err != nil {
		t.Fatal(err)
	}
	for day := 1; day <= 18; day++ {
		start := time.Date(2026, 6, day, 6, 0, 0, 0, time.UTC) // 08:00 in Stockholm
		postCreate(t, reports, fx.user, false, createBody(fx.projA,
			start.Format(time.RFC3339), start.Add(time.Hour).Format(time.RFC3339),
			fmt.Sprintf("day-%02d", day), fmt.Sprintf("page-%02d", day)))
	}
	// 06:00Z is 08:00 in Stockholm. 20:30Z on 30 June is 22:30, and two hours later is 00:30 on 1 July.
	// Both projects are named on that day, which is what a move requires. The
	// interval is still two hours, billed on Alpha until the move below.
	crossBody := createBody(fx.projA, "2026-06-30T20:30:00Z", "2026-06-30T22:30:00Z", "crosses-july", "cross")
	crossBody["lines"] = []map[string]any{
		{"project_id": fx.projA, "comment": "crosses-july"},
		{"project_id": fx.projB, "comment": "beta-named"},
	}
	postCreate(t, reports, fx.user, false, crossBody)

	pdf := callAs(t, fx.user, false, http.MethodGet,
		"/api/timesheets/pdf?month=2026-06&customer_id="+itoa(fx.customer)+"&timezone=Europe/Stockholm",
		nil, "", "", sheets.PDF)
	mustStatus(t, pdf, http.StatusOK)
	if n := pdfPageCount(pdf.Body.Bytes()); n < 2 {
		t.Fatalf("June PDF has %d pages", n)
	}
	plain := pdfStreams(t, pdf.Body.Bytes())
	if !bytes.Contains(plain, []byte("crosses-july")) || !bytes.Contains(plain, []byte("00:30")) {
		t.Fatal("June PDF did not keep the report that runs past local midnight on one row")
	}
	july := callAs(t, fx.user, false, http.MethodGet,
		"/api/timesheets/pdf?month=2026-07&customer_id="+itoa(fx.customer)+"&timezone=Europe/Stockholm",
		nil, "", "", sheets.PDF)
	mustStatus(t, july, http.StatusOK)
	if bytes.Contains(pdfStreams(t, july.Body.Bytes()), []byte("crosses-july")) {
		t.Fatal("July PDF included a report whose start is still in June locally")
	}

	move := callAs(t, fx.user, false, http.MethodPut, "/api/timesheets/reallocate", dto.TimesheetReallocateRequest{
		CustomerID: fx.customer, Month: "2026-06", Date: "2026-06-30",
		Moves: []dto.TimesheetReallocateMove{{
			FromProjectID: fx.projA, ToProjectID: fx.projB, Seconds: 30 * 60,
		}},
	}, "", "", sheets.Reallocate)
	mustStatus(t, move, http.StatusOK)
	var totals dto.TimesheetProjectsResponse
	decodeJSON(t, move, &totals)
	const monthSec = int64((18 + 2) * time.Hour / time.Second)
	if totals.TotalSec != monthSec {
		t.Fatalf("month total seconds %d, want %d", totals.TotalSec, monthSec)
	}
	var alpha, beta int64
	for _, p := range totals.Projects {
		switch p.ProjectID {
		case fx.projA:
			alpha = p.TotalSec
		case fx.projB:
			beta = p.TotalSec
		}
	}
	// Eighteen one-hour days stay on Alpha. Thirty minutes of the two-hour
	// 30 June report move to Beta, leaving 90 minutes on Alpha.
	if alpha != monthSec-30*60 || beta != 30*60 {
		t.Fatalf("alpha %d beta %d", alpha, beta)
	}
	after := callAs(t, fx.user, false, http.MethodGet,
		"/api/timesheets/pdf?month=2026-06&customer_id="+itoa(fx.customer)+"&timezone=Europe/Stockholm",
		nil, "", "", sheets.PDF)
	mustStatus(t, after, http.StatusOK)
	moved := pdfStreams(t, after.Body.Bytes())
	if !bytes.Contains(moved, []byte("(Beta)")) || !bytes.Contains(moved, []byte("(00:30)")) || !bytes.Contains(moved, []byte("(01:30)")) {
		t.Fatal("PDF did not show the moved 30 minutes on Beta and the remaining 90 on Alpha")
	}
}

func TestPG_LegacySecondsTruncateOnThePDFAndNewSavesRejectThem(t *testing.T) {
	fx, reports, sheets := requirePG(t)
	if err := testDB.Exec(`
		INSERT INTO report (user_id, customer_id, project_id, start, stop, comment, modified, seq, deleted, invoiced)
		VALUES (?, ?, ?, ?::timestamptz, ?::timestamptz, ?, now() AT TIME ZONE 'UTC', nextval('report_seq_seq'), false, false)`,
		fx.user, fx.customer, fx.projA,
		"2026-06-02 08:00:50+00", "2026-06-02 09:00:10+00", "leftover-seconds",
	).Error; err != nil {
		t.Fatal(err)
	}
	pdf := callAs(t, fx.user, false, http.MethodGet,
		"/api/timesheets/pdf?month=2026-06&customer_id="+itoa(fx.customer),
		nil, "", "", sheets.PDF)
	mustStatus(t, pdf, http.StatusOK)
	plain := pdfStreams(t, pdf.Body.Bytes())
	for _, s := range []string{"(leftover-seconds)", "(08:00)", "(09:00)", "(00:59)"} {
		if !bytes.Contains(plain, []byte(s)) {
			t.Fatalf("PDF missing %s", s)
		}
	}
	if bytes.Contains(plain, []byte("(01:00)")) {
		t.Fatal("PDF rounded leftover seconds up to a full hour")
	}
	rejected := callAs(t, fx.user, false, http.MethodPost, "/api/reports",
		createBody(fx.projB, "2026-06-03T08:00:50Z", "2026-06-03T09:00:10Z", "new", "seconds"),
		"", "", reports.Create)
	mustStatus(t, rejected, http.StatusBadRequest)
	if msg := errorMessage(t, rejected); !strings.Contains(msg, "minute") {
		t.Fatalf("message %q", msg)
	}
	if n := reportCount(t); n != 1 {
		t.Fatalf("rejected create stored a row (%d reports)", n)
	}
}

func TestPG_DesktopSQLiteRoundTripKeepsTheServerCopy(t *testing.T) {
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 is not installed")
	}
	fx, reports, _ := requirePG(t)
	srv := desktopTestServer(reports, fx.user)
	defer srv.Close()

	dir := t.TempDir()
	a := filepath.Join(dir, "a.db")
	b := filepath.Join(dir, "b.db")
	for _, path := range []string{a, b} {
		sqliteExec(t, path, `
			CREATE TABLE report (
				_id INTEGER PRIMARY KEY,
				server_id INTEGER NOT NULL DEFAULT 0,
				comment TEXT NOT NULL,
				seq INTEGER NOT NULL DEFAULT 0,
				updated INTEGER NOT NULL DEFAULT 1,
				conflict INTEGER NOT NULL DEFAULT 0,
				client_uuid TEXT NOT NULL
			);
			CREATE TABLE sync_state (id INTEGER PRIMARY KEY, last_seq INTEGER NOT NULL, repair_seq INTEGER NOT NULL);
			INSERT INTO sync_state (id, last_seq, repair_seq) VALUES (1, 0, 0);
		`)
	}
	sqliteExec(t, a, `INSERT INTO report (comment, client_uuid) VALUES ('from-a', 'desktop-a')`)

	created := desktopBatch(t, srv.URL, BatchPushRequest{Creates: []BatchCreateItem{{
		ClientUUID: "desktop-a", ProjectID: fx.projA,
		Start: "2026-06-02T08:00:00Z", Stop: "2026-06-02T09:00:00Z", Comment: "from-a",
		Lines: []models.ReportLine{{ProjectID: fx.projA, Comment: "from-a"}},
	}}})
	if len(created.Created) != 1 {
		t.Fatalf("created %+v", created)
	}
	row := created.Created[0]
	sqliteExec(t, a, fmt.Sprintf(
		`UPDATE report SET server_id=%d, seq=%d, updated=0 WHERE client_uuid='desktop-a'`,
		row.ID, row.Seq))
	sqliteExec(t, a, fmt.Sprintf(`UPDATE sync_state SET last_seq=%d WHERE id=1`, row.Seq))

	pulled := desktopPull(t, srv.URL, 0)
	if len(pulled) != 1 || pulled[0].ID != row.ID {
		t.Fatalf("pull %+v", pulled)
	}
	sqliteExec(t, b, fmt.Sprintf(
		`INSERT INTO report (server_id, comment, seq, updated, conflict, client_uuid) VALUES (%d, '%s', %d, 0, 0, 'desktop-a')`,
		pulled[0].ID, pulled[0].Comment, pulled[0].Seq))
	sqliteExec(t, b, fmt.Sprintf(`UPDATE sync_state SET last_seq=%d WHERE id=1`, pulled[0].Seq))

	edited := desktopBatch(t, srv.URL, BatchPushRequest{Updates: []BatchUpdateItem{{
		ID: row.ID, ProjectID: fx.projA, Seq: row.Seq,
		Start: "2026-06-02T08:00:00Z", Stop: "2026-06-02T09:00:00Z", Comment: "from-b",
		Lines: []models.ReportLine{{ProjectID: fx.projA, Comment: "from-b"}},
	}}})
	if len(edited.Updated) != 1 || edited.Updated[0].Comment != "from-b" || edited.Updated[0].Seq == row.Seq {
		t.Fatalf("edit %+v", edited.Updated)
	}
	sqliteExec(t, b, fmt.Sprintf(
		`UPDATE report SET comment='from-b', seq=%d, updated=0 WHERE server_id=%d`,
		edited.Updated[0].Seq, row.ID))

	// Device A still has the body it pushed, and the sequence from before B's edit.
	conflict := desktopBatchStatus(t, srv.URL, BatchPushRequest{Updates: []BatchUpdateItem{{
		ID: row.ID, ProjectID: fx.projA, Seq: row.Seq,
		Start: "2026-06-02T08:00:00Z", Stop: "2026-06-02T09:00:00Z", Comment: "from-a-again",
		Lines: []models.ReportLine{{ProjectID: fx.projA, Comment: "from-a-again"}},
	}}})
	if conflict != http.StatusConflict {
		t.Fatalf("stale device status %d", conflict)
	}
	sqliteExec(t, a, `UPDATE report SET conflict=1, updated=0 WHERE client_uuid='desktop-a'`)

	last := sqliteExec(t, a, `SELECT last_seq FROM sync_state WHERE id=1`)
	again := desktopPull(t, srv.URL, atoi(t, last))
	if len(again) != 1 || again[0].Comment != "from-b" {
		t.Fatalf("pull after conflict %+v", again)
	}
	// The local row was not saved again during the request, so the server body replaces it.
	if sqliteExec(t, a, `SELECT updated || ',' || conflict FROM report WHERE client_uuid='desktop-a'`) != "0,1" {
		t.Fatal("conflict flag was not held for the refused generation")
	}
	sqliteExec(t, a, fmt.Sprintf(
		`UPDATE report SET comment='%s', seq=%d, updated=0, conflict=0 WHERE client_uuid='desktop-a' AND updated=0`,
		again[0].Comment, again[0].Seq))
	if got := sqliteExec(t, a, `SELECT comment || ',' || seq FROM report WHERE client_uuid='desktop-a'`); got != fmt.Sprintf("from-b,%d", again[0].Seq) {
		t.Fatalf("device A stored %s", got)
	}
	if loadReport(t, row.ID).Comment != "from-b" {
		t.Fatal("server comment changed after the refused push")
	}

	// A row modified two years ago is still on the repair walk when maxage is sent.
	past := time.Now().UTC().AddDate(-2, 0, 0)
	if err := testDB.Model(&models.Report{}).Where("_id = ?", row.ID).Update("modified", past).Error; err != nil {
		t.Fatal(err)
	}
	repair := desktopPullQuery(t, srv.URL, 0, "limit=50&maxage=1")
	if len(repair) != 1 || repair[0].ID != row.ID {
		t.Fatalf("repair page %+v", repair)
	}
}

func desktopTestServer(reports *ReportsHandler, userID int64) *httptest.Server {
	e := echo.New()
	e.Use(func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			c.Set(middleware.ContextUserID, userID)
			c.Set(middleware.ContextIsAdmin, false)
			return next(c)
		}
	})
	e.POST("/api/reports/batch", reports.Batch)
	e.GET("/api/report/sync/:seq", reports.Sync)
	return httptest.NewServer(e)
}

func desktopBatch(t *testing.T, base string, body BatchPushRequest) BatchPushResponse {
	t.Helper()
	rec, raw := desktopPost(t, base, body)
	if rec != http.StatusOK {
		t.Fatalf("batch status %d: %s", rec, raw)
	}
	var out BatchPushResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func desktopBatchStatus(t *testing.T, base string, body BatchPushRequest) int {
	t.Helper()
	status, _ := desktopPost(t, base, body)
	return status
}

func desktopPost(t *testing.T, base string, body BatchPushRequest) (int, []byte) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	res, err := http.Post(base+"/api/reports/batch", "application/json", bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	buf, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return res.StatusCode, buf
}

func desktopPull(t *testing.T, base string, after int64) []dto.LegacyReport {
	t.Helper()
	return desktopPullQuery(t, base, after, "limit=50")
}

func desktopPullQuery(t *testing.T, base string, after int64, query string) []dto.LegacyReport {
	t.Helper()
	res, err := http.Get(fmt.Sprintf("%s/api/report/sync/%d?%s", base, after, query))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	buf, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != http.StatusOK {
		t.Fatalf("pull status %d: %s", res.StatusCode, buf)
	}
	var page struct {
		Data []dto.LegacyReport `json:"data"`
	}
	if err := json.Unmarshal(buf, &page); err != nil {
		t.Fatal(err)
	}
	return page.Data
}

func sqliteExec(t *testing.T, path, query string) string {
	t.Helper()
	cmd := exec.Command("sqlite3", path, query)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("sqlite3: %v: %s", err, out)
	}
	return strings.TrimSpace(string(out))
}

func atoi(t *testing.T, s string) int64 {
	t.Helper()
	var n int64
	if _, err := fmt.Sscan(s, &n); err != nil {
		t.Fatalf("atoi %q: %v", s, err)
	}
	return n
}

func pdfPageCount(b []byte) int {
	n := 0
	rest := b
	needle := []byte("/Type /Page")
	for {
		i := bytes.Index(rest, needle)
		if i < 0 {
			return n
		}
		rest = rest[i+len(needle):]
		if len(rest) == 0 || rest[0] != 's' {
			n++
		}
	}
}
