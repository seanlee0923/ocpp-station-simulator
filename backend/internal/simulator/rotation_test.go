package simulator

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/seanlee0923/ocpp/csms"
	"github.com/seanlee0923/ocpp/station"
	"github.com/seanlee0923/ocpp/v16"
)

type login struct {
	session  *csms.Session
	password string
}

func startRotationCSMS(t *testing.T) (string, <-chan login) {
	t.Helper()
	logins := make(chan login, 10)
	passwords := make(chan string, 10)
	server, err := csms.New(csms.Config{
		OnConnect: func(session *csms.Session) { logins <- login{session, <-passwords} },
		OnDuplicateSession: func(context.Context, csms.DuplicateSessionAttempt) (csms.DuplicateSessionDecision, error) {
			return csms.ReplaceExistingSession, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, password, _ := r.BasicAuth()
		passwords <- password
		server.ServeHTTP(w, r)
	}))
	t.Cleanup(httpServer.Close)
	return "ws" + strings.TrimPrefix(httpServer.URL, "http"), logins
}

func awaitLogin(t *testing.T, logins <-chan login, stage string) login {
	t.Helper()
	select {
	case l := <-logins:
		return l
	case <-time.After(5 * time.Second):
		t.Fatalf("%s: station did not connect", stage)
		return login{}
	}
}

func changePassword(t *testing.T, session *csms.Session, password string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	confirmation, err := csms.Call[v16.ChangeConfigurationRequest, v16.ChangeConfigurationConfirmation](
		ctx, session, v16.ChangeConfigurationRequest{Key: "AuthorizationKey", Value: password})
	if err != nil || confirmation.Status != v16.ChangeConfigurationConfirmationStatusAccepted {
		t.Fatalf("ChangeConfiguration: %v %v", confirmation.Status, err)
	}
}

// A new AuthorizationKey must be acknowledged, then used to reconnect, and it
// must still apply after the operator disconnects and connects again.
func TestPasswordRotationAnswersReconnectsAndPersists(t *testing.T) {
	url, logins := startRotationCSMS(t)
	sim, err := New(StationConfig{Identity: "CP1", CSMSURL: url, Version: "1.6", BasicAuthUser: "CP1", BasicAuthPass: "old"})
	if err != nil {
		t.Fatal(err)
	}
	if err := sim.Connect(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer sim.Disconnect()

	first := awaitLogin(t, logins, "first connect")
	if first.password != "old" {
		t.Fatalf("password = %q", first.password)
	}
	changePassword(t, first.session, "new")
	second := awaitLogin(t, logins, "after rotation")
	if second.password != "new" {
		t.Fatalf("password after rotation = %q", second.password)
	}

	sim.Disconnect()
	awaitState(t, sim, station.Disconnected, "disconnect")
	if err := sim.Connect(t.Context()); err != nil {
		t.Fatal(err)
	}
	third := awaitLogin(t, logins, "reconnect")
	if third.password != "new" {
		t.Fatalf("password after reconnect = %q", third.password)
	}
	changePassword(t, third.session, "newer") // handlers are still there
	if fourth := awaitLogin(t, logins, "second rotation"); fourth.password != "newer" {
		t.Fatalf("password = %q", fourth.password)
	}
}

// Connect immediately followed by Disconnect must leave the station off.
func TestImmediateDisconnectIsNotLost(t *testing.T) {
	url, logins := startRotationCSMS(t)
	go func() {
		for range logins {
		}
	}()
	sim, err := New(StationConfig{Identity: "CP1", CSMSURL: url, Version: "1.6"})
	if err != nil {
		t.Fatal(err)
	}
	for range 30 {
		if err := sim.Connect(t.Context()); err != nil {
			t.Fatal(err)
		}
		sim.Disconnect()
	}
	time.Sleep(300 * time.Millisecond)
	if state := sim.State(); state != station.Disconnected {
		t.Fatalf("state = %v, want disconnected", state)
	}
}
