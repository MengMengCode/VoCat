package device

import (
	"context"
	"errors"
	"strings"
	"testing"

	"vocat/internal/modem"
)

type checkedDisabledATLink struct {
	fakeATHostLink
	verifyErr error
	checks    int
}

func (link *checkedDisabledATLink) EnsureDisabled(context.Context, string) error {
	link.checks++
	return link.verifyErr
}

func newEC20DisableTestManager(t *testing.T, client modem.Client, link *checkedDisabledATLink) (*Manager, string) {
	t.Helper()
	manager, id := newStartedATDataTestManager(t, client, link)
	manager.mu.Lock()
	manager.devices[id].candidate.VendorID = "2c7c"
	manager.devices[id].candidate.ProductID = "0125"
	manager.mu.Unlock()
	return manager, id
}

func TestEC20DisablePreservesVerifiedLastEPSBearer(t *testing.T) {
	client := &transcriptClient{steps: []clientStep{
		{command: "AT+CGACT?", response: okResponse("+CGACT: 1,1", "+CGACT: 2,0", "+CGACT: 3,0")},
		{command: "AT+CEREG?", response: okResponse("+CEREG: 5", "+CEREG: 1,5")},
	}}
	link := &checkedDisabledATLink{}
	manager, id := newEC20DisableTestManager(t, client, link)
	result, err := manager.SetNetwork(context.Background(), id, NetworkRequest{Backend: "at", Enabled: false})
	if err != nil || result.Enabled || !strings.Contains(result.Detail, "retained") {
		t.Fatalf("disable = %+v, %v; want disabled host data with retained default bearer", result, err)
	}
	if link.checks != 1 {
		t.Fatalf("host checks = %d, want 1", link.checks)
	}
	client.assertDone(t)
}

func TestEC20DisableAlreadyInactiveIsIdempotent(t *testing.T) {
	client := &transcriptClient{steps: []clientStep{
		{command: "AT+CGACT?", response: okResponse("+CGACT: 1,0", "+CGACT: 2,0")},
	}}
	manager, id := newEC20DisableTestManager(t, client, &checkedDisabledATLink{})
	result, err := manager.SetNetwork(context.Background(), id, NetworkRequest{Backend: "at", Enabled: false})
	if err != nil || result.Enabled {
		t.Fatalf("disable = %+v, %v", result, err)
	}
	client.assertDone(t)
}

func TestEC20DisableDoesNotIgnoreUncertainState(t *testing.T) {
	queryFailure := errors.New("PDP query failed")
	registrationFailure := errors.New("EPS query failed")
	hostFailure := errors.New("host has a data route")
	for _, tc := range []struct {
		name    string
		steps   []clientStep
		hostErr error
	}{
		{name: "host path present", hostErr: hostFailure},
		{name: "PDP query failure", steps: []clientStep{{command: "AT+CGACT?", err: queryFailure}}},
		{name: "malformed PDP state", steps: []clientStep{{command: "AT+CGACT?", response: okResponse("+CGACT: broken")}}},
		{name: "missing target CID", steps: []clientStep{{command: "AT+CGACT?", response: okResponse("+CGACT: 2,0")}}},
		{name: "duplicate CID", steps: []clientStep{{command: "AT+CGACT?", response: okResponse("+CGACT: 1,1", "+CGACT: 1,0")}}},
		{name: "invalid PDP state", steps: []clientStep{{command: "AT+CGACT?", response: okResponse("+CGACT: 1,2")}}},
		{name: "EPS query failure", steps: []clientStep{
			{command: "AT+CGACT?", response: okResponse("+CGACT: 1,1")},
			{command: "AT+CEREG?", err: registrationFailure},
		}},
		{name: "malformed EPS state", steps: []clientStep{
			{command: "AT+CGACT?", response: okResponse("+CGACT: 1,1")},
			{command: "AT+CEREG?", response: okResponse("+CEREG: broken")},
		}},
		{name: "additional active bearer error", steps: []clientStep{
			{command: "AT+CGACT?", response: okResponse("+CGACT: 1,1", "+CGACT: 2,1")},
			{command: "AT+CGACT=0,1", err: &modem.CommandError{Command: "AT+CGACT=0,1", Final: "ERROR"}},
		}},
		{name: "not EPS registered", steps: []clientStep{
			{command: "AT+CGACT?", response: okResponse("+CGACT: 1,1")},
			{command: "AT+CEREG?", response: okResponse("+CEREG: 0,0")},
			{command: "AT+CGACT=0,1", err: &modem.CommandError{Command: "AT+CGACT=0,1", Final: "ERROR"}},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &transcriptClient{steps: tc.steps}
			manager, id := newEC20DisableTestManager(t, client, &checkedDisabledATLink{verifyErr: tc.hostErr})
			if _, err := manager.SetNetwork(context.Background(), id, NetworkRequest{Backend: "at", Enabled: false}); err == nil {
				t.Fatal("disable succeeded with an unverified host/modem state or a real command error")
			}
			client.assertDone(t)
		})
	}
}

func TestEC20OwnedSessionStillSurfacesOrdinaryDeactivateFailure(t *testing.T) {
	client := &transcriptClient{steps: []clientStep{
		{command: "AT+CGACT?", response: okResponse("+CGACT: 1,1", "+CGACT: 2,1")},
		{command: "AT+CGACT=0,1", err: &modem.CommandError{Command: "AT+CGACT=0,1", Final: "ERROR"}},
	}}
	link := &checkedDisabledATLink{}
	manager, id := newEC20DisableTestManager(t, client, link)
	state, err := manager.lookup(id)
	if err != nil {
		t.Fatal(err)
	}
	session := &fakeATHostSession{}
	state.dataMu.Lock()
	state.atHostSession = session
	state.dataMu.Unlock()
	if _, err := manager.SetNetwork(context.Background(), id, NetworkRequest{Backend: "at", Enabled: false}); err == nil {
		t.Fatal("owned session deactivate error was ignored")
	}
	if !session.isClosed() || link.checks != 1 {
		t.Fatalf("owned session closed=%v; bypass checks=%d", session.isClosed(), link.checks)
	}
	client.assertDone(t)
}

func TestEC20DisableThenEnableWithRetainedBearer(t *testing.T) {
	for _, tc := range []struct {
		name, requestAPN string
		leaseError       error
		wantSuccess      bool
	}{
		{name: "matching profile", requestAPN: "internet", wantSuccess: true},
		{name: "automatic APN", wantSuccess: true},
		{name: "changed APN", requestAPN: "another-apn"},
		{name: "host lease fails", requestAPN: "internet", leaseError: errors.New("DHCP failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &transcriptClient{steps: []clientStep{
				{command: "AT+CGACT?", response: okResponse("+CGACT: 1,1")},
				{command: "AT+CEREG?", response: okResponse("+CEREG: 0,5")},
				{command: "AT+CGACT?", response: okResponse("+CGACT: 1,1")},
				{command: "AT+CEREG?", response: okResponse("+CEREG: 0,5")},
				{command: "AT+CGDCONT?", response: okResponse(`+CGDCONT: 1,"IP","internet","0.0.0.0",0,0`)},
			}}
			link := &checkedDisabledATLink{}
			link.err = tc.leaseError
			manager, id := newEC20DisableTestManager(t, client, link)
			ctx := context.Background()
			if disabled, err := manager.SetNetwork(ctx, id, NetworkRequest{Backend: "at"}); err != nil || disabled.Enabled {
				t.Fatalf("disable = %+v, %v", disabled, err)
			}
			result, err := manager.SetNetwork(ctx, id, NetworkRequest{Backend: "at", Enabled: true, APN: tc.requestAPN})
			if (err == nil) != tc.wantSuccess || result.Enabled != tc.wantSuccess {
				t.Fatalf("enable = %+v, %v", result, err)
			}
			if tc.leaseError != nil && !errors.Is(err, tc.leaseError) {
				t.Fatalf("enable returned %v, want host lease error", err)
			}
			if started := len(link.startedInterfaces()); (started == 1) != (tc.wantSuccess || tc.leaseError != nil) {
				t.Fatalf("host lease attempts = %d", started)
			}
			client.assertDone(t)
		})
	}
}

func TestEC20ReusesKnownAuthenticatedBearer(t *testing.T) {
	client := &transcriptClient{steps: []clientStep{
		{command: "AT+CGACT?", response: okResponse("+CGACT: 1,0")},
		{command: `AT+CGDCONT=1,"IP","internet"`, response: okResponse()},
		{command: `AT+CGAUTH=1,1,"subscriber","sample-password"`, response: okResponse()},
		{command: "AT+CGATT=1", response: okResponse()},
		{command: "AT+CGACT=1,1", response: okResponse()},
		{command: "AT+CGACT?", response: okResponse("+CGACT: 1,1")},
		{command: "AT+CEREG?", response: okResponse("+CEREG: 0,5")},
		{command: "AT+CGACT?", response: okResponse("+CGACT: 1,1")},
		{command: "AT+CEREG?", response: okResponse("+CEREG: 0,5")},
		{command: "AT+CGDCONT?", response: okResponse(`+CGDCONT: 1,"IP","internet"`)},
		{command: "AT+CGACT?", response: okResponse("+CGACT: 1,1")},
		{command: "AT+CEREG?", response: okResponse("+CEREG: 0,5")},
	}}
	link := &checkedDisabledATLink{}
	manager, id := newEC20DisableTestManager(t, client, link)
	ctx := context.Background()
	req := NetworkRequest{Backend: "at", Enabled: true, APN: "internet", Authentication: "PAP", Username: "subscriber", Password: "sample-password"}
	if _, err := manager.SetNetwork(ctx, id, req); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.SetNetwork(ctx, id, NetworkRequest{Backend: "at"}); err != nil {
		t.Fatal(err)
	}
	if result, err := manager.SetNetwork(ctx, id, req); err != nil || !result.Enabled {
		t.Fatalf("re-enable = %+v, %v", result, err)
	}
	req.Password = "different-password"
	if _, err := manager.SetNetwork(ctx, id, req); err == nil {
		t.Fatal("reused bearer with changed credentials")
	}
	client.assertDone(t)
}

func TestEC20DisableWithAbsentHostInterfaceFallsBackToModem(t *testing.T) {
	client := &transcriptClient{steps: []clientStep{
		{command: "AT+CGACT=0,1", response: okResponse()},
	}}
	manager, id := newEC20DisableTestManager(t, client, &checkedDisabledATLink{verifyErr: errATHostInterfaceAbsent})
	if _, err := manager.SetNetwork(context.Background(), id, NetworkRequest{Backend: "at"}); err != nil {
		t.Fatal(err)
	}
	client.assertDone(t)
}
