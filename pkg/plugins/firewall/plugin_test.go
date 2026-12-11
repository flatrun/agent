package firewall

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestProductionStatusWithoutRunnerReportsUnhealthy(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	store := NewStore(t.TempDir())
	if err := store.Save(&Config{Enabled: true}); err != nil {
		t.Fatal(err)
	}
	plugin := New(store)
	plugin.enforced = true
	router := gin.New()
	if err := plugin.RegisterRoutes(router.Group("/plugins")); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/plugins/firewall", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"enforcement":"unhealthy"`) {
		t.Fatalf("status failed: %d %s", w.Code, w.Body.String())
	}
}

func TestLegacyPolicyIsNotReenforcedDuringUpgrade(t *testing.T) {
	store := NewStore(t.TempDir())
	if err := os.MkdirAll(filepath.Dir(store.path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(store.path, []byte("enabled: true\ndefault_inbound: deny\n"), 0600); err != nil {
		t.Fatal(err)
	}
	runner := &fakeRunner{available: true}
	plugin := &Plugin{store: store, runner: runner}
	if enforced, err := plugin.EnforceCurrent(); err == nil || enforced || len(runner.scripts) != 0 {
		t.Fatalf("legacy policy changed host rules: %t %v", enforced, err)
	}
	cfg, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if err = store.Save(cfg); err != nil {
		t.Fatal(err)
	}
	if enforced, err := plugin.EnforceCurrent(); err != nil || !enforced {
		t.Fatalf("explicitly saved policy did not apply: %t %v", enforced, err)
	}
}
