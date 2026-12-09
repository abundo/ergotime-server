package handlers

import (
	"errors"
	"time"

	"github.com/abundo/ergotime-server/internal/models"
	"gorm.io/gorm"
)

// Closed reports start and stop on a minute boundary (second and fraction 0)
// and last at least one minute. Stop is the next whole minute, so 12:20 for
// one minute is 12:20:00–12:21:00. An open report may omit stop; its start
// still has to be a whole minute. :59 is not a boundary.
var (
	errStartNotMinute = errors.New("start must be on a minute boundary")
	errStopNotMinute  = errors.New("stop must be on a minute boundary")
	errReportTooShort = errors.New("report must be at least 1 minute")
	errOverlap        = errors.New("report overlaps another report")
	errInvoiced       = errors.New("month is invoiced; unmark it before changing reported time")
	errReportDeleted  = errors.New("report is deleted")
	errSyncConflict   = errors.New("report was changed on the server")
)

func onMinute(t time.Time) bool {
	return t.Second() == 0 && t.Nanosecond() == 0
}

func validateReportTimes(start time.Time, stop *time.Time) error {
	if !onMinute(start) {
		return errStartNotMinute
	}
	if stop == nil {
		return nil
	}
	if !onMinute(*stop) {
		return errStopNotMinute
	}
	if stop.Sub(start) < time.Minute {
		return errReportTooShort
	}
	return nil
}

func attachLines(db *gorm.DB, items []models.Report) error {
	if len(items) == 0 {
		return nil
	}
	ids := make([]int64, 0, len(items))
	for i := range items {
		if items[i].ID > 0 {
			ids = append(ids, items[i].ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	var lines []models.ReportLine
	if err := db.Where("report_id IN ?", ids).Order("position ASC, _id ASC").Find(&lines).Error; err != nil {
		return err
	}
	byReport := map[int64][]models.ReportLine{}
	for _, ln := range lines {
		byReport[ln.ReportID] = append(byReport[ln.ReportID], ln)
	}
	for i := range items {
		items[i].Lines = byReport[items[i].ID]
	}
	return nil
}

func replaceLines(tx *gorm.DB, reportID int64, lines []models.ReportLine) error {
	if err := tx.Where("report_id = ?", reportID).Delete(&models.ReportLine{}).Error; err != nil {
		return err
	}
	if len(lines) == 0 {
		return nil
	}
	for i := range lines {
		lines[i].ID = 0
		lines[i].ReportID = reportID
		lines[i].Position = i
	}
	return tx.Create(&lines).Error
}

// applyLines sets customer, anchor project, comment, and lines from the request.
// When LinesSet is false, the single project_id and comment are the only line.
func applyLines(tx *gorm.DB, item *models.Report) error {
	inputs := make([]models.LineInput, 0, len(item.Lines))
	if item.LinesSet {
		for _, ln := range item.Lines {
			inputs = append(inputs, models.LineInput{ProjectID: ln.ProjectID, Comment: ln.Comment})
		}
	} else if item.ProjectID > 0 {
		inputs = append(inputs, models.LineInput{ProjectID: item.ProjectID, Comment: item.Comment})
	}
	if len(inputs) == 0 {
		return models.ErrNoReportLine
	}
	ids := make([]int64, 0, len(inputs))
	seen := map[int64]bool{}
	for _, in := range inputs {
		if in.ProjectID > 0 && !seen[in.ProjectID] {
			seen[in.ProjectID] = true
			ids = append(ids, in.ProjectID)
		}
	}
	var projects []models.Project
	if len(ids) > 0 {
		if err := tx.Where("_id IN ?", ids).Find(&projects).Error; err != nil {
			return err
		}
	}
	customerID, anchor, comment, lines, err := models.NormalizeReportLines(projects, inputs, item.ProjectID)
	if err != nil {
		return err
	}
	item.CustomerID = customerID
	item.ProjectID = anchor
	item.Comment = comment
	item.Lines = lines
	return nil
}

func sameInstants(before, after *models.Report) bool {
	if before == nil || after == nil {
		return false
	}
	return before.Start.UTC().Equal(after.Start.UTC()) && sameStopTime(before.Stop, after.Stop)
}

func sameStopTime(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.UTC().Equal(b.UTC())
}

// billingChanged is true when the save can change which hours are billed.
// A comment-only edit is not a billing change.
func billingChanged(before, after *models.Report) bool {
	if after == nil {
		return before != nil && before.Stop != nil
	}
	if before == nil {
		return after.Stop != nil
	}
	if before.UserID != after.UserID || before.CustomerID != after.CustomerID || before.ProjectID != after.ProjectID {
		return true
	}
	if !before.Start.UTC().Equal(after.Start.UTC()) || !sameStopTime(before.Stop, after.Stop) {
		return true
	}
	if len(before.Lines) != len(after.Lines) {
		return true
	}
	for i := range before.Lines {
		if before.Lines[i].ProjectID != after.Lines[i].ProjectID {
			return true
		}
	}
	return false
}

// samePushedWork reports whether the stored row already has the times and
// project notes the client is sending. A retry after a lost response matches
// and is not a second edit.
func samePushedWork(stored *models.Report, projectID int64, start time.Time, stop *time.Time, comment string, lines []models.ReportLine) bool {
	if stored == nil || stored.ProjectID != projectID || !stored.Start.UTC().Equal(start.UTC()) || !sameStopTime(stored.Stop, stop) {
		return false
	}
	if len(lines) == 0 {
		return stored.Comment == comment && len(stored.Lines) <= 1
	}
	if len(stored.Lines) != len(lines) {
		return false
	}
	for i := range lines {
		if stored.Lines[i].ProjectID != lines[i].ProjectID || stored.Lines[i].Comment != lines[i].Comment {
			return false
		}
	}
	return true
}

// laterMinuteOfSameReport is a desktop save of a report this server already
// has, with the same start and a later stop. The installed client keeps the
// sequence from the shorter copy, and saving again sends that old sequence.
// Refusing it puts the conflict flag back and the longer interval never lands.
// A different comment on the same clocks stays a conflict.
func laterMinuteOfSameReport(stored *models.Report, start time.Time, stop *time.Time, clientUUID string) bool {
	if stored == nil || stop == nil || !stored.Start.UTC().Equal(start.UTC()) {
		return false
	}
	if stored.ClientUUID != nil && *stored.ClientUUID != "" && clientUUID != "" && *stored.ClientUUID != clientUUID {
		return false
	}
	if stored.Stop != nil && !stop.UTC().After(stored.Stop.UTC()) {
		return false
	}
	return true
}

func userLocation(tx *gorm.DB, userID int64) *time.Location {
	loc := time.UTC
	if userID == 0 || tx == nil {
		return loc
	}
	var tz string
	_ = tx.Model(&models.User{}).Where("_id = ?", userID).Pluck("timezone", &tz).Error
	if tz == "" {
		return loc
	}
	if loaded, err := time.LoadLocation(tz); err == nil {
		return loaded
	}
	return loc
}

func shareDayStrings(tx *gorm.DB, r *models.Report) []string {
	if r == nil || r.Start.IsZero() {
		return nil
	}
	days := []string{r.Start.UTC().Format("2006-01-02")}
	if local := r.Start.In(userLocation(tx, r.UserID)).Format("2006-01-02"); local != days[0] {
		days = append(days, local)
	}
	return days
}

func monthHasInvoiced(tx *gorm.DB, userID, customerID int64, start time.Time) (bool, error) {
	if tx == nil || userID == 0 || customerID == 0 || start.IsZero() {
		return false, nil
	}
	loc := userLocation(tx, userID)
	local := start.In(loc)
	monthStart := time.Date(local.Year(), local.Month(), 1, 0, 0, 0, 0, loc)
	monthEnd := monthStart.AddDate(0, 1, 0)
	var n int64
	err := tx.Model(&models.Report{}).Where(
		`user_id = ? AND deleted = ? AND invoiced = ? AND stop IS NOT NULL AND start >= ? AND start < ?
		 AND (customer_id = ? OR project_id IN (SELECT _id FROM project WHERE customer_id = ?))`,
		userID, false, true, monthStart.UTC(), monthEnd.UTC(), customerID, customerID,
	).Count(&n).Error
	return n > 0, err
}

func rejectIfInvoiced(tx *gorm.DB, reports ...*models.Report) error {
	for _, r := range reports {
		if r == nil || r.Stop == nil || r.UserID == 0 || r.CustomerID == 0 {
			continue
		}
		frozen, err := monthHasInvoiced(tx, r.UserID, r.CustomerID, r.Start)
		if err != nil {
			return err
		}
		if frozen {
			return errInvoiced
		}
	}
	return nil
}

func reportOverlaps(tx *gorm.DB, item *models.Report) error {
	if item == nil || item.Stop == nil || item.UserID == 0 {
		return nil
	}
	// Two saves can both see no overlap before either commits. The lock is
	// held to the end of this transaction, so the second save waits and then
	// sees the first row. Existing overlaps already stored are left as they are.
	if err := tx.Exec("SELECT pg_advisory_xact_lock(1001, ?::integer)", int32(item.UserID)).Error; err != nil {
		return err
	}
	var n int64
	err := tx.Model(&models.Report{}).Where(
		"user_id = ? AND deleted = ? AND _id <> ? AND stop IS NOT NULL AND start < ? AND stop > ?",
		item.UserID, false, item.ID, item.Stop.UTC(), item.Start.UTC(),
	).Count(&n).Error
	if err != nil {
		return err
	}
	if n > 0 {
		return errOverlap
	}
	return nil
}

func writeReport(tx *gorm.DB, before *models.Report, item *models.Report, isNew bool) error {
	if err := applyLines(tx, item); err != nil {
		return err
	}
	// Instants are stored as UTC. timestamptz keeps the instant; the location
	// on the Go value is what later JSON and day-bucketing start from.
	item.Start = item.Start.UTC()
	if item.Stop != nil {
		stop := item.Stop.UTC()
		item.Stop = &stop
	}
	// A spelling fix sends the stored instants back. Reports already saved
	// with leftover seconds stay that way until the clock itself changes.
	if !sameInstants(before, item) {
		if err := validateReportTimes(item.Start, item.Stop); err != nil {
			return err
		}
	}
	if !isNew && before != nil && before.Deleted {
		return errReportDeleted
	}
	if !item.Modified.IsZero() {
		item.Modified = item.Modified.UTC()
	}
	changed := billingChanged(before, item)
	if changed {
		if err := reportOverlaps(tx, item); err != nil {
			return err
		}
		if err := rejectIfInvoiced(tx, before, item); err != nil {
			return err
		}
	}
	if isNew {
		if err := tx.Create(item).Error; err != nil {
			return err
		}
	} else if err := tx.Save(item).Error; err != nil {
		return err
	}
	if err := replaceLines(tx, item.ID, item.Lines); err != nil {
		return err
	}
	if !changed {
		return nil
	}
	// A comment edit leaves the day's billing split alone. A longer or shorter
	// interval keeps the split and moves the difference onto this report's project.
	return rebaseDayShares(tx, before, item)
}

func rebaseDayShares(tx *gorm.DB, before, after *models.Report) error {
	type key struct {
		user, customer int64
		day            string
	}
	type adj struct {
		delta  int64
		anchor int64
	}
	deltas := map[key]adj{}
	add := func(r *models.Report, sign int64) error {
		if r == nil || r.Stop == nil || r.UserID == 0 || r.CustomerID == 0 {
			return nil
		}
		dur := durationSeconds(*r)
		if dur == 0 || sign == 0 {
			return nil
		}
		anchor := anchorProjectID(*r)
		for _, day := range shareDayStrings(tx, r) {
			k := key{r.UserID, r.CustomerID, day}
			a := deltas[k]
			a.delta += sign * dur
			if sign > 0 || a.anchor == 0 {
				a.anchor = anchor
			}
			deltas[k] = a
		}
		return nil
	}
	if err := add(before, -1); err != nil {
		return err
	}
	if err := add(after, 1); err != nil {
		return err
	}
	for k, a := range deltas {
		if a.delta == 0 {
			continue
		}
		if err := applyShareDelta(tx, k.user, k.customer, k.day, a.delta, a.anchor); err != nil {
			return err
		}
	}
	return nil
}

// adjustShareMap adds delta seconds to anchor. It drops the split when the
// result cannot be billed (a negative project, or no seconds left).
func adjustShareMap(shares map[int64]int64, delta, anchor int64) (map[int64]int64, bool) {
	if len(shares) == 0 || delta == 0 {
		return shares, false
	}
	if anchor <= 0 {
		return nil, true
	}
	next := make(map[int64]int64, len(shares)+1)
	for id, sec := range shares {
		if sec > 0 {
			next[id] = sec
		}
	}
	next[anchor] += delta
	for _, sec := range next {
		if sec < 0 {
			return nil, true
		}
	}
	if next[anchor] == 0 {
		delete(next, anchor)
	}
	if len(next) == 0 {
		return nil, true
	}
	return next, false
}

func applyShareDelta(tx *gorm.DB, userID, customerID int64, day string, delta, anchor int64) error {
	var rows []models.DayShare
	if err := tx.Where("user_id = ? AND customer_id = ? AND day = ?", userID, customerID, day).
		Find(&rows).Error; err != nil {
		return err
	}
	if len(rows) == 0 {
		return nil
	}
	shares := make(map[int64]int64, len(rows))
	for _, row := range rows {
		if row.Seconds > 0 {
			shares[row.ProjectID] += row.Seconds
		}
	}
	next, drop := adjustShareMap(shares, delta, anchor)
	if drop {
		return tx.Where("user_id = ? AND customer_id = ? AND day = ?", userID, customerID, day).
			Delete(&models.DayShare{}).Error
	}
	if err := tx.Where("user_id = ? AND customer_id = ? AND day = ?", userID, customerID, day).
		Delete(&models.DayShare{}).Error; err != nil {
		return err
	}
	out := make([]models.DayShare, 0, len(next))
	for pid, sec := range next {
		if pid <= 0 || sec <= 0 {
			continue
		}
		out = append(out, models.DayShare{
			UserID: userID, CustomerID: customerID, Day: day, ProjectID: pid, Seconds: sec,
		})
	}
	if len(out) == 0 {
		return nil
	}
	return tx.Create(&out).Error
}

func lineError(err error) (string, bool) {
	switch {
	case errors.Is(err, models.ErrNoReportLine):
		return "project_id is required", true
	case errors.Is(err, models.ErrUnknownProject):
		return "project not found", true
	case errors.Is(err, models.ErrMixedCustomer):
		return err.Error(), true
	case errors.Is(err, errStartNotMinute), errors.Is(err, errStopNotMinute), errors.Is(err, errReportTooShort):
		return err.Error(), true
	case errors.Is(err, errOverlap), errors.Is(err, errInvoiced), errors.Is(err, errReportDeleted), errors.Is(err, errSyncConflict):
		return err.Error(), true
	default:
		return "", false
	}
}
