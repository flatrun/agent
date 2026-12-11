package securityreview

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/flatrun/agent/pkg/securityprofile"
)

func TestScheduleRecoversWindowsWithoutDuplicateRuns(t *testing.T) {
	s := testStore(t)
	profile := securityprofile.Draft("unknown")
	p, err := s.Propose("shop", "", "deployment", "operator", profile)
	if err != nil {
		t.Fatal(err)
	}
	state, err := s.Approve("shop", p.ID, "", "deployment", p.ProfileRevision, "user:1")
	if err != nil {
		t.Fatal(err)
	}
	end := state.Approval.ApprovedAt.Add(16 * time.Minute)
	engine := NewEngine(s, Runner{ScratchRoot: t.TempDir()}, nil, nil)
	if err = engine.Schedule(end); err != nil {
		t.Fatal(err)
	}
	reports, err := s.Reports("shop", 100, 0)
	if err != nil {
		t.Fatal(err)
	}
	incremental := 0
	for _, r := range reports {
		if r.Mode == "incremental" {
			incremental++
		}
		if !r.WindowEnd.After(r.WindowStart) || r.WindowEnd.After(end) {
			t.Fatal("invalid scheduled window")
		}
	}
	if incremental < 3 {
		t.Fatal("missed incremental windows disappeared")
	}
	restarted := NewEngine(s, Runner{ScratchRoot: t.TempDir()}, nil, nil)
	if err = restarted.Schedule(end); err != nil {
		t.Fatal(err)
	}
	again, err := s.Reports("shop", 100, 0)
	if err != nil || len(again) != len(reports) {
		t.Fatal("schedule replay duplicated work", err)
	}
}

func TestOutdatedApprovalProducesOneDeliverableGapPerHour(t *testing.T) {
	s := testStore(t)
	profile := securityprofile.Draft("unknown")
	proposal, err := s.Propose("shop", "", "deployment", "operator", profile)
	if err != nil {
		t.Fatal(err)
	}
	state, err := s.Approve("shop", proposal.ID, "", "deployment", proposal.ProfileRevision, "user:1")
	if err != nil {
		t.Fatal(err)
	}
	profile.Schedule.Full = "0 3 * * *"
	if _, err = s.Draft("shop", state.Revision, profile); err != nil {
		t.Fatal(err)
	}
	engine := NewEngine(s, Runner{}, nil, nil)
	engine.DeliveryEnabled = true
	now := state.Approval.ApprovedAt
	for i := 0; i < 2; i++ {
		if err = engine.Schedule(now); err != nil {
			t.Fatal(err)
		}
	}
	reports, err := s.Reports("shop", 100, 0)
	if err != nil || len(reports) != 1 {
		t.Fatalf("gap duplicated or missing: %v %v", reports, err)
	}
	if reports[0].Status != "skipped" || reports[0].DeliveryStatus != "pending" || reports[0].Coverage[0].Status != "unknown" {
		t.Fatalf("gap implies collection: %+v", reports[0])
	}
}

func TestPollingSelectsOneRunPerDeploymentBeforeLimiting(t *testing.T) {
	s := testStore(t)
	for deployment := 0; deployment < 12; deployment++ {
		for i := 0; i < 100; i++ {
			r := Report{ID: fmt.Sprint(i), Deployment: fmt.Sprintf("project-%d", deployment), Status: "queued", Mode: "incremental", RequestedAt: time.Now().UTC()}
			if err := s.SaveReport(r); err != nil {
				t.Fatal(err)
			}
		}
	}
	engine := NewEngine(s, Runner{}, nil, nil)
	runs, err := engine.pendingReports()
	if err != nil || len(runs) != 12 {
		t.Fatalf("deployment lost behind another backlog: %d %v", len(runs), err)
	}
	seen := map[string]bool{}
	for _, run := range runs {
		if seen[run.Deployment] {
			t.Fatal("duplicate deployment selected")
		}
		seen[run.Deployment] = true
	}
}

func TestInterruptedRunPreservesDurableFindings(t *testing.T) {
	s := testStore(t)
	r := Report{ID: "interrupted", Deployment: "shop", Status: "collecting", RequestedAt: time.Now().UTC(), Findings: []Finding{{ID: "candidate", Concern: "integrity", EvidenceID: "durable-reference", Occurrences: 1}}}
	if err := s.SaveReport(r); err != nil {
		t.Fatal(err)
	}
	engine := NewEngine(s, Runner{ScratchRoot: t.TempDir()}, nil, nil)
	if err := engine.Prepare(); err != nil {
		t.Fatal(err)
	}
	recovered, err := s.Report("shop", r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if recovered.Status != "failed" || len(recovered.Findings) != 1 {
		t.Fatal("interrupted findings discarded")
	}
}

func TestRestrictedDeliveryThroughHTTPS(t *testing.T) {
	s := testStore(t)
	now := time.Now().UTC()
	r := Report{APIVersion: "flatrun.security-report/v1", ID: "delivery", Deployment: "shop", Status: "partial", ModelStatus: "unavailable", RequestedAt: now, CompletedAt: &now, DeliveryStatus: "pending", Coverage: []Coverage{}, Findings: []Finding{}}
	if err := s.SaveReport(r); err != nil {
		t.Fatal(err)
	}
	calls := 0
	redirect := false
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		calls++
		if req.Header.Get("Authorization") != "Bearer delivery-test-placeholder" || req.Header.Get("Idempotency-Key") == "" {
			t.Error("missing delivery authentication or identity")
		}
		if redirect {
			http.Redirect(w, req, "https://unapproved.invalid/", http.StatusTemporaryRedirect)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if body["kind"] != "report" || body["deployment"] != "shop" {
			t.Error("wrong delivery scope")
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer server.Close()
	u, _ := url.Parse(server.URL)
	delivery := Delivery{URL: server.URL, AllowedHosts: []string{u.Hostname()}, Client: server.Client(), Credential: func() (string, error) { return "delivery-test-placeholder", nil }}
	if err := s.Deliver(context.Background(), delivery, r); err != nil {
		t.Fatal(err)
	}
	saved, err := s.Report("shop", r.ID)
	if err != nil || saved.DeliveryStatus != "delivered" {
		t.Fatal("delivery acknowledgement not retained", err)
	}
	redirect = true
	if s.Deliver(context.Background(), delivery, r) == nil {
		t.Fatal("delivery followed redirect")
	}
	if calls != 2 {
		t.Fatal("unexpected destination requests")
	}
	delivery.AllowedHosts = nil
	if delivery.Validate() == nil {
		t.Fatal("unapproved destination accepted")
	}
}

func TestScheduleCoalescesLongOutage(t *testing.T) {
	s := testStore(t)
	profile := securityprofile.Draft("unknown")
	proposal, err := s.Propose("shop", "", "deployment", "owner", profile)
	if err != nil {
		t.Fatal(err)
	}
	state, err := s.Approve("shop", proposal.ID, "", "deployment", proposal.ProfileRevision, "user:1")
	if err != nil {
		t.Fatal(err)
	}
	engine := NewEngine(s, Runner{ScratchRoot: t.TempDir()}, nil, nil)
	if err = engine.Schedule(state.Approval.ApprovedAt.AddDate(0, 0, 30)); err != nil {
		t.Fatal(err)
	}
	reports, err := s.Reports("shop", 100, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(reports) > 20 {
		t.Fatal("outage generated unbounded catch-up", len(reports))
	}
	coalesced := 0
	for _, report := range reports {
		for _, limitation := range report.Limitations {
			if limitation == "Missed schedule windows coalesced; historical completeness remains unknown" {
				coalesced++
			}
		}
	}
	if coalesced != 3 {
		t.Fatal("missing explicit historical gaps", coalesced)
	}
}

func TestScheduledRecoverySharesManualQueueCapacity(t *testing.T) {
	store := testStore(t)
	proposal, err := store.Propose("shop", "", "deployment", "operator", securityprofile.Draft("unknown"))
	if err != nil {
		t.Fatal(err)
	}
	state, err := store.Approve("shop", proposal.ID, "", "deployment", proposal.ProfileRevision, "user:1")
	if err != nil {
		t.Fatal(err)
	}
	engine := NewEngine(store, Runner{}, nil, nil)
	for i := 0; i < 99; i++ {
		if _, err = engine.Queue("shop", "incremental", state.Revision, "deployment"); err != nil {
			t.Fatal(err)
		}
	}
	if err = engine.Schedule(state.Approval.ApprovedAt.Add(2 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	var count int
	if err = store.db.QueryRow("SELECT COUNT(*) FROM reports WHERE deployment='shop'").Scan(&count); err != nil || count != 100 {
		t.Fatalf("queued %d, error %v", count, err)
	}
}
