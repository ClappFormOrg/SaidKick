package main

import (
	"fmt"
	"log/slog"
	"slices"

	"github.com/ClappFormOrg/SaidKick/API/internal/db/models"
)

// advisorySeverities are the three levels the dashboard renders.
var advisorySeverities = []string{"info", "warning", "critical"}

// seedAdvisory is one entry of the seed file's "advisories" array: a notice
// on the dashboard of everyone with a session. It is identified by its
// title, so re-running the seed updates the same notice.
type seedAdvisory struct {
	Title    string `json:"title"`
	Body     string `json:"body"`
	Severity string `json:"severity"`
	// AppSlug scopes the advisory to one application; left out it is
	// platform-wide.
	AppSlug string `json:"app_slug"`

	PublishedDaysAgo *float64 `json:"published_days_ago"`
	ExpiresInDays    *float64 `json:"expires_in_days"`
}

// applyAdvisories upserts the dashboard notices.
func applyAdvisories(r *resolver, advisories []seedAdvisory) error {
	for _, sa := range advisories {
		if sa.Title == "" {
			return fmt.Errorf("advisory: title is required")
		}
		if !slices.Contains(advisorySeverities, sa.Severity) {
			return fmt.Errorf("advisory %q: severity %q is not one of info, warning, critical", sa.Title, sa.Severity)
		}

		advisory := models.Advisory{
			Title:       sa.Title,
			Body:        sa.Body,
			Severity:    sa.Severity,
			AppSlug:     ptr(sa.AppSlug),
			PublishedAt: daysAgoOr(sa.PublishedDaysAgo, seedNow),
			ExpiresAt:   inDays(sa.ExpiresInDays),
		}

		var existing models.Advisory
		err := r.db.RW.WithContext(r.ctx).First(&existing, "title = ?", sa.Title).Error
		switch {
		case notFound(err):
			if err := r.db.RW.WithContext(r.ctx).Create(&advisory).Error; err != nil {
				return fmt.Errorf("advisory %q: create: %w", sa.Title, err)
			}
		case err != nil:
			return fmt.Errorf("advisory %q: lookup: %w", sa.Title, err)
		default:
			if err := r.db.RW.WithContext(r.ctx).Model(&existing).Select(
				"body", "severity", "app_slug", "published_at", "expires_at",
			).Updates(advisory).Error; err != nil {
				return fmt.Errorf("advisory %q: update: %w", sa.Title, err)
			}
		}
		slog.Info("advisory applied", "title", sa.Title, "severity", sa.Severity)
	}
	return nil
}
