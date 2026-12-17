package device

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"vocat/internal/modem"
)

var apnPattern = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9._-]{0,98}[A-Za-z0-9])?$`)

// qmiDataSession is deliberately independent from the QMI library types so
// the manager can be tested and built on non-Linux hosts. A live session owns
// its WDS client ID and must remain open for as long as the packet call exists.
type qmiDataSession interface {
	Start(context.Context, string, string, string, uint8, uint8) (uint32, error)
	Stop(context.Context, uint32) error
	StopAny(context.Context, bool) error
	Connected(context.Context) (bool, error)
	RawIP(context.Context) (bool, error)
	SetRawIP(context.Context) error
	RuntimeIPv4(context.Context) (qmiIPv4Settings, error)
	Close() error
}

// atHostDataSession is a live host-side lease for the AT data backend. The
// session owns its DHCP process and the protected policy routing generation;
// Close must tear down every host path it created.
type atHostDataSession interface {
	Status(context.Context) (bool, string, error)
	Close(context.Context) error
}

type atHostDataDisabledChecker interface {
	EnsureDisabled(context.Context, string) error
}

var errATHostInterfaceAbsent = errors.New("AT host data interface is absent")

type atBearerConfiguration struct {
	apn  string
	auth atBearerAuth
}

// atBearerAuth is the PDP authentication a retained AT bearer was activated
// with. It stays in process memory only and is compared field by field, so a
// later enable can tell whether the bearer must be reconfigured.
type atBearerAuth struct {
	method   string
	username string
	password string
}

// atHostDataLink starts a host-side lease on a cellular network interface.
// Linux runs a foreground busybox udhcpc with protected routing; other
// platforms return ErrDataBackendUnavailable. If startup cleanup fails, Start
// returns the remaining session with its error so the caller retains ownership
// and can retry cleanup before allowing another backend to use the interface.
type atHostDataLink interface {
	Start(ctx context.Context, networkInterface string) (atHostDataSession, error)
}

// atDataPDPContextID is the single PDP context the AT data backend manages.
// Modems such as the ZXIC platform auto-activate their default PDN on context 1,
// so the enable flow deactivates it before reconfiguring.
const atDataPDPContextID = 1

// Data-path AT timeouts follow vendor FAQ budgets (observed on the ZXIC
// ZXIC platform manual): attach may retry for ~75s, activation for ~150s.
const (
	atDataAttachTimeout   = 90 * time.Second
	atDataActivateTimeout = 150 * time.Second
	atDataCleanupTimeout  = 20 * time.Second
)

// qmiDataEventSource is an optional capability implemented by native QMI
// sessions. The event channel only carries a wake-up signal; the caller must
// query NetworkStatus before deciding whether recovery is required.
type qmiDataEventSource interface {
	RegisterPacketStatusEvents(context.Context) error
	PacketStatusEvents() <-chan struct{}
}

// DeviceLifecycleEvent reports a physical modem discovery transition. It is
// intentionally separate from packet-service events: a disappearance ends a
// data-session lifecycle immediately and must not be treated as a recoverable
// network probe failure.
type DeviceLifecycleEvent struct {
	ID      string
	Present bool
}

// SubscribeDeviceLifecycleEvents subscribes to hotplug/discovery transitions.
// Subscribers receive a best-effort wake-up and should re-read the current
// device state before starting any new operation.
func (manager *Manager) SubscribeDeviceLifecycleEvents(ctx context.Context) (<-chan DeviceLifecycleEvent, error) {
	if manager == nil {
		return nil, ErrDataBackendUnavailable
	}
	if ctx == nil {
		ctx = context.Background()
	}
	events := make(chan DeviceLifecycleEvent, 4)
	manager.deviceEventsMu.Lock()
	if manager.deviceEventSubscribers == nil {
		manager.deviceEventSubscribers = make(map[chan DeviceLifecycleEvent]struct{})
	}
	manager.deviceEventSubscribers[events] = struct{}{}
	manager.deviceEventsMu.Unlock()
	if done := ctx.Done(); done != nil {
		go func() {
			<-done
			manager.removeDeviceLifecycleSubscriber(events)
		}()
	}
	return events, nil
}

func (manager *Manager) removeDeviceLifecycleSubscriber(events chan DeviceLifecycleEvent) {
	manager.deviceEventsMu.Lock()
	defer manager.deviceEventsMu.Unlock()
	if _, ok := manager.deviceEventSubscribers[events]; !ok {
		return
	}
	delete(manager.deviceEventSubscribers, events)
	close(events)
}

func (manager *Manager) publishDeviceLifecycleEvent(event DeviceLifecycleEvent) {
	if strings.TrimSpace(event.ID) == "" {
		return
	}
	manager.deviceEventsMu.Lock()
	defer manager.deviceEventsMu.Unlock()
	for events := range manager.deviceEventSubscribers {
		select {
		case events <- event:
		default:
			// A later discovery or monitor pass will re-read state; do not let a
			// slow subscriber block USB discovery for every other device.
		}
	}
}

type qmiDataSessionOpener func(context.Context, string) (qmiDataSession, error)

type qmiIPv4Settings struct {
	Address string
	Prefix  int
	Gateway string
	DNS     []string
	MTU     int
}

// SubscribeNetworkStatusEvents subscribes to modem-side packet-service
// indications. The channel carries the physical device ID and is only a
// wake-up signal; callers must query NetworkStatus before changing state.
// Subscriptions are global so a server can keep one listener while devices
// are added, removed, or remapped.
func (manager *Manager) SubscribeNetworkStatusEvents(ctx context.Context) (<-chan string, error) {
	if manager == nil {
		return nil, ErrDataBackendUnavailable
	}
	if ctx == nil {
		ctx = context.Background()
	}
	events := make(chan string, 1)
	manager.networkEventsMu.Lock()
	if manager.networkEventSubscribers == nil {
		manager.networkEventSubscribers = make(map[chan string]struct{})
	}
	manager.networkEventSubscribers[events] = struct{}{}
	manager.networkEventsMu.Unlock()
	if done := ctx.Done(); done != nil {
		go func() {
			<-done
			manager.removeNetworkStatusEventSubscriber(events)
		}()
	}
	return events, nil
}

func (manager *Manager) removeNetworkStatusEventSubscriber(events chan string) {
	manager.networkEventsMu.Lock()
	defer manager.networkEventsMu.Unlock()
	if _, ok := manager.networkEventSubscribers[events]; !ok {
		return
	}
	delete(manager.networkEventSubscribers, events)
	close(events)
}

func (manager *Manager) publishNetworkStatusEvent(deviceID string) {
	deviceID = strings.TrimSpace(deviceID)
	if deviceID == "" {
		return
	}
	manager.networkEventsMu.Lock()
	defer manager.networkEventsMu.Unlock()
	for events := range manager.networkEventSubscribers {
		select {
		case events <- deviceID:
		default:
			// A pending wake-up is enough; the subscriber will query the latest
			// state and the periodic monitor remains the safety net.
		}
	}
}

// ValidAPN reports whether value can safely be used as a modem PDP-context APN.
// An empty value is valid and means that the modem/operator default should be used.
func ValidAPN(value string) bool {
	value = strings.TrimSpace(value)
	return value == "" || apnPattern.MatchString(value)
}

func validNetworkCredential(value string) bool {
	if len(value) > 128 || strings.ContainsAny(value, "\r\n\x00\"") {
		return false
	}
	for _, character := range value {
		if character < 0x20 || character == 0x7f {
			return false
		}
	}
	return true
}

func normalizeNetworkAuthentication(value string) string {
	switch strings.ToUpper(strings.TrimSpace(value)) {
	case "", "NONE":
		return "NONE"
	case "PAP":
		return "PAP"
	case "CHAP":
		return "CHAP"
	case "PAP_OR_CHAP":
		return "PAP_OR_CHAP"
	default:
		return ""
	}
}

func (manager *Manager) SetNetwork(
	ctx context.Context,
	id string,
	request NetworkRequest,
) (NetworkResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	state, err := manager.lookup(id)
	if err != nil {
		return NetworkResult{}, err
	}
	apn := strings.TrimSpace(request.APN)
	if request.Enabled && !ValidAPN(apn) {
		return NetworkResult{}, ErrInvalidNetworkAPN
	}
	if !validNetworkCredential(request.Username) || !validNetworkCredential(request.Password) {
		return NetworkResult{}, errors.New("APN username or password contains unsupported characters")
	}
	authentication := normalizeNetworkAuthentication(request.Authentication)
	if authentication == "" {
		return NetworkResult{}, errors.New("authentication type must be NONE, PAP, CHAP, or PAP_OR_CHAP")
	}
	ipVersion := normalizeIPVersion(request.IPVersion)
	if ipVersion == "" {
		return NetworkResult{}, errors.New("IP version must be IP, IPV6, or IPV4V6")
	}
	unlockProfileRead, err := manager.lockProfileSwitchRead(ctx, id, state)
	if err != nil {
		return NetworkResult{}, err
	}
	defer unlockProfileRead()

	candidate := manager.candidateFor(state)
	backend := strings.ToLower(strings.TrimSpace(request.Backend))
	if backend == "" {
		if candidate.QMIControl != "" && candidate.NetworkInterface != "" {
			backend = "qmi"
		} else {
			backend = "at"
		}
	}
	if backend != "at" && backend != "qmi" {
		return NetworkResult{}, fmt.Errorf("unsupported cellular data backend %q", request.Backend)
	}
	if backend == "qmi" {
		// QMI WDS owns a different control surface from the serial AT actor. Do
		// not hold opMu while an external QMI transaction is in flight: a stale
		// WDS client may take seconds to time out, and blocking opMu here also
		// blocks SMS synchronization, IMS status and ordinary health probes.
		if err := lockMutexContext(ctx, &state.dataMu); err != nil {
			return NetworkResult{}, err
		}
		defer state.dataMu.Unlock()
		if err := ctx.Err(); err != nil {
			return NetworkResult{}, err
		}
		if err := manager.validateActive(id, state); err != nil {
			return NetworkResult{}, err
		}
		candidate = manager.candidateFor(state)
		if request.Enabled {
			if err := manager.regionBlockError(state); err != nil {
				return NetworkResult{}, err
			}
		}
		if candidate.QMIControl == "" || candidate.NetworkInterface == "" {
			return NetworkResult{}, fmt.Errorf("%w: QMI control device and network interface are required", ErrDataBackendUnavailable)
		}
		// Switching to the QMI backend must tear the AT host session down
		// first. Both backends own the same host interface: a surviving
		// udhcpc would keep reapplying its lease, and its later deconfig
		// would flush the address and routes the QMI session just
		// installed. Both backends hold dataMu until the previous owner has
		// finished cleanup and the replacement setup has completed.
		state.dataBackend = "qmi"
		state.atBearerConfig = nil
		if err := manager.closeATHostSessionLocked(state); err != nil {
			return NetworkResult{}, err
		}
		// OpenStick's native WWAN path must drive registration through QMI NAS.
		// AT+COPS only updates the legacy AT facade on this firmware and can leave
		// NAS in not-registered-searching, which then makes WDS dialing report a
		// generic-no-service call failure.
		if request.Enabled && isNativeQMICandidate(candidate) {
			registrationContext, cancel := context.WithTimeout(ctx, manager.scanTimeout)
			registrationSession, openErr := manager.openNativeQMIRegistration(registrationContext, candidate)
			if openErr != nil {
				cancel()
				manager.setResult(id, state, nil, openErr)
				return NetworkResult{}, fmt.Errorf("prepare native QMI registration: %w", openErr)
			}
			registrationErr := ensureNativeQMIRegistration(
				registrationContext,
				registrationSession,
				qmiRegistrationRequestAutomatic(),
				true,
			)
			_ = registrationSession.Close()
			cancel()
			if registrationErr != nil {
				manager.setResult(id, state, nil, registrationErr)
				return NetworkResult{}, registrationErr
			}
		}
		result, err := manager.setQMINetwork(ctx, state, candidate, request.Enabled, apn, ipVersion, request.Username, request.Password, authentication)
		if err != nil && (request.Username != "" || request.Password != "") {
			// Keep credential-bearing request failures generic. Lower layers may
			// include request fields in diagnostic errors. Preserve the sentinel
			// class so callers can still classify an unavailable backend.
			if errors.Is(err, ErrDataBackendUnavailable) {
				return NetworkResult{}, fmt.Errorf("%w: authenticated QMI cellular data operation failed", ErrDataBackendUnavailable)
			}
			return NetworkResult{}, errors.New("authenticated QMI cellular data operation failed")
		}
		return result, err
	}

	if err := lockMutexContext(ctx, &state.opMu); err != nil {
		return NetworkResult{}, err
	}
	defer state.opMu.Unlock()
	// AT commands need the serial actor as well as exclusive ownership of the
	// host data path. Always acquire opMu before dataMu; the QMI branch never
	// takes opMu while holding dataMu. Keep dataMu until teardown and startup
	// have finished so a competing backend cannot replace a half-built lease.
	if err := lockMutexContext(ctx, &state.dataMu); err != nil {
		return NetworkResult{}, err
	}
	defer state.dataMu.Unlock()
	if err := ctx.Err(); err != nil {
		return NetworkResult{}, err
	}
	if err := manager.validateActive(id, state); err != nil {
		return NetworkResult{}, err
	}
	if request.Enabled {
		if err := manager.regionBlockError(state); err != nil {
			manager.setResult(id, state, nil, err)
			return NetworkResult{}, err
		}
	}
	candidate = manager.candidateFor(state)
	state.dataBackend = "at"

	result, err := manager.setATNetwork(
		ctx, state, candidate, request.Enabled,
		apn, ipVersion, request.Username, request.Password, authentication,
	)
	manager.setResult(id, state, nil, err)
	return result, err
}

// setATNetwork drives the AT data backend: PDP commands come from the
// resolved profile, and a successful activation is followed by a host-side
// lease on the candidate's network interface. Disable is fail-closed: the
// host path is removed before the modem is asked to deactivate.
func (manager *Manager) setATNetwork(
	ctx context.Context,
	state *managedDevice,
	candidate modem.Candidate,
	enabled bool,
	apn string,
	ipVersion string,
	username string,
	password string,
	authentication string,
) (NetworkResult, error) {
	networkInterface := strings.TrimSpace(candidate.NetworkInterface)
	profile := state.atProfile.PDP

	if !enabled {
		// Fail closed on the host path first: even a wedged modem must not
		// leave an application routing through the cellular interface.
		if err := manager.closeATHostSessionLocked(state); err != nil {
			return NetworkResult{}, err
		}
		if err := stopOwnedQMIDataSessionLocked(state, networkInterface); err != nil {
			return NetworkResult{}, err
		}
		client, err := manager.clientLocked(ctx, state, candidate)
		if err != nil {
			return NetworkResult{}, err
		}
		if detail, err := manager.ec20DisabledHostData(ctx, state, client, candidate); err != nil {
			return NetworkResult{}, err
		} else if detail != "" {
			return NetworkResult{Enabled: false, Backend: "at", Interface: networkInterface,
				APN: apn, IPVersion: ipVersion, Detail: detail}, nil
		}
		if err := manager.deactivatePDPContext(ctx, client, candidate, profile); err != nil {
			return NetworkResult{}, err
		}
		state.atBearerConfig = nil
		return NetworkResult{
			Enabled:   false,
			Backend:   "at",
			Interface: networkInterface,
			APN:       apn,
			IPVersion: ipVersion,
			Detail:    "PDP context deactivated",
		}, nil
	}
	// The host interface and the platform link are only required to bring
	// the data path up. A device that lost its host interface must still be
	// able to deactivate its PDP context.
	if networkInterface == "" {
		return NetworkResult{}, fmt.Errorf("%w: a host network interface is required for the AT data backend", ErrDataBackendUnavailable)
	}
	if manager.atHostDataLink == nil {
		return NetworkResult{}, ErrDataBackendUnavailable
	}

	// A recovery re-enable must not leave the previous DHCP process and its
	// protected routes alive alongside the new lease: the old session would
	// keep its udhcpc running, and its later deconfig would flush the
	// per-interface table the new lease shares.
	if err := manager.closeATHostSessionLocked(state); err != nil {
		return NetworkResult{}, err
	}
	if err := stopOwnedQMIDataSessionLocked(state, networkInterface); err != nil {
		return NetworkResult{}, err
	}
	client, err := manager.clientLocked(ctx, state, candidate)
	if err != nil {
		return NetworkResult{}, err
	}

	auth := atBearerAuth{method: authentication, username: username, password: password}
	// 3GPP forbids reconfiguring an active context, and modems such as the
	// ZXIC platform auto-activates a default PDN on context 1. Probe the state and
	// deactivate first so CGDCONT always sees an inactive context. A failed
	// probe is not fatal: the configure step below fails loudly if the modem
	// really refuses to proceed.
	if response, queryErr := manager.command(ctx, client, "AT+CGACT?"); queryErr == nil &&
		parsePDPContextActive(response, atDataPDPContextID) {
		if manager.supportsRetainedATBearer(candidate) {
			active, count, err := checkedPDPContextState(response, atDataPDPContextID)
			if err != nil {
				return NetworkResult{}, err
			}
			if active && count == 1 {
				registered, err := manager.queryEPSRegistered(ctx, client)
				if err != nil {
					return NetworkResult{}, err
				}
				if registered {
					configured := state.atBearerConfig
					authRequested := authentication != "NONE" || username != "" || password != ""
					if (configured == nil && authRequested) || (configured != nil && configured.auth != auth) {
						return NetworkResult{}, errors.New("cannot verify credentials for the retained LTE bearer")
					}
					if apn == "" && configured != nil && configured.apn != "" {
						return NetworkResult{}, errors.New("retained LTE bearer has an explicitly configured APN; re-register to switch to automatic APN")
					}
					match, err := manager.retainedPDPMatches(ctx, client, apn, ipVersion)
					if err != nil {
						return NetworkResult{}, err
					}
					if !match {
						return NetworkResult{}, errors.New("retained LTE bearer has different APN or IP settings; re-register before enabling data")
					}
					return manager.startATHostLease(ctx, state, client, candidate, apn, ipVersion, true)
				}
			}
		}
		if err := manager.deactivatePDPContext(ctx, client, candidate, profile); err != nil {
			return NetworkResult{}, err
		}
	}

	state.atBearerConfig = nil
	contextCommand, err := profile.ConfigureContextCommand(atDataPDPContextID, ipVersion, apn)
	if err != nil {
		return NetworkResult{}, err
	}
	if _, err := manager.command(ctx, client, contextCommand); err != nil {
		return NetworkResult{}, err
	}
	if authentication != "NONE" {
		authCode := map[string]int{"PAP": 1, "CHAP": 2, "PAP_OR_CHAP": 3}[authentication]
		authCommand, err := profile.ConfigureAuthenticationCommand(atDataPDPContextID, authCode, username, password)
		if err != nil {
			return NetworkResult{}, err
		}
		if _, err := manager.sensitiveCommand(ctx, client, authCommand); err != nil {
			return NetworkResult{}, err
		}
	}

	// Attach and activate can take minutes when the network is slow (vendor
	// FAQ budgets: attach up to 75s, activate up to 150s), so they use
	// dedicated data-path timeouts instead of the short command timeout.
	if _, err := manager.timedCommand(ctx, client, profile.AttachCommand(true), atDataAttachTimeout); err != nil {
		return NetworkResult{}, err
	}
	if _, err := manager.timedCommand(ctx, client, profile.ActivateCommand(atDataPDPContextID, true), atDataActivateTimeout); err != nil {
		return NetworkResult{}, err
	}
	if manager.supportsRetainedATBearer(candidate) {
		state.atBearerConfig = &atBearerConfiguration{apn: apn, auth: auth}
	}
	// Restore the autoconn that deactivatePDPContext clears, only after activation succeeds.
	if modem.IsML307(candidate) {
		if _, err := manager.command(ctx, client, `AT+MUECONFIG="autoconn",1`); err != nil {
			return NetworkResult{}, err
		}
	}

	return manager.startATHostLease(ctx, state, client, candidate, apn, ipVersion, false)
}

func (manager *Manager) startATHostLease(ctx context.Context, state *managedDevice, client modem.Client, candidate modem.Candidate, apn, ipVersion string, retained bool) (NetworkResult, error) {
	networkInterface := strings.TrimSpace(candidate.NetworkInterface)
	session, err := manager.atHostDataLink.Start(ctx, networkInterface)
	if err != nil {
		// The host path must be gone before the modem rollback: a half-lazy
		// lease with an active PDP would keep an unreachable route around.
		if session != nil {
			state.atHostSession = session
			if cleanupErr := manager.closeATHostSessionLocked(state); cleanupErr != nil {
				return NetworkResult{}, errors.Join(fmt.Errorf("start AT host data session: %w", err), cleanupErr)
			}
		}
		if retained {
			return NetworkResult{}, fmt.Errorf("start AT host data session: %w", err)
		}
		state.atBearerConfig = nil
		rollbackContext, cancelRollback := context.WithTimeout(context.Background(), atDataCleanupTimeout)
		defer cancelRollback()
		if rollbackErr := manager.deactivatePDPContext(rollbackContext, client, candidate, state.atProfile.PDP); rollbackErr != nil {
			return NetworkResult{}, fmt.Errorf("start AT host data session: %w (PDP rollback failed: %v)", err, rollbackErr)
		}
		return NetworkResult{}, fmt.Errorf("start AT host data session: %w", err)
	}
	state.atHostSession = session
	detail := "PDP context activated and host lease established"
	if retained {
		detail = "Retained LTE bearer reused and host lease established"
	}
	return NetworkResult{
		Enabled:   true,
		Backend:   "at",
		Interface: networkInterface,
		APN:       apn,
		IPVersion: ipVersion,
		Detail:    detail,
	}, nil
}

// The EC20 R2 and EC25 share this USB ID. The retained-bearer path also needs
// platform support for taking the corresponding host interface down.
func (manager *Manager) supportsRetainedATBearer(candidate modem.Candidate) bool {
	_, ok := manager.atHostDataLink.(atHostDataDisabledChecker)
	return ok && candidate.VendorID == "2c7c" && candidate.ProductID == "0125" &&
		strings.TrimSpace(candidate.NetworkInterface) != ""
}

func (manager *Manager) ec20DisabledHostData(ctx context.Context, state *managedDevice, client modem.Client, candidate modem.Candidate) (string, error) {
	if !manager.supportsRetainedATBearer(candidate) {
		return "", nil
	}
	checker := manager.atHostDataLink.(atHostDataDisabledChecker)
	if err := checker.EnsureDisabled(ctx, strings.TrimSpace(candidate.NetworkInterface)); err != nil {
		if errors.Is(err, errATHostInterfaceAbsent) {
			return "", nil
		}
		return "", fmt.Errorf("disable EC20 host data: %w", err)
	}
	response, err := manager.command(ctx, client, "AT+CGACT?")
	if err != nil {
		return "", err
	}
	active, count, err := checkedPDPContextState(response, atDataPDPContextID)
	if err != nil {
		return "", err
	}
	if !active {
		state.atBearerConfig = nil
		return "Host data disabled; PDP context already inactive", nil
	}
	if count != 1 {
		return "", nil
	}
	registered, err := manager.queryEPSRegistered(ctx, client)
	if err != nil {
		return "", err
	}
	if registered {
		return "Host data disabled; last LTE default bearer retained", nil
	}
	return "", nil
}

func (manager *Manager) queryEPSRegistered(ctx context.Context, client modem.Client) (bool, error) {
	response, err := manager.command(ctx, client, "AT+CEREG?")
	if err != nil {
		return false, err
	}
	var n, status int
	found := false
	for _, line := range response.Lines {
		if !strings.HasPrefix(strings.ToUpper(strings.TrimSpace(line)), "+CEREG:") {
			continue
		}
		fields := strings.Split(strings.TrimSpace(strings.SplitN(line, ":", 2)[1]), ",")
		if len(fields) < 2 {
			continue // A one-field unsolicited registration update.
		}
		mode, nErr := strconv.Atoi(strings.TrimSpace(fields[0]))
		reported, statusErr := strconv.Atoi(strings.TrimSpace(fields[1]))
		if nErr != nil || statusErr != nil || mode < 0 || mode > 5 || reported < 0 || reported > 10 {
			continue
		}
		if found && (mode != n || reported != status) {
			return false, errors.New("ambiguous EPS registration query response")
		}
		n, status, found = mode, reported, true
	}
	if !found {
		return false, errors.New("missing valid EPS registration query response")
	}
	return status == 1 || status == 5, nil
}

func (manager *Manager) retainedPDPMatches(ctx context.Context, client modem.Client, apn, ipVersion string) (bool, error) {
	response, err := manager.command(ctx, client, "AT+CGDCONT?")
	if err != nil {
		return false, err
	}
	found, matches := false, false
	for _, line := range response.Lines {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(strings.ToUpper(line), "+CGDCONT:") {
			continue
		}
		fields := strings.SplitN(line[len("+CGDCONT:"):], ",", 4)
		cid, err := strconv.Atoi(strings.TrimSpace(fields[0]))
		if err != nil || cid != atDataPDPContextID {
			continue
		}
		if found || len(fields) < 3 {
			return false, errors.New("invalid retained PDP context definition")
		}
		version, versionErr := strconv.Unquote(strings.TrimSpace(fields[1]))
		configuredAPN, apnErr := strconv.Unquote(strings.TrimSpace(fields[2]))
		if versionErr != nil || apnErr != nil {
			return false, errors.New("invalid retained PDP context definition")
		}
		found = true
		// An automatic request leaves the APN to the modem/operator.
		matches = normalizeIPVersion(version) == ipVersion && (apn == "" || strings.EqualFold(configuredAPN, apn))
	}
	return matches, nil
}

func checkedPDPContextState(response modem.Response, target int) (bool, int, error) {
	seen := make(map[int]bool)
	activeCount := 0
	for _, line := range response.Lines {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(strings.ToUpper(line), "+CGACT:") {
			continue
		}
		fields := strings.Split(strings.TrimSpace(strings.SplitN(line, ":", 2)[1]), ",")
		if len(fields) != 2 {
			return false, 0, errors.New("invalid PDP context state response")
		}
		cid, cidErr := strconv.Atoi(strings.TrimSpace(fields[0]))
		state, stateErr := strconv.Atoi(strings.TrimSpace(fields[1]))
		if _, duplicate := seen[cid]; cidErr != nil || stateErr != nil || cid < 0 || (state != 0 && state != 1) || duplicate {
			return false, 0, errors.New("invalid PDP context state response")
		}
		seen[cid] = state == 1
		if state == 1 {
			activeCount++
		}
	}
	active, found := seen[target]
	if !found {
		return false, 0, errors.New("missing target PDP context state")
	}
	return active, activeCount, nil
}

// closeATHostSessionLocked closes the AT host session while the caller holds
// state.dataMu. Keep the reference until cleanup succeeds so a failed cleanup
// can be retried and cannot be followed by a new owner of the same host paths.
// dataBackend records the selected backend even when no live session remains.
func (manager *Manager) closeATHostSessionLocked(state *managedDevice) error {
	session := state.atHostSession
	if session == nil {
		return nil
	}
	cleanupContext, cancelCleanup := context.WithTimeout(context.Background(), atDataCleanupTimeout)
	defer cancelCleanup()
	if err := session.Close(cleanupContext); err != nil {
		return fmt.Errorf("close AT host data session: %w", err)
	}
	state.atHostSession = nil
	return nil
}

// invalidateNetworkSessions drops both the QMI and the AT host data session
// state on radio-reset, profile-switch and device-disconnect paths. Callers
// hold state.dataMu; the AT session close runs under the same lock so a reset
// cannot race a live lease teardown. Session.Close never takes dataMu, so
// holding it here cannot deadlock (the process stop is bounded internally).
func invalidateNetworkSessions(state *managedDevice, candidate modem.Candidate) error {
	state.atBearerConfig = nil
	invalidateQMINetworkSession(state, candidate)
	if state.atHostSession != nil {
		cleanupContext, cancelCleanup := context.WithTimeout(context.Background(), atDataCleanupTimeout)
		err := state.atHostSession.Close(cleanupContext)
		cancelCleanup()
		if err != nil {
			return fmt.Errorf("close AT host data session before reset: %w", err)
		}
		state.atHostSession = nil
	}
	return nil
}

// parsePDPContextActive reports whether a +CGACT? response marks cid active.
func parsePDPContextActive(response modem.Response, cid int) bool {
	for _, line := range response.Lines {
		line = strings.TrimSpace(line)
		if len(line) < len("+CGACT:") || !strings.EqualFold(line[:len("+CGACT:")], "+CGACT:") {
			continue
		}
		fields := strings.Split(strings.TrimSpace(line[len("+CGACT:"):]), ",")
		if len(fields) != 2 {
			continue
		}
		contextID, cidErr := strconv.Atoi(strings.TrimSpace(fields[0]))
		state, stateErr := strconv.Atoi(strings.TrimSpace(fields[1]))
		if cidErr == nil && stateErr == nil && contextID == cid && state == 1 {
			return true
		}
	}
	return false
}

// deactivatePDPContext deactivates the data context.
func (manager *Manager) deactivatePDPContext(ctx context.Context, client modem.Client, candidate modem.Candidate, profile modem.PDPATProfile) error {
	// With autoconn=1, ML307 redials right after CGACT=0.
	if modem.IsML307(candidate) {
		if _, err := manager.command(ctx, client, `AT+MUECONFIG="autoconn",0`); err != nil {
			return err
		}
	}
	_, err := manager.command(ctx, client, profile.ActivateCommand(atDataPDPContextID, false))
	return err
}

func normalizeIPVersion(value string) string {
	switch strings.ToUpper(strings.TrimSpace(value)) {
	case "", "IP", "IPV4":
		return "IP"
	case "IPV6":
		return "IPV6"
	case "IPV4V6", "IPV6V4":
		return "IPV4V6"
	default:
		return ""
	}
}

// PrepareRegistration writes the PDP context that the modem will use during
// the next EPS attach without starting a host data session. Some roaming SIMs
// are rejected during registration when EC20 firmware restores a stale APN
// after a baseband reboot, even when cellular data is disabled in VoCat.
func (manager *Manager) PrepareRegistration(
	ctx context.Context,
	id string,
	apn string,
	ipVersion string,
) error {
	if ctx == nil {
		ctx = context.Background()
	}
	apn = strings.TrimSpace(apn)
	if apn == "" {
		return nil
	}
	if !ValidAPN(apn) {
		return ErrInvalidNetworkAPN
	}
	ipVersion = normalizeIPVersion(ipVersion)
	if ipVersion == "" {
		return errors.New("IP version must be IP, IPV6, or IPV4V6")
	}
	state, err := manager.lookup(id)
	if err != nil {
		return err
	}
	unlockProfileRead, err := manager.lockProfileSwitchRead(ctx, id, state)
	if err != nil {
		return err
	}
	defer unlockProfileRead()
	state.opMu.Lock()
	defer state.opMu.Unlock()
	if err := manager.validateActive(id, state); err != nil {
		return err
	}
	client, err := manager.clientLocked(ctx, state, manager.candidateFor(state))
	if err != nil {
		manager.setResult(id, state, nil, err)
		return err
	}
	contextCommand, err := state.atProfile.PDP.ConfigureContextCommand(atDataPDPContextID, ipVersion, apn)
	if err != nil {
		manager.setResult(id, state, nil, err)
		return err
	}
	_, err = manager.command(ctx, client, contextCommand)
	manager.setResult(id, state, nil, err)
	return err
}

func (manager *Manager) USBNetMode(ctx context.Context, id string) (USBNetMode, error) {
	response, err := manager.ExecuteAT(ctx, id, `AT+QCFG="usbnet"`)
	if err != nil {
		return USBNetMode{}, err
	}
	for _, line := range response.Lines {
		upper := strings.ToUpper(strings.TrimSpace(line))
		if !strings.HasPrefix(upper, `+QCFG: "USBNET",`) {
			continue
		}
		value := strings.TrimSpace(strings.TrimPrefix(upper, `+QCFG: "USBNET",`))
		mode, parseErr := strconv.Atoi(value)
		if parseErr == nil {
			return USBNetMode{Mode: mode, Name: usbNetModeName(mode)}, nil
		}
	}
	return USBNetMode{}, errors.New("modem did not return a valid USB network mode")
}

func (manager *Manager) SetUSBNetMode(ctx context.Context, id string, mode int) (USBNetMode, error) {
	if mode < 0 || mode > 3 {
		return USBNetMode{}, errors.New("USB network mode must be between 0 and 3")
	}
	response, err := manager.ExecuteSensitiveAT(ctx, id, fmt.Sprintf(`AT+QCFG="usbnet",%d`, mode))
	if err != nil {
		return USBNetMode{}, err
	}
	if !response.OK() {
		return USBNetMode{}, &modem.CommandError{Command: response.Command, Final: response.Final, Lines: response.Lines}
	}
	return USBNetMode{Mode: mode, Name: usbNetModeName(mode)}, nil
}

// SetUSBNetModeByPort sets the USB network mode on a device that has only been
// discovered (not yet taken over), addressed by its AT port path. The port must
// belong to a currently discovered candidate, so the endpoint cannot be used to
// open arbitrary host paths.
func (manager *Manager) SetUSBNetModeByPort(
	ctx context.Context,
	atPortPath string,
	mode int,
) (USBNetMode, error) {
	if mode < 0 || mode > 3 {
		return USBNetMode{}, errors.New("USB network mode must be between 0 and 3")
	}
	atPortPath = strings.TrimSpace(atPortPath)
	if atPortPath == "" {
		return USBNetMode{}, errors.New("an AT port path is required")
	}
	manager.mu.RLock()
	var candidate modem.Candidate
	found := false
	for _, state := range manager.devices {
		if state.discovered &&
			(state.candidate.ATPort.OpenPath() == atPortPath || state.candidate.ATPort.Path == atPortPath) {
			candidate = copyCandidate(state.candidate)
			found = true
			break
		}
	}
	manager.mu.RUnlock()
	if !found {
		return USBNetMode{}, fmt.Errorf("no discovered device owns AT port %q", atPortPath)
	}
	client, err := manager.opener.Open(ctx, candidate.ATPort)
	if err != nil {
		return USBNetMode{}, err
	}
	defer func() { _ = client.Close() }()
	commandCtx, cancel := manager.withTimeout(ctx, manager.commandTimeout)
	defer cancel()
	response, err := client.Execute(commandCtx, fmt.Sprintf(`AT+QCFG="usbnet",%d`, mode))
	if err != nil {
		return USBNetMode{}, err
	}
	if !response.OK() {
		return USBNetMode{}, &modem.CommandError{Command: response.Command, Final: response.Final, Lines: response.Lines}
	}
	return USBNetMode{Mode: mode, Name: usbNetModeName(mode)}, nil
}

func usbNetModeName(mode int) string {
	switch mode {
	case 0:
		return "QMI"
	case 1:
		return "ECM"
	case 2:
		return "MBIM"
	case 3:
		return "RNDIS"
	default:
		return "unknown"
	}
}

func (manager *Manager) OperatorSelection(ctx context.Context, id string) (OperatorSelection, error) {
	state, err := manager.lookup(id)
	if err != nil {
		return OperatorSelection{}, err
	}
	if err := lockMutexContext(ctx, &state.opMu); err != nil {
		return OperatorSelection{}, err
	}
	defer state.opMu.Unlock()
	if err := manager.validateActive(id, state); err != nil {
		return OperatorSelection{}, err
	}
	candidate := manager.candidateFor(state)
	if isNativeQMICandidate(candidate) {
		return manager.nativeQMIOperatorSelectionLocked(ctx, candidate)
	}
	client, err := manager.clientLocked(ctx, state, candidate)
	if err != nil {
		manager.setResult(id, state, nil, err)
		return OperatorSelection{}, err
	}
	profile := operatorProfileForState(state, candidate)
	response, err := manager.command(ctx, client, profile.SelectionQueryCommand())
	if err != nil {
		manager.setResult(id, state, nil, err)
		return OperatorSelection{}, err
	}
	if !response.OK() {
		err = &modem.CommandError{Command: response.Command, Final: response.Final, Lines: response.Lines}
		manager.setResult(id, state, nil, err)
		return OperatorSelection{}, err
	}
	selection, err := operatorSelectionFromProfile(profile, response)
	manager.setResult(id, state, nil, err)
	return selection, err
}

func operatorSelectionFromProfile(
	profile modem.OperatorATProfile,
	response modem.Response,
) (OperatorSelection, error) {
	selection, err := profile.ParseSelection(response)
	if err != nil {
		return OperatorSelection{}, err
	}
	return OperatorSelection{
		Mode:             selection.Mode,
		Format:           selection.Format,
		Operator:         strings.TrimSpace(selection.Operator),
		AccessTechnology: accessTechnology(selection.AccessTechnologyCode),
	}, nil
}

func (manager *Manager) SetOperatorSelection(
	ctx context.Context,
	id string,
	automatic bool,
	plmn string,
	accessTechnologyValue *int,
) (OperatorSelection, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	result := OperatorSelection{Mode: 0}
	if !automatic {
		plmn = strings.TrimSpace(plmn)
		if len(plmn) < 5 || len(plmn) > 6 || strings.IndexFunc(plmn, func(r rune) bool { return r < '0' || r > '9' }) >= 0 {
			return OperatorSelection{}, errors.New("operator PLMN must contain 5 or 6 digits")
		}
		// Mode 1 is a real manual lock. Mode 4 is only a manual attempt with
		// automatic fallback; using it made a rejected registration silently
		// return to COPS=0 while the UI incorrectly reported a successful lock.
		actName := ""
		if accessTechnologyValue != nil {
			if *accessTechnologyValue < 0 || *accessTechnologyValue > 9 {
				return OperatorSelection{}, errors.New("invalid operator access technology")
			}
			actName = accessTechnology(strconv.Itoa(*accessTechnologyValue))
		}
		result = OperatorSelection{Mode: 1, Format: 2, Operator: plmn, AccessTechnology: actName}
	}
	state, err := manager.lookup(id)
	if err != nil {
		return OperatorSelection{}, err
	}
	unlockProfileRead, err := manager.lockProfileSwitchRead(ctx, id, state)
	if err != nil {
		return OperatorSelection{}, err
	}
	defer unlockProfileRead()
	state.opMu.Lock()
	defer state.opMu.Unlock()
	if err := manager.validateActive(id, state); err != nil {
		return OperatorSelection{}, err
	}
	candidate := manager.candidateFor(state)
	if isNativeQMICandidate(candidate) {
		selection, err := manager.setNativeQMIOperatorSelectionLocked(
			ctx,
			candidate,
			automatic,
			plmn,
			accessTechnologyValue,
		)
		manager.setResult(id, state, nil, err)
		return selection, err
	}
	client, err := manager.clientLocked(ctx, state, candidate)
	if err != nil {
		manager.setResult(id, state, nil, err)
		return OperatorSelection{}, err
	}
	profile := operatorProfileForState(state, candidate)
	// Manual PLMN selection makes the modem search for and register on the
	// requested network, which can take tens of seconds — far longer than the
	// normal command timeout. Use the same deadline budget as operator scan so
	// the lock is not aborted while registration is still in progress.
	lockCtx, cancel := manager.withTimeout(ctx, manager.scanTimeout)
	defer cancel()
	if automatic {
		result, err = restoreAutomaticOperatorSelection(lockCtx, client, profile)
		manager.setResult(id, state, nil, err)
		return result, err
	}
	command, err := profile.ManualSelectionCommand(plmn, accessTechnologyValue)
	if err != nil {
		manager.setResult(id, state, nil, err)
		return OperatorSelection{}, err
	}
	response, err := client.Execute(lockCtx, command)
	if err != nil || !response.OK() {
		if err == nil {
			err = &modem.CommandError{Command: response.Command, Final: response.Final, Lines: response.Lines}
		}
		rollbackOperatorSelection(manager, client, profile)
		wrapped := fmt.Errorf("manual operator selection failed and automatic selection was restored: %w", err)
		manager.setResult(id, state, nil, wrapped)
		return OperatorSelection{}, wrapped
	}
	actual, err := queryOperatorSelection(lockCtx, client, profile)
	if err != nil {
		rollbackOperatorSelection(manager, client, profile)
		manager.setResult(id, state, nil, err)
		return OperatorSelection{}, fmt.Errorf("verify manual operator selection: %w", err)
	}
	if actual.Mode != 1 || actual.Operator != plmn {
		rollbackOperatorSelection(manager, client, profile)
		err := fmt.Errorf("network %s did not accept registration; automatic selection was restored (modem reported mode=%d operator=%q)", plmn, actual.Mode, actual.Operator)
		manager.setResult(id, state, nil, err)
		return OperatorSelection{}, err
	}
	result = actual
	manager.setResult(id, state, nil, nil)
	return result, nil
}

func queryOperatorSelection(
	ctx context.Context,
	client modem.Client,
	profile modem.OperatorATProfile,
) (OperatorSelection, error) {
	response, err := client.Execute(ctx, profile.SelectionQueryCommand())
	if err != nil {
		return OperatorSelection{}, err
	}
	if !response.OK() {
		return OperatorSelection{}, &modem.CommandError{Command: response.Command, Final: response.Final, Lines: response.Lines}
	}
	return operatorSelectionFromProfile(profile, response)
}

// restoreAutomaticOperatorSelection clears both a manual PLMN latch and an
// old RAT-only scan restriction. The latter is important on Quectel EC20 modules:
// COPS=0 alone can remain effectively LTE-only after an earlier lock, unlike a
// phone's normal automatic GSM/WCDMA/LTE acquisition policy.
func restoreAutomaticOperatorSelection(
	ctx context.Context,
	client modem.Client,
	profile modem.OperatorATProfile,
) (OperatorSelection, error) {
	// Older Quectel firmware may not implement nwscanmode; COPS auto is still
	// useful in that case, so this compatibility reset is best effort. Quectel
	// based modules are also sold under other USB identities, so the command is
	// sent to every modem and only its response is ignored.
	_, _ = client.Execute(ctx, `AT+QCFG="nwscanmode",0,1`)
	_, _ = client.Execute(ctx, profile.DeregisterCommand())
	response, err := client.Execute(ctx, profile.AutomaticSelectionCommand())
	if err != nil {
		return OperatorSelection{}, err
	}
	if !response.OK() {
		return OperatorSelection{}, &modem.CommandError{Command: response.Command, Final: response.Final, Lines: response.Lines}
	}
	actual, err := queryOperatorSelection(ctx, client, profile)
	if err != nil {
		return OperatorSelection{}, fmt.Errorf("verify automatic operator selection: %w", err)
	}
	if actual.Mode != 0 {
		return OperatorSelection{}, fmt.Errorf("modem did not enter automatic operator selection (mode=%d operator=%q)", actual.Mode, actual.Operator)
	}
	return actual, nil
}

func rollbackOperatorSelection(
	manager *Manager,
	client modem.Client,
	profile modem.OperatorATProfile,
) {
	rollbackCtx, cancel := context.WithTimeout(context.Background(), manager.longTimeout)
	defer cancel()
	_, _ = restoreAutomaticOperatorSelection(rollbackCtx, client, profile)
}

// ReRegisterOperator detaches from the network and reapplies the modem's
// current automatic/manual selection. This is intentionally different from a
// passive refresh: it forces a new registration attempt without changing the
// user's lock policy.
func (manager *Manager) ReRegisterOperator(ctx context.Context, id string) (OperatorSelection, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	state, err := manager.lookup(id)
	if err != nil {
		return OperatorSelection{}, err
	}
	unlockProfileRead, err := manager.lockProfileSwitchRead(ctx, id, state)
	if err != nil {
		return OperatorSelection{}, err
	}
	defer unlockProfileRead()
	state.opMu.Lock()
	defer state.opMu.Unlock()
	if err := manager.validateActive(id, state); err != nil {
		return OperatorSelection{}, err
	}
	candidate := manager.candidateFor(state)
	if isNativeQMICandidate(candidate) {
		selection, err := manager.reRegisterNativeQMIOperatorLocked(ctx, candidate)
		manager.setResult(id, state, nil, err)
		return selection, err
	}
	client, err := manager.clientLocked(ctx, state, manager.candidateFor(state))
	if err != nil {
		manager.setResult(id, state, nil, err)
		return OperatorSelection{}, err
	}
	longCtx, cancel := manager.withTimeout(ctx, manager.scanTimeout)
	defer cancel()
	profile := operatorProfileForState(state, candidate)

	current, err := queryOperatorSelection(longCtx, client, profile)
	if err != nil {
		manager.setResult(id, state, nil, err)
		return OperatorSelection{}, err
	}
	manual := current.Mode == 1 || current.Mode == 4
	if manual && !decimalPLMN(current.Operator) {
		response, formatErr := client.Execute(longCtx, profile.SetOperatorFormatCommand(2))
		if formatErr != nil || !response.OK() {
			if formatErr == nil {
				formatErr = &modem.CommandError{Command: response.Command, Final: response.Final, Lines: response.Lines}
			}
			manager.setResult(id, state, nil, formatErr)
			return OperatorSelection{}, formatErr
		}
		current, err = queryOperatorSelection(longCtx, client, profile)
		if err != nil {
			manager.setResult(id, state, nil, err)
			return OperatorSelection{}, err
		}
		manual = current.Mode == 1 || current.Mode == 4
	}

	if !manual {
		result, restoreErr := restoreAutomaticOperatorSelection(longCtx, client, profile)
		manager.setResult(id, state, nil, restoreErr)
		return result, restoreErr
	}
	desired := ""
	if manual {
		if !decimalPLMN(current.Operator) {
			return OperatorSelection{}, errors.New("current manual operator is not available as a numeric PLMN")
		}
		var accessTechnologyValue *int
		if code, ok := accessTechnologyCode(current.AccessTechnology); ok {
			accessTechnologyValue = &code
		}
		desired, err = profile.ManualSelectionCommand(current.Operator, accessTechnologyValue)
		if err != nil {
			manager.setResult(id, state, nil, err)
			return OperatorSelection{}, err
		}
	}
	for _, command := range []string{profile.DeregisterCommand(), desired} {
		response, executeErr := client.Execute(longCtx, command)
		if executeErr != nil {
			manager.setResult(id, state, nil, executeErr)
			return OperatorSelection{}, executeErr
		}
		if !response.OK() {
			executeErr = &modem.CommandError{Command: response.Command, Final: response.Final, Lines: response.Lines}
			manager.setResult(id, state, nil, executeErr)
			return OperatorSelection{}, executeErr
		}
	}
	result, err := queryOperatorSelection(longCtx, client, profile)
	manager.setResult(id, state, nil, err)
	if err != nil {
		return OperatorSelection{}, err
	}
	return result, nil
}

func decimalPLMN(value string) bool {
	value = strings.TrimSpace(value)
	return (len(value) == 5 || len(value) == 6) && strings.IndexFunc(value, func(r rune) bool {
		return r < '0' || r > '9'
	}) < 0
}

func accessTechnologyCode(name string) (int, bool) {
	switch strings.ToUpper(strings.TrimSpace(name)) {
	case "GSM":
		return 0, true
	case "UTRAN":
		return 2, true
	case "EDGE":
		return 3, true
	case "HSDPA":
		return 4, true
	case "HSUPA":
		return 5, true
	case "HSPA":
		return 6, true
	case "LTE":
		return 7, true
	case "NR5G":
		return 9, true
	default:
		return 0, false
	}
}
