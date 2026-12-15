package device

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"vocat/internal/modem"
)

type sequenceOpener struct {
	mu      sync.Mutex
	clients []modem.Client
	opens   int
}

func (o *sequenceOpener) Open(context.Context, modem.Port) (modem.Client, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.opens >= len(o.clients) {
		return nil, errors.New("unexpected extra Open call")
	}
	client := o.clients[o.opens]
	o.opens++
	return client, nil
}

type poisonOnExecuteClient struct {
	poisonAfterError bool
	poisoned         bool
	closed           bool
	err              error
	commands         []string
}

func (c *poisonOnExecuteClient) Execute(_ context.Context, command string) (modem.Response, error) {
	c.commands = append(c.commands, command)
	if c.poisonAfterError {
		c.poisoned = true
	}
	return modem.Response{Command: command}, c.err
}

func (c *poisonOnExecuteClient) ExecutePrompt(_ context.Context, command string, _ []byte) (modem.Response, error) {
	return c.Execute(context.Background(), command)
}

func (c *poisonOnExecuteClient) WaitURC(context.Context, func(string) bool) (string, error) {
	return "", context.Canceled
}

func (c *poisonOnExecuteClient) Close() error {
	c.closed = true
	return nil
}

func (c *poisonOnExecuteClient) Poisoned() bool {
	return c.poisoned
}

type healthyMockClient struct {
	mode     int
	iccid    string
	closed   bool
	commands []string
}

func (c *healthyMockClient) Execute(_ context.Context, command string) (modem.Response, error) {
	c.commands = append(c.commands, command)
	switch command {
	case "ATI":
		return modem.Response{Command: command, Final: "OK", Lines: []string{"Quectel", "EG25", "Revision: EG25GGBR07A08M2G"}}, nil
	case "AT+CPIN?":
		return modem.Response{Command: command, Final: "OK", Lines: []string{"+CPIN: READY"}}, nil
	case "AT+CCID", "AT+QCCID":
		return modem.Response{Command: command, Final: "OK", Lines: []string{"+CCID: " + c.iccid}}, nil
	case "AT+CFUN?":
		if c.mode == 4 {
			return modem.Response{Command: command, Final: "OK", Lines: []string{"+CFUN: 4"}}, nil
		}
		return modem.Response{Command: command, Final: "OK", Lines: []string{"+CFUN: 1"}}, nil
	case "AT+CFUN=4":
		c.mode = 4
		return modem.Response{Command: command, Final: "OK"}, nil
	case "AT+CFUN=1":
		c.mode = 1
		return modem.Response{Command: command, Final: "OK"}, nil
	default:
		return modem.Response{Command: command, Final: "OK"}, nil
	}
}

func (c *healthyMockClient) ExecutePrompt(_ context.Context, command string, _ []byte) (modem.Response, error) {
	return c.Execute(context.Background(), command)
}

func (c *healthyMockClient) WaitURC(context.Context, func(string) bool) (string, error) {
	return "", context.Canceled
}

func (c *healthyMockClient) Close() error {
	c.closed = true
	return nil
}

func newSequenceTestManager(t *testing.T, opener *sequenceOpener) (*Manager, string) {
	t.Helper()
	candidate := modem.Candidate{
		ID:        "usb-test-modem",
		VendorID:  "2c7c",
		ProductID: "0125",
		Product:   "EC25",
		ATPort:    modem.Port{Name: "ttyUSB2", Path: "/dev/ttyUSB2", Role: modem.PortRoleAT},
	}
	manager, err := NewManager(Options{
		Discoverer: staticDiscoverer{candidates: []modem.Candidate{candidate}},
		Opener:     opener,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Stop(context.Background()) })
	return manager, candidate.ID
}

func TestRefreshReopensPoisonedATSession(t *testing.T) {
	stale := &poisonOnExecuteClient{
		poisonAfterError: true,
		err:              modem.ErrSessionClosed,
	}
	fresh := &healthyMockClient{
		mode:  4,
		iccid: "89000000000000000001",
	}
	opener := &sequenceOpener{clients: []modem.Client{stale, fresh}}
	manager, id := newSequenceTestManager(t, opener)

	snapshot, err := manager.Refresh(context.Background(), id)
	if err != nil {
		t.Fatalf("Refresh failed after poisoned session reopen: %v", err)
	}
	if !stale.closed {
		t.Fatalf("expected stale poisoned client to be closed")
	}
	if opener.opens != 2 {
		t.Fatalf("opener.opens = %d, want 2", opener.opens)
	}
	if snapshot.ICCID != fresh.iccid {
		t.Fatalf("snapshot.ICCID = %q, want %q", snapshot.ICCID, fresh.iccid)
	}
}

type rfOffDisconnectClient struct {
	healthyMockClient
	poisoned bool
}

func (c *rfOffDisconnectClient) Execute(ctx context.Context, command string) (modem.Response, error) {
	if command == "AT+CFUN=4" {
		c.poisoned = true
		return modem.Response{Command: command}, modem.ErrSessionClosed
	}
	return c.healthyMockClient.Execute(ctx, command)
}

func (c *rfOffDisconnectClient) Poisoned() bool { return c.poisoned }

func TestRefreshPreservesChangedSIMProtectionFailure(t *testing.T) {
	const previousICCID = "89000000000000000001"
	stale := &rfOffDisconnectClient{healthyMockClient: healthyMockClient{
		mode: 1, iccid: "89000000000000000002",
	}}
	// A new session may not be able to read the ICCID yet. A full retry
	// would skip RF protection and turn the failed CFUN write into success.
	fresh := &healthyMockClient{mode: 1}
	opener := &sequenceOpener{clients: []modem.Client{stale, fresh}}
	manager, id := newSequenceTestManager(t, opener)
	state, err := manager.lookup(id)
	if err != nil {
		t.Fatal(err)
	}
	state.lastICCID = previousICCID

	snapshot, err := manager.Refresh(context.Background(), id)
	if !errors.Is(err, modem.ErrSessionClosed) || !stale.Poisoned() {
		t.Fatalf("expected session loss while disabling RF, got %v", err)
	}
	if opener.opens != 1 || snapshot.ICCID != stale.iccid || state.lastICCID != previousICCID {
		t.Fatalf("unexpected retry or SIM change: opens=%d snapshot=%q last=%q", opener.opens, snapshot.ICCID, state.lastICCID)
	}
}

func TestSetFlightReopensPoisonedATSessionBeforeQuery(t *testing.T) {
	stale := &poisonOnExecuteClient{
		poisonAfterError: true,
		err:              modem.ErrSessionClosed,
	}
	fresh := &healthyMockClient{
		mode:  1,
		iccid: "89000000000000000001",
	}
	opener := &sequenceOpener{clients: []modem.Client{stale, fresh}}
	manager, id := newSequenceTestManager(t, opener)

	result, err := manager.SetFlight(context.Background(), id, true)
	if err != nil {
		t.Fatalf("SetFlight failed after poisoned session reopen: %v", err)
	}
	if !stale.closed {
		t.Fatalf("expected stale poisoned client to be closed")
	}
	if opener.opens != 2 {
		t.Fatalf("opener.opens = %d, want 2", opener.opens)
	}
	if !result.FlightMode || result.CurrentMode != 4 {
		t.Fatalf("SetFlight result = %#v, want FlightMode=true CurrentMode=4", result)
	}
}

func TestRefreshDoesNotReopenNonPoisonedError(t *testing.T) {
	failing := &poisonOnExecuteClient{
		poisonAfterError: false,
		err:              modem.ErrCommandTimeout,
	}
	fresh := &healthyMockClient{mode: 1, iccid: "89000000000000000001"}
	opener := &sequenceOpener{clients: []modem.Client{failing, fresh}}
	manager, id := newSequenceTestManager(t, opener)

	if _, err := manager.Refresh(context.Background(), id); err == nil {
		t.Fatalf("expected Refresh to fail on non-poisoned error")
	}
	if opener.opens != 1 {
		t.Fatalf("opener.opens = %d, want 1 (must not reopen non-poisoned client)", opener.opens)
	}
}

type slowRefreshClient struct {
	healthyMockClient
	delay          time.Duration
	sawCtxCanceled bool
}

func (c *slowRefreshClient) Execute(ctx context.Context, command string) (modem.Response, error) {
	select {
	case <-time.After(c.delay):
	case <-ctx.Done():
		c.sawCtxCanceled = true
		return modem.Response{Command: command}, ctx.Err()
	}
	return c.healthyMockClient.Execute(ctx, command)
}

func TestRefreshAfterProfileSwitchUsesLongTimeout(t *testing.T) {
	// Total refresh takes > 2*CommandTimeout (10+ commands * 12ms > 80ms) while each
	// individual command stays well below CommandTimeout (40ms) and total stays under
	// LongTimeout (500ms). With the old 2*CommandTimeout budget, mid-refresh commands
	// hit context deadline exceeded.
	client := &slowRefreshClient{
		healthyMockClient: healthyMockClient{mode: 4, iccid: "89000000000000000001"},
		delay:             12 * time.Millisecond,
	}
	candidate := modem.Candidate{
		ID:        "usb-test-modem",
		VendorID:  "2c7c",
		ProductID: "0125",
		Product:   "EC25",
		ATPort:    modem.Port{Name: "ttyUSB2", Path: "/dev/ttyUSB2", Role: modem.PortRoleAT},
	}
	manager, err := NewManager(Options{
		Discoverer:     staticDiscoverer{candidates: []modem.Candidate{candidate}},
		Opener:         &sequenceOpener{clients: []modem.Client{client}},
		CommandTimeout: 40 * time.Millisecond,
		LongTimeout:    500 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Stop(context.Background()) })

	if err := manager.refreshAfterProfileSwitchContext(context.Background(), candidate.ID); err != nil {
		t.Fatalf("refreshAfterProfileSwitchContext failed: %v", err)
	}
	if client.sawCtxCanceled {
		t.Fatalf("expected refreshAfterProfileSwitchContext to complete within LongTimeout without cancelling mid-refresh AT commands")
	}
}
