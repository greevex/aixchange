package hub

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

var reRelDue = regexp.MustCompile(`^\+?(\d{1,3})([dhw])$`)

// NormDue приводит срок к YYYY-MM-DD или RFC3339 (UTC); ok=false — формат не распознан.
// Относительные формы для агентов: today, tomorrow, +3d (дни), +2w (недели), +6h (часы, со временем).
func NormDue(s string) (string, bool) {
	return normDueAt(s, time.Now())
}

func normDueAt(s string, now time.Time) (string, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", true
	}
	now = now.UTC()
	switch strings.ToLower(s) {
	case "today":
		return now.Format("2006-01-02"), true
	case "tomorrow":
		return now.AddDate(0, 0, 1).Format("2006-01-02"), true
	}
	if m := reRelDue.FindStringSubmatch(strings.ToLower(s)); m != nil {
		n, _ := strconv.Atoi(m[1])
		switch m[2] {
		case "d":
			return now.AddDate(0, 0, n).Format("2006-01-02"), true
		case "w":
			return now.AddDate(0, 0, 7*n).Format("2006-01-02"), true
		case "h":
			return now.Add(time.Duration(n) * time.Hour).Truncate(time.Minute).Format(time.RFC3339), true
		}
	}
	if t, err := time.Parse("2006-01-02", s); err == nil {
		return t.Format("2006-01-02"), true
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC().Format(time.RFC3339), true
	}
	return "", false
}

// IsOverdue: срок-дата просрочен со следующего дня (UTC), срок со временем — с этого момента.
func IsOverdue(due string, now time.Time) bool {
	switch {
	case due == "":
		return false
	case len(due) == 10:
		return due < now.UTC().Format("2006-01-02")
	}
	t, err := time.Parse(time.RFC3339, due)
	return err == nil && t.Before(now)
}
