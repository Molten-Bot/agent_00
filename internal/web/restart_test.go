package web

import (
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/Molten-Bot/agent_00/internal/restart"
)

func TestRestartDrainHTTP(t *testing.T) {
	t.Parallel()
	s := NewServer("", NewBroker())
	h := s.Handler()
	request := func(method, path string, code int) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(method, path, nil))
		if w.Code != code {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
		}
		return w
	}
	status := func(method string) restart.Status {
		t.Helper()
		var v restart.Status
		if err := json.Unmarshal(request(method, "/api/restart/drain", 200).Body.Bytes(), &v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	request("GET", "/api/status", 200)
	if v := status("GET"); v.Draining || v.Safe {
		t.Fatal(v)
	}
	release := s.Drain.Begin("volatile_queue")
	if v := status("POST"); v.Safe || !v.Draining || v.Blockers["volatile_queue"] != 1 {
		t.Fatal(v)
	}
	request("GET", "/api/state", 200)
	if request("POST", "/api/local-prompt", 503).Header().Get("Retry-After") == "" {
		t.Fatal("missing retry delay")
	}
	release()
	if v := status("GET"); !v.Safe || !v.Draining {
		t.Fatal(v)
	}
	if v := status("DELETE"); v.Safe || v.Draining {
		t.Fatal(v)
	}
	if done := s.Drain.Begin("worker"); done == nil {
		t.Fatal("still closed")
	} else {
		done()
	}
}
