package main

import (
	"fmt"
	"log/slog"
	"time"

	"github.com/ClappFormOrg/SaidKick/API/internal/db/models"
	"github.com/google/uuid"
)

// seedCluster is one entry of the seed file's "clusters" array. A cluster is
// identified by its name; re-running the seed updates the row in place.
type seedCluster struct {
	Name        string `json:"name"`
	Description string `json:"description"`

	// Scope is public, org or restricted. The latter two need
	// OwningOrganizationSlug — the clusters_scope_owner_invariant CHECK
	// constraint rejects the row otherwise.
	Scope                  string `json:"scope"`
	OwningOrganizationSlug string `json:"owning_organization_slug"`

	State                   string `json:"state"`
	OrchestratorClusterName string `json:"orchestrator_cluster_name"`
	ArgoCDProjectName       string `json:"argocd_project_name"`

	// IngressClassName and BaseDomain are what the deploy form pre-fills
	// ingress.className and ingress.host from, so a seeded cluster that
	// carries them makes the form fill itself in.
	IngressClassName string `json:"ingress_class_name"`
	BaseDomain       string `json:"base_domain"`

	AgentVersion            string   `json:"agent_version"`
	LastHeartbeatSecondsAgo *float64 `json:"last_heartbeat_seconds_ago"`
	RegisteredDaysAgo       *float64 `json:"registered_days_ago"`
	AgentCertExpiresInDays  *float64 `json:"agent_cert_expires_in_days"`

	// AccessGrants are the org slugs allowed onto a restricted cluster, and
	// AccessGrantedByEmail is the user the grant is recorded against.
	AccessGrants         []string `json:"access_grants"`
	AccessGrantedByEmail string   `json:"access_granted_by_email"`
}

// applyClusters upserts every cluster in the seed file and its access grants.
func applyClusters(r *resolver, clusters []seedCluster) error {
	for _, sc := range clusters {
		cluster, err := applyCluster(r, sc)
		if err != nil {
			return fmt.Errorf("cluster %q: %w", sc.Name, err)
		}
		r.clusters[cluster.Name] = cluster
		slog.Info("cluster applied", "name", cluster.Name, "id", cluster.ID, "scope", cluster.Scope, "state", cluster.State)
	}
	return nil
}

func applyCluster(r *resolver, sc seedCluster) (models.Cluster, error) {
	if sc.Name == "" {
		return models.Cluster{}, fmt.Errorf("name is required")
	}
	if err := oneOf("scope", sc.Scope, models.AllClusterScopes); err != nil {
		return models.Cluster{}, err
	}
	if err := oneOf("state", sc.State, models.AllClusterStates); err != nil {
		return models.Cluster{}, err
	}

	var ownerID *uuid.UUID
	if sc.Scope != string(models.ClusterScopePublic) {
		if sc.OwningOrganizationSlug == "" {
			return models.Cluster{}, fmt.Errorf("scope %q needs owning_organization_slug", sc.Scope)
		}
		org, err := r.org(sc.OwningOrganizationSlug)
		if err != nil {
			return models.Cluster{}, err
		}
		ownerID = &org.ID
	}

	var heartbeat *time.Time
	if sc.LastHeartbeatSecondsAgo != nil {
		t := seedNow.Add(-time.Duration(*sc.LastHeartbeatSecondsAgo * float64(time.Second)))
		heartbeat = &t
	}

	cluster := models.Cluster{
		Name:                    sc.Name,
		Description:             ptr(sc.Description),
		OrchestratorClusterName: sc.OrchestratorClusterName,
		Scope:                   models.ClusterScope(sc.Scope),
		OwningOrganizationID:    ownerID,
		ArgoCDProjectName:       ptr(sc.ArgoCDProjectName),
		IngressClassName:        ptr(sc.IngressClassName),
		BaseDomain:              ptr(sc.BaseDomain),
		AgentVersion:            ptr(sc.AgentVersion),
		AgentCertExpiresAt:      inDays(sc.AgentCertExpiresInDays),
		AgentCertNotAfter:       inDays(sc.AgentCertExpiresInDays),
		State:                   models.ClusterState(sc.State),
		LastHeartbeatAt:         heartbeat,
		RegisteredAt:            daysAgoPtr(sc.RegisteredDaysAgo),
	}

	var existing models.Cluster
	err := r.db.RW.WithContext(r.ctx).First(&existing, "name = ?", sc.Name).Error
	switch {
	case notFound(err):
		if err := r.db.RW.WithContext(r.ctx).Create(&cluster).Error; err != nil {
			return models.Cluster{}, fmt.Errorf("create: %w", err)
		}
	case err != nil:
		return models.Cluster{}, fmt.Errorf("lookup: %w", err)
	default:
		cluster.ID = existing.ID
		if err := r.db.RW.WithContext(r.ctx).Model(&existing).Select(
			"description", "orchestrator_cluster_name", "scope", "owning_organization_id",
			"argocd_project_name", "ingress_class_name", "base_domain", "agent_version",
			"agent_cert_expires_at", "agent_cert_not_after", "state", "last_heartbeat_at",
			"registered_at",
		).Updates(cluster).Error; err != nil {
			return models.Cluster{}, fmt.Errorf("update: %w", err)
		}
	}

	if err := applyClusterGrants(r, cluster, sc); err != nil {
		return models.Cluster{}, err
	}
	return cluster, nil
}

// applyClusterGrants gives the named organisations access to a restricted
// cluster. Grants on a public or org-scoped cluster are meaningless, so they
// are refused rather than silently stored.
func applyClusterGrants(r *resolver, cluster models.Cluster, sc seedCluster) error {
	if len(sc.AccessGrants) == 0 {
		return nil
	}
	if cluster.Scope != models.ClusterScopeRestricted {
		return fmt.Errorf("access_grants only apply to a restricted cluster, this one is %q", cluster.Scope)
	}
	grantedBy, err := r.user(sc.AccessGrantedByEmail)
	if err != nil {
		return fmt.Errorf("access_granted_by_email: %w", err)
	}
	for _, slug := range sc.AccessGrants {
		org, err := r.org(slug)
		if err != nil {
			return err
		}
		var count int64
		if err := r.db.RW.WithContext(r.ctx).Model(&models.ClusterAccessGrant{}).
			Where("cluster_id = ? AND organization_id = ?", cluster.ID, org.ID).
			Count(&count).Error; err != nil {
			return fmt.Errorf("count grants: %w", err)
		}
		if count > 0 {
			continue
		}
		grant := models.ClusterAccessGrant{
			ClusterID:      cluster.ID,
			OrganizationID: org.ID,
			GrantedBy:      grantedBy.ID,
		}
		if err := r.db.RW.WithContext(r.ctx).Create(&grant).Error; err != nil {
			return fmt.Errorf("grant access to %q: %w", slug, err)
		}
	}
	return nil
}
