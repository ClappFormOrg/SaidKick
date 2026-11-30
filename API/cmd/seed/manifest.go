package main

import (
	"encoding/json"

	"github.com/ClappFormOrg/SaidKick/API/internal/manifest"
)

// manifestWithDefaults fills in the parts of an appstore.yaml that are the
// same for every app, so a seed file only has to carry what makes one app
// different from the next: its name, vendor, categories and AI block.
//
// The demo block is deliberately left alone. The webapp resolves
// spec.demo.description and spec.demo.screenshots against
// raw.githubusercontent.com, so filling them in for a repository that does
// not exist would put a failed description and broken images on the page.
func manifestWithDefaults(slug string, m manifest.AppManifest) manifest.AppManifest {
	if m.APIVersion == "" {
		m.APIVersion = manifest.CurrentAPIVersion
	}
	if m.Kind == "" {
		m.Kind = manifest.CurrentKind
	}
	if m.Metadata.Name == "" {
		m.Metadata.Name = slug
	}
	if m.Metadata.DisplayName == "" {
		m.Metadata.DisplayName = slug
	}
	if m.Metadata.License == "" {
		m.Metadata.License = "EUPL-1.2"
	}

	if m.Spec.Chart.Path == "" {
		m.Spec.Chart.Path = "./chart"
	}
	if m.Spec.Chart.Type == "" {
		m.Spec.Chart.Type = "helm"
	}
	if len(m.Spec.Interfaces) == 0 {
		m.Spec.Interfaces = []manifest.Interface{{Type: "api", OpenAPI: "./api/openapi.yaml"}}
	}

	// The audit block is filled in only when the seed file says nothing about
	// it. A seed entry that names even one evidence path is describing a real
	// repository, and topping the rest up would invent files that are not
	// there — the catalogue would link to them and the auditor would be
	// handed evidence the app never submitted.
	if m.Spec.Audit == (manifest.Audit{}) {
		m.Spec.Audit = manifest.Audit{
			DPIA:          "./audit/dpia.pdf",
			SecurityScan:  "./audit/security-scan.sarif",
			AIRisk:        "./audit/ai-risk.pdf",
			Accessibility: "./audit/wcag-2.2.pdf",
			ModelCard:     "./audit/model-card.md",
		}
	}

	if m.Spec.AI.RiskClass == "" {
		m.Spec.AI.RiskClass = "limited"
	}
	if m.Spec.AI.DataResidency == "" {
		m.Spec.AI.DataResidency = "EU"
	}
	return m
}

// defaultValuesSchema is the values.schema.json a seeded version gets when
// the seed file does not supply one. It is the shape the deploy form reads:
// a few plain settings, an ingress block the launcher derives an app's URL
// from, and one secret field that routes to the secret store instead of the
// values column.
//
// Keep secret-typed properties at the top level: the deploy-time validator
// only recognises them there.
var defaultValuesSchema = json.RawMessage(`{
  "$schema": "https://json-schema.org/draft-07/schema#",
  "type": "object",
  "required": ["replicaCount", "ingress"],
  "properties": {
    "replicaCount": {
      "type": "integer",
      "title": "Aantal replica's",
      "description": "Hoeveel pods van deze applicatie draaien.",
      "default": 2,
      "minimum": 1,
      "maximum": 10
    },
    "logLevel": {
      "type": "string",
      "title": "Logniveau",
      "description": "Hoe uitgebreid de applicatie logt.",
      "enum": ["debug", "info", "warn", "error"],
      "default": "info"
    },
    "ingress": {
      "type": "object",
      "title": "Ingress",
      "required": ["host"],
      "properties": {
        "enabled": {
          "type": "boolean",
          "title": "Ingress aanzetten",
          "description": "Zet uit als de applicatie alleen intern bereikbaar hoeft te zijn.",
          "default": true
        },
        "className": {
          "type": "string",
          "title": "IngressClass",
          "description": "Wordt voorgevuld vanuit het gekozen cluster.",
          "default": "nginx"
        },
        "host": {
          "type": "string",
          "title": "Hostnaam",
          "description": "Het adres waarop de applicatie bereikbaar wordt."
        },
        "tls": {
          "type": "boolean",
          "title": "TLS",
          "description": "Certificaat via cert-manager aanvragen.",
          "default": true
        }
      }
    },
    "resources": {
      "type": "object",
      "title": "Resources",
      "properties": {
        "cpu": {
          "type": "string",
          "title": "CPU-limiet",
          "default": "500m"
        },
        "memory": {
          "type": "string",
          "title": "Geheugenlimiet",
          "default": "1Gi"
        }
      }
    },
    "apiKey": {
      "type": "string",
      "format": "secret",
      "title": "API-sleutel",
      "description": "Wordt opgeslagen in de kluis, niet in de database."
    }
  }
}`)
