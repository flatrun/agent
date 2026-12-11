package api

import (
	"net/http"
	"testing"

	"github.com/flatrun/agent/pkg/config"
)

func TestSettingsCannotChangeReviewTrustOrManagementVersion(t *testing.T) {
	s, _, ts := setupPlanTestServer(t)
	before := s.config.ConfigVersion
	for _, update := range []struct {
		key   string
		value any
	}{
		{"config_version", 1},
		{"docker_socket", "unix:///tmp/unapproved.sock"},
		{"security_reviews.approved_images", []string{"example/collector@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}},
		{"security_reviews.delivery.url", "https://receiver.example.test"},
		{"security_reviews", map[string]any{"state_path": "/tmp/unapproved"}},
		{"auth", map[string]any{"enabled": false, "jwt_secret": "your-api-key-here"}},
		{"security", map[string]any{"internal_api_token": "your-api-key-here"}},
	} {
		t.Run(update.key, func(t *testing.T) {
			resp, _ := doJSON(t, http.MethodPut, ts.URL+"/api/config/"+update.key, map[string]any{"value": update.value})
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("trust setting accepted: %d", resp.StatusCode)
			}
		})
	}
	if s.config.ConfigVersion != before {
		t.Fatal("rejected request changed management version")
	}
}

func TestDeletionChecksPrivateReviewStateBeforeRemovingDeployment(t *testing.T) {
	s, _, ts := setupPlanTestServer(t)
	resp, body := doJSON(t, http.MethodPost, ts.URL+"/api/deployments", map[string]any{"name": "review-delete-check", "compose_content": "services:\n  web:\n    image: nginx:alpine\n", "auto_start": false})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create %d: %v", resp.StatusCode, body)
	}
	s.config.SecurityReviews.StatePath = s.config.DeploymentsPath
	resp, _ = doJSON(t, http.MethodDelete, ts.URL+"/api/deployments/review-delete-check", nil)
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("unsafe review state did not stop deletion: %d", resp.StatusCode)
	}
	resp, _ = doJSON(t, http.MethodGet, ts.URL+"/api/deployments/review-delete-check", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatal("failed review preflight removed deployment")
	}
}

func TestRuntimeConfigKeysAdvertisesTrustKeys(t *testing.T) {
	server := &Server{config: &config.Config{}}
	keys := server.runtimeConfigKeys()

	for _, key := range []string{"security.trusted_proxies", "security.trust_cf_header"} {
		if !keys[key] {
			t.Errorf("expected %q to be advertised as a runtime config key", key)
		}
	}
}

func TestTrustKeyApplierNoOpWhenSecurityDisabled(t *testing.T) {
	server := &Server{config: &config.Config{}}
	server.config.Security.Enabled = false

	apply := server.runtimeAppliers()["security.trusted_proxies"]
	if apply == nil {
		t.Fatal("expected an applier for security.trusted_proxies")
	}
	if err := apply(server); err != nil {
		t.Fatalf("applier should be a no-op when security is disabled, got: %v", err)
	}
}
