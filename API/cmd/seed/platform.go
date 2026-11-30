package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/ClappFormOrg/SaidKick/API/internal/db"
	"github.com/ClappFormOrg/SaidKick/API/internal/db/models"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// resolver turns the names a seed file uses — an org slug, a user email, a
// cluster name, an app slug — into the rows they refer to. Sections fill it
// in as they are applied, and every lookup falls back to the database so a
// seed file may reference rows an earlier run created.
type resolver struct {
	ctx context.Context
	db  *db.Handle
	// baseDir is the directory of the seed file, which the paths inside it
	// are resolved against.
	baseDir  string
	orgs     map[string]models.Organization
	users    map[string]models.User
	clusters map[string]models.Cluster
	apps     map[string]models.App
}

func newResolver(ctx context.Context, handle *db.Handle, baseDir string, orgs map[string]models.Organization, users map[string]models.User) *resolver {
	return &resolver{
		ctx:      ctx,
		db:       handle,
		baseDir:  baseDir,
		orgs:     orgs,
		users:    users,
		clusters: make(map[string]models.Cluster),
		apps:     make(map[string]models.App),
	}
}

func (r *resolver) org(slug string) (models.Organization, error) {
	if org, ok := r.orgs[slug]; ok {
		return org, nil
	}
	var org models.Organization
	if err := r.db.RW.WithContext(r.ctx).First(&org, "slug = ?", slug).Error; err != nil {
		return models.Organization{}, fmt.Errorf("organisation %q not found", slug)
	}
	r.orgs[slug] = org
	return org, nil
}

func (r *resolver) user(email string) (models.User, error) {
	key := strings.ToLower(strings.TrimSpace(email))
	if user, ok := r.users[key]; ok {
		return user, nil
	}
	var user models.User
	if err := r.db.RW.WithContext(r.ctx).First(&user, "LOWER(email) = ?", key).Error; err != nil {
		return models.User{}, fmt.Errorf("user %q not found", email)
	}
	r.users[key] = user
	return user, nil
}

func (r *resolver) cluster(name string) (models.Cluster, error) {
	if cluster, ok := r.clusters[name]; ok {
		return cluster, nil
	}
	var cluster models.Cluster
	if err := r.db.RW.WithContext(r.ctx).First(&cluster, "name = ?", name).Error; err != nil {
		return models.Cluster{}, fmt.Errorf("cluster %q not found", name)
	}
	r.clusters[name] = cluster
	return cluster, nil
}

func (r *resolver) app(slug string) (models.App, error) {
	if app, ok := r.apps[slug]; ok {
		return app, nil
	}
	var app models.App
	if err := r.db.RW.WithContext(r.ctx).First(&app, "slug = ?", slug).Error; err != nil {
		return models.App{}, fmt.Errorf("app %q not found", slug)
	}
	r.apps[slug] = app
	return app, nil
}

// notFound reports whether err is GORM's "no row" error, the one every
// upsert in this command treats as "create it".
func notFound(err error) bool { return errors.Is(err, gorm.ErrRecordNotFound) }

// ─── Timestamps ───────────────────────────────────────────────────────────────

// seedNow is captured once so every row in one run shares a reference point
// and the relative ages in a seed file stay consistent with each other.
var seedNow = time.Now().UTC()

// daysAgo turns a "…_days_ago" field into an absolute time. Fractions are
// allowed: 0.25 is six hours ago.
func daysAgo(days float64) time.Time {
	return seedNow.Add(-time.Duration(days * float64(24*time.Hour)))
}

// daysAgoPtr is daysAgo for a nullable column; a nil field stays NULL.
func daysAgoPtr(days *float64) *time.Time {
	if days == nil {
		return nil
	}
	t := daysAgo(*days)
	return &t
}

// daysAgoOr is daysAgo with a fallback for an absent field.
func daysAgoOr(days *float64, fallback time.Time) time.Time {
	if days == nil {
		return fallback
	}
	return daysAgo(*days)
}

// inDays is daysAgo in the other direction, for expiry columns.
func inDays(days *float64) *time.Time {
	if days == nil {
		return nil
	}
	t := seedNow.Add(time.Duration(*days * float64(24*time.Hour)))
	return &t
}

// ─── Small helpers ────────────────────────────────────────────────────────────

// ptr returns a pointer to v, or nil when v is the empty string — the shape
// every optional varchar column on these models uses.
func ptr(v string) *string {
	if strings.TrimSpace(v) == "" {
		return nil
	}
	return &v
}

// envOrLiteral expands a value that names an environment variable, written
// as $NAME or ${NAME}, and returns anything else unchanged. A variable this
// shell does not set expands to the empty string, which every caller reads
// as "leave this unconfigured".
func envOrLiteral(v string) string {
	v = strings.TrimSpace(v)
	name, ok := strings.CutPrefix(v, "$")
	if !ok {
		return v
	}
	if inner, wrapped := strings.CutPrefix(name, "{"); wrapped {
		name = strings.TrimSuffix(inner, "}")
	}
	return os.Getenv(name)
}

// oneOf reports whether value is in allowed, listing the allowed values in
// the error so a typo in a seed file names its own fix.
func oneOf[T ~string](field, value string, allowed []T) error {
	for _, a := range allowed {
		if string(a) == value {
			return nil
		}
	}
	names := make([]string, len(allowed))
	for i, a := range allowed {
		names[i] = string(a)
	}
	return fmt.Errorf("%s %q is not one of %s", field, value, strings.Join(names, ", "))
}

// fakeSHA derives a stable 40-character hex string from the parts it is
// given, so a seed file does not have to carry hand-written commit hashes
// and re-running the seed resolves to the same version row.
func fakeSHA(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "/")))
	return hex.EncodeToString(sum[:])[:40]
}

// prefixNamespace mirrors handlers.CreateDeployment: the namespace stored on
// a deployment is the requested label behind the last 8 characters of the
// owning organisation's UUID, so seeded deployments carry the same names the
// API would have given them.
func prefixNamespace(orgID uuid.UUID, namespace string) string {
	id := orgID.String()
	return id[len(id)-8:] + "-" + namespace
}
