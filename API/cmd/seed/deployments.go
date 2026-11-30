package main

import (
	"encoding/json"
	"fmt"
	"log/slog"

	"github.com/ClappFormOrg/SaidKick/API/internal/db/models"
	"github.com/ClappFormOrg/SaidKick/API/internal/valuesschema"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// seedDeployment is one entry of the seed file's "deployments" array: one
// version of one app running on one cluster. It is identified by app,
// cluster and namespace, the same triple the API refuses to duplicate.
type seedDeployment struct {
	AppSlug          string `json:"app_slug"`
	VersionGitRef    string `json:"version_git_ref"`
	ClusterName      string `json:"cluster_name"`
	OrganizationSlug string `json:"organization_slug"`
	DeployerEmail    string `json:"deployer_email"`

	// Namespace is the bare label a deployer types; the organisation prefix
	// the API adds is applied here too.
	Namespace string `json:"namespace"`

	State  string          `json:"state"`
	Values json.RawMessage `json:"values"`

	CreatedDaysAgo         *float64 `json:"created_days_ago"`
	LastStateChangeDaysAgo *float64 `json:"last_state_change_days_ago"`
}

// applyDeployments upserts every deployment in the seed file.
func applyDeployments(r *resolver, deployments []seedDeployment) error {
	for _, sd := range deployments {
		dep, err := applyDeployment(r, sd)
		if err != nil {
			return fmt.Errorf("deployment %q on %q: %w", sd.AppSlug, sd.ClusterName, err)
		}
		slog.Info("deployment applied", "app", sd.AppSlug, "cluster", sd.ClusterName,
			"namespace", dep.Namespace, "state", dep.State)
	}
	return nil
}

func applyDeployment(r *resolver, sd seedDeployment) (models.Deployment, error) {
	if err := oneOf("state", sd.State, models.AllDeploymentStates); err != nil {
		return models.Deployment{}, err
	}
	app, err := r.app(sd.AppSlug)
	if err != nil {
		return models.Deployment{}, err
	}
	cluster, err := r.cluster(sd.ClusterName)
	if err != nil {
		return models.Deployment{}, err
	}
	org, err := r.org(sd.OrganizationSlug)
	if err != nil {
		return models.Deployment{}, err
	}
	deployer, err := r.user(sd.DeployerEmail)
	if err != nil {
		return models.Deployment{}, err
	}

	var version models.AppVersion
	if err := r.db.RW.WithContext(r.ctx).
		First(&version, "app_id = ? AND git_ref = ?", app.ID, sd.VersionGitRef).Error; err != nil {
		return models.Deployment{}, fmt.Errorf("version %q not found", sd.VersionGitRef)
	}
	if version.State != models.AppVersionPublished {
		return models.Deployment{}, fmt.Errorf("version %q is %q, only a published version can be deployed",
			sd.VersionGitRef, version.State)
	}

	values := sd.Values
	if len(values) == 0 {
		values = json.RawMessage("{}")
	}
	// The same check the API runs at deploy time, so a seeded deployment
	// cannot hold values its own chart would have rejected.
	if errs, fatal := valuesschema.Validate(version.ValuesSchema, values, nil); fatal != nil {
		return models.Deployment{}, fmt.Errorf("values schema of %q: %w", sd.VersionGitRef, fatal)
	} else if len(errs) > 0 {
		return models.Deployment{}, fmt.Errorf("values rejected by the chart schema: %s: %s",
			errs[0].Path, errs[0].Message)
	}

	namespace := prefixNamespace(org.ID, sd.Namespace)
	createdAt := daysAgoOr(sd.CreatedDaysAgo, seedNow)
	argocdName := "app-" + app.Slug + "-" + namespace

	deployment := models.Deployment{
		AppID:                app.ID,
		AppVersionID:         version.ID,
		ClusterID:            cluster.ID,
		OwningOrganizationID: org.ID,
		DeployerUserID:       deployer.ID,
		Namespace:            namespace,
		Values:               datatypes.JSON(values),
		SecretRefs:           datatypes.JSON("[]"),
		State:                models.DeploymentState(sd.State),
		LastStateChangeAt:    daysAgoOr(sd.LastStateChangeDaysAgo, createdAt),
		LastArgocdAppName:    &argocdName,
		CreatedAt:            createdAt,
	}

	var existing models.Deployment
	lookupErr := r.db.RW.WithContext(r.ctx).
		First(&existing, "app_id = ? AND cluster_id = ? AND namespace = ?", app.ID, cluster.ID, namespace).Error
	switch {
	case notFound(lookupErr):
		if err := r.db.RW.WithContext(r.ctx).Create(&deployment).Error; err != nil {
			return models.Deployment{}, fmt.Errorf("create: %w", err)
		}
	case lookupErr != nil:
		return models.Deployment{}, fmt.Errorf("lookup: %w", lookupErr)
	default:
		deployment.ID = existing.ID
		// SkipHooks: Deployment.BeforeUpdate stamps last_state_change_at on a
		// state change, and this update already assigns that column.
		if err := r.db.RW.WithContext(r.ctx).
			Session(&gorm.Session{SkipHooks: true}).
			Model(&models.Deployment{}).
			Where("id = ?", existing.ID).
			Updates(map[string]any{
				"app_version_id":         deployment.AppVersionID,
				"owning_organization_id": deployment.OwningOrganizationID,
				"deployer_user_id":       deployment.DeployerUserID,
				"values":                 deployment.Values,
				"secret_refs":            deployment.SecretRefs,
				"state":                  deployment.State,
				"last_state_change_at":   deployment.LastStateChangeAt,
				"last_argocd_app_name":   deployment.LastArgocdAppName,
				"created_at":             deployment.CreatedAt,
				"deleted_at":             nil,
			}).Error; err != nil {
			return models.Deployment{}, fmt.Errorf("update: %w", err)
		}
	}
	return deployment, nil
}
