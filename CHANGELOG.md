# Changelog

All notable changes to sAId-Kick Appstore are documented here.

## 0.3.0

### 🚀 Features

* A demo seed (`scripts/dev/seed-demo.json`) that fills a local database
  with three invented government bodies, ten people, four clusters, ten
  applications, seven deployments and three advisories. `make demo` loads
  it and starts the API and the webapp.
* White-label branding with a Huisstijl settings page, the GovNL component
  set and dashboard layout, and an app-user launcher.
* Scoped, expiring API keys, session revocation, agent health probes,
  agent certificate rotation and agent metrics.

### 🐛 Fixes

* Restricted-cluster ownership, auditor and platform-admin separation,
  host-only cookies, nonce-based CSP and session-only API keys.
* The agent chart default is `oci://ghcr.io/clappformorg/charts`, and the
  chart, webapp and documentation links name this repository.

### 🔒 Security

* Cleared every vulnerability `govulncheck` reports: echo v4.16.6,
  otel v1.47.0, klauspost/compress v1.20.2, and the Go line moved to
  1.26.11 for GO-2026-6809 and GO-2026-6859.

## 0.2.0

First public release. Development history before this version is not
included in this repository.
