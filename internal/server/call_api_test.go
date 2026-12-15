package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"vocat/internal/device"
	"vocat/internal/modem"
	"vocat/internal/store"
	"vocat/internal/vowifi"
)

func TestParseCLCC(t *testing.T) {
	calls := parseCLCC(modem.Response{Lines: []string{
		`+CLCC: 1,1,4,0,0,"+447700900000",145`,
		`+clcc: 2,0,0,0,0,"12345",129`,
		`+CLCC: 3,1,4,invalid,0,"12345",129`,
	}})
	if len(calls) != 2 || calls[0]["number"] != "+447700900000" || calls[1]["state"] != 0 {
		t.Fatalf("parseCLCC = %#v", calls)
	}
}

func TestCallAPIRejectsDialBeforeSelectingTransport(t *testing.T) {
	server := &Server{} // no initialized modem or VoWiFi runtime is needed
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/api/devices/dev1/calls/dial",
		strings.NewReader(`{"number":"+447700900123","duration_seconds":5}`))
	server.handleCallAction(recorder, request, store.Device{ID: "dev1"}, "", "dial")
	if recorder.Code != http.StatusForbidden || !strings.Contains(recorder.Body.String(), "outbound_voice_disabled") {
		t.Fatalf("dial HTTP %d: %s", recorder.Code, recorder.Body)
	}
}

type manualCellularCallTestController struct {
	fakeDeviceController
	apply func(context.Context, string, int, bool) error
}

func (controller manualCellularCallTestController) ApplyManualCellularCallAction(ctx context.Context, physicalID string, index int, answer bool) error {
	return controller.apply(ctx, physicalID, index, answer)
}

func TestWebCellularManualCallUsesGuardedIndex(t *testing.T) {
	for _, tc := range []struct {
		action        string
		body          string
		index         int
		answer        bool
		useController bool
		err           error
		status        int
	}{
		{action: "answer", body: `{"call_id":"2"}`, index: 2, answer: true, useController: true, status: http.StatusAccepted},
		{action: "hangup", body: `{"call_id":"6"}`, index: 6, useController: true, err: device.ErrCellularCallNotMatched, status: http.StatusConflict},
		{action: "hangup", body: `{"call_id":"not-an-index"}`, status: http.StatusBadRequest},
	} {
		t.Run(tc.action+tc.body, func(t *testing.T) {
			calls := 0
			controller := manualCellularCallTestController{
				fakeDeviceController: fakeDeviceController{atHandler: func(command string) (modem.Response, error) {
					t.Fatalf("unguarded AT command %q", command)
					return modem.Response{}, nil
				}},
				apply: func(_ context.Context, physicalID string, index int, answer bool) error {
					calls++
					if physicalID != "physical" || index != tc.index || answer != tc.answer {
						t.Fatalf("guarded call got device %q, index %d, answer %t", physicalID, index, answer)
					}
					return tc.err
				},
			}
			server := &Server{devices: controller, maxRequestBodyBytes: 1024}
			request := httptest.NewRequest(http.MethodPost, "/api/devices/dev1/calls/"+tc.action, strings.NewReader(tc.body))
			recorder := httptest.NewRecorder()
			server.handleCallAction(recorder, request, store.Device{ID: "dev1"}, "physical", tc.action)
			if recorder.Code != tc.status || (calls == 1) != tc.useController {
				t.Fatalf("HTTP status %d, guarded calls %d, response %s", recorder.Code, calls, recorder.Body)
			}
		})
	}
}

func TestValidDialNumber(t *testing.T) {
	for _, value := range []string{"+447700900000", "12345", "*100#"} {
		if !validDialNumber(value) {
			t.Errorf("validDialNumber(%q) = false", value)
		}
	}
	for _, value := range []string{"", "+", "12;ATH", "12 34", "abc"} {
		if validDialNumber(value) {
			t.Errorf("validDialNumber(%q) = true", value)
		}
	}
}

func TestCallTransportRequiresIMSReady(t *testing.T) {
	controller := &fakeVoWiFiController{state: vowifi.State{Enabled: true}}
	server := &Server{vowifi: controller}
	if got := server.callTransport("ec20"); got != "cellular" {
		t.Fatalf("callTransport before IMS registration = %q, want cellular", got)
	}
	controller.state.IMSReady = true
	if got := server.callTransport("ec20"); got != "vowifi" {
		t.Fatalf("callTransport with IMS ready = %q, want vowifi", got)
	}
}

func TestResolveVoWiFiCallIDIgnoresTerminalCalls(t *testing.T) {
	controller := &fakeCallController{calls: []vowifi.Call{
		{ID: "failed", State: "failed"},
		{ID: "active", State: "active"},
	}}
	got, err := resolveVoWiFiCallID(controller, "ec20", "", "")
	if err != nil || got != "active" {
		t.Fatalf("resolveVoWiFiCallID() = %q, %v; want active", got, err)
	}
}

type fakeCallController struct {
	calls []vowifi.Call
}

func (controller *fakeCallController) Calls(string) ([]vowifi.Call, error) {
	return controller.calls, nil
}

func (*fakeCallController) DialCall(context.Context, string, string) (vowifi.Call, error) {
	return vowifi.Call{}, nil
}

func (*fakeCallController) AnswerCall(context.Context, string, string) (vowifi.Call, error) {
	return vowifi.Call{}, nil
}

func (*fakeCallController) HangupCall(context.Context, string, string) error { return nil }
