package handlers

import (
	"bytes"
	"math"
	"net/http"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/abundo/ergotime-server/internal/dto"
)

// storedOverlap is one closed report already in the database. The times are
// the overlapping production rows from 2026. They are inserted with SQL, so
// the new overlap check never sees them. That is how the old rows got there.
type storedOverlap struct {
	start, stop, comment string
}

func productionOverlaps2026() [][2]storedOverlap {
	return [][2]storedOverlap{
		{{"2026-01-23T09:12:07Z", "2026-01-23T14:27:46Z", "ov-5933"}, {"2026-01-23T13:02:47Z", "2026-01-23T17:01:24Z", "ov-5935"}},
		{{"2026-01-27T15:25:00Z", "2026-01-27T17:09:00Z", "ov-5938"}, {"2026-01-27T11:30:13Z", "2026-01-27T16:35:51Z", "ov-5939"}},
		{{"2026-04-20T14:55:22Z", "2026-04-20T17:50:53Z", "ov-6038"}, {"2026-04-20T17:50:35Z", "2026-04-20T20:54:53Z", "ov-6039"}},
		{{"2026-08-11T10:30:26Z", "2026-08-11T13:03:09Z", "ov-6120"}, {"2026-08-11T12:15:10Z", "2026-08-11T17:56:52Z", "ov-6121"}},
		{{"2026-11-20T09:05:00Z", "2026-11-20T11:11:00Z", "ov-6202"}, {"2026-11-20T09:58:20Z", "2026-11-20T12:45:33Z", "ov-6203"}},
	}
}

func insertStoredOverlaps(t *testing.T, userID, customerID, projectID int64) map[string]int64 {
	t.Helper()
	ids := map[string]int64{}
	for _, pair := range productionOverlaps2026() {
		for _, row := range pair {
			var id int64
			err := testDB.Raw(`
				INSERT INTO report (user_id, customer_id, project_id, start, stop, comment, modified, seq, deleted, invoiced)
				VALUES (?, ?, ?, ?::timestamptz, ?::timestamptz, ?, now(), nextval('report_seq_seq'), false, false)
				RETURNING _id`,
				userID, customerID, projectID, row.start, row.stop, row.comment,
			).Scan(&id).Error
			if err != nil {
				t.Fatal(err)
			}
			if err := testDB.Exec(
				`INSERT INTO report_line (report_id, project_id, comment, position) VALUES (?, ?, ?, 0)`,
				id, projectID, row.comment,
			).Error; err != nil {
				t.Fatal(err)
			}
			ids[row.comment] = id
		}
	}
	return ids
}

func TestPG_StoredOverlapsStayOnTheMonthlyReportAndBlockNewWrites(t *testing.T) {
	fx, reports, sheets := requirePG(t)
	ids := insertStoredOverlaps(t, fx.user, fx.customer, fx.projA)

	for _, month := range []string{"2026-01", "2026-04", "2026-08", "2026-11"} {
		rec := callAs(t, fx.user, false, http.MethodGet, "/api/reports/monthly?month="+month, nil, "", "", reports.Monthly)
		mustStatus(t, rec, http.StatusOK)
		var body dto.MonthlyReportResponse
		decodeJSON(t, rec, &body)
		sum, merged, comments := overlapMonth(t, month)
		if body.TotalHM != formatHM(sum) {
			t.Fatalf("%s total %s, want the sum of both reports %s", month, body.TotalHM, formatHM(sum))
		}
		var gotSeconds float64
		seen := map[string]bool{}
		for _, cust := range body.Customers {
			for _, day := range cust.Days {
				for _, entry := range day.Entries {
					gotSeconds += entry.Hours * 3600
					for _, note := range entry.Notes {
						seen[note.Comment] = true
					}
				}
			}
		}
		if math.Abs(gotSeconds-sum.Seconds()) > 1 {
			t.Fatalf("%s entry seconds %.1f, want %.0f", month, gotSeconds, sum.Seconds())
		}
		if gotSeconds <= merged.Seconds()+1 {
			t.Fatalf("%s total collapsed the overlap (%.1f seconds, merged %.0f)", month, gotSeconds, merged.Seconds())
		}
		for _, comment := range comments {
			if !seen[comment] {
				t.Fatalf("%s monthly report is missing %s", month, comment)
			}
		}
	}

	pdf := callAs(t, fx.user, false, http.MethodGet,
		"/api/timesheets/pdf?month=2026-01&customer_id="+itoa(fx.customer), nil, "", "", sheets.PDF)
	mustStatus(t, pdf, http.StatusOK)
	plain := pdfStreams(t, pdf.Body.Bytes())
	_, _, january := overlapMonth(t, "2026-01")
	for _, comment := range january {
		if !bytes.Contains(plain, []byte(comment)) {
			t.Fatalf("January PDF missing %s", comment)
		}
	}

	// The minute-aligned row can still have its comment edited. The overlap stays.
	note := callAs(t, fx.user, false, http.MethodPut, "/api/reports/"+itoa(ids["ov-6202"]), map[string]any{
		"project_id": fx.projA,
		"start":      "2026-11-20T09:05:00Z",
		"stop":       "2026-11-20T11:11:00Z",
		"comment":    "ov-6202-note",
		"lines":      []map[string]any{{"project_id": fx.projA, "comment": "ov-6202-note"}},
	}, "id", itoa(ids["ov-6202"]), reports.Update)
	mustStatus(t, note, http.StatusOK)
	if loadReport(t, ids["ov-6203"]).Comment != "ov-6203" {
		t.Fatal("comment edit changed the other overlapping report")
	}

	// A comment edit keeps leftover seconds. Changing the clock still has to land on a minute.
	seconds := callAs(t, fx.user, false, http.MethodPut, "/api/reports/"+itoa(ids["ov-5933"]), map[string]any{
		"project_id": fx.projA,
		"start":      "2026-01-23T09:12:07Z",
		"stop":       "2026-01-23T14:27:46Z",
		"comment":    "ov-5933-note",
		"lines":      []map[string]any{{"project_id": fx.projA, "comment": "ov-5933-note"}},
	}, "id", itoa(ids["ov-5933"]), reports.Update)
	mustStatus(t, seconds, http.StatusOK)
	keptSeconds := loadReport(t, ids["ov-5933"])
	if keptSeconds.Comment != "ov-5933-note" {
		t.Fatalf("comment %q", keptSeconds.Comment)
	}
	if !keptSeconds.Start.Equal(time.Date(2026, 1, 23, 9, 12, 7, 0, time.UTC)) || keptSeconds.Stop == nil || !keptSeconds.Stop.Equal(time.Date(2026, 1, 23, 14, 27, 46, 0, time.UTC)) {
		t.Fatalf("comment edit moved the clocks: %v .. %v", keptSeconds.Start, keptSeconds.Stop)
	}
	shifted := callAs(t, fx.user, false, http.MethodPut, "/api/reports/"+itoa(ids["ov-5933"]), map[string]any{
		"project_id": fx.projA,
		"start":      "2026-01-23T09:12:08Z",
		"stop":       "2026-01-23T14:27:46Z",
		"comment":    "ov-5933-shifted",
		"lines":      []map[string]any{{"project_id": fx.projA, "comment": "ov-5933-shifted"}},
	}, "id", itoa(ids["ov-5933"]), reports.Update)
	mustStatus(t, shifted, http.StatusBadRequest)
	if msg := errorMessage(t, shifted); !strings.Contains(msg, "minute") {
		t.Fatalf("message %q", msg)
	}
	if loadReport(t, ids["ov-5933"]).Comment != "ov-5933-note" {
		t.Fatal("rejected clock edit changed the comment")
	}

	longer := callAs(t, fx.user, false, http.MethodPut, "/api/reports/"+itoa(ids["ov-6202"]), map[string]any{
		"project_id": fx.projA,
		"start":      "2026-11-20T09:05:00Z",
		"stop":       "2026-11-20T12:00:00Z",
		"comment":    "ov-6202-note",
		"lines":      []map[string]any{{"project_id": fx.projA, "comment": "ov-6202-note"}},
	}, "id", itoa(ids["ov-6202"]), reports.Update)
	mustStatus(t, longer, http.StatusBadRequest)
	if msg := errorMessage(t, longer); !strings.Contains(msg, "overlap") {
		t.Fatalf("message %q", msg)
	}
	if got := loadReport(t, ids["ov-6202"]); got.Stop == nil || !got.Stop.Equal(time.Date(2026, 11, 20, 11, 11, 0, 0, time.UTC)) {
		t.Fatalf("rejected length edit stored %v", got.Stop)
	}

	// Ending at 09:58 drops the overlap with the report that starts at 09:58:20.
	shorter := callAs(t, fx.user, false, http.MethodPut, "/api/reports/"+itoa(ids["ov-6202"]), map[string]any{
		"project_id": fx.projA,
		"start":      "2026-11-20T09:05:00Z",
		"stop":       "2026-11-20T09:58:00Z",
		"comment":    "ov-6202-note",
		"lines":      []map[string]any{{"project_id": fx.projA, "comment": "ov-6202-note"}},
	}, "id", itoa(ids["ov-6202"]), reports.Update)
	mustStatus(t, shorter, http.StatusOK)

	fresh := callAs(t, fx.user, false, http.MethodPost, "/api/reports", createBody(
		fx.projA, "2026-11-20T10:00:00Z", "2026-11-20T11:00:00Z", "new-overlap", "new-overlap",
	), "", "", reports.Create)
	mustStatus(t, fresh, http.StatusBadRequest)
	if msg := errorMessage(t, fresh); !strings.Contains(msg, "overlap") {
		t.Fatalf("message %q", msg)
	}
}

func overlapMonth(t *testing.T, month string) (sum, merged time.Duration, comments []string) {
	t.Helper()
	var spans [][2]time.Time
	for _, pair := range productionOverlaps2026() {
		for _, row := range pair {
			start, err := time.Parse(time.RFC3339, row.start)
			if err != nil {
				t.Fatal(err)
			}
			if start.UTC().Format("2006-01") != month {
				continue
			}
			stop, err := time.Parse(time.RFC3339, row.stop)
			if err != nil {
				t.Fatal(err)
			}
			sum += stop.Sub(start)
			spans = append(spans, [2]time.Time{start, stop})
			comments = append(comments, row.comment)
		}
	}
	if len(spans) == 0 {
		t.Fatalf("no overlaps in %s", month)
	}
	sort.Slice(spans, func(i, j int) bool { return spans[i][0].Before(spans[j][0]) })
	curStart, curStop := spans[0][0], spans[0][1]
	for _, span := range spans[1:] {
		if span[0].Before(curStop) {
			if span[1].After(curStop) {
				curStop = span[1]
			}
			continue
		}
		merged += curStop.Sub(curStart)
		curStart, curStop = span[0], span[1]
	}
	merged += curStop.Sub(curStart)
	return sum, merged, comments
}
