// Command seed applies a declarative seed configuration to the sAId-Kick
// database. It is safe to re-run; all operations are idempotent.
//
// Usage:
//
//	go run ./cmd/seed seed.json
//	go run ./cmd/seed            # reads SEED_FILE env var
//
// The seed file (JSON) supports these top-level arrays, applied in order.
// All but the first two are optional:
//
//	organizations – orgs to create/update, optionally with OIDC federation
//	users         – users to create/update with role assignments
//	clusters      – target clusters, with their access grants
//	apps          – apps with their versions, audit submissions and decisions
//	deployments   – one app version running on one cluster
//	advisories    – notices on the dashboard
//
// OIDC client secrets are read from the env var named in
// "oidc_client_secret_env" — they are never stored in the seed file.
// Secrets are encrypted with AUTH_SECRET_ENCRYPTION_KEY when set, or stored
// as v0-inline: refs in dev mode (APP_DEV_MODE=true).
//
// The command is for development and test databases only. It exits non-zero
// unless APP_ENV is dev, development, local, test or ci.
//
// scripts/dev/seed-demo.json uses every section; scripts/dev/seed.json is
// the minimal one.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ClappFormOrg/SaidKick/API/internal/auth"
	"github.com/ClappFormOrg/SaidKick/API/internal/config"
	"github.com/ClappFormOrg/SaidKick/API/internal/db"
	"github.com/ClappFormOrg/SaidKick/API/internal/db/models"
	"github.com/ClappFormOrg/SaidKick/API/internal/integrations/vault"
	"github.com/joho/godotenv"
	"gorm.io/gorm"
)

// ─── Seed file schema ─────────────────────────────────────────────────────────

type seedFile struct {
	Organizations []seedOrg  `json:"organizations"`
	Users         []seedUser `json:"users"`

	// The sections below describe the platform's own content — what the
	// webapp shows once someone signs in. They are optional: a seed file
	// with only orgs and users keeps working as before.
	Clusters    []seedCluster    `json:"clusters"`
	Apps        []seedApp        `json:"apps"`
	Deployments []seedDeployment `json:"deployments"`
	Advisories  []seedAdvisory   `json:"advisories"`
}

type seedOrg struct {
	Slug         string `json:"slug"`
	DisplayName  string `json:"display_name"`
	ContactEmail string `json:"contact_email"`
	OIDCIssuer   string `json:"oidc_issuer"`
	OIDCClientID string `json:"oidc_client_id"`
	// OIDCClientSecretEnv is the NAME of the env var that holds the plain
	// client secret. Never put the secret itself in the seed file.
	OIDCClientSecretEnv string `json:"oidc_client_secret_env"`
}

type seedUser struct {
	Email            string   `json:"email"`
	DisplayName      string   `json:"display_name"`
	OrganizationSlug string   `json:"organization_slug"`
	Roles            []string `json:"roles"`
}

// ─── Entry point ──────────────────────────────────────────────────────────────

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo})))

	if err := run(); err != nil {
		slog.Error("seed failed", "error", err)
		os.Exit(1)
	}
	slog.Info("seed complete")
}

// checkEnv refuses to seed when APP_ENV is production-like. It uses the same
// rule as config's dev-mode guard, so an unset or unknown APP_ENV is refused.
func checkEnv() error {
	if config.IsProdLikeEnv() {
		return fmt.Errorf("refusing to seed a production-like environment (APP_ENV=%s)", os.Getenv("APP_ENV"))
	}
	return nil
}

func run() error {
	// Same as the API and the other commands: settings come from API/.env
	// unless the shell already set them. A seed that configures OIDC runs
	// with APP_DEV_MODE=false, which needs the same keys the API needs.
	_ = godotenv.Load()

	if err := checkEnv(); err != nil {
		return err
	}

	// Resolve seed file path.
	path := ""
	if len(os.Args) > 1 {
		path = os.Args[1]
	} else {
		path = os.Getenv("SEED_FILE")
	}
	if path == "" {
		return errors.New("usage: seed <seed-file.json>  or set SEED_FILE env var")
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read seed file: %w", err)
	}
	var sf seedFile
	if err := json.Unmarshal(raw, &sf); err != nil {
		return fmt.Errorf("parse seed file: %w", err)
	}

	// Load config and open DB.
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}

	handle, err := db.Open(cfg.DB)
	if err != nil {
		return fmt.Errorf("open db: %w", err)
	}
	defer func() {
		if cErr := handle.Close(); cErr != nil {
			slog.Warn("close db", "error", cErr)
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	slog.Info("running migrations")
	if err := db.Migrate(ctx, handle); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}

	// Build the secret store (same logic as the API).
	var kvClient vault.KVClient = vault.NullClient{}
	if cfg.Secrets.Configured() {
		kvClient = vault.New(cfg.Secrets.VaultAddr, cfg.Secrets.VaultToken, cfg.Secrets.VaultMount, nil)
	}
	secretStore := auth.NewSecretRefStore(kvClient, cfg.Auth.OIDC.SecretEncryptionKey, cfg.IsDevMode)

	// Apply seed in order: orgs first (users reference them by slug).
	orgBySlug := make(map[string]models.Organization)
	userByEmail := make(map[string]models.User)
	for _, so := range sf.Organizations {
		org, err := applyOrg(ctx, handle, secretStore, so)
		if err != nil {
			return fmt.Errorf("org %q: %w", so.Slug, err)
		}
		orgBySlug[org.Slug] = org
		slog.Info("org applied", "slug", org.Slug, "id", org.ID)
	}

	for _, su := range sf.Users {
		org, ok := orgBySlug[su.OrganizationSlug]
		if !ok {
			// Org not in this seed file — try to fetch from DB.
			if err := handle.RW.WithContext(ctx).First(&org, "slug = ?", su.OrganizationSlug).Error; err != nil {
				return fmt.Errorf("user %q: org %q not found", su.Email, su.OrganizationSlug)
			}
		}
		user, err := applyUser(ctx, handle, org, su)
		if err != nil {
			return fmt.Errorf("user %q: %w", su.Email, err)
		}
		userByEmail[strings.ToLower(user.Email)] = user
		slog.Info("user applied", "email", user.Email, "id", user.ID, "roles", su.Roles)
	}

	// Then the platform content, in dependency order: clusters and apps
	// name orgs and users, deployments name clusters and apps.
	r := newResolver(ctx, handle, filepath.Dir(path), orgBySlug, userByEmail)
	if err := applyClusters(r, sf.Clusters); err != nil {
		return err
	}
	if err := applyApps(r, sf.Apps); err != nil {
		return err
	}
	if err := applyDeployments(r, sf.Deployments); err != nil {
		return err
	}
	if err := applyAdvisories(r, sf.Advisories); err != nil {
		return err
	}

	return nil
}

// ─── Org upsert ───────────────────────────────────────────────────────────────

func applyOrg(ctx context.Context, handle *db.Handle, store *auth.SecretRefStore, so seedOrg) (models.Organization, error) {
	if strings.TrimSpace(so.Slug) == "" {
		return models.Organization{}, errors.New("slug is required")
	}
	if strings.TrimSpace(so.DisplayName) == "" {
		return models.Organization{}, errors.New("display_name is required")
	}

	var org models.Organization
	err := handle.RW.WithContext(ctx).First(&org, "slug = ?", so.Slug).Error
	switch {
	case errors.Is(err, gorm.ErrRecordNotFound):
		org = models.Organization{
			Slug:         so.Slug,
			DisplayName:  so.DisplayName,
			ContactEmail: so.ContactEmail,
		}
		if err := handle.RW.WithContext(ctx).Create(&org).Error; err != nil {
			return models.Organization{}, fmt.Errorf("create: %w", err)
		}
	case err != nil:
		return models.Organization{}, fmt.Errorf("lookup: %w", err)
	default:
		updates := map[string]any{
			"display_name":  so.DisplayName,
			"contact_email": so.ContactEmail,
		}
		if err := handle.RW.WithContext(ctx).Model(&org).Updates(updates).Error; err != nil {
			return models.Organization{}, fmt.Errorf("update: %w", err)
		}
	}

	// Wire OIDC if all three fields are present. The issuer and the client id
	// may name an environment variable instead of carrying the value, so a
	// seed file can point at whichever identity provider the machine running
	// it has, and leave the org unfederated when it has none.
	issuer, clientID := envOrLiteral(so.OIDCIssuer), envOrLiteral(so.OIDCClientID)
	if (so.OIDCIssuer != "" || so.OIDCClientID != "") && (issuer == "" || clientID == "") {
		// The seed file asked for federation and the values did not resolve.
		// Any earlier configuration is cleared rather than left behind, so
		// the login page cannot offer an org whose provider is gone. A seed
		// file that says nothing about OIDC leaves the org untouched.
		if err := handle.RW.WithContext(ctx).Model(&org).Updates(map[string]any{
			"oidc_issuer":            nil,
			"oidc_client_id":         nil,
			"oidc_client_secret_ref": nil,
		}).Error; err != nil {
			return models.Organization{}, fmt.Errorf("clear oidc: %w", err)
		}
		slog.Info("oidc left unconfigured: the seed file names env vars this shell does not set",
			"slug", org.Slug, "issuer", so.OIDCIssuer, "client_id", so.OIDCClientID)
	}
	if issuer != "" && clientID != "" && so.OIDCClientSecretEnv != "" {
		secret := os.Getenv(so.OIDCClientSecretEnv)
		if secret == "" {
			return models.Organization{}, fmt.Errorf(
				"env var %q (oidc_client_secret_env) is not set or empty", so.OIDCClientSecretEnv)
		}
		ref, err := store.Write(ctx, org.ID, secret)
		if err != nil {
			return models.Organization{}, fmt.Errorf("store oidc secret: %w", err)
		}
		oidcUpdates := map[string]any{
			"oidc_issuer":            issuer,
			"oidc_client_id":         clientID,
			"oidc_client_secret_ref": ref,
		}
		if err := handle.RW.WithContext(ctx).Model(&org).Updates(oidcUpdates).Error; err != nil {
			return models.Organization{}, fmt.Errorf("update oidc: %w", err)
		}
		slog.Info("oidc configured", "slug", org.Slug, "issuer", issuer, "ref_scheme", ref[:strings.Index(ref, ":")+1])
	}

	// Reload to get updated fields.
	if err := handle.RW.WithContext(ctx).First(&org, "id = ?", org.ID).Error; err != nil {
		return models.Organization{}, fmt.Errorf("reload org: %w", err)
	}
	return org, nil
}

// ─── User upsert ──────────────────────────────────────────────────────────────

func applyUser(ctx context.Context, handle *db.Handle, org models.Organization, su seedUser) (models.User, error) {
	if strings.TrimSpace(su.Email) == "" {
		return models.User{}, errors.New("email is required")
	}

	// Seed users get a stable external_subject derived from their email so the
	// provisionUser email-fallback can link their real OIDC sub on first login.
	externalSubject := "seed:" + strings.ToLower(strings.TrimSpace(su.Email))

	// A person who has already signed in has a row carrying their real OIDC
	// subject, and that is the account they will be signed in as. Prefer it
	// over the seed: placeholder, so re-running the seed grants the roles to
	// the account that will actually use them. This matters for an identity
	// provider that sends no email_verified claim — Entra ID, for one — where
	// the API cannot link the placeholder on first login and provisions a
	// separate row instead.
	var user models.User
	err := handle.RW.WithContext(ctx).
		Where("organization_id = ? AND email = ?", org.ID, su.Email).
		Order("CASE WHEN external_subject LIKE 'seed:%' THEN 1 ELSE 0 END, created_at").
		First(&user).Error

	switch {
	case errors.Is(err, gorm.ErrRecordNotFound):
		user = models.User{
			OrganizationID:  org.ID,
			ExternalSubject: externalSubject,
			Email:           su.Email,
			DisplayName:     su.DisplayName,
		}
		if err := handle.RW.WithContext(ctx).Create(&user).Error; err != nil {
			return models.User{}, fmt.Errorf("create user: %w", err)
		}
	case err != nil:
		return models.User{}, fmt.Errorf("lookup user: %w", err)
	default:
		updates := map[string]any{"display_name": su.DisplayName}
		if err := handle.RW.WithContext(ctx).Model(&user).Updates(updates).Error; err != nil {
			return models.User{}, fmt.Errorf("update user: %w", err)
		}
	}

	// Once the real identity exists, the seed: placeholder for the same
	// address is dead weight: it lists the person twice in their
	// organisation and holds roles no session will ever carry. Retire it.
	if !strings.HasPrefix(user.ExternalSubject, "seed:") {
		if err := handle.RW.WithContext(ctx).
			Where("organization_id = ? AND email = ? AND external_subject = ?", org.ID, su.Email, externalSubject).
			Delete(&models.User{}).Error; err != nil {
			return models.User{}, fmt.Errorf("retire placeholder for %q: %w", su.Email, err)
		}
	}

	// Apply roles (idempotent — skip if already active).
	for _, roleStr := range su.Roles {
		role := models.Role(roleStr)
		valid := false
		for _, r := range models.AllRoles {
			if r == role {
				valid = true
				break
			}
		}
		if !valid {
			slog.Warn("unknown role — skipping", "role", roleStr, "email", su.Email)
			continue
		}

		var count int64
		if err := handle.RW.WithContext(ctx).Model(&models.RoleAssignment{}).
			Where("user_id = ? AND role = ? AND revoked_at IS NULL", user.ID, role).
			Count(&count).Error; err != nil {
			return models.User{}, fmt.Errorf("count role assignments: %w", err)
		}
		if count > 0 {
			continue // already active
		}

		assignment := models.RoleAssignment{
			UserID:          user.ID,
			Role:            role,
			GrantedByUserID: user.ID, // self-grant for seed users
		}
		if err := handle.RW.WithContext(ctx).Create(&assignment).Error; err != nil {
			return models.User{}, fmt.Errorf("grant role %q: %w", role, err)
		}
	}

	return user, nil
}
