package platoon

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRedispatchPayloadAndHeaders(t *testing.T) {
	var got Request
	var gotMethod, gotPath, gotAuth, gotContentType string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotContentType = r.Header.Get("Content-Type")
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &got); err != nil {
			t.Errorf("decode payload: %v", err)
		}
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	c := New(srv.URL, "secret-token", srv.Client(), 1, 0)
	resp := c.Redispatch(context.Background(), Request{
		WorkPackage: "watchtower:nexus",
		Reason:      "health check failed",
		Service:     "nexus",
		Detail:      "GET http://127.0.0.1:8080/healthz: 状态码 503",
	})
	if !resp.OK || resp.Attempts != 1 || resp.StatusCode != http.StatusAccepted {
		t.Fatalf("unexpected response: %+v", resp)
	}
	if gotMethod != http.MethodPost || gotPath != "/api/redispatch" {
		t.Errorf("request = %s %s, want POST /api/redispatch", gotMethod, gotPath)
	}
	if gotAuth != "Bearer secret-token" {
		t.Errorf("Authorization = %q", gotAuth)
	}
	if !strings.HasPrefix(gotContentType, "application/json") {
		t.Errorf("Content-Type = %q", gotContentType)
	}
	want := Request{
		WorkPackage: "watchtower:nexus",
		Reason:      "health check failed",
		Service:     "nexus",
		Detail:      "GET http://127.0.0.1:8080/healthz: 状态码 503",
	}
	if got != want {
		t.Errorf("payload = %+v, want %+v", got, want)
	}
}

func TestRedispatchNoTokenOmitsAuthorization(t *testing.T) {
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	c := New(srv.URL, "", srv.Client(), 1, 0)
	if resp := c.Redispatch(context.Background(), Request{Service: "x"}); !resp.OK {
		t.Fatalf("unexpected response: %+v", resp)
	}
	if auth != "" {
		t.Errorf("Authorization = %q, want empty", auth)
	}
}

func TestRedispatchRetriesServerErrors(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&calls, 1)
		if n < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	c := New(srv.URL, "", srv.Client(), 3, time.Millisecond)
	resp := c.Redispatch(context.Background(), Request{Service: "x"})
	if !resp.OK {
		t.Fatalf("expected success after retries, got %+v", resp)
	}
	if resp.Attempts != 3 {
		t.Errorf("Attempts = %d, want 3", resp.Attempts)
	}
	if got := atomic.LoadInt32(&calls); got != 3 {
		t.Errorf("server calls = %d, want 3", got)
	}
}

func TestRedispatchDoesNotRetryClientErrors(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()

	c := New(srv.URL, "", srv.Client(), 3, time.Millisecond)
	resp := c.Redispatch(context.Background(), Request{Service: "x"})
	if resp.OK {
		t.Fatal("expected failure")
	}
	if resp.Attempts != 1 || atomic.LoadInt32(&calls) != 1 {
		t.Errorf("Attempts = %d calls = %d, want 1/1", resp.Attempts, atomic.LoadInt32(&calls))
	}
	if !strings.Contains(resp.Error, "400") {
		t.Errorf("Error = %q, want mention of 400", resp.Error)
	}
}

func TestRedispatchExhaustsRetries(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	c := New(srv.URL, "", srv.Client(), 3, time.Millisecond)
	resp := c.Redispatch(context.Background(), Request{Service: "x"})
	if resp.OK {
		t.Fatal("expected failure")
	}
	if resp.Attempts != 3 || atomic.LoadInt32(&calls) != 3 {
		t.Errorf("Attempts = %d calls = %d, want 3/3", resp.Attempts, atomic.LoadInt32(&calls))
	}
	if resp.StatusCode != http.StatusInternalServerError || resp.Error == "" {
		t.Errorf("unexpected response: %+v", resp)
	}
}

func TestRedispatchNetworkErrorRetries(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := srv.URL
	srv.Close()

	c := New(url, "", &http.Client{Timeout: time.Second}, 2, time.Millisecond)
	resp := c.Redispatch(context.Background(), Request{Service: "x"})
	if resp.OK {
		t.Fatal("expected failure")
	}
	if resp.Attempts != 2 {
		t.Errorf("Attempts = %d, want 2", resp.Attempts)
	}
	if resp.Error == "" {
		t.Error("expected non-empty error")
	}
}
