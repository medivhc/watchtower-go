package loop_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/medivhc/watchtower-go/internal/loop"
	"github.com/medivhc/watchtower-go/internal/platoon"
	"github.com/medivhc/watchtower-go/internal/probe"
	"github.com/medivhc/watchtower-go/internal/registry"
)

type fakePlatoon struct {
	mu     sync.Mutex
	reqs   []platoon.Request
	auth   []string
	status int
}

func (f *fakePlatoon) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.URL.Path != "/api/redispatch" {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	var req platoon.Request
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	f.reqs = append(f.reqs, req)
	f.auth = append(f.auth, r.Header.Get("Authorization"))
	f.mu.Unlock()

	status := f.status
	if status == 0 {
		status = http.StatusAccepted
	}
	w.WriteHeader(status)
	_, _ = w.Write([]byte(`{"ok":true}`))
}

func (f *fakePlatoon) snapshot() ([]platoon.Request, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]platoon.Request(nil), f.reqs...), append([]string(nil), f.auth...)
}

func startFakePlatoon(t *testing.T, f *fakePlatoon) string {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return srv.URL
}

func newLoop(t *testing.T, services []registry.Service, threshold int, statePath, platoonURL string, out *bytes.Buffer) *loop.Loop {
	t.Helper()
	l, err := loop.New(loop.Options{
		Services:      services,
		FailThreshold: threshold,
		Interval:      time.Second,
		Prober:        probe.New(2 * time.Second),
		Dispatcher:    platoon.New(platoonURL, "test-token", http.DefaultClient, 1, 0),
		StatePath:     statePath,
		Out:           out,
	})
	if err != nil {
		t.Fatalf("loop.New: %v", err)
	}
	return l
}

func readState(t *testing.T, path string) loop.State {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read state: %v", err)
	}
	var st loop.State
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatalf("decode state: %v\n%s", err, raw)
	}
	return st
}

func stateService(t *testing.T, st loop.State, name string) loop.ServiceState {
	t.Helper()
	for _, svc := range st.Results {
		if svc.Service == name {
			return svc
		}
	}
	t.Fatalf("service %q not found in state: %+v", name, st.Results)
	return loop.ServiceState{}
}

func TestEndToEndDetectRedispatchWriteStateAndRecover(t *testing.T) {
	var svcBFaulty atomic.Bool
	svcBFaulty.Store(true)
	healthySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	t.Cleanup(healthySrv.Close)
	faultySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if svcBFaulty.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(faultySrv.Close)

	fake := &fakePlatoon{status: http.StatusAccepted}
	platoonURL := startFakePlatoon(t, fake)

	services := []registry.Service{
		{Name: "svc-a", BaseURL: healthySrv.URL, Health: "/healthz", Metrics: "/metrics", Trace: "/traces"},
		{Name: "svc-b", BaseURL: faultySrv.URL, Health: "/healthz"},
	}
	statePath := filepath.Join(t.TempDir(), "nested", "state.json")
	var out bytes.Buffer
	l := newLoop(t, services, 1, statePath, platoonURL, &out)
	ctx := context.Background()

	// 第 1 轮：svc-b 故障，阈值 1，立即重派。
	round, err := l.RunOnce(ctx)
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if round.Round != 1 || len(round.Results) != 2 {
		t.Fatalf("unexpected round: %+v", round)
	}
	if !round.Results[0].OK || round.Results[0].Unhealthy {
		t.Errorf("svc-a should be healthy: %+v", round.Results[0])
	}
	failed := round.Results[1]
	if failed.OK || !failed.Unhealthy || failed.ConsecutiveFailures != 1 {
		t.Errorf("svc-b should be unhealthy at threshold 1: %+v", failed)
	}
	if failed.StatusCode != http.StatusServiceUnavailable || failed.Error == "" {
		t.Errorf("svc-b should record status/error: %+v", failed)
	}
	if failed.Redispatch == nil || !failed.Redispatch.OK || failed.Redispatch.Attempts != 1 {
		t.Errorf("svc-b redispatch not recorded: %+v", failed.Redispatch)
	}
	if round.Results[0].Redispatch != nil {
		t.Errorf("svc-a should not be redispatched: %+v", round.Results[0].Redispatch)
	}

	reqs, auths := fake.snapshot()
	if len(reqs) != 1 {
		t.Fatalf("platoon calls = %d, want 1", len(reqs))
	}
	wantReq := platoon.Request{
		WorkPackage: "watchtower:svc-b",
		Reason:      "health check failed",
		Service:     "svc-b",
	}
	if reqs[0].WorkPackage != wantReq.WorkPackage || reqs[0].Reason != wantReq.Reason || reqs[0].Service != wantReq.Service {
		t.Errorf("payload = %+v, want %+v", reqs[0], wantReq)
	}
	if !strings.Contains(reqs[0].Detail, faultySrv.URL+"/healthz") || !strings.Contains(reqs[0].Detail, "503") {
		t.Errorf("detail = %q, want URL and 503", reqs[0].Detail)
	}
	if len(auths) != 1 || auths[0] != "Bearer test-token" {
		t.Errorf("Authorization = %v, want Bearer test-token", auths)
	}

	st := readState(t, statePath)
	if st.SchemaVersion != 1 || st.Round != 1 || st.FailThreshold != 1 {
		t.Errorf("unexpected state header: %+v", st)
	}
	stB := stateService(t, st, "svc-b")
	if stB.OK || !stB.Unhealthy || stB.Redispatch == nil || !stB.Redispatch.OK {
		t.Errorf("state svc-b = %+v", stB)
	}
	stA := stateService(t, st, "svc-a")
	if stA.MetricsURL != healthySrv.URL+"/metrics" || stA.TraceURL != healthySrv.URL+"/traces" {
		t.Errorf("state svc-a URLs = %+v", stA)
	}
	if info, err := os.Stat(statePath); err != nil {
		t.Fatalf("stat state: %v", err)
	} else if info.Mode().Perm() != 0o600 {
		t.Errorf("state perm = %v, want 0600", info.Mode().Perm())
	}
	if got := strings.Count(out.String(), `"kind":"redispatch"`); got != 1 {
		t.Errorf("stdout redispatch lines = %d, want 1\n%s", got, out.String())
	}
	if got := strings.Count(out.String(), `"kind":"probe"`); got != 2 {
		t.Errorf("stdout probe lines = %d, want 2\n%s", got, out.String())
	}

	// 修复故障后再跑一轮：恢复健康，不再重派，重派记录清除。
	svcBFaulty.Store(false)
	round, err = l.RunOnce(ctx)
	if err != nil {
		t.Fatalf("RunOnce round 2: %v", err)
	}
	if round.Round != 2 {
		t.Errorf("round = %d, want 2", round.Round)
	}
	for _, svc := range round.Results {
		if !svc.OK || svc.Unhealthy || svc.ConsecutiveFailures != 0 {
			t.Errorf("service %s should be healthy after recovery: %+v", svc.Service, svc)
		}
		if svc.Redispatch != nil {
			t.Errorf("service %s redispatch record should be cleared: %+v", svc.Service, svc.Redispatch)
		}
	}
	reqs, _ = fake.snapshot()
	if len(reqs) != 1 {
		t.Errorf("platoon calls after recovery = %d, want still 1", len(reqs))
	}
	st = readState(t, statePath)
	if st.Round != 2 {
		t.Errorf("state round = %d, want 2", st.Round)
	}
	if got := stateService(t, st, "svc-b"); !got.OK || got.Redispatch != nil {
		t.Errorf("state svc-b after recovery = %+v", got)
	}
}

func TestThresholdDispatchesOncePerOutage(t *testing.T) {
	var faulty atomic.Bool
	faulty.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if faulty.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	fake := &fakePlatoon{}
	platoonURL := startFakePlatoon(t, fake)
	statePath := filepath.Join(t.TempDir(), "state.json")
	var out bytes.Buffer
	l := newLoop(t, []registry.Service{{Name: "svc", BaseURL: srv.URL, Health: "/healthz"}}, 2, statePath, platoonURL, &out)
	ctx := context.Background()

	// 第 1 次失败：未达阈值，不重派。
	round, err := l.RunOnce(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if svc := round.Results[0]; svc.Unhealthy || svc.ConsecutiveFailures != 1 || svc.Redispatch != nil {
		t.Errorf("round1 = %+v, want 1 failure without dispatch", svc)
	}
	if reqs, _ := fake.snapshot(); len(reqs) != 0 {
		t.Fatalf("round1 platoon calls = %d, want 0", len(reqs))
	}

	// 第 2 次连续失败：达到阈值，重派一次。
	round, err = l.RunOnce(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if svc := round.Results[0]; !svc.Unhealthy || svc.ConsecutiveFailures != 2 || svc.Redispatch == nil || !svc.Redispatch.OK {
		t.Errorf("round2 = %+v, want threshold dispatch", svc)
	}
	if reqs, _ := fake.snapshot(); len(reqs) != 1 {
		t.Fatalf("round2 platoon calls = %d, want 1", len(reqs))
	}

	// 第 3 次仍失败：已重派过，不重复触发。
	round, err = l.RunOnce(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if svc := round.Results[0]; !svc.Unhealthy || svc.ConsecutiveFailures != 3 || svc.Redispatch == nil {
		t.Errorf("round3 = %+v, want still unhealthy with prior dispatch record", svc)
	}
	if reqs, _ := fake.snapshot(); len(reqs) != 1 {
		t.Fatalf("round3 platoon calls = %d, want still 1", len(reqs))
	}

	// 恢复后再故障：重新计数并再次重派。
	faulty.Store(false)
	if _, err := l.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	faulty.Store(true)
	if round, err = l.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if svc := round.Results[0]; svc.ConsecutiveFailures != 1 || svc.Unhealthy {
		t.Errorf("round5 = %+v, want fresh failure count 1", svc)
	}
	if round, err = l.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if svc := round.Results[0]; svc.ConsecutiveFailures != 2 || svc.Redispatch == nil {
		t.Errorf("round6 = %+v, want second dispatch", svc)
	}
	if reqs, _ := fake.snapshot(); len(reqs) != 2 {
		t.Fatalf("platoon calls after second outage = %d, want 2", len(reqs))
	}
}

func TestRedispatchFailureIsRecorded(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(srv.Close)

	fake := &fakePlatoon{status: http.StatusInternalServerError}
	platoonURL := startFakePlatoon(t, fake)
	statePath := filepath.Join(t.TempDir(), "state.json")
	var out bytes.Buffer

	l, err := loop.New(loop.Options{
		Services:      []registry.Service{{Name: "svc", BaseURL: srv.URL, Health: "/healthz"}},
		FailThreshold: 1,
		Prober:        probe.New(2 * time.Second),
		// 总尝试 2 次，验证重试与记录。
		Dispatcher: platoon.New(platoonURL, "", http.DefaultClient, 2, time.Millisecond),
		StatePath:  statePath,
		Out:        &out,
	})
	if err != nil {
		t.Fatal(err)
	}
	round, err := l.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	svc := round.Results[0]
	if svc.Redispatch == nil {
		t.Fatal("expected redispatch record")
	}
	if svc.Redispatch.OK {
		t.Errorf("expected failed dispatch: %+v", svc.Redispatch)
	}
	if svc.Redispatch.Attempts != 2 {
		t.Errorf("Attempts = %d, want 2", svc.Redispatch.Attempts)
	}
	if svc.Redispatch.Error == "" {
		t.Error("expected recorded dispatch error")
	}
	if reqs, _ := fake.snapshot(); len(reqs) != 2 {
		t.Errorf("platoon calls = %d, want 2", len(reqs))
	}
	st := readState(t, statePath)
	stSvc := stateService(t, st, "svc")
	if stSvc.Redispatch == nil || stSvc.Redispatch.OK || stSvc.Redispatch.Attempts != 2 {
		t.Errorf("state redispatch = %+v", stSvc.Redispatch)
	}
	if !strings.Contains(out.String(), `"kind":"redispatch"`) || !strings.Contains(out.String(), `"ok":false`) {
		t.Errorf("stdout should record failed redispatch:\n%s", out.String())
	}
}
