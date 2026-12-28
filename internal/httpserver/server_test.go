package httpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/sriharip316/myhealthz/internal/mysql"
)

type fakeProvider struct {
	mu    sync.Mutex
	facts *mysql.Facts
	err   error
}

func (p *fakeProvider) Facts(ctx context.Context) (*mysql.Facts, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.facts, p.err
}

// answer changes what the provider returns, between requests.
func (p *fakeProvider) answer(facts *mysql.Facts, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.facts, p.err = facts, err
}

func newTestServer(p FactsProvider) *httptest.Server {
	return httptest.NewServer(New(p, 1, -1).Handler())
}

func TestHealthPrimaryEndpoint(t *testing.T) {
	tests := []struct {
		name     string
		facts    *mysql.Facts
		wantCode int
		wantOK   bool
		wantRole string
	}{
		{name: "primary healthy", facts: &mysql.Facts{ConnectedReplicas: 2}, wantCode: 200, wantOK: true, wantRole: "primary"},
		{name: "replica is not primary", facts: &mysql.Facts{ReadOnly: true, ReplicaConfigured: true, IORunning: "Yes", SQLRunning: "Yes"}, wantCode: 503, wantOK: false, wantRole: "replica"},
		{name: "lone node is not primary", facts: &mysql.Facts{}, wantCode: 503, wantOK: false, wantRole: "none"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts := newTestServer(&fakeProvider{facts: tt.facts})
			defer ts.Close()

			resp, err := http.Get(ts.URL + "/health/primary")
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != tt.wantCode {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tt.wantCode)
			}
			var body HealthResponse
			if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			if body.OK != tt.wantOK || body.Role != tt.wantRole || body.Endpoint != "primary" {
				t.Fatalf("body = %+v", body)
			}
			if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
				t.Fatalf("content-type = %q", ct)
			}
		})
	}
}

func TestHealthReplicaEndpoint(t *testing.T) {
	ts := newTestServer(&fakeProvider{facts: &mysql.Facts{
		ReadOnly: true, ReplicaConfigured: true, SourceHost: "db1", IORunning: "Yes", SQLRunning: "Yes",
	}})
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/health/replica")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var body HealthResponse
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if !body.OK || body.Role != "replica" || len(body.Reasons) != 0 {
		t.Fatalf("body = %+v", body)
	}
	if body.Facts == nil || body.Facts.SourceHost != "db1" {
		t.Fatalf("facts missing in body: %+v", body.Facts)
	}
}

func TestHealthEndpointsOnDBError(t *testing.T) {
	ts := newTestServer(&fakeProvider{err: fmt.Errorf("dial tcp: connection refused")})
	defer ts.Close()

	for _, path := range []string{"/health/primary", "/health/replica"} {
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("%s: status = %d, want 503", path, resp.StatusCode)
		}
		var body HealthResponse
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if body.OK || body.Role != "error" || body.Error == "" {
			t.Fatalf("%s: body = %+v", path, body)
		}
	}
}

func TestHealthEndpointsOnNilFacts(t *testing.T) {
	// A provider returning (nil, nil) — no error, no facts — must fail
	// closed rather than panic in health.Decide.
	ts := newTestServer(&fakeProvider{})
	defer ts.Close()

	for _, path := range []string{"/health/primary", "/health/replica"} {
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatalf("%s: %v (a handler panic surfaces as a connection error)", path, err)
		}
		var body HealthResponse
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusServiceUnavailable || body.OK || body.Role != "none" || body.Facts == nil {
			t.Fatalf("%s: status = %d, body = %+v, want 503 with role \"none\"", path, resp.StatusCode, body)
		}
	}

	resp, err := http.Get(ts.URL + "/status")
	if err != nil {
		t.Fatal(err)
	}
	var body StatusResponse
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || body.OK || body.Role != "none" || body.Decision == nil {
		t.Fatalf("status: code = %d, body = %+v, want 200 with role \"none\" and a decision", resp.StatusCode, body)
	}
}

func TestStatusEndpointAlways200(t *testing.T) {
	ts := newTestServer(&fakeProvider{err: fmt.Errorf("boom")})
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/status")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var body StatusResponse
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if body.Role != "error" || body.Error == "" {
		t.Fatalf("body = %+v", body)
	}
}

func TestAuxEndpoints(t *testing.T) {
	ts := newTestServer(&fakeProvider{facts: &mysql.Facts{ConnectedReplicas: 1}})
	defer ts.Close()

	// No index page: only the documented endpoints answer 200.
	for path, wantCode := range map[string]int{"/healthz": 200, "/": 404, "/nope": 404} {
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != wantCode {
			t.Fatalf("%s: status = %d, want %d", path, resp.StatusCode, wantCode)
		}
	}
}

func TestRoleLogCarriesTheErrorReason(t *testing.T) {
	// The log is what the person on call reads, so it must say why a node
	// went bad — each time the reason changes, and only then.
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	p := &fakeProvider{err: fmt.Errorf("connection refused")}
	ts := httptest.NewServer(New(p, 1, -1).Handler())
	defer ts.Close()
	get := func() string {
		resp, err := http.Get(ts.URL + "/health/primary")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		out := buf.String()
		buf.Reset()
		return out
	}

	if got := get(); !strings.Contains(got, `role changed "unknown" -> "error": connection refused`) {
		t.Fatalf("first failure: log = %q, want the role change with its error", got)
	}
	if got := get(); got != "" {
		t.Fatalf("same failure again: log = %q, want silence", got)
	}
	p.answer(nil, fmt.Errorf("access denied"))
	if got := get(); !strings.Contains(got, "database check failed: access denied") {
		t.Fatalf("new reason for the same role: log = %q, want the new error", got)
	}
	p.answer(&mysql.Facts{ConnectedReplicas: 1}, nil)
	if got := get(); !strings.Contains(got, `role changed "error" -> "primary"`) {
		t.Fatalf("recovery: log = %q, want the role change", got)
	}
	p.answer(nil, fmt.Errorf("connection refused"))
	if got := get(); !strings.Contains(got, `role changed "primary" -> "error": connection refused`) {
		t.Fatalf("same error after recovery: log = %q, want it logged again", got)
	}
}
