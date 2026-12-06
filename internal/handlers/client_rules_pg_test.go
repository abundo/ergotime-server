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

// These tests run the desktop client's sync rules against the real server.
// The rules are the ones in ergotime-client src/sync.cpp and src/store.cpp:
// a refused update holds the local row only when it was not saved again, a
// repair walk rewrites a clean local row and does not move last_seq, and one
// report with no server project does not stop the others. SQLite is the
// client's database, driven with the sqlite3 CLI. The Qt program is not run.

const (
	clientPageSize        = 50
	clientRepairPagesSync = 10
)

func TestPG_ClientHoldKeepsASaveThatLandedDuringThePush(t *testing.T) {
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 is not installed")
	}
	fx, reports, _ := requirePG(t)
	srv := clientTestServer(reports, fx.user)
	defer srv.Close()
	db := filepath.Join(t.TempDir(), "hold.db")
	sqliteExec(t, db, clientLocalSchema)

	created := desktopBatch(t, srv.URL, BatchPushRequest{Creates: []BatchCreateItem{{
		ClientUUID: "hold-1", ProjectID: fx.projA,
		Start: "2026-06-02T08:00:00Z", Stop: "2026-06-02T09:00:00Z", Comment: "from-a",
		Lines: []models.ReportLine{{ProjectID: fx.projA, Comment: "from-a"}},
	}}})
	row := created.Created[0]
	const pushedMod = "2026-06-02T08:00:00Z"
	sqliteExec(t, db, fmt.Sprintf(
		`INSERT INTO report (_id, server_id, comment, seq, updated, conflict, client_uuid, modified, start, stop, project_id)
		 VALUES (1, %d, 'from-a', %d, 1, 0, 'hold-1', '%s', '2026-06-02T08:00:00Z', '2026-06-02T09:00:00Z', %d)`,
		row.ID, row.Seq, pushedMod, fx.projA))

	edited := desktopBatch(t, srv.URL, BatchPushRequest{Updates: []BatchUpdateItem{{
		ID: row.ID, ProjectID: fx.projA, Seq: row.Seq,
		Start: "2026-06-02T08:00:00Z", Stop: "2026-06-02T09:00:00Z", Comment: "from-b",
		Lines: []models.ReportLine{{ProjectID: fx.projA, Comment: "from-b"}},
	}}})
	if len(edited.Updated) != 1 || edited.Updated[0].Comment != "from-b" {
		t.Fatalf("server edit %+v", edited.Updated)
	}

	// The push already left with from-a. The user saved typed-during before the 409 came back.
	sqliteExec(t, db, `UPDATE report SET comment='typed-during', modified='2026-06-02T08:05:00Z', updated=1, conflict=0 WHERE _id=1`)
	status, _ := desktopPost(t, srv.URL, BatchPushRequest{Updates: []BatchUpdateItem{{
		ID: row.ID, ProjectID: fx.projA, Seq: row.Seq,
		Start: "2026-06-02T08:00:00Z", Stop: "2026-06-02T09:00:00Z", Comment: "from-a",
		Lines: []models.ReportLine{{ProjectID: fx.projA, Comment: "from-a"}},
	}}})
	if status != http.StatusConflict {
		t.Fatalf("stale push status %d", status)
	}
	clientHold(t, db, 1, pushedMod)
	if got := sqliteExec(t, db, `SELECT comment || ',' || updated || ',' || conflict FROM report WHERE _id=1`); got != "typed-during,1,0" {
		t.Fatalf("save during the push was overwritten: %s", got)
	}
	if pending := sqliteExec(t, db, clientPendingSQL); pending != "hold-1" {
		t.Fatalf("pending after a newer save: %q", pending)
	}

	// The same 409, when nothing was saved during the request, keeps the server copy.
	sqliteExec(t, db, fmt.Sprintf(
		`UPDATE report SET comment='from-a', modified='%s', updated=1, conflict=0 WHERE _id=1`, pushedMod))
	clientHold(t, db, 1, pushedMod)
	if got := sqliteExec(t, db, `SELECT comment || ',' || updated || ',' || conflict FROM report WHERE _id=1`); got != "from-a,0,1" {
		t.Fatalf("refused generation was not held: %s", got)
	}
	if pending := sqliteExec(t, db, clientPendingSQL); pending != "" {
		t.Fatalf("held row is still pending: %q", pending)
	}
	if loadReport(t, row.ID).Comment != "from-b" {
		t.Fatal("refused push changed the server")
	}
}

func TestPG_ClientRepairWalksOldRowsAndDoesNotMoveLastSeq(t *testing.T) {
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 is not installed")
	}
	fx, reports, _ := requirePG(t)
	const n = clientPageSize*clientRepairPagesSync + 1 // 501, so the page cap stops before the end
	if err := testDB.Exec(fmt.Sprintf(`
		INSERT INTO report (user_id, customer_id, project_id, start, stop, comment, modified, seq, deleted, invoiced)
		SELECT %d, %d, %d,
			timestamptz '2020-01-01 00:00:00+00' + (g.i * interval '1 minute'),
			timestamptz '2020-01-01 00:01:00+00' + (g.i * interval '1 minute'),
			'srv-' || g.i,
			timestamptz '2019-01-01 00:00:00+00',
			nextval('report_seq_seq'),
			false,
			false
		FROM generate_series(0, %d) AS g(i)`, fx.user, fx.customer, fx.projA, n-1)).Error; err != nil {
		t.Fatal(err)
	}
	type seeded struct {
		ID      int64
		Seq     int64
		Comment string
	}
	var rows []seeded
	if err := testDB.Raw(`SELECT _id AS id, seq, comment FROM report ORDER BY seq ASC`).Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if len(rows) != n {
		t.Fatalf("seeded %d reports", len(rows))
	}
	stale, dirty, gone, past := rows[0], rows[100], rows[200], rows[n-1]
	if err := testDB.Model(&models.Report{}).Where("_id = ?", gone.ID).Update("deleted", true).Error; err != nil {
		t.Fatal(err)
	}

	srv := clientTestServer(reports, fx.user)
	defer srv.Close()
	db := filepath.Join(t.TempDir(), "repair.db")
	sqliteExec(t, db, clientLocalSchema)
	insertLocal := func(r seeded, comment string, updated int) {
		t.Helper()
		sqliteExec(t, db, fmt.Sprintf(
			`INSERT INTO report (_id, server_id, comment, seq, updated, conflict, client_uuid, modified, deleted)
			 VALUES (%d, %d, '%s', %d, %d, 0, 'local-%d', '2019-01-01T00:00:00Z', 0)`,
			r.ID, r.ID, comment, r.Seq, updated, r.ID))
	}
	insertLocal(stale, "stale-local", 0)
	insertLocal(dirty, "dirty-keep", 1)
	insertLocal(gone, gone.Comment, 0)
	insertLocal(past, "past-the-cap", 0)
	sqliteExec(t, db, fmt.Sprintf(`UPDATE sync_state SET last_seq=%d, repair_seq=0 WHERE id=1`, past.Seq))

	clientRepair(t, db, srv.URL)

	if got := sqliteExec(t, db, fmt.Sprintf(`SELECT comment FROM report WHERE server_id=%d`, stale.ID)); got != stale.Comment {
		t.Fatalf("clean row comment %q, want server %q", got, stale.Comment)
	}
	if got := sqliteExec(t, db, fmt.Sprintf(`SELECT comment || ',' || updated FROM report WHERE server_id=%d`, dirty.ID)); got != "dirty-keep,1" {
		t.Fatalf("dirty row was repaired: %s", got)
	}
	if got := sqliteExec(t, db, fmt.Sprintf(`SELECT COUNT(*) FROM report WHERE server_id=%d`, gone.ID)); got != "0" {
		t.Fatalf("deleted server row still local: %s", got)
	}
	if got := sqliteExec(t, db, fmt.Sprintf(`SELECT comment FROM report WHERE server_id=%d`, past.ID)); got != "past-the-cap" {
		t.Fatalf("row past the page cap was repaired: %s", got)
	}
	if got := sqliteExec(t, db, `SELECT last_seq || ',' || repair_seq FROM sync_state WHERE id=1`); got != fmt.Sprintf("%d,%d", past.Seq, rows[n-2].Seq) {
		t.Fatalf("cursors %s, want last_seq %d and repair_seq %d", got, past.Seq, rows[n-2].Seq)
	}
}

func TestPG_ClientSkipsUnmappedProjectAndPushesTheRest(t *testing.T) {
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 is not installed")
	}
	fx, reports, _ := requirePG(t)
	srv := clientTestServer(reports, fx.user)
	defer srv.Close()

	// Sending both is what the server does with a bad project: nothing is stored.
	both := callAs(t, fx.user, false, http.MethodPost, "/api/reports/batch", BatchPushRequest{Creates: []BatchCreateItem{
		{ClientUUID: "bad-proj", ProjectID: 999999, Start: "2026-06-02T08:00:00Z", Stop: "2026-06-02T09:00:00Z", Comment: "unmapped"},
		{ClientUUID: "good-proj", ProjectID: fx.projA, Start: "2026-06-02T10:00:00Z", Stop: "2026-06-02T11:00:00Z", Comment: "mapped"},
	}}, "", "", reports.Batch)
	mustStatus(t, both, http.StatusBadRequest)
	if n := reportCount(t); n != 0 {
		t.Fatalf("rejected batch stored %d reports", n)
	}

	db := filepath.Join(t.TempDir(), "map.db")
	sqliteExec(t, db, clientLocalSchema)
	sqliteExec(t, db, `
		INSERT INTO project (_id, server_id) VALUES (1, 0), (2, `+itoa(fx.projA)+`);
		INSERT INTO report (_id, project_id, comment, updated, client_uuid, start, stop)
		VALUES
			(1, 1, 'unmapped', 1, 'bad-proj', '2026-06-02T08:00:00Z', '2026-06-02T09:00:00Z'),
			(2, 2, 'mapped', 1, 'good-proj', '2026-06-02T10:00:00Z', '2026-06-02T11:00:00Z');
	`)
	var ready []BatchCreateItem
	for _, id := range strings.Fields(sqliteExec(t, db, clientPendingSQL)) {
		localProject := atoi(t, sqliteExec(t, db, `SELECT project_id FROM report WHERE client_uuid='`+id+`'`))
		serverProject, ok := clientServerProject(t, db, localProject)
		if !ok {
			continue
		}
		comment := sqliteExec(t, db, `SELECT comment FROM report WHERE client_uuid='`+id+`'`)
		ready = append(ready, BatchCreateItem{
			ClientUUID: id, ProjectID: serverProject, Comment: comment,
			Start: "2026-06-02T10:00:00Z", Stop: "2026-06-02T11:00:00Z",
			Lines: []models.ReportLine{{ProjectID: serverProject, Comment: comment}},
		})
	}
	if len(ready) != 1 || ready[0].ClientUUID != "good-proj" {
		t.Fatalf("ready %+v", ready)
	}
	// The skipped row is the morning one. The pushed row is the later interval.
	ready[0].Start = "2026-06-02T10:00:00Z"
	ready[0].Stop = "2026-06-02T11:00:00Z"
	made := desktopBatch(t, srv.URL, BatchPushRequest{Creates: ready})
	if len(made.Created) != 1 || made.Created[0].Comment != "mapped" {
		t.Fatalf("created %+v", made.Created)
	}
	if n := reportCount(t); n != 1 {
		t.Fatalf("stored %d reports", n)
	}
	if pending := sqliteExec(t, db, clientPendingSQL); pending != "bad-proj" && !strings.Contains(pending, "bad-proj") {
		t.Fatalf("unmapped row left the pending list: %q", pending)
	}
}

func TestPG_RejectedBatchSplitsOntoSingleCreates(t *testing.T) {
	fx, reports, _ := requirePG(t)
	srv := clientTestServer(reports, fx.user)
	defer srv.Close()
	body := BatchPushRequest{Creates: []BatchCreateItem{
		{ClientUUID: "first", ProjectID: fx.projA, Start: "2026-06-02T08:00:00Z", Stop: "2026-06-02T09:00:00Z", Comment: "first",
			Lines: []models.ReportLine{{ProjectID: fx.projA, Comment: "first"}}},
		{ClientUUID: "overlap", ProjectID: fx.projA, Start: "2026-06-02T08:30:00Z", Stop: "2026-06-02T09:30:00Z", Comment: "overlap",
			Lines: []models.ReportLine{{ProjectID: fx.projA, Comment: "overlap"}}},
	}}
	status, raw := desktopPost(t, srv.URL, body)
	if status != http.StatusBadRequest {
		t.Fatalf("batch status %d: %s", status, raw)
	}
	if n := reportCount(t); n != 0 {
		t.Fatalf("batch stored %d reports", n)
	}
	if !clientShouldSplit(status) {
		t.Fatal("400 did not fall back to one report at a time")
	}
	var stored int
	for _, item := range body.Creates {
		code, resp := clientPostCreate(t, srv.URL, item)
		if item.ClientUUID == "first" && code != http.StatusCreated {
			t.Fatalf("first create %d: %s", code, resp)
		}
		if item.ClientUUID == "overlap" && code != http.StatusBadRequest {
			t.Fatalf("overlap create %d: %s", code, resp)
		}
		if code == http.StatusCreated {
			stored++
		}
	}
	if stored != 1 || reportCount(t) != 1 {
		t.Fatalf("stored %d creates, table %d", stored, reportCount(t))
	}
	var comment string
	if err := testDB.Model(&models.Report{}).Limit(1).Pluck("comment", &comment).Error; err != nil {
		t.Fatal(err)
	}
	if comment != "first" {
		t.Fatalf("stored comment %q", comment)
	}
}

func TestPG_ClientTransportErrorDoesNotSplitOrPull(t *testing.T) {
	fx, _, _ := requirePG(t)
	// Nothing is listening. Status 0 does not split the batch and does not pull.
	status, split, err := clientPushBatch("http://127.0.0.1:1", BatchPushRequest{Creates: []BatchCreateItem{{
		ClientUUID: "net", ProjectID: fx.projA,
		Start: "2026-06-02T08:00:00Z", Stop: "2026-06-02T09:00:00Z", Comment: "net",
	}}})
	if err == nil {
		t.Fatal("closed port returned a response")
	}
	if status != 0 || split {
		t.Fatalf("status %d split %v", status, split)
	}
	if n := reportCount(t); n != 0 {
		t.Fatalf("transport error stored %d reports", n)
	}
}

func TestPG_ConcurrentUpdateWaitsAndThenOverlaps(t *testing.T) {
	fx, reports, _ := requirePG(t)
	a := postCreate(t, reports, fx.user, false, createBody(fx.projA, "2026-06-02T08:00:00Z", "2026-06-02T09:00:00Z", "first", "cu-a"))
	b := postCreate(t, reports, fx.user, false, createBody(fx.projA, "2026-06-02T10:00:00Z", "2026-06-02T11:00:00Z", "second", "cu-b"))
	var before models.Report
	if err := testDB.First(&before, a.ID).Error; err != nil {
		t.Fatal(err)
	}
	tx := testDB.Begin()
	if tx.Error != nil {
		t.Fatal(tx.Error)
	}
	seq, err := database.NextReportSeq(tx)
	if err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	stop := before.Start.Add(90 * time.Minute)
	item := before
	item.Stop = &stop
	item.Seq = seq
	item.Modified = time.Now().UTC()
	item.LinesSet = true
	item.Lines = []models.ReportLine{{ProjectID: fx.projA, Comment: before.Comment}}
	if err := writeReport(tx, &before, &item, false); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}

	type httpResult struct {
		code int
		body string
	}
	done := make(chan httpResult, 1)
	go func() {
		e := echo.New()
		raw := []byte(`{"project_id":` + itoa(fx.projA) + `,"start":"2026-06-02T09:00:00Z","stop":"2026-06-02T10:00:00Z","comment":"moved-over","lines":[{"project_id":` + itoa(fx.projA) + `,"comment":"moved-over"}]}`)
		req := httptest.NewRequest(http.MethodPut, "/api/reports/"+itoa(b.ID), bytes.NewReader(raw))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)
		c.SetParamNames("id")
		c.SetParamValues(itoa(b.ID))
		c.Set(middleware.ContextUserID, fx.user)
		c.Set(middleware.ContextIsAdmin, false)
		if err := reports.Update(c); err != nil {
			e.HTTPErrorHandler(err, c)
		}
		done <- httpResult{rec.Code, rec.Body.String()}
	}()

	deadline := time.Now().Add(2 * time.Second)
	for {
		select {
		case res := <-done:
			tx.Rollback()
			t.Fatalf("the overlapping update finished while the first transaction was open (%d %s)", res.code, res.body)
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
			t.Fatal("the overlapping update did not wait on the user lock")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := tx.Commit().Error; err != nil {
		t.Fatal(err)
	}
	select {
	case res := <-done:
		if res.code != http.StatusBadRequest || !strings.Contains(res.body, "overlap") {
			t.Fatalf("update after the commit: %d %s", res.code, res.body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("overlapping update did not finish after the first transaction committed")
	}
	kept := loadReport(t, b.ID)
	if kept.Start.UTC().Format(time.RFC3339) != "2026-06-02T10:00:00Z" {
		t.Fatalf("second report moved to %s", kept.Start.UTC().Format(time.RFC3339))
	}
}

func TestPG_PDFDropsLeftoverSecondsOnTheLinesAndKeepsThemInTheTotal(t *testing.T) {
	fx, _, sheets := requirePG(t)
	// Each interval is a minute short of an hour, on its own day, so each
	// printed length is 00:59. Added together the seconds are one extra
	// minute, and the month total is 01:59. The clocks still show the hour.
	if err := testDB.Exec(`
		INSERT INTO report (user_id, customer_id, project_id, start, stop, comment, modified, seq, deleted, invoiced)
		VALUES
			(?, ?, ?, ?::timestamptz, ?::timestamptz, 'leftover-a', now() AT TIME ZONE 'UTC', nextval('report_seq_seq'), false, false),
			(?, ?, ?, ?::timestamptz, ?::timestamptz, 'leftover-b', now() AT TIME ZONE 'UTC', nextval('report_seq_seq'), false, false)`,
		fx.user, fx.customer, fx.projA, "2026-06-02 08:00:50+00", "2026-06-02 09:00:10+00",
		fx.user, fx.customer, fx.projA, "2026-06-03 10:00:40+00", "2026-06-03 11:00:20+00",
	).Error; err != nil {
		t.Fatal(err)
	}
	pdf := callAs(t, fx.user, false, http.MethodGet,
		"/api/timesheets/pdf?month=2026-06&customer_id="+itoa(fx.customer),
		nil, "", "", sheets.PDF)
	mustStatus(t, pdf, http.StatusOK)
	plain := pdfStreams(t, pdf.Body.Bytes())
	for _, s := range []string{"(leftover-a)", "(leftover-b)", "(08:00)", "(09:00)", "(10:00)", "(11:00)", "(00:59)", "(01:59)"} {
		if !bytes.Contains(plain, []byte(s)) {
			t.Fatalf("PDF missing %s", s)
		}
	}
	sum := 59*time.Minute + 20*time.Second + 59*time.Minute + 40*time.Second
	wantHours := "(" + formatDecimalHours(sum) + ")"
	if !bytes.Contains(plain, []byte(wantHours)) {
		t.Fatalf("PDF missing decimal total %s", wantHours)
	}
	if bytes.Contains(plain, []byte("(02:00)")) {
		t.Fatal("PDF rounded the two short intervals up to two hours")
	}
}

const clientLocalSchema = `
CREATE TABLE report (
	_id INTEGER PRIMARY KEY,
	user_id INTEGER NOT NULL DEFAULT 0,
	project_id INTEGER NOT NULL DEFAULT 0,
	customer_id INTEGER NOT NULL DEFAULT 0,
	server_id INTEGER NOT NULL DEFAULT 0,
	comment TEXT NOT NULL DEFAULT '',
	start TEXT NOT NULL DEFAULT '',
	stop TEXT,
	modified TEXT NOT NULL DEFAULT '',
	seq INTEGER NOT NULL DEFAULT 0,
	updated INTEGER NOT NULL DEFAULT 1,
	deleted INTEGER NOT NULL DEFAULT 0,
	conflict INTEGER NOT NULL DEFAULT 0,
	client_uuid TEXT NOT NULL DEFAULT ''
);
CREATE TABLE project (
	_id INTEGER PRIMARY KEY,
	server_id INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE sync_state (
	id INTEGER PRIMARY KEY,
	last_seq INTEGER NOT NULL,
	repair_seq INTEGER NOT NULL
);
INSERT INTO sync_state (id, last_seq, repair_seq) VALUES (1, 0, 0);
`

// clientPendingSQL is Store::listPendingOps, reduced to the client_uuid column.
const clientPendingSQL = `SELECT client_uuid FROM report
WHERE (updated = 1 OR deleted = 1) AND conflict = 0
AND (stop IS NOT NULL AND stop != '' OR deleted = 1)
ORDER BY start`

// clientHold is Store::holdReportForServer.
func clientHold(t *testing.T, db string, localID int64, pushedModified string) {
	t.Helper()
	sqliteExec(t, db, fmt.Sprintf(`
		UPDATE report SET
			conflict = CASE WHEN modified = '%s' THEN 1 ELSE conflict END,
			updated = CASE WHEN modified = '%s' THEN 0 ELSE updated END
		WHERE _id = %d`, pushedModified, pushedModified, localID))
}

// clientServerProject is Store::serverProjectId. ok is false when the local
// project has not been synced, which is when the client skips that report.
func clientServerProject(t *testing.T, db string, localID int64) (int64, bool) {
	t.Helper()
	got := sqliteExec(t, db, fmt.Sprintf(`SELECT server_id FROM project WHERE _id = %d`, localID))
	if got == "" {
		return 0, false
	}
	id := atoi(t, got)
	if id <= 0 {
		return 0, false
	}
	return id, true
}

// clientRepair is Engine::pullFrom in repair mode: at most 10 pages of 50,
// nothing past last_seq, and last_seq itself stays where the incremental pull left it.
func clientRepair(t *testing.T, db, base string) {
	t.Helper()
	after := atoi(t, sqliteExec(t, db, `SELECT repair_seq FROM sync_state WHERE id=1`))
	ceiling := atoi(t, sqliteExec(t, db, `SELECT last_seq FROM sync_state WHERE id=1`))
	pages := 0
	for {
		if pages >= clientRepairPagesSync || after >= ceiling {
			break
		}
		page := desktopPullQuery(t, base, after, fmt.Sprintf("limit=%d", clientPageSize))
		pages++
		if len(page) == 0 {
			if ceiling > after {
				clientSetRepairSeq(t, db, ceiling)
			}
			break
		}
		pageHigh := after
		capped := false
		for _, srv := range page {
			if srv.Seq > ceiling {
				capped = true
				break
			}
			if srv.Seq > pageHigh {
				pageHigh = srv.Seq
			}
			clientRepairOne(t, db, srv)
		}
		if pageHigh <= after && !capped {
			break
		}
		cursor := pageHigh
		if capped {
			cursor = ceiling
		}
		if cursor > after {
			clientSetRepairSeq(t, db, cursor)
		}
		if capped {
			break
		}
		after = pageHigh
		if len(page) < clientPageSize {
			if ceiling > after {
				clientSetRepairSeq(t, db, ceiling)
			}
			break
		}
	}
}

// clientRepairOne is Store::repairCleanReport for the columns this test stores.
func clientRepairOne(t *testing.T, db string, srv dto.LegacyReport) {
	t.Helper()
	found := sqliteExec(t, db, fmt.Sprintf(
		`SELECT _id || ',' || updated || ',' || comment FROM report WHERE server_id = %d`, srv.ID))
	if found == "" {
		return
	}
	parts := strings.SplitN(found, ",", 3)
	if len(parts) != 3 {
		t.Fatalf("local row %q", found)
	}
	localID := atoi(t, parts[0])
	updated := parts[1] == "1"
	if updated {
		return
	}
	if srv.Deleted != 0 {
		sqliteExec(t, db, fmt.Sprintf(`DELETE FROM report WHERE _id = %d`, localID))
		return
	}
	if parts[2] == srv.Comment {
		return
	}
	mod := srv.Modified.UTC().Format(time.RFC3339)
	sqliteExec(t, db, fmt.Sprintf(
		`UPDATE report SET comment='%s', seq=%d, modified='%s', updated=0, deleted=0, conflict=0, server_id=%d WHERE _id=%d`,
		srv.Comment, srv.Seq, mod, srv.ID, localID))
}

func clientSetRepairSeq(t *testing.T, db string, seq int64) {
	t.Helper()
	sqliteExec(t, db, fmt.Sprintf(
		`UPDATE sync_state SET repair_seq = MAX(repair_seq, %d) WHERE id = 1`, seq))
}

func clientShouldSplit(status int) bool {
	return status == http.StatusBadRequest || status == http.StatusNotFound ||
		status == http.StatusMethodNotAllowed || status == http.StatusConflict ||
		status == http.StatusInternalServerError
}

// clientPushBatch is the batch half of Engine::pushOps. A transport error is
// status 0 and split is false, so the caller does not send the reports again
// and does not pull.
func clientPushBatch(base string, body BatchPushRequest) (status int, split bool, err error) {
	raw, err := jsonMarshal(body)
	if err != nil {
		return 0, false, err
	}
	res, err := http.Post(base+"/api/reports/batch", "application/json", bytes.NewReader(raw))
	if err != nil {
		return 0, false, err
	}
	defer res.Body.Close()
	_, _ = io.ReadAll(res.Body)
	return res.StatusCode, clientShouldSplit(res.StatusCode), nil
}

func clientPostCreate(t *testing.T, base string, item BatchCreateItem) (int, string) {
	t.Helper()
	raw, err := jsonMarshal(item)
	if err != nil {
		t.Fatal(err)
	}
	res, err := http.Post(base+"/api/reports", "application/json", bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	buf, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return res.StatusCode, string(buf)
}

func clientTestServer(reports *ReportsHandler, userID int64) *httptest.Server {
	e := echo.New()
	e.Use(func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			c.Set(middleware.ContextUserID, userID)
			c.Set(middleware.ContextIsAdmin, false)
			return next(c)
		}
	})
	e.POST("/api/reports/batch", reports.Batch)
	e.POST("/api/reports", reports.Create)
	e.PUT("/api/reports/:id", reports.Update)
	e.GET("/api/report/sync/:seq", reports.Sync)
	return httptest.NewServer(e)
}

func jsonMarshal(v any) ([]byte, error) {
	return json.Marshal(v)
}
