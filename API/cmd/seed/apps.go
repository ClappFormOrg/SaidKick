package main

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/ClappFormOrg/SaidKick/API/internal/db/models"
	"github.com/ClappFormOrg/SaidKick/API/internal/manifest"
	"github.com/ClappFormOrg/SaidKick/API/internal/valuesschema"
	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// seedApp is one entry of the seed file's "apps" array: a registered
// application plus the versions that have been submitted for audit. An app
// is identified by its slug; re-running the seed updates it in place.
type seedApp struct {
	Slug             string `json:"slug"`
	OrganizationSlug string `json:"organization_slug"`
	OwnerEmail       string `json:"owner_email"`

	GitHub seedRepo `json:"github"`

	State          string   `json:"state"`
	RepoLinkState  string   `json:"repo_link_state"`
	CreatedDaysAgo *float64 `json:"created_days_ago"`
	UpdatedDaysAgo *float64 `json:"updated_days_ago"`

	Versions []seedVersion `json:"versions"`
}

// seedRepo is the GitHub linkage. Nothing contacts GitHub during a seed, so
// the repository only has to look right.
type seedRepo struct {
	Owner          string `json:"owner"`
	Name           string `json:"name"`
	DefaultBranch  string `json:"default_branch"`
	InstallationID int64  `json:"installation_id"`
}

// seedVersion is one submitted commit of an app. GitSHA is derived from the
// slug and the ref when the seed file leaves it out, so the same seed always
// resolves to the same version row.
type seedVersion struct {
	GitRef string `json:"git_ref"`
	GitSHA string `json:"git_sha"`
	State  string `json:"state"`

	// ChartVersion is what the catalogue shows as the app's version, and
	// AppVersion is the upstream application version in Chart.yaml.
	ChartVersion string `json:"chart_version"`
	AppVersion   string `json:"app_version"`

	CreatedDaysAgo   *float64 `json:"created_days_ago"`
	PublishedDaysAgo *float64 `json:"published_days_ago"`

	// Manifest is a partial appstore.yaml: everything the seed file leaves
	// out is filled in by manifestWithDefaults.
	Manifest manifest.AppManifest `json:"manifest"`

	// ValuesSchema is the chart's values.schema.json, the one the deploy
	// form is generated from. ValuesSchemaFile reads it from a file next to
	// the seed file instead, which keeps a real chart's schema out of the
	// seed file. Either may be left out: the default is defaultValuesSchema.
	ValuesSchema     json.RawMessage `json:"values_schema"`
	ValuesSchemaFile string          `json:"values_schema_file"`

	Audit seedAudit `json:"audit"`
}

// seedAudit is the audit package of one version: what Stage-1 made of it,
// what the auditors said about it, and how it was decided.
type seedAudit struct {
	AutoValidationState  string   `json:"auto_validation_state"`
	AutoValidationErrors []string `json:"auto_validation_errors"`

	FormVersion   string          `json:"form_version"`
	FormResponses json.RawMessage `json:"form_responses"`

	Comments []seedAuditComment `json:"comments"`
	Decision *seedAuditDecision `json:"decision"`
}

type seedAuditComment struct {
	AuthorEmail string   `json:"author_email"`
	Body        string   `json:"body"`
	DaysAgo     *float64 `json:"days_ago"`
}

type seedAuditDecision struct {
	Decision string `json:"decision"`
	// Rationale is checked for a minimum length by the database, so a
	// one-word verdict is refused here with a clearer message.
	Rationale      string   `json:"rationale"`
	DecidedByEmail string   `json:"decided_by_email"`
	DecidedDaysAgo *float64 `json:"decided_days_ago"`
}

// minRationaleLength mirrors the audit_decisions CHECK constraint.
const minRationaleLength = 20

// applyApps upserts every app in the seed file with its versions, audit
// submissions, evidence, comments and decisions.
func applyApps(r *resolver, apps []seedApp) error {
	for _, sa := range apps {
		app, err := applyApp(r, sa)
		if err != nil {
			return fmt.Errorf("app %q: %w", sa.Slug, err)
		}
		r.apps[app.Slug] = app
		slog.Info("app applied", "slug", app.Slug, "id", app.ID, "state", app.State, "versions", len(sa.Versions))
	}
	return nil
}

func applyApp(r *resolver, sa seedApp) (models.App, error) {
	if sa.Slug == "" {
		return models.App{}, fmt.Errorf("slug is required")
	}
	if err := oneOf("state", sa.State, models.AllAppStates); err != nil {
		return models.App{}, err
	}
	org, err := r.org(sa.OrganizationSlug)
	if err != nil {
		return models.App{}, err
	}
	owner, err := r.user(sa.OwnerEmail)
	if err != nil {
		return models.App{}, err
	}

	repoLink := models.RepoConnected
	if sa.RepoLinkState != "" {
		repoLink = models.RepoLinkState(sa.RepoLinkState)
	}
	branch := sa.GitHub.DefaultBranch
	if branch == "" {
		branch = "main"
	}
	createdAt := daysAgoOr(sa.CreatedDaysAgo, seedNow)

	app := models.App{
		Slug:                 sa.Slug,
		OwningOrganizationID: org.ID,
		OwningUserID:         owner.ID,
		GitHubInstallationID: sa.GitHub.InstallationID,
		GitHubRepoOwner:      sa.GitHub.Owner,
		GitHubRepoName:       sa.GitHub.Name,
		GitHubDefaultBranch:  branch,
		State:                models.AppState(sa.State),
		RepoLinkState:        repoLink,
		CreatedAt:            createdAt,
		UpdatedAt:            daysAgoOr(sa.UpdatedDaysAgo, createdAt),
	}

	var existing models.App
	err = r.db.RW.WithContext(r.ctx).First(&existing, "slug = ?", sa.Slug).Error
	switch {
	case notFound(err):
		if err := r.db.RW.WithContext(r.ctx).Create(&app).Error; err != nil {
			return models.App{}, fmt.Errorf("create: %w", err)
		}
	case err != nil:
		return models.App{}, fmt.Errorf("lookup: %w", err)
	default:
		app.ID = existing.ID
		if err := r.db.RW.WithContext(r.ctx).Model(&existing).Select(
			"owning_organization_id", "owning_user_id", "github_installation_id",
			"github_repo_owner", "github_repo_name", "github_default_branch",
			"state", "repo_link_state", "created_at", "updated_at",
		).Updates(app).Error; err != nil {
			return models.App{}, fmt.Errorf("update: %w", err)
		}
	}

	// The catalogue reads everything it shows off the published version, so
	// the app's pointer to it is set from whichever version the seed file
	// marks published last.
	var publishedID *uuid.UUID
	for _, sv := range sa.Versions {
		version, err := applyVersion(r, app, sv)
		if err != nil {
			return models.App{}, fmt.Errorf("version %q: %w", sv.GitRef, err)
		}
		if version.State == models.AppVersionPublished {
			id := version.ID
			publishedID = &id
		}
	}
	if publishedID != nil {
		if err := r.db.RW.WithContext(r.ctx).Model(&models.App{}).
			Where("id = ?", app.ID).
			Update("current_published_version_id", *publishedID).Error; err != nil {
			return models.App{}, fmt.Errorf("set current published version: %w", err)
		}
		app.CurrentPublishedVersionID = publishedID
	}
	return app, nil
}

// applyVersion upserts one app version together with the audit submission it
// points at. The two rows reference each other and neither side carries a
// database-level foreign key (see models.AppVersion), so both ids are minted
// up-front and written in one transaction, the same way the API's
// CreateAppVersion handler does it.
func applyVersion(r *resolver, app models.App, sv seedVersion) (models.AppVersion, error) {
	if sv.GitRef == "" {
		return models.AppVersion{}, fmt.Errorf("git_ref is required")
	}
	if err := oneOf("state", sv.State, models.AllAppVersionStates); err != nil {
		return models.AppVersion{}, err
	}
	if err := oneOf("audit.auto_validation_state", sv.Audit.AutoValidationState,
		[]models.AutoValidationState{models.AutoValPending, models.AutoValPassed, models.AutoValFailed}); err != nil {
		return models.AppVersion{}, err
	}

	sha := sv.GitSHA
	if sha == "" {
		sha = fakeSHA(app.Slug, sv.GitRef)
	}

	man := manifestWithDefaults(app.Slug, sv.Manifest)
	manifestJSON, err := json.Marshal(man)
	if err != nil {
		return models.AppVersion{}, fmt.Errorf("marshal manifest: %w", err)
	}

	schema := sv.ValuesSchema
	if sv.ValuesSchemaFile != "" {
		raw, err := os.ReadFile(filepath.Join(r.baseDir, sv.ValuesSchemaFile))
		if err != nil {
			return models.AppVersion{}, fmt.Errorf("values_schema_file: %w", err)
		}
		schema = raw
	}
	if len(schema) == 0 {
		schema = defaultValuesSchema
	}
	// A schema the deploy-time validator cannot compile would make the app
	// undeployable, which is a broken demo rather than a realistic one.
	if err := valuesschema.Enforceable(schema); err != nil {
		return models.AppVersion{}, fmt.Errorf("values_schema: %w", err)
	}

	chartVersion := sv.ChartVersion
	if chartVersion == "" {
		chartVersion = "0.1.0"
	}
	appVersion := sv.AppVersion
	if appVersion == "" {
		appVersion = chartVersion
	}
	chartJSON, err := json.Marshal(map[string]any{
		"name":        app.Slug,
		"version":     chartVersion,
		"appVersion":  appVersion,
		"description": man.Metadata.DisplayName,
		"type":        "application",
	})
	if err != nil {
		return models.AppVersion{}, fmt.Errorf("marshal chart metadata: %w", err)
	}

	formResponses := sv.Audit.FormResponses
	if len(formResponses) == 0 {
		formResponses = json.RawMessage("{}")
	}
	formVersion := sv.Audit.FormVersion
	if formVersion == "" {
		formVersion = "v1.0"
	}
	var validationErrors datatypes.JSON
	if len(sv.Audit.AutoValidationErrors) > 0 {
		raw, err := json.Marshal(sv.Audit.AutoValidationErrors)
		if err != nil {
			return models.AppVersion{}, fmt.Errorf("marshal auto_validation_errors: %w", err)
		}
		validationErrors = raw
	}

	evidence := evidenceFor(man)
	evidenceJSON, err := json.Marshal(evidence)
	if err != nil {
		return models.AppVersion{}, fmt.Errorf("marshal evidence files: %w", err)
	}

	createdAt := daysAgoOr(sv.CreatedDaysAgo, app.CreatedAt)
	var publishedAt *time.Time
	if sv.State == string(models.AppVersionPublished) {
		t := daysAgoOr(sv.PublishedDaysAgo, createdAt)
		publishedAt = &t
	}

	// Reuse the ids of a version this seed already created, so a re-run
	// updates the same rows instead of stacking duplicates.
	var existing models.AppVersion
	lookupErr := r.db.RW.WithContext(r.ctx).
		First(&existing, "app_id = ? AND git_sha = ?", app.ID, sha).Error
	if lookupErr != nil && !notFound(lookupErr) {
		return models.AppVersion{}, fmt.Errorf("lookup: %w", lookupErr)
	}
	versionID, submissionID := existing.ID, existing.AuditSubmissionID
	if notFound(lookupErr) {
		if versionID, err = uuid.NewV7(); err != nil {
			return models.AppVersion{}, fmt.Errorf("mint version id: %w", err)
		}
		if submissionID, err = uuid.NewV7(); err != nil {
			return models.AppVersion{}, fmt.Errorf("mint submission id: %w", err)
		}
	}

	submission := models.AuditSubmission{
		AppVersionID:         versionID,
		FormResponses:        datatypes.JSON(formResponses),
		FormVersion:          formVersion,
		EvidenceFiles:        datatypes.JSON(evidenceJSON),
		AutoValidationState:  models.AutoValidationState(sv.Audit.AutoValidationState),
		AutoValidationErrors: validationErrors,
		CreatedAt:            createdAt,
	}
	submission.ID = submissionID

	version := models.AppVersion{
		AppID:             app.ID,
		GitRef:            sv.GitRef,
		GitSHA:            sha,
		AppstoreYAML:      datatypes.JSON(manifestJSON),
		ValuesSchema:      datatypes.JSON(schema),
		ChartMetadata:     datatypes.JSON(chartJSON),
		AuditSubmissionID: submissionID,
		State:             models.AppVersionState(sv.State),
		PublishedAt:       publishedAt,
		CreatedAt:         createdAt,
	}
	version.ID = versionID

	err = r.db.RW.WithContext(r.ctx).Transaction(func(tx *gorm.DB) error {
		if notFound(lookupErr) {
			if err := tx.Create(&submission).Error; err != nil {
				return fmt.Errorf("create submission: %w", err)
			}
			if err := tx.Create(&version).Error; err != nil {
				return fmt.Errorf("create version: %w", err)
			}
		} else {
			if err := tx.Model(&models.AuditSubmission{}).Where("id = ?", submissionID).
				Updates(map[string]any{
					"form_responses":         submission.FormResponses,
					"form_version":           submission.FormVersion,
					"evidence_files":         submission.EvidenceFiles,
					"auto_validation_state":  submission.AutoValidationState,
					"auto_validation_errors": submission.AutoValidationErrors,
					"created_at":             submission.CreatedAt,
				}).Error; err != nil {
				return fmt.Errorf("update submission: %w", err)
			}
			if err := tx.Model(&models.AppVersion{}).Where("id = ?", versionID).
				Updates(map[string]any{
					"git_ref":        version.GitRef,
					"appstore_yaml":  version.AppstoreYAML,
					"values_schema":  version.ValuesSchema,
					"chart_metadata": version.ChartMetadata,
					"state":          version.State,
					"published_at":   version.PublishedAt,
					"created_at":     version.CreatedAt,
				}).Error; err != nil {
				return fmt.Errorf("update version: %w", err)
			}
		}
		return storeEvidence(tx, submissionID, evidence)
	})
	if err != nil {
		return models.AppVersion{}, err
	}

	if err := applyAuditComments(r, submissionID, sv.Audit.Comments); err != nil {
		return models.AppVersion{}, err
	}
	if err := applyAuditDecision(r, submissionID, sv.Audit.Decision); err != nil {
		return models.AppVersion{}, err
	}
	return version, nil
}

// applyAuditComments appends the review notes on one submission. Comments are
// append-only in the product, so a comment this seed already wrote is left
// alone rather than rewritten.
func applyAuditComments(r *resolver, submissionID uuid.UUID, comments []seedAuditComment) error {
	for _, sc := range comments {
		author, err := r.user(sc.AuthorEmail)
		if err != nil {
			return fmt.Errorf("comment author: %w", err)
		}
		var count int64
		if err := r.db.RW.WithContext(r.ctx).Model(&models.AuditComment{}).
			Where("audit_submission_id = ? AND author_user_id = ? AND body = ?", submissionID, author.ID, sc.Body).
			Count(&count).Error; err != nil {
			return fmt.Errorf("count comments: %w", err)
		}
		if count > 0 {
			continue
		}
		comment := models.AuditComment{
			AuditSubmissionID: submissionID,
			AuthorUserID:      author.ID,
			Body:              sc.Body,
			CreatedAt:         daysAgoOr(sc.DaysAgo, seedNow),
		}
		if err := r.db.RW.WithContext(r.ctx).Create(&comment).Error; err != nil {
			return fmt.Errorf("create comment: %w", err)
		}
	}
	return nil
}

// applyAuditDecision records the auditor's verdict. A submission holds at
// most one decision, so an existing one is updated in place.
func applyAuditDecision(r *resolver, submissionID uuid.UUID, sd *seedAuditDecision) error {
	if sd == nil {
		return nil
	}
	if err := oneOf("audit.decision.decision", sd.Decision,
		[]models.Decision{models.DecisionApprove, models.DecisionRequestChanges, models.DecisionReject}); err != nil {
		return err
	}
	if len(sd.Rationale) < minRationaleLength {
		return fmt.Errorf("audit.decision.rationale must be at least %d characters", minRationaleLength)
	}
	decider, err := r.user(sd.DecidedByEmail)
	if err != nil {
		return fmt.Errorf("audit.decision.decided_by_email: %w", err)
	}

	decision := models.AuditDecision{
		AuditSubmissionID: submissionID,
		Decision:          models.Decision(sd.Decision),
		Rationale:         sd.Rationale,
		DecidedByUserID:   decider.ID,
		DecidedAt:         daysAgoOr(sd.DecidedDaysAgo, seedNow),
	}

	var existing models.AuditDecision
	lookupErr := r.db.RW.WithContext(r.ctx).
		First(&existing, "audit_submission_id = ?", submissionID).Error
	switch {
	case notFound(lookupErr):
		if err := r.db.RW.WithContext(r.ctx).Create(&decision).Error; err != nil {
			return fmt.Errorf("create decision: %w", err)
		}
	case lookupErr != nil:
		return fmt.Errorf("lookup decision: %w", lookupErr)
	default:
		if err := r.db.RW.WithContext(r.ctx).Model(&existing).Updates(map[string]any{
			"decision":           decision.Decision,
			"rationale":          decision.Rationale,
			"decided_by_user_id": decision.DecidedByUserID,
			"decided_at":         decision.DecidedAt,
		}).Error; err != nil {
			return fmt.Errorf("update decision: %w", err)
		}
	}
	return nil
}
