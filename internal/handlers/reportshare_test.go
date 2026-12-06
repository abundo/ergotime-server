package handlers

import (
	"testing"
	"time"

	"github.com/abundo/ergotime-server/internal/models"
)

func TestPlanDayShareMove_KeepsTheReports(t *testing.T) {
	morningStart := time.Date(2026, 11, 2, 8, 0, 0, 0, time.UTC)
	morningStop := morningStart.Add(2*time.Hour + 30*time.Minute)
	afternoonStart := time.Date(2026, 11, 2, 11, 30, 0, 0, time.UTC)
	afternoonStop := afternoonStart.Add(2 * time.Hour)
	reports := []models.Report{
		{
			ID: 1, UserID: 2, CustomerID: 7, ProjectID: 22,
			Start: morningStart, Stop: &morningStop,
			Comment: "reconfigured border router",
			Lines: []models.ReportLine{
				{ProjectID: 22, Comment: "reconfigured border router"},
				{ProjectID: 66, Comment: "upgraded server"},
			},
		},
		{
			ID: 2, UserID: 2, CustomerID: 7, ProjectID: 22,
			Start: afternoonStart, Stop: &afternoonStop,
			Lines: []models.ReportLine{{ProjectID: 22, Comment: "afternoon note"}},
		},
	}
	current := dayBilling(reports, nil)
	if current[22] != int64((4*time.Hour+30*time.Minute)/time.Second) || current[66] != 0 {
		t.Fatalf("default billing: %v", current)
	}
	got, err := planDayShareMove(current, 22, 66, int64((45*time.Minute)/time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if got[22] != int64((3*time.Hour+45*time.Minute)/time.Second) || got[66] != int64((45*time.Minute)/time.Second) {
		t.Fatalf("shares: %v", got)
	}
	if !reports[0].Start.Equal(morningStart) || !reports[0].Stop.Equal(morningStop) || reports[0].Comment != "reconfigured border router" {
		t.Fatalf("morning report changed: %+v", reports[0])
	}
	if !reports[1].Stop.Equal(afternoonStop) {
		t.Fatalf("afternoon report changed: %+v", reports[1])
	}
}

func TestPlanDayShareMove_NotEnough(t *testing.T) {
	_, err := planDayShareMove(map[int64]int64{1: int64(time.Hour / time.Second)}, 1, 2, int64((2*time.Hour)/time.Second))
	if err == nil {
		t.Fatal("expected not enough time")
	}
}

func TestAdjustShareMap_KeepsTheSplitWhenTimeIsAdded(t *testing.T) {
	shares := map[int64]int64{22: 75 * 60, 66: 30 * 60}
	next, drop := adjustShareMap(shares, 15*60, 22)
	if drop {
		t.Fatal("split should stay")
	}
	if next[22] != 90*60 || next[66] != 30*60 {
		t.Fatalf("shares: %v", next)
	}
	if shares[22] != 75*60 {
		t.Fatal("input map was changed")
	}
}

func TestAdjustShareMap_DropsWhenTheProjectWouldGoNegative(t *testing.T) {
	_, drop := adjustShareMap(map[int64]int64{22: 10 * 60, 66: 30 * 60}, -15*60, 22)
	if !drop {
		t.Fatal("expected the split to be dropped")
	}
}

func TestBillingChanged_CommentOnlyIsNotABillingChange(t *testing.T) {
	start := time.Date(2026, 11, 2, 8, 0, 0, 0, time.UTC)
	stop := start.Add(time.Hour)
	before := &models.Report{
		UserID: 2, CustomerID: 7, ProjectID: 22, Start: start, Stop: &stop,
		Comment: "first",
		Lines:   []models.ReportLine{{ProjectID: 22, Comment: "first"}},
	}
	after := *before
	after.Comment = "second"
	after.Lines = []models.ReportLine{{ProjectID: 22, Comment: "second"}}
	if billingChanged(before, &after) {
		t.Fatal("comment edit changed billing")
	}
	longer := stop.Add(time.Minute)
	after.Stop = &longer
	if !billingChanged(before, &after) {
		t.Fatal("a longer interval should change billing")
	}
}

func TestSamePushedWork_MatchesARetry(t *testing.T) {
	start := time.Date(2026, 11, 2, 8, 0, 0, 0, time.UTC)
	stop := start.Add(time.Hour)
	stored := &models.Report{
		ProjectID: 22, Start: start, Stop: &stop, Comment: "note",
		Lines: []models.ReportLine{{ProjectID: 22, Comment: "note"}},
	}
	if !samePushedWork(stored, 22, start, &stop, "note", stored.Lines) {
		t.Fatal("expected the same work")
	}
	other := stop.Add(time.Minute)
	if samePushedWork(stored, 22, start, &other, "note", stored.Lines) {
		t.Fatal("a different stop matched")
	}
}

func TestReconcileHourHundredths_AddsToTheTotal(t *testing.T) {
	parts := []int64{
		decimalHourHundredths(20 * time.Minute),
		decimalHourHundredths(20 * time.Minute),
		decimalHourHundredths(20 * time.Minute),
	}
	got := reconcileHourHundredths(parts, time.Hour)
	var sum int64
	for _, h := range got {
		sum += h
	}
	if sum != decimalHourHundredths(time.Hour) {
		t.Fatalf("hundredths %d, want %d (%v)", sum, decimalHourHundredths(time.Hour), got)
	}
	if formatDecimalHours(20*time.Minute) != "0.33" || formatDecimalHours(40*time.Minute) != "0.67" {
		t.Fatalf("20m=%s 40m=%s", formatDecimalHours(20*time.Minute), formatDecimalHours(40*time.Minute))
	}
	if formatDecimalHours(90*time.Minute) != "1.50" || formatDecimalHours(time.Hour) != "1.00" {
		t.Fatalf("90m=%s 60m=%s", formatDecimalHours(90*time.Minute), formatDecimalHours(time.Hour))
	}
}

func TestDayBilling_OneProjectCannotSplit(t *testing.T) {
	start := time.Date(2026, 11, 2, 8, 0, 0, 0, time.UTC)
	stop := start.Add(2*time.Hour + 30*time.Minute)
	reports := []models.Report{{
		ProjectID: 22, Start: start, Stop: &stop,
		Lines: []models.ReportLine{{ProjectID: 22, Comment: "worked on xxxx"}},
	}}
	if len(projectsNamedOnReports(reports)) != 1 {
		t.Fatal("expected a single project")
	}
	got := dayBilling(reports, nil)
	if got[22] != int64((2*time.Hour+30*time.Minute)/time.Second) {
		t.Fatalf("got %v", got)
	}
}
