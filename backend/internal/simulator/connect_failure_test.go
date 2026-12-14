package simulator

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A CSMS that refuses the station must show up in the event log with the
// reason, once rather than on every retry, and again when the reason changes
// or the operator tries again.
func TestConnectFailureIsReportedOncePerCause(t *testing.T) {
	var status, attempts atomic.Int32
	status.Store(http.StatusUnauthorized)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts.Add(1)
		w.WriteHeader(int(status.Load()))
	}))
	defer server.Close()

	for _, version := range []string{"1.6", "2.0.1", "2.1"} {
		t.Run(version, func(t *testing.T) {
			status.Store(http.StatusUnauthorized)
			sim, err := New(StationConfig{Identity: "CP1", CSMSURL: "ws" + strings.TrimPrefix(server.URL, "http"), Version: version})
			if err != nil {
				t.Fatal(err)
			}
			if err := sim.Connect(t.Context()); err != nil {
				t.Fatal(err)
			}
			defer sim.Disconnect()

			assertFailure(t, sim, http.StatusUnauthorized)
			// The retry about a second later fails the same way.
			before := attempts.Load()
			for deadline := time.Now().Add(10 * time.Second); attempts.Load() < before+1; time.Sleep(10 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("no retry")
				}
			}
			assertNoEvent(t, sim)

			status.Store(http.StatusNotFound)
			assertFailure(t, sim, http.StatusNotFound)

			// Trying again by hand reports it again.
			if err := sim.Connect(t.Context()); err != nil {
				t.Fatal(err)
			}
			assertFailure(t, sim, http.StatusNotFound)
		})
	}
}

func assertFailure(t *testing.T, sim Simulator, status int) {
	t.Helper()
	select {
	case event := <-sim.Events():
		var payload struct {
			Reason     string `json:"reason"`
			Error      string `json:"error"`
			StatusCode int    `json:"statusCode"`
		}
		if err := json.Unmarshal([]byte(event.Payload), &payload); err != nil {
			t.Fatalf("event = %+v: %v", event, err)
		}
		if event.Type != EventConnectFailed || event.Direction != "error" || payload.StatusCode != status || payload.Reason == "" || payload.Error == "" {
			t.Fatalf("event = %+v, want a connect failure with status %d", event, status)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("no connect failure with status %d", status)
	}
}

func assertNoEvent(t *testing.T, sim Simulator) {
	t.Helper()
	select {
	case event := <-sim.Events():
		t.Fatalf("unexpected event %+v", event)
	case <-time.After(300 * time.Millisecond):
	}
}
