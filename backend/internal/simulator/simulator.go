// Package simulator wraps github.com/seanlee0923/ocpp's station.Station with
// a version-agnostic interface, so the REST/WS layer never has to know
// whether it's driving an OCPP 1.6, 2.0.1, or 2.1 virtual charge point.
package simulator

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/seanlee0923/ocpp/station"
)

// StationConfig is what the operator supplies when creating a virtual
// charge point, independent of OCPP version.
type StationConfig struct {
	Identity      string
	CSMSURL       string
	Version       string // "1.6", "2.0.1", or "2.1"
	BasicAuthUser string
	BasicAuthPass string
	// InsecureSkipTLSVerify disables server certificate verification on a
	// wss:// connection. Default false (verified TLS) — this exists only
	// for pointing a wss:// test CSMS with a self-signed/internal-CA
	// certificate during local testing; never enable it against a
	// production CSMS.
	InsecureSkipTLSVerify bool
	// HeartbeatInterval is the automatic OCPP Heartbeat period in seconds.
	// Zero disables the loop.
	HeartbeatInterval int
	// PingInterval is the WebSocket-level ping period in seconds. Zero
	// disables it. This is a different layer from HeartbeatInterval: a CSMS
	// that closes connections it considers silent ("websocket ping
	// timeout") counts ping frames, not OCPP Heartbeat messages, so a
	// Heartbeat alone will not keep such a connection alive. OCPP 1.6-J
	// exposes the CSMS's expectation as the WebSocketPingInterval
	// configuration key — see persistPingInterval for how a CSMS-supplied
	// value reaches this field.
	PingInterval int
}

// disconnectEvent records why the link dropped. station.Station reports the
// cause to OnDisconnect and it used to be discarded, which left the event
// log unable to distinguish our own PongTimeout from an i/o timeout from a
// CSMS-initiated close — the one detail needed to tell whose side a
// recurring disconnect is on. A stop the operator asked for carries no
// reason, and a deliberate reconnect carries one without being an error.
func disconnectEvent(err error) Event {
	event := Event{Type: EventDisconnected}
	if err == nil || errors.Is(err, station.ErrStopped) || errors.Is(err, context.Canceled) {
		return event
	}
	if !errors.Is(err, station.ErrReconnectRequested) {
		event.Direction = "error"
	}
	if payload, marshalErr := json.Marshal(map[string]string{"error": err.Error()}); marshalErr == nil {
		event.Payload = string(payload)
	}
	return event
}

// pingSettings converts a ping period in seconds into the station.Config
// pair. station.New rejects a PongTimeout at or below PingInterval (the
// deadline would expire before the first ping could be answered), so the
// timeout is derived rather than configured: 3x leaves room for two missed
// pongs before the link is declared dead.
func pingSettings(seconds int) (pingInterval, pongTimeout time.Duration) {
	if seconds <= 0 {
		// Negative disables; zero would mean station's default keepalive.
		return -1, -1
	}
	interval := time.Duration(seconds) * time.Second
	return interval, 3 * interval
}

// EventType is the kind of thing that just happened to a Simulator. It
// doubles as the value stored in db.StationEvent.EventType.
type EventType string

const (
	EventConnected           EventType = "connected"
	EventDisconnected        EventType = "disconnected"
	EventConnectFailed       EventType = "connect_failed"
	EventMessageSent         EventType = "message_sent"
	EventMessageReceived     EventType = "message_received"
	EventRemoteCommandCalled EventType = "remote_command_received"
)

// Event is everything observable a Simulator produces: connection
// transitions, every OCPP frame sent/received, and CSMS-initiated remote
// commands. It is the single feed that backs both the live WebSocket push
// and (via an async writer elsewhere) the persisted message/audit log.
type Event struct {
	Type      EventType
	Action    string
	Direction string // "sent" | "received" | "error" | ""
	Payload   string // always valid JSON, or empty — never a bare error string
	Timestamp time.Time
}

// eventBus is embedded by each version adapter so Connect/Disconnect/Call
// wiring can emit without every adapter reimplementing channel plumbing.
// The channel is generously buffered and emit never blocks: a slow consumer
// must not be able to stall the OCPP read/write loop it's observing.
type eventBus struct {
	events chan Event
	// failure is the connect failure last reported. The station retries
	// with a delay of at most 30s, so reporting each attempt would fill the
	// event log while nothing changes.
	failure *lastFailure
}

type lastFailure struct {
	mu    sync.Mutex
	cause string
}

// changed records cause and reports whether it differs from the last one.
func (f *lastFailure) changed(cause string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.cause == cause {
		return false
	}
	f.cause = cause
	return true
}

const eventBufferSize = 256

func newEventBus() eventBus {
	return eventBus{events: make(chan Event, eventBufferSize), failure: &lastFailure{}}
}

func (b *eventBus) Events() <-chan Event { return b.events }

func (b *eventBus) emit(event Event) {
	if event.Timestamp.IsZero() {
		event.Timestamp = time.Now()
	}
	select {
	case b.events <- event:
	default:
		// Consumer (WS hub / DB writer) is behind; drop rather than block
		// the OCPP connection that produced this event.
	}
}

// forgetConnectFailure makes the next failure be reported even if it is the
// same as the last one.
func (b *eventBus) forgetConnectFailure() { b.failure.changed("") }

func (b *eventBus) emitConnected() {
	b.forgetConnectFailure()
	b.emit(Event{Type: EventConnected})
}

func (b *eventBus) emitConnectFailure(err error) {
	status, reason := connectFailureReason(err)
	// Not the error text: a network error names a new local port every time.
	if !b.failure.changed(fmt.Sprintf("%d %s", status, reason)) {
		return
	}
	details := map[string]any{"reason": reason, "error": err.Error()}
	if status != 0 {
		details["statusCode"] = status
	}
	event := Event{Type: EventConnectFailed, Direction: "error"}
	if payload, marshalErr := json.Marshal(details); marshalErr == nil {
		event.Payload = string(payload)
	}
	b.emit(event)
}

// connectFailureReason says in the operator's terms why connecting failed,
// with the HTTP status if the CSMS answered with one.
func connectFailureReason(err error) (status int, reason string) {
	var refused *station.HandshakeError
	if errors.As(err, &refused) {
		switch refused.StatusCode {
		case http.StatusUnauthorized:
			return refused.StatusCode, "인증 실패: Basic Auth 사용자와 비밀번호를 확인하세요"
		case http.StatusForbidden:
			return refused.StatusCode, "CSMS가 접속을 거부했습니다"
		case http.StatusNotFound:
			return refused.StatusCode, "주소를 찾을 수 없습니다: CSMS URL과 충전기 ID를 확인하세요"
		case http.StatusConflict:
			return refused.StatusCode, "같은 ID의 충전기가 이미 접속해 있습니다"
		case http.StatusTooManyRequests:
			return refused.StatusCode, "접속 시도가 너무 잦아 CSMS가 제한했습니다"
		default:
			return refused.StatusCode, "CSMS가 WebSocket 접속을 받지 않았습니다"
		}
	}
	var unverified *tls.CertificateVerificationError
	if errors.As(err, &unverified) {
		return 0, "CSMS의 TLS 인증서를 검증할 수 없습니다"
	}
	return 0, "CSMS에 연결할 수 없습니다"
}

func (b *eventBus) emitMessage(eventType EventType, action, direction string, payload any) {
	raw, err := json.Marshal(payload)
	if err != nil {
		raw = []byte(`{}`)
	}
	b.emit(Event{Type: eventType, Action: action, Direction: direction, Payload: string(raw)})
}

func (b *eventBus) emitRemoteCommand(action string, payload any) {
	b.emitMessage(EventRemoteCommandCalled, action, "received", payload)
}

// Simulator is the version-agnostic surface the API layer drives. Each
// method mirrors one OCPP action; StartTransaction/StopTransaction hide the
// version-specific detail that OCPP 1.6 has the CSMS allocate the
// transaction ID while 2.0.1/2.1 have the charging station allocate it —
// callers always just get a TransactionID string back from StartTransaction.
type Simulator interface {
	Connect(ctx context.Context) error
	Disconnect()
	State() station.ConnectionState

	SendBootNotification(ctx context.Context, fields BootFields) (BootResult, error)
	SendAuthorize(ctx context.Context, idTag string) (AuthorizeResult, error)
	SendHeartbeat(ctx context.Context) error
	StartTransaction(ctx context.Context, req StartTxRequest) (StartTxResult, error)
	SendMeterValues(ctx context.Context, req MeterValuesRequest) error
	StopTransaction(ctx context.Context, req StopTxRequest) error
	SendStatusNotification(ctx context.Context, req StatusRequest) error
	// SendFirmwareStatusNotification and SendDiagnosticsStatusNotification
	// are the operator-driven follow-up to a CSMS-initiated UpdateFirmware /
	// GetDiagnostics (1.6) or GetLog (2.0.1/2.1) request — see the
	// handleUpdateFirmware/handleGetDiagnostics/handleGetLog handlers in
	// each version adapter, which auto-accept the request itself and just
	// emit an event; the operator then picks whichever status to report
	// next from the UI, same "no automatic progression" philosophy as
	// MeterValues.
	SendFirmwareStatusNotification(ctx context.Context, status string) error
	SendDiagnosticsStatusNotification(ctx context.Context, status string) error

	// RegisterDataTransferResponse/UnregisterDataTransferResponse manage the
	// canned responses the generic inbound DataTransfer handler consults
	// (see dataTransferMatcher). SendDataTransfer is the outbound direction
	// — the simulator initiating a DataTransfer to the CSMS.
	RegisterDataTransferResponse(vendorID, messageID, status, data string)
	UnregisterDataTransferResponse(vendorID, messageID string)
	SendDataTransfer(ctx context.Context, vendorID, messageID, data string) (DataTransferResult, error)

	// GetConfigValues snapshots every key/value the CSMS has set so far via
	// ChangeConfiguration (1.6) or SetVariables (2.0.1/2.1) — see
	// configStore. Purely CSMS-driven; there is no operator-facing setter.
	GetConfigValues() map[string]string

	// SetPingInterval changes the WebSocket ping period used from the next
	// Connect onwards. It deliberately does not disturb the live
	// connection: station.Config is immutable once built, so applying it
	// now would force a reconnect, and the CSMS that asked for the change
	// re-sends WebSocketPingInterval on every fresh connection — the two
	// would chase each other forever.
	SetPingInterval(seconds int)

	Events() <-chan Event
}

type BootFields struct {
	VendorName      string `json:"vendorName"`
	Model           string `json:"model"`
	SerialNumber    string `json:"serialNumber"`
	FirmwareVersion string `json:"firmwareVersion"`
}

type BootResult struct {
	Status      string `json:"status"`
	CurrentTime string `json:"currentTime"`
	Interval    int    `json:"interval"`
}

type AuthorizeResult struct {
	Status string `json:"status"`
}

type StartTxRequest struct {
	ConnectorID int    `json:"connectorId"` // OCPP 1.6
	EVSEID      int    `json:"evseId"`      // OCPP 2.0.1 / 2.1
	IDTag       string `json:"idTag"`
	MeterStart  int    `json:"meterStart"` // Wh; OCPP 1.6 only
	Timestamp   string `json:"timestamp"`
}

type StartTxResult struct {
	TransactionID string `json:"transactionId"`
}

type StopTxRequest struct {
	TransactionID string `json:"transactionId"`
	MeterStop     int    `json:"meterStop"` // Wh; OCPP 1.6 only
	Reason        string `json:"reason"`
	Timestamp     string `json:"timestamp"`
}

type MeterValuesRequest struct {
	TransactionID string        `json:"transactionId"` // optional; OCPP 1.6 only
	ConnectorID   int           `json:"connectorId"`   // OCPP 1.6
	EVSEID        int           `json:"evseId"`        // OCPP 2.0.1 / 2.1
	Samples       []MeterSample `json:"samples"`
	Timestamp     string        `json:"timestamp"`
}

type MeterSample struct {
	Measurand string `json:"measurand"` // e.g. "Energy.Active.Import.Register", "Power.Active.Import", "SoC"
	Value     string `json:"value"`     // decimal value as text; adapters parse to float64 where the version needs it
	Unit      string `json:"unit,omitempty"`
}

type StatusRequest struct {
	ConnectorID int    `json:"connectorId"` // OCPP 1.6 and 2.0.1/2.1 connector
	EVSEID      int    `json:"evseId"`      // OCPP 2.0.1 / 2.1 only
	Status      string `json:"status"`
	ErrorCode   string `json:"errorCode,omitempty"` // OCPP 1.6 only
	Info        string `json:"info,omitempty"`      // OCPP 1.6 only
	Timestamp   string `json:"timestamp"`
}

// requestTimestamp uses the caller-supplied time when present and otherwise
// defaults to the send time. OCPP timestamps are always emitted in UTC.
func requestTimestamp(timestamp string) string {
	if timestamp == "" {
		return time.Now().UTC().Format(time.RFC3339)
	}
	return timestamp
}

// New constructs the Simulator implementation matching cfg.Version.
func New(cfg StationConfig) (Simulator, error) {
	switch cfg.Version {
	case "1.6":
		return newV16Simulator(cfg)
	case "2.0.1":
		return newV201Simulator(cfg)
	case "2.1":
		return newV21Simulator(cfg)
	default:
		return nil, unsupportedVersionError(cfg.Version)
	}
}

func basicAuth(cfg StationConfig) *station.BasicCredentials {
	if cfg.BasicAuthUser == "" {
		return nil
	}
	return &station.BasicCredentials{Username: cfg.BasicAuthUser, Password: cfg.BasicAuthPass}
}

// tlsConfig returns nil (standard verified TLS, or plain ws:// if the URL
// isn't wss://) unless the operator explicitly opted out of verification
// for a test CSMS.
func tlsConfig(cfg StationConfig) *tls.Config {
	if !cfg.InsecureSkipTLSVerify {
		return nil
	}
	return &tls.Config{InsecureSkipVerify: true} //nolint:gosec // explicit opt-in, test CSMS only — see StationConfig doc comment
}
