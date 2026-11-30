package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/ClappFormOrg/SaidKick/API/internal/manifest"
	"github.com/ClappFormOrg/SaidKick/API/internal/valuesschema"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// demoSeedPath is the demo seed file, relative to this package.
const demoSeedPath = "../../../scripts/dev/seed-demo.json"

func TestManifestWithDefaults(t *testing.T) {
	m := manifestWithDefaults("govchat", manifest.AppManifest{})

	assert.Equal(t, manifest.CurrentAPIVersion, m.APIVersion)
	assert.Equal(t, manifest.CurrentKind, m.Kind)
	assert.Equal(t, "govchat", m.Metadata.Name)
	assert.Equal(t, "helm", m.Spec.Chart.Type)
	assert.Equal(t, "EU", m.Spec.AI.DataResidency)
	assert.NotEmpty(t, m.Spec.Audit.DPIA)
	assert.NotEmpty(t, m.Spec.Audit.SecurityScan)

	// The demo block stays empty: the webapp resolves it against GitHub.
	assert.Empty(t, m.Spec.Demo.Description)
	assert.Empty(t, m.Spec.Demo.Screenshots)
}

func TestManifestWithDefaultsKeepsWhatTheSeedFileSets(t *testing.T) {
	m := manifestWithDefaults("govchat", manifest.AppManifest{
		Metadata: manifest.Metadata{Name: "eigen-naam", License: "MIT"},
		Spec: manifest.Spec{
			AI:    manifest.AIBlock{RiskClass: "high"},
			Audit: manifest.Audit{DPIA: "./docs/dpia.pdf"},
		},
	})

	assert.Equal(t, "eigen-naam", m.Metadata.Name)
	assert.Equal(t, "MIT", m.Metadata.License)
	assert.Equal(t, "high", m.Spec.AI.RiskClass)
	assert.Equal(t, "./docs/dpia.pdf", m.Spec.Audit.DPIA)
}

func TestDefaultValuesSchemaIsEnforceable(t *testing.T) {
	require.NoError(t, valuesschema.Enforceable(defaultValuesSchema))

	// The ingress block the launcher derives an app's URL from must pass.
	values := json.RawMessage(`{"replicaCount":2,"logLevel":"info",
		"ingress":{"enabled":true,"className":"nginx","host":"app.example.test","tls":true}}`)
	errs, fatal := valuesschema.Validate(defaultValuesSchema, values, nil)
	require.NoError(t, fatal)
	assert.Empty(t, errs)
}

func TestEvidenceForGeneratesOpenableFiles(t *testing.T) {
	m := manifestWithDefaults("govchat", manifest.AppManifest{})
	files := evidenceFor(m)

	byName := make(map[string]manifest.EvidenceFileInfo, len(files))
	for _, f := range files {
		byName[f.LogicalName] = f
		assert.NotEmpty(t, f.Content, f.LogicalName)
		assert.Equal(t, len(f.Content), f.SizeBytes, f.LogicalName)
		assert.Len(t, f.ContentSHA256, 64, f.LogicalName)
		assert.NotContains(t, f.RepoPath, "./", f.LogicalName)
	}

	require.Contains(t, byName, "dpia")
	assert.Equal(t, "application/pdf", byName["dpia"].ContentType)
	assert.True(t, bytes.HasPrefix(byName["dpia"].Content, []byte("%PDF-1.")))

	require.Contains(t, byName, "security_scan")
	var sarif struct {
		Version string `json:"version"`
		Runs    []struct {
			Results []json.RawMessage `json:"results"`
		} `json:"runs"`
	}
	require.NoError(t, json.Unmarshal(byName["security_scan"].Content, &sarif))
	assert.Equal(t, "2.1.0", sarif.Version)
	require.Len(t, sarif.Runs, 1)
	assert.NotEmpty(t, sarif.Runs[0].Results)

	require.Contains(t, byName, "model_card")
	assert.Equal(t, "text/markdown", byName["model_card"].ContentType)
}

// TestPDFDocumentCrossReferenceTable checks the offsets in the xref table
// point at the start of the object they index. A browser that trusts the
// table renders nothing when they drift.
func TestPDFDocumentCrossReferenceTable(t *testing.T) {
	doc := pdfDocument("DPIA", []string{"Regel een", "Regel (twee)"})

	_, table, found := bytes.Cut(doc, []byte("xref\n"))
	require.True(t, found, "no xref table")
	lines := strings.Split(string(table), "\n")
	require.Greater(t, len(lines), 2)

	count, err := strconv.Atoi(strings.Fields(lines[0])[1])
	require.NoError(t, err)
	assert.Equal(t, 6, count, "one free entry plus five objects")

	// lines[0] is the subsection header and lines[1] the free entry, so
	// object n is indexed by line n+1.
	for obj := 1; obj < count; obj++ {
		offset, err := strconv.Atoi(strings.Fields(lines[obj+1])[0])
		require.NoError(t, err)
		require.Less(t, offset, len(doc))
		assert.True(t, bytes.HasPrefix(doc[offset:], []byte(fmt.Sprintf("%d 0 obj", obj))),
			"entry %d points at %q", obj, string(doc[offset:min(offset+10, len(doc))]))
	}

	assert.Contains(t, string(doc), `(Regel \(twee\))`, "parentheses are escaped")
	assert.True(t, bytes.HasSuffix(doc, []byte("%%EOF\n")))
}

func TestPrefixNamespace(t *testing.T) {
	id := uuid.MustParse("01a134b9-4051-7d5d-86a7-57e44be7c1cb")
	assert.Equal(t, "4be7c1cb-govchat", prefixNamespace(id, "govchat"))
}

func TestFakeSHAIsStableAndWellFormed(t *testing.T) {
	sha := fakeSHA("govchat", "v1.4.2")
	assert.Len(t, sha, 40)
	assert.Equal(t, sha, fakeSHA("govchat", "v1.4.2"))
	assert.NotEqual(t, sha, fakeSHA("govchat", "v1.3.0"))
	assert.Regexp(t, "^[0-9a-f]{40}$", sha)
}

// demoSeedAddress matches every e-mail address in the demo seed, wherever it
// sits: an organisation's contact, a person, an app owner, or the vendor
// contact inside a version's manifest.
var demoSeedAddress = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+`)

// TestDemoSeedCarriesNoRealAddresses keeps the published seed free of
// addresses that can reach an inbox. The repository is public, so a personal
// or client address added here would be a disclosure rather than a typo.
// Whoever records a walkthrough puts their own account in the git-ignored
// seed-demo.local.json instead, which the Makefile prefers.
func TestDemoSeedCarriesNoRealAddresses(t *testing.T) {
	raw, err := os.ReadFile(demoSeedPath)
	require.NoError(t, err)

	for _, address := range demoSeedAddress.FindAllString(string(raw), -1) {
		assert.True(t, strings.HasSuffix(address, ".example.test"),
			"%q can reach a real inbox: use a .example.test address, or put the account in seed-demo.local.json", address)
	}
}

// TestDemoSeedFileIsConsistent reads the demo seed the way the command does
// and checks the references between its sections, so a typo in a slug or an
// e-mail fails here rather than halfway through a recording.
func TestDemoSeedFileIsConsistent(t *testing.T) {
	raw, err := os.ReadFile(demoSeedPath)
	require.NoError(t, err)

	var sf seedFile
	require.NoError(t, json.Unmarshal(raw, &sf))
	require.NotEmpty(t, sf.Apps)
	require.NotEmpty(t, sf.Deployments)

	orgs := make(map[string]bool, len(sf.Organizations))
	for _, o := range sf.Organizations {
		orgs[o.Slug] = true
	}
	userOrg := make(map[string]string, len(sf.Users))
	for _, u := range sf.Users {
		assert.True(t, orgs[u.OrganizationSlug], "user %q names unknown org %q", u.Email, u.OrganizationSlug)
		userOrg[u.Email] = u.OrganizationSlug
	}

	clusters := make(map[string]bool, len(sf.Clusters))
	for _, c := range sf.Clusters {
		clusters[c.Name] = true
		if len(c.AccessGrants) > 0 {
			assert.Contains(t, userOrg, c.AccessGrantedByEmail, "cluster %q grants access on behalf of an unknown user", c.Name)
		}
	}

	type versionKey struct{ app, ref string }
	published := make(map[versionKey]json.RawMessage)
	for _, a := range sf.Apps {
		assert.True(t, orgs[a.OrganizationSlug], "app %q names unknown org %q", a.Slug, a.OrganizationSlug)
		require.Contains(t, userOrg, a.OwnerEmail, "app %q names unknown owner", a.Slug)

		for _, v := range a.Versions {
			schema := v.ValuesSchema
			if v.ValuesSchemaFile != "" {
				raw, err := os.ReadFile(filepath.Join(filepath.Dir(demoSeedPath), v.ValuesSchemaFile))
				require.NoError(t, err, "app %q version %q", a.Slug, v.GitRef)
				schema = raw
			}
			if len(schema) == 0 {
				schema = defaultValuesSchema
			}
			require.NoError(t, valuesschema.Enforceable(schema), "app %q version %q", a.Slug, v.GitRef)

			if d := v.Audit.Decision; d != nil {
				require.Contains(t, userOrg, d.DecidedByEmail, "app %q version %q", a.Slug, v.GitRef)
				// An auditor may not decide on their own org's submission.
				assert.NotEqual(t, a.OrganizationSlug, userOrg[d.DecidedByEmail],
					"app %q version %q is decided by its own organisation", a.Slug, v.GitRef)
				assert.GreaterOrEqual(t, len(d.Rationale), minRationaleLength,
					"app %q version %q rationale is too short", a.Slug, v.GitRef)
			}
			for _, c := range v.Audit.Comments {
				assert.Contains(t, userOrg, c.AuthorEmail, "app %q version %q comment author", a.Slug, v.GitRef)
			}
			if v.State == "published" {
				published[versionKey{a.Slug, v.GitRef}] = schema
			}
		}
	}

	for _, d := range sf.Deployments {
		assert.True(t, clusters[d.ClusterName], "deployment of %q names unknown cluster %q", d.AppSlug, d.ClusterName)
		assert.True(t, orgs[d.OrganizationSlug], "deployment of %q names unknown org %q", d.AppSlug, d.OrganizationSlug)
		require.Contains(t, userOrg, d.DeployerEmail, "deployment of %q names unknown deployer", d.AppSlug)
		assert.Equal(t, d.OrganizationSlug, userOrg[d.DeployerEmail],
			"deployment of %q is deployed by someone from another organisation", d.AppSlug)

		schema, ok := published[versionKey{d.AppSlug, d.VersionGitRef}]
		require.True(t, ok, "deployment names %q %q, which is not a published version", d.AppSlug, d.VersionGitRef)

		errs, fatal := valuesschema.Validate(schema, d.Values, nil)
		require.NoError(t, fatal, "deployment of %q", d.AppSlug)
		assert.Empty(t, errs, "deployment of %q has values its chart would reject", d.AppSlug)
	}
}
