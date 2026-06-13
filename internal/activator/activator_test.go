package activator

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"
)

// fakeScaler stands in for the Kubernetes API. ScaleTo(up) optionally blocks on
// a gate so a test can hold every caller inside the same singleflight window
// and prove they coalesce.
type fakeScaler struct {
	mu             sync.Mutex
	ready          int32
	desired        int32
	scaleUpCalls   int
	scaleDownCalls int
	gate           chan struct{} // if non-nil, ScaleTo(>0) waits on it
}

func (f *fakeScaler) DesiredReplicas(_ context.Context, _, _ string) (int32, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.desired, nil
}

func (f *fakeScaler) ReadyReplicas(_ context.Context, _, _ string) (int32, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ready, nil
}

func (f *fakeScaler) ScaleTo(_ context.Context, _, _ string, n int32) error {
	if n > 0 && f.gate != nil {
		<-f.gate // block until the test releases the cold start
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if n > 0 {
		f.scaleUpCalls++
		f.ready = n
		f.desired = n
	} else {
		f.scaleDownCalls++
		f.ready = 0
		f.desired = 0
	}
	return nil
}

func (f *fakeScaler) ups() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.scaleUpCalls
}

// newTestActivator wires an Activator to a fake scaler and a real routing Table
// pointed at the given backend URL. Fast intervals so the test doesn't crawl.
func newTestActivator(t *testing.T, scaler Scaler, backend string) (*Activator, *Table) {
	t.Helper()
	u, err := url.Parse(backend)
	if err != nil {
		t.Fatalf("parse backend: %v", err)
	}
	table := NewTable()
	table.Upsert(&Target{
		Namespace: "demo", Name: "echo", Backend: u, WakeReplicas: 1, IdleAfter: time.Hour,
	})
	a := New(table, scaler, Options{
		WaitTimeout:  2 * time.Second,
		PollInterval: 5 * time.Millisecond,
		ScanInterval: time.Hour,
	})
	return a, table
}

func TestActivatorWakesColdService(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("served by the real pod"))
	}))
	defer backend.Close()

	scaler := &fakeScaler{} // starts cold: 0 ready, 0 desired
	a, _ := newTestActivator(t, scaler, backend.URL)

	req := httptest.NewRequest(http.MethodGet, "http://echo.demo.svc.cluster.local/", nil)
	rec := httptest.NewRecorder()
	a.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("got status %d, want 200 (body: %q)", rec.Code, rec.Body.String())
	}
	if got := rec.Body.String(); got != "served by the real pod" {
		t.Errorf("body = %q, want the backend's response", got)
	}
	if n := scaler.ups(); n != 1 {
		t.Errorf("scale-up calls = %d, want exactly 1", n)
	}
}

func TestActivatorUnknownHostIs404(t *testing.T) {
	a, _ := newTestActivator(t, &fakeScaler{}, "http://127.0.0.1:1")
	req := httptest.NewRequest(http.MethodGet, "http://nope.elsewhere.svc.cluster.local/", nil)
	rec := httptest.NewRecorder()
	a.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("got %d, want 404 for an unknown host", rec.Code)
	}
}

// A burst of requests to a cold service must trigger exactly one scale-up, not
// one per request. This is the property that keeps a thundering herd from
// stampeding the API server the moment a sleepy service gets popular.
func TestActivatorCoalescesConcurrentWakes(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer backend.Close()

	scaler := &fakeScaler{gate: make(chan struct{})}
	a, _ := newTestActivator(t, scaler, backend.URL)

	const n = 50
	var wg sync.WaitGroup
	codes := make([]int, n)
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodGet, "http://echo.demo.svc.cluster.local/", nil)
			rec := httptest.NewRecorder()
			a.ServeHTTP(rec, req)
			codes[i] = rec.Code
		}(i)
	}

	// Give every goroutine time to pile into the shared singleflight, then
	// release the cold start.
	time.Sleep(50 * time.Millisecond)
	close(scaler.gate)
	wg.Wait()

	if got := scaler.ups(); got != 1 {
		t.Errorf("scale-up calls = %d, want exactly 1 (singleflight should coalesce)", got)
	}
	for i, c := range codes {
		if c != http.StatusOK {
			t.Errorf("request %d got status %d, want 200", i, c)
		}
	}
}

func TestScaleDownIdle(t *testing.T) {
	scaler := &fakeScaler{ready: 1, desired: 1} // currently warm
	table := NewTable()
	table.Upsert(&Target{Namespace: "demo", Name: "echo", WakeReplicas: 1, IdleAfter: time.Minute})
	a := New(table, scaler, Options{})

	// Pin the clock and say the last request was two minutes ago — past the
	// one-minute idle window.
	now := time.Now()
	a.now = func() time.Time { return now }
	a.lastSeen.Store("demo/echo", now.Add(-2*time.Minute))

	a.scaleDownIdle(context.TODO())

	if scaler.scaleDownCalls != 1 {
		t.Fatalf("scale-down calls = %d, want 1", scaler.scaleDownCalls)
	}
	if scaler.desired != 0 {
		t.Errorf("desired = %d after idle scale-down, want 0", scaler.desired)
	}
}

func TestScaleDownLeavesWarmServiceAlone(t *testing.T) {
	scaler := &fakeScaler{ready: 1, desired: 1}
	table := NewTable()
	table.Upsert(&Target{Namespace: "demo", Name: "echo", WakeReplicas: 1, IdleAfter: time.Minute})
	a := New(table, scaler, Options{})

	now := time.Now()
	a.now = func() time.Time { return now }
	a.lastSeen.Store("demo/echo", now.Add(-10*time.Second)) // seen recently

	a.scaleDownIdle(context.TODO())

	if scaler.scaleDownCalls != 0 {
		t.Errorf("scaled down a service touched 10s ago; want it left warm")
	}
}
