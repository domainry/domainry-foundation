package capacity

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestControllerEnforcesHierarchyAndTenantFairness(t *testing.T) {
	controller := NewController(Limits{GlobalInFlight: 4, TenantInFlight: 2, UseCaseInFlight: 3, RetryInFlight: 1}, nil)
	first, decision := controller.Acquire(t.Context(), Request{TenantID: "hot", UseCase: "mutation", Essential: true})
	if !decision.Allowed {
		t.Fatal(decision)
	}
	second, decision := controller.Acquire(t.Context(), Request{TenantID: "hot", UseCase: "mutation", Essential: true})
	if !decision.Allowed {
		t.Fatal(decision)
	}
	if _, decision := controller.Acquire(t.Context(), Request{TenantID: "hot", UseCase: "mutation", Essential: true}); decision.Allowed || decision.Dimension != DimensionTenant {
		t.Fatalf("hot tenant not rejected: %#v", decision)
	}
	other, decision := controller.Acquire(t.Context(), Request{TenantID: "other", UseCase: "mutation", Essential: true})
	if !decision.Allowed {
		t.Fatalf("other tenant starved: %#v", decision)
	}
	first.Release()
	second.Release()
	other.Release()
}

func TestControllerSeparatesRetryBudget(t *testing.T) {
	controller := NewController(Limits{GlobalInFlight: 8, TenantInFlight: 8, UseCaseInFlight: 8, RetryInFlight: 1}, nil)
	retry, decision := controller.Acquire(t.Context(), Request{TenantID: "a", UseCase: "connector", Retry: true})
	if !decision.Allowed {
		t.Fatal(decision)
	}
	if _, decision := controller.Acquire(t.Context(), Request{TenantID: "b", UseCase: "connector", Retry: true}); decision.Allowed || decision.Code != "capacity.retry_budget_exhausted" {
		t.Fatalf("retry storm not bounded: %#v", decision)
	}
	normal, decision := controller.Acquire(t.Context(), Request{TenantID: "b", UseCase: "connector"})
	if !decision.Allowed {
		t.Fatalf("retry consumed normal capacity: %#v", decision)
	}
	retry.Release()
	normal.Release()
}

func TestControllerEnforcesTenantRateAndRecoversNextWindow(t *testing.T) {
	now := time.Now()
	controller := NewController(Limits{GlobalInFlight: 8, TenantInFlight: 8, UseCaseInFlight: 8, GlobalRate: 10, TenantRate: 2, UseCaseRate: 10, RateWindow: time.Minute}, nil)
	controller.now = func() time.Time { return now }
	for index := 0; index < 2; index++ {
		lease, decision := controller.Acquire(t.Context(), Request{TenantID: "hot", UseCase: "mutation"})
		if !decision.Allowed {
			t.Fatal(decision)
		}
		lease.Release()
	}
	if _, decision := controller.Acquire(t.Context(), Request{TenantID: "hot", UseCase: "mutation"}); decision.Allowed || decision.Code != "capacity.tenant_rate_exceeded" {
		t.Fatalf("tenant rate was not enforced: %#v", decision)
	}
	other, decision := controller.Acquire(t.Context(), Request{TenantID: "other", UseCase: "mutation"})
	if !decision.Allowed {
		t.Fatalf("hot tenant rate starved another tenant: %#v", decision)
	}
	other.Release()
	now = now.Add(time.Minute)
	lease, decision := controller.Acquire(t.Context(), Request{TenantID: "hot", UseCase: "mutation"})
	if !decision.Allowed {
		t.Fatalf("rate window did not recover: %#v", decision)
	}
	lease.Release()
}

func TestControllerUsesHysteresisAndShedsNonEssentialWork(t *testing.T) {
	events := []Event{}
	controller := NewController(Limits{GlobalInFlight: 4, TenantInFlight: 4, UseCaseInFlight: 4, DegradedRatio: .5, RecoveryRatio: .25}, func(event Event) { events = append(events, event) })
	one, _ := controller.Acquire(t.Context(), Request{TenantID: "a", UseCase: "core", Essential: true})
	two, decision := controller.Acquire(t.Context(), Request{TenantID: "b", UseCase: "core", Essential: true})
	if !decision.Allowed || controller.State() != Degraded {
		t.Fatalf("did not degrade: %#v", controller.Snapshot())
	}
	if _, decision := controller.Acquire(t.Context(), Request{TenantID: "c", UseCase: "report", Essential: false}); decision.Allowed || decision.Code != "capacity.nonessential_shed" {
		t.Fatalf("nonessential work not shed: %#v", decision)
	}
	if controller.State() != Degraded {
		t.Fatalf("shedding nonessential work escalated state: %#v", controller.Snapshot())
	}
	one.Release()
	if controller.State() != Normal {
		t.Fatalf("did not recover below hysteresis: %#v", controller.Snapshot())
	}
	two.Release()
	if len(events) < 2 || events[len(events)-1].Code != "capacity.recovered" {
		t.Fatalf("overload/recovery events missing: %#v", events)
	}
}

func TestControllerStaysBoundedAndRecoversAfterConcurrentPressure(t *testing.T) {
	controller := NewController(Limits{GlobalInFlight: 32, TenantInFlight: 2, UseCaseInFlight: 32, MaxTenantStates: 64, MaxUseCaseStates: 8}, nil)
	var wait sync.WaitGroup
	for index := 0; index < 2_000; index++ {
		wait.Add(1)
		go func(index int) {
			defer wait.Done()
			lease, _ := controller.Acquire(t.Context(), Request{TenantID: fmt.Sprintf("tenant-%d", index), UseCase: fmt.Sprintf("use-case-%d", index%8), Essential: true})
			if lease != nil {
				lease.Release()
			}
		}(index)
	}
	wait.Wait()
	snapshot := controller.Snapshot()
	if snapshot.GlobalInFlight != 0 || snapshot.TenantStates > 64 || snapshot.UseCaseStates > 8 {
		t.Fatalf("capacity state grew or leaked after pressure: %#v", snapshot)
	}
	if snapshot.State != Normal {
		t.Fatalf("controller did not recover after pressure: %#v", snapshot)
	}
}

func TestControllerEvictsIdleTenantState(t *testing.T) {
	now := time.Now()
	controller := NewController(Limits{MaxTenantStates: 1, TenantStateTTL: time.Minute}, nil)
	controller.now = func() time.Time { return now }
	lease, _ := controller.Acquire(t.Context(), Request{TenantID: "old", UseCase: "core"})
	lease.Release()
	now = now.Add(2 * time.Minute)
	lease, decision := controller.Acquire(t.Context(), Request{TenantID: "new", UseCase: "core"})
	if !decision.Allowed {
		t.Fatalf("idle state was not evicted: %#v", decision)
	}
	lease.Release()
}
