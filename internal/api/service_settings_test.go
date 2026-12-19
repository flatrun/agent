package api

import (
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/flatrun/agent/internal/docker"
	"github.com/flatrun/agent/pkg/models"
)

func serviceSettingsServer(t *testing.T, meta *models.ServiceMetadata) (*Server, string, string) {
	t.Helper()
	if err := exec.Command("docker", "compose", "version").Run(); err != nil {
		t.Skip("docker compose is not available to validate the overlay")
	}
	s, tmpDir, ts := setupPlanTestServer(t)
	if meta == nil {
		meta = &models.ServiceMetadata{Name: "shop", Type: "web"}
	}
	createTestDeployment(t, tmpDir, "shop", meta)
	return s, tmpDir, ts.URL + "/api/deployments/shop/services/web/settings"
}

func TestServiceSettingsAreSavedAndRenderedIntoTheOverlay(t *testing.T) {
	s, tmpDir, url := serviceSettingsServer(t, nil)

	resp, body := doJSON(t, http.MethodPut, url, map[string]any{
		"resources":   map[string]string{"cpus": "0.5", "memory": "512m"},
		"restart":     "unless-stopped",
		"logging":     map[string]any{"max_size": "10m", "max_files": 3},
		"environment": map[string]string{"PRICE": "$5"},
		"command":     []string{"nginx", "-g", "daemon off;"},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d: %v", resp.StatusCode, body)
	}

	overlay, err := os.ReadFile(filepath.Join(tmpDir, "shop", models.ComposeOverlayFile))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"memory: 512m", "restart: unless-stopped", "max-size: 10m", "PRICE: $$5", "- daemon off;"} {
		if !strings.Contains(string(overlay), want) {
			t.Errorf("overlay is missing %q:\n%s", want, overlay)
		}
	}
	deployment, _ := s.manager.GetDeployment("shop")
	if got := deployment.Metadata.ServiceSettings["web"]; got.Resources == nil || got.Resources.Memory != "512m" || got.Environment["PRICE"] != "$5" {
		t.Fatalf("service.yml settings = %+v", got)
	}

	resp, body = doJSON(t, http.MethodGet, url, nil)
	settings, _ := body["settings"].(map[string]any)
	if resp.StatusCode != http.StatusOK || settings["restart"] != "unless-stopped" {
		t.Fatalf("GET = %d %v", resp.StatusCode, body)
	}
}

func TestClearingServiceSettingsRemovesTheOverlay(t *testing.T) {
	_, tmpDir, url := serviceSettingsServer(t, nil)
	if resp, body := doJSON(t, http.MethodPut, url, map[string]any{"restart": "always"}); resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d: %v", resp.StatusCode, body)
	}
	if resp, body := doJSON(t, http.MethodPut, url, map[string]any{}); resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d: %v", resp.StatusCode, body)
	}
	if _, err := os.Stat(filepath.Join(tmpDir, "shop", models.ComposeOverlayFile)); !os.IsNotExist(err) {
		t.Fatalf("an overlay with nothing in it must not stay active, stat err = %v", err)
	}
	data, _ := os.ReadFile(filepath.Join(tmpDir, "shop", "service.yml"))
	if strings.Contains(string(data), "service_settings") {
		t.Fatalf("empty settings must not be saved:\n%s", data)
	}
}

func TestInvalidServiceSettingsAreRefused(t *testing.T) {
	_, tmpDir, url := serviceSettingsServer(t, nil)

	for name, body := range map[string]map[string]any{
		"memory":   {"resources": map[string]string{"memory": "1m"}},
		"cpus":     {"resources": map[string]string{"cpus": "lots"}},
		"cpus nan": {"resources": map[string]string{"cpus": "NaN"}},
		"restart":  {"restart": "sometimes"},
		"env name": {"environment": map[string]string{"1BAD": "x"}},
		"log":      {"logging": map[string]any{"max_files": 3}},
	} {
		if resp, parsed := doJSON(t, http.MethodPut, url, body); resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: status = %d: %v", name, resp.StatusCode, parsed)
		}
	}
	missing := strings.Replace(url, "/web/", "/ghost/", 1)
	if resp, parsed := doJSON(t, http.MethodPut, missing, map[string]any{"restart": "always"}); resp.StatusCode != http.StatusNotFound {
		t.Errorf("unknown service: status = %d: %v", resp.StatusCode, parsed)
	}
	if _, err := os.Stat(filepath.Join(tmpDir, "shop", models.ComposeOverlayFile)); !os.IsNotExist(err) {
		t.Fatal("a refused setting must not create an overlay")
	}
}

func TestComposeRejectionKeepsTheWorkingOverlay(t *testing.T) {
	s, tmpDir, url := serviceSettingsServer(t, nil)
	if resp, body := doJSON(t, http.MethodPut, url, map[string]any{"restart": "always"}); resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d: %v", resp.StatusCode, body)
	}
	before, _ := os.ReadFile(filepath.Join(tmpDir, "shop", models.ComposeOverlayFile))

	s.manager.SetOverlayValidator(func(string, string) error {
		return &docker.OverlayValidationError{Output: "refused for the test"}
	})
	resp, body := doJSON(t, http.MethodPut, url, map[string]any{"restart": "no"})
	if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(body["error"].(string), "refused for the test") {
		t.Fatalf("status = %d: %v", resp.StatusCode, body)
	}
	after, _ := os.ReadFile(filepath.Join(tmpDir, "shop", models.ComposeOverlayFile))
	if string(after) != string(before) {
		t.Fatalf("overlay changed after compose refused the new one:\n%s", after)
	}
	deployment, _ := s.manager.GetDeployment("shop")
	if deployment.Metadata.ServiceSettings["web"].Restart != "always" {
		t.Fatalf("service.yml changed after compose refused the new settings: %+v", deployment.Metadata.ServiceSettings)
	}
}

func TestPlannedServiceSettingsHideTheEnvironmentUntilApplied(t *testing.T) {
	_, tmpDir, url := serviceSettingsServer(t, &models.ServiceMetadata{Name: "shop", Type: "web", RequirePlan: true})

	if resp, body := doJSON(t, http.MethodPut, url, map[string]any{"restart": "always"}); resp.StatusCode != http.StatusPreconditionRequired {
		t.Fatalf("a deployment that requires plans must refuse a direct change, status = %d: %v", resp.StatusCode, body)
	}

	resp, body := doJSON(t, http.MethodPut, url+"?plan=true", map[string]any{"environment": map[string]string{"API_TOKEN": "plan-only-value"}})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("status = %d: %v", resp.StatusCode, body)
	}
	p := planFromResponse(t, body)
	if strings.Contains(stringify(p), "plan-only-value") {
		t.Fatalf("the plan shown to reviewers must redact environment values: %v", p)
	}
	if _, err := os.Stat(filepath.Join(tmpDir, "shop", models.ComposeOverlayFile)); !os.IsNotExist(err) {
		t.Fatal("planning must not write the overlay")
	}

	planURL := strings.Split(url, "/api/")[0] + "/api/plans/" + p["id"].(string) + "/apply"
	if resp, body := doJSON(t, http.MethodPost, planURL, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("apply status = %d: %v", resp.StatusCode, body)
	}
	overlay, err := os.ReadFile(filepath.Join(tmpDir, "shop", models.ComposeOverlayFile))
	if err != nil || !strings.Contains(string(overlay), "API_TOKEN: plan-only-value") {
		t.Fatalf("applied overlay = %q, %v", overlay, err)
	}
}

func stringify(v any) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

func TestSettingsOfARemovedServiceCanBeCleared(t *testing.T) {
	s, _, url := serviceSettingsServer(t, &models.ServiceMetadata{Name: "shop", Type: "web", ServiceSettings: map[string]models.ServiceSettings{
		"ghost": {Restart: "always"},
	}})
	ghost := strings.Replace(url, "/web/", "/ghost/", 1)

	if resp, body := doJSON(t, http.MethodPut, ghost, map[string]any{}); resp.StatusCode != http.StatusOK {
		t.Fatalf("clearing a removed service's settings: status = %d: %v", resp.StatusCode, body)
	}
	deployment, _ := s.manager.GetDeployment("shop")
	if _, ok := deployment.Metadata.ServiceSettings["ghost"]; ok {
		t.Fatalf("settings of a removed service were kept: %+v", deployment.Metadata.ServiceSettings)
	}
}

func TestPlannedServiceSettingsHideOtherServicesEnvironment(t *testing.T) {
	_, _, url := serviceSettingsServer(t, &models.ServiceMetadata{Name: "shop", Type: "web", ServiceSettings: map[string]models.ServiceSettings{
		"worker": {Environment: map[string]string{"WORKER_TOKEN": "worker-only-value"}},
	}})

	resp, body := doJSON(t, http.MethodPut, url+"?plan=true", map[string]any{"restart": "always"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("status = %d: %v", resp.StatusCode, body)
	}
	if strings.Contains(stringify(planFromResponse(t, body)), "worker-only-value") {
		t.Fatal("the plan shows another service's environment value to reviewers")
	}
}

func TestContainerLimitsAreNotSavedWhenTheDeploymentRequiresPlans(t *testing.T) {
	s, _, _ := serviceSettingsServer(t, &models.ServiceMetadata{Name: "shop", Type: "web", RequirePlan: true})
	deployment, err := s.manager.GetDeployment("shop")
	if err != nil {
		t.Fatal(err)
	}
	cpus := 0.5

	persisted, err := s.persistServiceResources(deployment, "web", &docker.ResourceUpdate{CPUs: &cpus})
	if persisted || err == nil {
		t.Fatalf("persisted = %v, err = %v; want the limit kept off service.yml", persisted, err)
	}
	deployment, _ = s.manager.GetDeployment("shop")
	if len(deployment.Metadata.ServiceSettings) != 0 {
		t.Fatalf("service.yml changed outside a plan: %+v", deployment.Metadata.ServiceSettings)
	}
}

func TestAllowDownIsSavedWithoutAnOverlay(t *testing.T) {
	s, tmpDir, url := serviceSettingsServer(t, nil)

	resp, body := doJSON(t, http.MethodPut, url, map[string]any{"allow_down": true})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d: %v", resp.StatusCode, body)
	}
	if _, err := os.Stat(filepath.Join(tmpDir, "shop", models.ComposeOverlayFile)); !os.IsNotExist(err) {
		t.Fatalf("allow_down is not a compose setting and must not create an overlay, stat err = %v", err)
	}
	deployment, _ := s.manager.GetDeployment("shop")
	if !deployment.Metadata.ServiceSettings["web"].AllowDown {
		t.Fatalf("service.yml settings = %+v", deployment.Metadata.ServiceSettings)
	}

	resp, body = doJSON(t, http.MethodGet, url, nil)
	settings, _ := body["settings"].(map[string]any)
	if resp.StatusCode != http.StatusOK || settings["allow_down"] != true {
		t.Fatalf("GET = %d %v", resp.StatusCode, body)
	}

	if resp, body := doJSON(t, http.MethodPut, url, map[string]any{}); resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d: %v", resp.StatusCode, body)
	}
	data, _ := os.ReadFile(filepath.Join(tmpDir, "shop", "service.yml"))
	if strings.Contains(string(data), "allow_down") {
		t.Fatalf("cleared settings must not keep allow_down:\n%s", data)
	}
}
