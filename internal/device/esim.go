package device

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/iniwex5/quectel-qmi-go/pkg/qmi"

	"vocat/internal/i18n"
	"vocat/internal/modem"
	"vocat/internal/pcsc"
)

// eUICC / eSIM (LPA, SGP.22) access over the modem's AT+CSIM APDU passthrough.
//
// The Quectel EC20's AT+CCHO logical-channel command is non-functional on the
// deployed firmware, so — like lpac's `at_csim` backend — we drive MANAGE
// CHANNEL / SELECT / STORE DATA manually over AT+CSIM. The logical channel is
// separate from the modem's own basic channel, so reading and switching
// profiles does not disturb the modem's network registration.
//
// Verified against a live eUICC: channel open/select/STORE DATA/close all
// succeed and GetProfilesInfo returns every profile with no authentication.

// isdRAID is the standard ISD-R AID that hosts the LPA functions (ES10).
const isdRAID = "A0000005591010FFFFFFFF8900000100"

// xesimISDRAID is the alternate ISD-R application exposed by XeSIM cards.
// It implements the same ES10 interface, but is not selectable through the
// standard ...0100 AID. Selecting it is a read-only capability probe; profile
// state is never changed during discovery.
const xesimISDRAID = "A0000005591010FFFFFFFF8900000177"

// fiveBerISDRAID is the ISD-R application of 5ber removable eUICC cards. They
// answer 6A82 to the standard ...0100 AID and expose ES10 only here.
const fiveBerISDRAID = "A0000005591010FFFFFFFF8900050500"

// eSTK multi-SE products expose each eUICC storage through its own vendor
// ISD-R AID. The standard GSMA AID aliases one of them, so probing only that
// AID silently hides the second storage.
const (
	estkProductAID = "A06573746B6D65FFFFFFFFFFFF6D6774"
	estkSE0AID     = "A06573746B6D65FFFF4953442D522030"
	estkSE1AID     = "A06573746B6D65FFFF4953442D522031"
)

func targetEuiccAID(aidHex string) string {
	aidHex = strings.ToUpper(strings.TrimSpace(aidHex))
	if aidHex == "" {
		return isdRAID
	}
	return aidHex
}

var (
	errNoLogicalChannel  = errors.New("esim: modem could not open a logical channel")
	errNoEUICC           = errors.New("esim: no eUICC (ISD-R) found on the inserted card")
	errESIMSW            = errors.New("esim: eUICC returned an error status word")
	errESIMRecovering    = errors.New("esim: profile-switch recovery is in progress")
	errEUICCChannelStuck = errors.New("esim: eUICC APDU channel is unavailable until the modem restarts")
)

// ErrNoEUICC is returned when the inserted card exposes no eUICC ISD-R, so the
// HTTP layer can render the empty state instead of an error.
var ErrNoEUICC = errNoEUICC

// ErrESIMRecovering reports an active profile switch or detached SIM recovery.
// Callers should wait for recovery instead of starting another reset or probe.
var ErrESIMRecovering = errESIMRecovering

// ErrESIMManagementUnavailable 表示 eSTK 产品应用可访问，但两个管理应用均返回 6A82。
// 普通 SIM 的 ErrNoEUICC 不属于此类异常，不能据此重置 SIM。
var ErrESIMManagementUnavailable = errors.New("esim: eSTK management applications are unavailable (SW=6A82)")

type euiccSelectError struct{ sw int }

func (err *euiccSelectError) Error() string {
	return fmt.Sprintf("%s (SELECT SW=%04X)", errNoEUICC, err.sw)
}

func (*euiccSelectError) Unwrap() error { return errNoEUICC }

// ErrEUICCChannelStuck means the modem kept rejecting MANAGE CHANNEL or
// SELECT ISD-R with the EC20's non-descriptive +CME ERROR: 0 after retries.
// This is observed after SIM hot-swap and requires a modem restart; repeating
// the same profile-list request cannot reset the baseband's UIM/APDU state.
var ErrEUICCChannelStuck = errEUICCChannelStuck

// EsimProfile is one eUICC profile decoded from GetProfilesInfo.
type EsimProfile struct {
	ICCID           string `json:"iccid"`
	AID             string `json:"aidHex"`
	ServiceProvider string `json:"serviceProviderName,omitempty"`
	Name            string `json:"name,omitempty"`
	Nickname        string `json:"nickname,omitempty"`
	State           int    `json:"state"` // 0 = disabled, 1 = enabled
	StateText       string `json:"stateText"`
	Class           string `json:"classText,omitempty"`
}

// EsimInfo is the decoded profile list plus chip metadata for one eUICC.
type EsimInfo struct {
	EID      string        `json:"eid,omitempty"`
	AID      string        `json:"aidHex,omitempty"`
	Profiles []EsimProfile `json:"profiles"`
}

// EsimInventoryEntry is one independently addressable eUICC storage together
// with its profile list and production metadata.
type EsimInventoryEntry struct {
	Info EsimInfo
	Chip EsimChipInfo
}

// EnabledProfile returns the currently enabled profile, or nil.
func (info *EsimInfo) EnabledProfile() *EsimProfile {
	for index := range info.Profiles {
		if info.Profiles[index].State == 1 {
			return &info.Profiles[index]
		}
	}
	return nil
}

// decodeICCID converts a GSM BCD (nibble-swapped) ICCID to its digit string.
func decodeICCID(raw []byte) string {
	var builder strings.Builder
	for _, b := range raw {
		lo, hi := b&0x0F, b>>4
		if lo <= 9 {
			builder.WriteByte(byte('0' + lo))
		}
		if hi <= 9 {
			builder.WriteByte(byte('0' + hi))
		}
	}
	return builder.String()
}

// encodeFixedDigitBCD converts decimal digits to GSM BCD (nibble-swapped) and
// pads every unused nibble with F up to the requested fixed field size.
func encodeFixedDigitBCD(digits string, octets int, label string) ([]byte, error) {
	digits = strings.TrimSpace(digits)
	if digits == "" {
		return nil, fmt.Errorf("esim: empty %s", label)
	}
	if octets <= 0 || len(digits) > octets*2 {
		return nil, fmt.Errorf("esim: %s exceeds its %d-byte field", label, octets)
	}
	out := make([]byte, octets)
	for index := range out {
		out[index] = 0xFF
	}
	for index := 0; index < len(digits); index += 2 {
		lo := digits[index]
		if lo < '0' || lo > '9' {
			return nil, fmt.Errorf("esim: invalid %s digit %q", label, lo)
		}
		// hiNibble is the high nibble value; a trailing odd digit pads with 0xF.
		hiNibble := byte(0xF)
		if index+1 < len(digits) {
			hi := digits[index+1]
			if hi < '0' || hi > '9' {
				return nil, fmt.Errorf("esim: invalid %s digit %q", label, hi)
			}
			hiNibble = hi - '0'
		}
		out[index/2] = hiNibble<<4 | (lo - '0')
	}
	return out, nil
}

// SGP.22 defines Iccid as the 10-octet EF-ICCID representation even when the
// printed identifier contains only 18 or 19 digits.
func encodeICCID(digits string) ([]byte, error) {
	return encodeFixedDigitBCD(digits, 10, "ICCID")
}

func buildEnableProfileRequest(iccid string) ([]byte, error) {
	return buildEnableProfileRequestWithRefresh(iccid, true)
}

func buildEnableProfileRequestWithRefresh(iccid string, refresh bool) ([]byte, error) {
	bcd, err := encodeICCID(iccid)
	if err != nil {
		return nil, err
	}
	profileID := derConstruct(0xA0, derEncode(0x5A, bcd))
	refreshFlag := byte(0x00)
	if refresh {
		refreshFlag = 0xFF
	}
	return derConstruct(0xBF31, profileID, derEncode(0x81, []byte{refreshFlag})), nil
}

// buildEnableProfileRequestWithAID constructs an ES10c EnableProfileRequest
// with ISD-P AID addressing (tag 4F) per GSMA SGP.22 clause 5.7.17:
//
//	BF31 { A0 { 4F <AID> } 81 01 <refreshFlag> }
func buildEnableProfileRequestWithAID(aid []byte, refresh bool) ([]byte, error) {
	if len(aid) == 0 || len(aid) > 16 {
		return nil, fmt.Errorf("esim: invalid ISD-P AID length %d (must be 1-16 octets)", len(aid))
	}
	profileID := derConstruct(0xA0, derEncode(0x4F, aid))
	refreshFlag := byte(0x00)
	if refresh {
		refreshFlag = 0xFF
	}
	return derConstruct(0xBF31, profileID, derEncode(0x81, []byte{refreshFlag})), nil
}

// isHexAID reports whether an identifier represents an ISD-P AID (a hexadecimal
// string of up to 16 octets / 32 hex chars) rather than a decimal ICCID.
func isHexAID(id string) bool {
	id = strings.TrimSpace(id)
	if len(id) < 10 || len(id) > 32 || len(id)%2 != 0 {
		return false
	}
	for _, c := range id {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	if len(id) == 32 {
		return true
	}
	for _, c := range id {
		if (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F') {
			return true
		}
	}
	return false
}

// euiccChannel is an open logical channel to the eUICC's ISD-R.
type euiccChannel struct {
	manager      *Manager
	id           string
	channel      int
	pcscSession  *pcsc.Session
	qmiSession   nativeQMIEuiccSession
	qmiSlot      uint8
	resetOnClose bool
}

func (channel *euiccChannel) registerProfileRefresh(ctx context.Context) (bool, error) {
	refreshSession, ok := channel.qmiSession.(nativeQMIRefreshSession)
	if !ok {
		return false, nil
	}
	if err := refreshSession.RegisterUIMRefresh(ctx); err != nil {
		var unsupported *qmi.NotSupportedError
		if errors.As(err, &unsupported) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func (channel *euiccChannel) completeProfileRefresh(ctx context.Context) error {
	refreshSession, ok := channel.qmiSession.(nativeQMIRefreshSession)
	if !ok {
		return nil
	}
	return refreshSession.CompleteUIMRefresh(ctx)
}

func (channel *euiccChannel) acknowledgeProfileRefresh(ctx context.Context) error {
	refreshSession, ok := channel.qmiSession.(nativeQMIRefreshSession)
	if !ok {
		return nil
	}
	return refreshSession.AcknowledgeUIMRefresh(ctx)
}

func (channel *euiccChannel) recoverCATBusy(ctx context.Context) error {
	if channel.qmiSession == nil {
		return nil
	}
	// A power cycle must happen while the CAT2 client remains registered, or
	// the card can issue its first proactive command before VoCat is listening
	// and immediately become busy again.
	if channel.channel > 0 {
		_ = channel.qmiSession.CloseLogicalChannel(ctx, channel.qmiSlot, byte(channel.channel))
		channel.channel = 0
	}
	power, ok := channel.qmiSession.(interface {
		PowerOffSIM(context.Context, uint8) error
		PowerOnSIM(context.Context, uint8) error
	})
	if !ok {
		return nil
	}
	if err := cycleNativeQMISIMPower(ctx, power, channel.qmiSlot, time.Second); err != nil {
		return err
	}
	return channel.completeProfileRefresh(ctx)
}

// csimAPDUTimeout bounds a single AT+CSIM exchange. Loading a BoundProfilePackage
// makes the eUICC decrypt/write sizeable SCP03t segments on-card, which can exceed
// the modem's default 3s command timeout, so eSIM APDUs get a longer budget.
const csimAPDUTimeout = 30 * time.Second

// csim sends one raw APDU over AT+CSIM and returns payload + status word.
func (manager *Manager) csim(ctx context.Context, id string, apdu []byte) ([]byte, int, error) {
	state, err := manager.lookup(id)
	if err != nil {
		return nil, 0, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := lockMutexContext(ctx, &state.opMu); err != nil {
		return nil, 0, err
	}
	defer state.opMu.Unlock()
	if err := manager.validateActive(id, state); err != nil {
		return nil, 0, err
	}
	candidate := manager.candidateFor(state)
	client, err := manager.clientLocked(ctx, state, candidate)
	if err != nil {
		err = sanitizeManagerAPDUError(err)
		manager.setResult(id, state, nil, err)
		return nil, 0, err
	}
	response, err := manager.executeAPDULocked(ctx, id, state, client, modem.APDUCSIM, 0, apdu)
	if err != nil {
		return nil, 0, err
	}
	if len(response) < 2 {
		return nil, 0, modem.ErrAPDUResponseInvalid
	}
	sw := int(response[len(response)-2])<<8 | int(response[len(response)-1])
	return response[:len(response)-2], sw, nil
}

// openEuicc opens a logical channel and selects the ISD-R AID on it.
func (manager *Manager) openEuicc(ctx context.Context, id string) (*euiccChannel, error) {
	return manager.openEuiccAID(ctx, id, isdRAID)
}

func (manager *Manager) openEuiccAID(ctx context.Context, id, aidHex string) (*euiccChannel, error) {
	if manager.esimRecoveryActive(id) {
		return nil, errESIMRecovering
	}
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		channel, err := manager.openEuiccOnceAID(ctx, id, aidHex)
		if err == nil {
			return channel, nil
		}
		lastErr = err
		if attempt == 0 && errors.Is(err, errNoLogicalChannel) &&
			manager.releaseStaleEuiccChannel(ctx, id) {
			// EC20 firmware exposes only one MANAGE CHANNEL slot. A canceled or
			// interrupted APDU transaction can leave channel 1 allocated, after
			// which every eSIM page load returns 6A81 until reboot. Closing the
			// orphan while holding the shared UICC transaction lock makes the
			// operation self-healing without disturbing an active AKA exchange.
			continue
		}
		if attempt == 1 && isTransientEuiccCME(err) {
			// When SIM hot-swap occurs or the modem baseband APDU channel is stuck (+CME ERROR: 0),
			// perform a soft SIM subsystem reset (AT+CFUN=0 -> AT+CFUN=1/4) to re-initialize
			// card interface voltage and ATR without restarting the whole hardware module.
			_ = manager.softResetForProfileSwitch(ctx, id)
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(600 * time.Millisecond):
			}
			continue
		}
		if !isTransientEuiccCME(err) {
			return nil, err
		}
		if attempt == 2 {
			return nil, fmt.Errorf("%w: %v", ErrEUICCChannelStuck, err)
		}
		delay := time.Duration(attempt+1) * 250 * time.Millisecond
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(delay):
		}
	}
	return nil, lastErr
}

func (manager *Manager) releaseStaleEuiccChannel(ctx context.Context, id string) bool {
	_, sw, err := manager.csim(ctx, id, []byte{0x00, 0x70, 0x80, 0x01, 0x00})
	return err == nil && sw == 0x9000
}

func (manager *Manager) openEuiccOnce(ctx context.Context, id string) (*euiccChannel, error) {
	return manager.openEuiccOnceAID(ctx, id, isdRAID)
}

func (manager *Manager) openEuiccOnceAID(ctx context.Context, id, aidHex string) (*euiccChannel, error) {
	state, lookupErr := manager.lookup(id)
	if lookupErr != nil {
		return nil, lookupErr
	}
	candidate := manager.candidateFor(state)
	if candidate.HardwareKind == pcsc.HardwareKind {
		return manager.openPCSCEuiccOnceAID(ctx, id, candidate, aidHex)
	}
	if strings.EqualFold(manager.esimTransportFor(state), "qmi") && isNativeQMICandidate(candidate) {
		return manager.openQMIEuiccOnceAID(ctx, id, candidate, aidHex)
	}
	// MANAGE CHANNEL (open): 00 70 00 00 01 -> "<channel> 90 00". This EC20
	// firmware requires the explicit one-byte expected length: Le=00 opens a
	// channel but then rejects SELECT ISD-R at the AT+CSIM layer.
	payload, sw, err := manager.csim(ctx, id, []byte{0x00, 0x70, 0x00, 0x00, 0x01})
	if err != nil {
		return nil, err
	}
	if sw != 0x9000 || len(payload) != 1 {
		return nil, errNoLogicalChannel
	}
	channel := &euiccChannel{manager: manager, id: id, channel: int(payload[0])}

	// SELECT ISD-R by AID on the logical channel: CLA=channel, INS=A4, P1=04.
	aidHex = strings.ToUpper(strings.TrimSpace(aidHex))
	aid, err := hex.DecodeString(aidHex)
	if err != nil || len(aid) == 0 || len(aid) > 255 {
		channel.close(context.Background())
		return nil, fmt.Errorf("esim: invalid ISD-R AID %q", aidHex)
	}
	selectAID := append([]byte{byte(channel.channel), 0xA4, 0x04, 0x00, byte(len(aid))}, aid...)
	_, sw, err = manager.csim(ctx, id, selectAID)
	if err != nil {
		channel.close(context.Background())
		return nil, err
	}
	if sw>>8 == 0x61 {
		// Drain the select FCP the card is holding with a proper GET RESPONSE
		// (CLA=0x80|channel, INS=0xC0). transmit() injects the channel into the
		// CLA low nibble, so the first byte here stays 0x80.
		_, sw, err = channel.transmit(ctx, []byte{0x80, 0xC0, 0x00, 0x00, byte(sw & 0xFF)}, 0x80)
		if err != nil {
			channel.close(context.Background())
			return nil, fmt.Errorf("esim: AT SELECT GET RESPONSE AID=%s: %w", aidHex, err)
		}
	}
	if sw != 0x9000 {
		channel.close(context.Background())
		return nil, &euiccSelectError{sw: sw}
	}
	return channel, nil
}

func (manager *Manager) openQMIEuiccOnceAID(ctx context.Context, id string, candidate modem.Candidate, aidHex string) (*euiccChannel, error) {
	aidHex = strings.ToUpper(strings.TrimSpace(aidHex))
	aid, err := hex.DecodeString(aidHex)
	if err != nil || len(aid) == 0 || len(aid) > 255 {
		return nil, fmt.Errorf("esim: invalid ISD-R AID %q", aidHex)
	}
	if manager.qmiRadioOpener == nil {
		return nil, errors.New("esim: QMI UIM transport is unavailable")
	}
	openContext, cancel := context.WithTimeout(ctx, csimAPDUTimeout)
	defer cancel()
	radioSession, err := manager.qmiRadioOpener(openContext, candidate.QMIControl)
	if err != nil {
		return nil, fmt.Errorf("esim: open QMI UIM transport: %w", err)
	}
	session, ok := radioSession.(nativeQMIEuiccSession)
	if !ok {
		_ = radioSession.Close()
		return nil, errors.New("esim: QMI UIM transport does not support logical channels")
	}
	const slot uint8 = 1
	logicalChannel, err := session.OpenLogicalChannel(openContext, slot, aid)
	if recoverySession, recoveryOK := session.(nativeQMIChannelRecoverySession); recoveryOK && isQMIInsufficientResources(err) {
		logicalChannel, err = openNativeQMIChannelWithRecovery(openContext, recoverySession, slot, aid)
	}
	if err != nil {
		_ = session.Close()
		return nil, fmt.Errorf("%w: %v", errNoEUICC, err)
	}
	return &euiccChannel{
		manager: manager, id: id, channel: int(logicalChannel),
		qmiSession: session, qmiSlot: slot,
	}, nil
}

func (manager *Manager) openPCSCEuiccOnceAID(ctx context.Context, id string, candidate modem.Candidate, aidHex string) (*euiccChannel, error) {
	session, err := manager.cardReaders.OpenSession(ctx, pcsc.Selector{
		USBPath: candidate.USBPath, ReaderName: candidate.ReaderName,
	})
	if err != nil {
		return nil, err
	}
	payload, sw, err := session.Transmit(ctx, []byte{0x00, 0x70, 0x00, 0x00, 0x01})
	if err != nil || sw != 0x9000 || len(payload) != 1 {
		session.Close()
		if err != nil {
			return nil, fmt.Errorf("esim: PC/SC MANAGE CHANNEL: %w", err)
		}
		return nil, errNoLogicalChannel
	}
	channel := &euiccChannel{manager: manager, id: id, channel: int(payload[0]), pcscSession: session}
	aidHex = strings.ToUpper(strings.TrimSpace(aidHex))
	aid, err := hex.DecodeString(aidHex)
	if err != nil || len(aid) == 0 || len(aid) > 255 {
		channel.close(context.Background())
		return nil, fmt.Errorf("esim: invalid ISD-R AID %q", aidHex)
	}
	selectAID := append([]byte{byte(channel.channel), 0xA4, 0x04, 0x00, byte(len(aid))}, aid...)
	_, selectSW, err := channel.transmit(ctx, selectAID, 0x00)
	if err != nil || selectSW != 0x9000 {
		channel.close(context.Background())
		return nil, errNoEUICC
	}
	return channel, nil
}

// discoverEuiccAIDs detects eSTK multi-SE and alternate-ISD-R cards without
// changing any profile state. The vendor product applet and candidate ISD-R
// applications are selected only as read-only capability probes. Per
// OpenEUICC's eSTK integration, generic AIDs are not appended after an eSTK SE
// opens, because the standard AID aliases one of the same storages.
func (manager *Manager) discoverEuiccAIDs(ctx context.Context, id string) []string {
	aids, err := manager.discoverEuiccAIDsForInventory(ctx, id)
	if err != nil {
		return []string{isdRAID}
	}
	return aids
}

func (manager *Manager) discoverEuiccAIDsForInventory(ctx context.Context, id string) ([]string, error) {
	managementMissing := false
	product, err := manager.openEuiccAID(ctx, id, estkProductAID)
	if err == nil {
		product.close(context.Background())

		var found []string
		missing := 0
		for _, aid := range []string{estkSE0AID, estkSE1AID} {
			channel, err := manager.openEuiccAID(ctx, id, aid)
			if err != nil {
				var selectErr *euiccSelectError
				if errors.As(err, &selectErr) && selectErr.sw == 0x6A82 {
					missing++
				}
				continue
			}
			channel.close(context.Background())
			found = append(found, aid)
		}
		if len(found) > 0 {
			return found, nil
		}
		managementMissing = missing == 2
	}

	// The standard and vendor ISD-R AIDs are alternatives: a card exposes ES10
	// through exactly one of them. Stop at the first match so an optional
	// vendor probe cannot spend the caller's deadline after discovery has
	// already succeeded.
	for _, aid := range []string{isdRAID, xesimISDRAID, fiveBerISDRAID} {
		channel, err := manager.openEuiccAID(ctx, id, aid)
		if err != nil {
			continue
		}
		channel.close(context.Background())
		return []string{aid}, nil
	}
	if managementMissing {
		return nil, ErrESIMManagementUnavailable
	}
	// Preserve the old error path for a physical SIM with no eUICC. The caller
	// retries the standard AID once and returns ErrNoEUICC to the HTTP layer.
	return []string{isdRAID}, nil
}

func isTransientEuiccCME(err error) bool {
	var rejected *modem.APDUCommandRejectedError
	if errors.As(err, &rejected) {
		return rejected.Final == "+CME ERROR: 0"
	}
	var commandErr *modem.CommandError
	return errors.As(err, &commandErr) &&
		strings.EqualFold(strings.TrimSpace(commandErr.Final), "+CME ERROR: 0")
}

// close releases the logical channel (MANAGE CHANNEL close).
func (channel *euiccChannel) close(ctx context.Context) {
	// Closing a logical channel is best-effort cleanup. Never let a modem that
	// stopped answering turn this cleanup into an unbounded wait (the eSIM page
	// would otherwise remain in its loading state forever).
	if ctx == nil {
		ctx = context.Background()
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
	}
	if channel.qmiSession != nil {
		if channel.channel > 0 {
			_ = channel.qmiSession.CloseLogicalChannel(ctx, channel.qmiSlot, byte(channel.channel))
		}
		_ = channel.qmiSession.Close()
		channel.qmiSession = nil
		return
	}
	closeAPDU := []byte{0x00, 0x70, 0x80, byte(channel.channel), 0x00}
	_, _, _ = channel.exchange(ctx, closeAPDU)
	if channel.pcscSession != nil {
		if channel.resetOnClose {
			_ = channel.pcscSession.CloseWithReset()
		} else {
			_ = channel.pcscSession.Close()
		}
		channel.pcscSession = nil
	}
}

func (channel *euiccChannel) exchange(ctx context.Context, apdu []byte) ([]byte, int, error) {
	if channel.qmiSession != nil {
		raw, err := channel.qmiSession.SendAPDU(ctx, channel.qmiSlot, byte(channel.channel), apdu)
		if err != nil {
			return nil, 0, err
		}
		if len(raw) < 2 {
			return nil, 0, fmt.Errorf("esim: short QMI UIM APDU response")
		}
		sw := int(raw[len(raw)-2])<<8 | int(raw[len(raw)-1])
		return raw[:len(raw)-2], sw, nil
	}
	if channel.pcscSession != nil {
		payload, sw, err := channel.pcscSession.Transmit(ctx, apdu)
		return payload, int(sw), err
	}
	return channel.manager.csim(ctx, channel.id, apdu)
}

// transmit sends one APDU on the logical channel (CLA high nibble from insClass,
// channel number in the low nibble), following 61xx "more data" continuations,
// and returns the assembled payload.
func (channel *euiccChannel) transmit(ctx context.Context, apdu []byte, insClass byte) ([]byte, int, error) {
	apdu[0] = (apdu[0] & 0xF0) | byte(channel.channel)
	payload, sw, err := channel.exchange(ctx, apdu)
	if err != nil {
		return nil, 0, err
	}
	assembled := append([]byte(nil), payload...)
	guard := 0
	for sw>>8 == 0x61 && guard < 24 {
		guard++
		getResponse := []byte{0x80 | byte(channel.channel), 0xC0, 0x00, 0x00, byte(sw & 0xFF)}
		frag, nextSW, err := channel.exchange(ctx, getResponse)
		if err != nil {
			return nil, 0, err
		}
		assembled = append(assembled, frag...)
		sw = nextSW
	}
	return assembled, sw, nil
}

// es10 runs one ES10 command: it wraps the DER request body in one or more
// chained STORE DATA APDUs (see storeDataChained) and returns the assembled
// response body. Small requests produce a single P1=0x91/P2=0x00 block, exactly
// as before; larger ones (AuthenticateServer, LoadBoundProfilePackage, …) are
// split across continuation blocks.
func (channel *euiccChannel) es10(ctx context.Context, derRequest []byte) ([]byte, error) {
	return channel.storeDataChained(ctx, derRequest)
}

// derNode is one decoded BER-TLV element (long-form tags and lengths handled).
type derNode struct {
	tag      int
	value    []byte
	children []*derNode
}

// derParse decodes a sequence of BER-TLV elements. Constructed elements have
// their value recursively decoded into children.
func derParse(data []byte) []*derNode {
	var nodes []*derNode
	index := 0
	for index < len(data) {
		node, next, ok := derDecodeOne(data, index)
		if !ok {
			break
		}
		nodes = append(nodes, node)
		index = next
	}
	return nodes
}

func derDecodeOne(data []byte, start int) (*derNode, int, bool) {
	index := start
	if index >= len(data) {
		return nil, 0, false
	}
	first := data[index]
	index++
	constructed := first&0x20 != 0
	tag := int(first)
	if first&0x1F == 0x1F { // long-form tag: keep the full tag bytes (e.g. 9F70, BF2D)
		for index < len(data) {
			b := data[index]
			index++
			tag = tag<<8 | int(b)
			if b&0x80 == 0 {
				break
			}
		}
	}
	if index >= len(data) {
		return nil, 0, false
	}
	lengthByte := data[index]
	index++
	length := 0
	if lengthByte&0x80 == 0 {
		length = int(lengthByte)
	} else {
		count := int(lengthByte & 0x7F)
		if count == 0 || count > 4 || index+count > len(data) {
			return nil, 0, false
		}
		for i := 0; i < count; i++ {
			length = length<<8 | int(data[index])
			index++
		}
	}
	if index+length > len(data) {
		return nil, 0, false
	}
	value := data[index : index+length]
	node := &derNode{tag: tag, value: value}
	if constructed {
		node.children = derParse(value)
	}
	return node, index + length, true
}

// derValue returns the raw value of the first node with tag.
func derValue(nodes []*derNode, tag int) []byte {
	for _, node := range nodes {
		if node.tag == tag {
			return node.value
		}
	}
	return nil
}

// derFindAll recursively collects every node with the given tag. Icons live in
// primitive (non-constructed) leaves, so their bytes are never descended into.
func derFindAll(nodes []*derNode, tag int) []*derNode {
	var found []*derNode
	for _, node := range nodes {
		if node.tag == tag {
			found = append(found, node)
		}
		found = append(found, derFindAll(node.children, tag)...)
	}
	return found
}

// parseProfilesInfo decodes a GetProfilesInfo response body into profiles. The
// ProfileInfo records (tag E3) are collected wherever they sit (some cards use
// a BF3D root, others echo BF2D, with an optional A0 list wrapper).
func parseProfilesInfo(payload []byte) []EsimProfile {
	records := derFindAll(derParse(payload), 0xE3)
	var profiles []EsimProfile
	seenICCID := make(map[string]struct{})
	for _, record := range records {
		fields := record.children
		profile := EsimProfile{
			ServiceProvider: string(derValue(fields, 0x91)),
			Name:            string(derValue(fields, 0x92)),
			Nickname:        string(derValue(fields, 0x90)),
		}
		if iccid := derValue(fields, 0x5A); iccid != nil {
			profile.ICCID = decodeICCID(iccid)
		}
		// E3 is reused by constructed metadata inside some eUICC 4.x profile
		// records. Recursive discovery is needed for cards that wrap the real
		// ProfileInfo list, but those nested E3 nodes are not profiles and carry
		// no ICCID. Never expose an entry that cannot be safely addressed by the
		// ES10c profile operations; also collapse duplicate ICCIDs defensively.
		if !validProfileICCID(profile.ICCID) {
			continue
		}
		if _, exists := seenICCID[profile.ICCID]; exists {
			continue
		}
		seenICCID[profile.ICCID] = struct{}{}
		if aid := derValue(fields, 0x4F); aid != nil {
			profile.AID = strings.ToUpper(hex.EncodeToString(aid))
		}
		if state := derValue(fields, 0x9F70); len(state) == 1 {
			profile.State = int(state[0])
		}
		profile.StateText = i18n.T("已禁用")
		if profile.State == 1 {
			profile.StateText = i18n.T("已启用")
		}
		if class := derValue(fields, 0x95); len(class) == 1 {
			profile.Class = map[int]string{0: "test", 1: "provisioning", 2: "operational"}[int(class[0])]
		}
		profiles = append(profiles, profile)
	}
	return profiles
}

func validProfileICCID(iccid string) bool {
	if len(iccid) < 18 || len(iccid) > 20 || !strings.HasPrefix(iccid, "89") {
		return false
	}
	for _, character := range iccid {
		if character < '0' || character > '9' {
			return false
		}
	}
	return true
}

// ESIMListProfiles reads the eUICC profile list via ES10c GetProfilesInfo.
func (manager *Manager) ESIMListProfiles(ctx context.Context, id string) (EsimInfo, error) {
	ctx, cancel := boundESIMContext(ctx)
	defer cancel()
	if err := manager.lockESIMContext(ctx); err != nil {
		return EsimInfo{}, err
	}
	defer manager.unlockESIM()
	if manager.esimRecoveryActive(id) {
		if cached, ok := manager.cachedESIMInfo(id); ok {
			return cached, nil
		}
		return EsimInfo{}, errESIMRecovering
	}
	var lastErr error
	for _, aid := range manager.discoverEuiccAIDs(ctx, id) {
		channel, err := manager.openEuiccAID(ctx, id, aid)
		if err != nil {
			lastErr = err
			continue
		}
		payload, err := channel.es10(ctx, []byte{0xBF, 0x2D, 0x00}) // GetProfilesInfo
		channel.close(context.Background())
		if err != nil {
			lastErr = err
			continue
		}
		info := EsimInfo{AID: aid, Profiles: parseProfilesInfo(payload)}
		manager.cacheESIMInfo(id, info)
		return info, nil
	}
	if lastErr != nil {
		return EsimInfo{}, lastErr
	}
	return EsimInfo{}, ErrNoEUICC
}

func boundESIMContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, hasDeadline := ctx.Deadline(); hasDeadline {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, 10*time.Second)
}

// resolveProfileISDR returns the ISD-R that owns iccid when a caller (such as
// the MCP switch tool) omits the AID. It prefers the cached inventory, then
// falls back to read-only discovery and GetProfilesInfo on each candidate. An
// empty result keeps the standard ISD-R default. The caller holds the eSIM lock.
func (manager *Manager) resolveProfileISDR(ctx context.Context, id, iccid string) string {
	clean := strings.TrimSpace(iccid)
	if cached, ok := manager.cachedESIMInfo(id); ok && strings.TrimSpace(cached.AID) != "" {
		for _, profile := range cached.Profiles {
			if strings.TrimSpace(profile.ICCID) == clean {
				return strings.TrimSpace(cached.AID)
			}
		}
	}
	aids := manager.discoverEuiccAIDs(ctx, id)
	if len(aids) == 1 {
		return aids[0]
	}
	for _, aid := range aids {
		channel, err := manager.openEuiccAID(ctx, id, aid)
		if err != nil {
			continue
		}
		payload, err := channel.es10(ctx, []byte{0xBF, 0x2D, 0x00}) // GetProfilesInfo
		channel.close(context.Background())
		if err != nil {
			continue
		}
		for _, profile := range parseProfilesInfo(payload) {
			if strings.TrimSpace(profile.ICCID) == clean {
				return aid
			}
		}
	}
	return ""
}

// resolveProfileAID attempts to look up the ISD-P AID for a profile by its ICCID.
// It checks the in-memory eSIM cache first; if missing and an active eUICC
// channel is provided, it executes a live GetProfilesInfo (BF2D) on the open channel.
func (manager *Manager) resolveProfileAID(ctx context.Context, id string, channel *euiccChannel, iccid string) string {
	clean := strings.TrimSpace(iccid)
	if cached, ok := manager.cachedESIMInfo(id); ok {
		for _, p := range cached.Profiles {
			if strings.TrimSpace(p.ICCID) == clean && strings.TrimSpace(p.AID) != "" {
				return strings.TrimSpace(p.AID)
			}
		}
	}
	if channel != nil {
		probeContext, cancelProbe := context.WithTimeout(context.WithoutCancel(ctx), csimAPDUTimeout)
		payload, err := channel.es10(probeContext, []byte{0xBF, 0x2D, 0x00})
		cancelProbe()
		if err == nil {
			profiles := parseProfilesInfo(payload)
			for _, p := range profiles {
				if strings.TrimSpace(p.ICCID) == clean && strings.TrimSpace(p.AID) != "" {
					return strings.TrimSpace(p.AID)
				}
			}
		}
	}
	return ""
}

// ESIMSwitchProfile enables a profile via ES10c and verifies its live ICCID.
// PC/SC uses refresh=false and a host reset to apply the switch; modem transports
// retain their own REFRESH handling. Accepting EnableProfile is not sufficient:
// recovery must expose the requested ICCID before this method reports success.
func (manager *Manager) ESIMSwitchProfile(ctx context.Context, id string, iccid string, aidHex string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(iccid) == "" {
		return errors.New("esim: an ICCID is required")
	}
	lease, err := manager.beginProfileSwitchLease(ctx, id, true)
	if err != nil {
		return err
	}
	defer manager.releaseProfileSwitchLease(id, lease)
	ownerContext := context.WithValue(ctx, esimSwitchLeaseKey{}, lease)
	// RF-off and EnableProfile belong to the same transaction. An ordinary
	// policy operation already running when we reserved the gate may have
	// re-enabled RF after the HTTP layer's earlier RF-off request.
	flight, err := manager.SetFlight(ownerContext, id, true)
	if err != nil {
		return fmt.Errorf("esim: disable RF before switching profile: %w", err)
	}
	if !flight.RadioOff {
		return errors.New("esim: profile switch requires verified RF-off mode")
	}
	return manager.esimSwitchProfile(ownerContext, id, iccid, aidHex)
}

func (manager *Manager) esimSwitchProfile(ctx context.Context, id string, iccid string, aidHex string) error {
	iccid = strings.TrimSpace(iccid)
	if iccid == "" {
		return errors.New("esim: an ICCID is required")
	}
	state, err := manager.lookup(id)
	if err != nil {
		return err
	}
	_, nativeQMI, nativeErr := manager.nativeQMIControl(id)
	if nativeErr != nil {
		return nativeErr
	}
	if err := manager.lockESIMContext(ctx); err != nil {
		return err
	}
	if err := manager.waitForESIMRecovery(ctx, id); err != nil {
		manager.unlockESIM()
		return err
	}
	if strings.TrimSpace(aidHex) == "" {
		aidHex = manager.resolveProfileISDR(ctx, id, iccid)
	}
	channel, err := manager.openEuiccAID(ctx, id, targetEuiccAID(aidHex))
	if err != nil {
		manager.unlockESIM()
		return err
	}
	// PC/SC applies profile switches with the host reset below.
	// Some removable eUICCs reject refresh=true with commandError (0x07),
	// including when addressed by AID. Use the existing CloseWithReset below
	// to apply the switch before recovering and verifying the live ICCID.
	refreshRequested := !nativeQMI && channel.pcscSession == nil
	if nativeQMI {
		refreshContext, cancelRefresh := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		refreshRequested, err = channel.registerProfileRefresh(refreshContext)
		cancelRefresh()
		if err != nil {
			channel.close(context.Background())
			manager.unlockESIM()
			return fmt.Errorf("esim: register QMI UIM refresh: %w", err)
		}
		// After a refresh=true attempt reports catBusy, retry without asking the
		// eUICC to start another REFRESH proactive command. SGP.22 permits the
		// card to terminate the pre-existing proactive session in this mode; the
		// native-QMI recovery below performs the required SIM reset and cache
		// reload on behalf of the device.
		if attempt, _ := ctx.Value(esimCATBusyRetryKey{}).(int); attempt > 0 {
			refreshRequested = false
		}
	}
	var der []byte
	if isHexAID(iccid) {
		aidBytes, hexErr := hex.DecodeString(strings.TrimSpace(iccid))
		if hexErr != nil {
			channel.close(context.Background())
			manager.unlockESIM()
			return fmt.Errorf("esim: decode ISD-P AID %q: %w", iccid, hexErr)
		}
		der, err = buildEnableProfileRequestWithAID(aidBytes, refreshRequested)
	} else {
		der, err = buildEnableProfileRequestWithRefresh(iccid, refreshRequested)
	}
	if err != nil {
		channel.close(context.Background())
		manager.unlockESIM()
		return err
	}

	// EnableProfile request (SGP.22 ES10c, per lpac):
	//   BF31 { A0 { 5A <iccid bcd> } 81 01 FF }   (refresh = yes)
	// The profileIdentifier is an explicitly-tagged [0] CHOICE, so the ICCID
	// element (5A) must be wrapped in A0 — omitting that wrapper makes the eUICC
	// reject the command with result 0x7F (undefined error). refreshFlag (81)
	// stays a sibling of A0, directly under BF31.
	// EnableProfile is a non-idempotent commit. Once its APDU starts, a browser
	// disconnect or reverse-proxy timeout must not cancel it halfway through and
	// skip post-commit recovery; EC20 may otherwise remain in SIM failure
	// (+CME 13).
	// From this point the old identity is no longer trustworthy, including
	// when the commit response is lost. Keep lastICCID only for changed-card
	// detection; ordinary policy reconciliation must await a fresh snapshot.
	manager.clearSnapshot(id, state)
	commitContext, cancelCommit := context.WithTimeout(context.WithoutCancel(ctx), csimAPDUTimeout)
	payload, err := channel.es10(commitContext, der)
	cancelCommit()
	// A rejected EnableProfile (for example CAT busy) does not emit REFRESH.
	// Parse the card-level result before waiting for an indication, otherwise
	// every retry needlessly waits for the refresh timeout.
	resultBeforeClose, resultPresentBeforeClose := enableProfileResult(payload)

	// If addressing by ICCID was rejected with commandError (0x07),
	// undefinedError (0x7F), or notFound (0x01), try ISD-P AID addressing
	// per SGP.22 clause 5.7.17 while the logical channel remains open.
	// commandError alone does not identify a directory lookup failure.
	if err == nil && resultPresentBeforeClose && !isHexAID(iccid) &&
		(byte(resultBeforeClose) == 7 || byte(resultBeforeClose) == 0x7F || byte(resultBeforeClose) == 1) {
		if aidStr := manager.resolveProfileAID(ctx, id, channel, iccid); aidStr != "" {
			if aidBytes, decErr := hex.DecodeString(aidStr); decErr == nil && len(aidBytes) > 0 {
				if aidDer, buildErr := buildEnableProfileRequestWithAID(aidBytes, refreshRequested); buildErr == nil {
					aidCommitContext, cancelAIDCommit := context.WithTimeout(context.WithoutCancel(ctx), csimAPDUTimeout)
					aidPayload, aidErr := channel.es10(aidCommitContext, aidDer)
					cancelAIDCommit()
					// The second commit may have reached the card even when its
					// response is lost. Keep its actual outcome so uncertainty
					// starts recovery instead of returning the first rejection.
					payload, err = aidPayload, aidErr
					resultBeforeClose, resultPresentBeforeClose = enableProfileResult(payload)
				}
			}
		}
	}
	if err == nil && resultPresentBeforeClose && byte(resultBeforeClose) == 5 && nativeQMI {
		// Registering CAT2 may immediately deliver a proactive command that was
		// already pending before EnableProfile. Drain it on catBusy so the raw
		// REFRESH command receives its terminal response before the retry.
		catContext, cancelCAT := context.WithTimeout(context.Background(), 3*time.Second)
		_ = channel.completeProfileRefresh(catContext)
		cancelCAT()
		if attempt, _ := ctx.Value(esimCATBusyRetryKey{}).(int); attempt == 0 {
			recoveryContext, cancelRecovery := context.WithTimeout(context.Background(), 12*time.Second)
			_ = channel.recoverCATBusy(recoveryContext)
			cancelRecovery()
		}
		ackContext, cancelAck := context.WithTimeout(context.Background(), 5*time.Second)
		_ = channel.acknowledgeProfileRefresh(ackContext)
		cancelAck()
	}
	if err == nil && resultPresentBeforeClose &&
		enableProfileResponseError(byte(resultBeforeClose), payload) == nil &&
		refreshRequested && nativeQMI {
		refreshContext, cancelRefresh := context.WithTimeout(context.Background(), 20*time.Second)
		_ = channel.completeProfileRefresh(refreshContext)
		cancelRefresh()
	}
	// Release the logical channel before any reset: openEuicc's csim holds
	// opMu only for the duration of each APDU, so by here the lock is free.
	closeContext, cancelClose := context.WithTimeout(context.Background(), csimAPDUTimeout)
	channel.resetOnClose = channel.pcscSession != nil
	channel.close(closeContext)
	cancelClose()
	if err != nil {
		// The card may have committed immediately before the transport error. A
		// detached reset is safe in either case and prevents an uncertain switch
		// from leaving the modem's SIM cache unusable.
		manager.startProfileSwitchRecovery(id, iccid)
		manager.unlockESIM()
		return err
	}
	// A transport SW 9000 only means the APDU reached the eUICC. The real outcome
	// is the EnableProfile result code (tag 80) inside the BF31 response — honour
	// it so a rejected switch is surfaced instead of reported as "switched".
	result, ok := enableProfileResult(payload)
	if !ok {
		manager.startProfileSwitchRecovery(id, iccid)
		manager.unlockESIM()
		return fmt.Errorf("esim: unexpected EnableProfile response %s", strings.ToUpper(hex.EncodeToString(payload)))
	}
	if err := enableProfileResponseError(byte(result), payload); err != nil {
		if errors.Is(err, ErrESIMEnableCATBusy) {
			attempt, _ := ctx.Value(esimCATBusyRetryKey{}).(int)
			if attempt < 11 {
				manager.unlockESIM()
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(2 * time.Second):
				}
				return manager.esimSwitchProfile(context.WithValue(ctx, esimCATBusyRetryKey{}, attempt+1), id, iccid, aidHex)
			}
		}
		manager.unlockESIM()
		return err
	}
	manager.markCachedProfileEnabled(id, iccid)
	// EnableProfile already requested an eUICC REFRESH. Some AT modems consume
	// that proactive command and expose the new subscription immediately, so a
	// full CFUN=1,1 reset would only add downtime. Give those devices a short
	// chance to prove that their SIM cache is current; modems that keep reporting
	// the old ICCID continue through the established reboot/recovery path below.
	if manager.canVerifyProfileSwitchWithoutRestart(id) {
		probeContext, cancelProbe := context.WithTimeout(
			context.WithoutCancel(ctx),
			profileSwitchRefreshProbeTimeout(manager),
		)
		probeErr := manager.verifySwitchedICCIDAttempts(probeContext, id, iccid, 3, time.Second)
		cancelProbe()
		if probeErr == nil {
			// Repopulate the cached snapshot while the AT transport is still live.
			// Verification above is authoritative, so snapshot refresh remains
			// best-effort just as it is after the legacy reboot path.
			refreshContext, cancelRefresh := context.WithTimeout(
				context.WithoutCancel(ctx),
				manager.longTimeout,
			)
			_, _ = manager.Refresh(refreshContext, id)
			cancelRefresh()
			manager.unlockESIM()
			mbnContext, cancelMBN := context.WithTimeout(context.WithoutCancel(ctx), profileSwitchVerificationTimeout(manager))
			defer cancelMBN()
			manager.reconcileEC20MBNAfterProfileSwitchBestEffort(mbnContext, id, iccid)
			return nil
		}
	}
	// The eUICC accepted the target profile. Reset and repopulate the modem in
	// a detached recovery so it survives an HTTP disconnect, but keep this API
	// call pending until the live modem ICCID proves that the switch took effect.
	recovery := manager.startProfileSwitchRecovery(id, iccid)
	manager.unlockESIM()

	verifyContext, cancelVerify := context.WithTimeout(context.WithoutCancel(ctx), profileSwitchVerificationTimeout(manager))
	defer cancelVerify()
	if err := manager.waitForESIMRecoveryResult(verifyContext, recovery); err != nil {
		return err
	}
	// The retained recovery result includes live target-ICCID verification;
	// do not issue a second independent read after releasing its QMI lease.
	mbnContext, cancelMBN := context.WithTimeout(context.WithoutCancel(ctx), profileSwitchVerificationTimeout(manager))
	defer cancelMBN()
	manager.reconcileEC20MBNAfterProfileSwitchBestEffort(mbnContext, id, iccid)
	return nil
}

type esimCATBusyRetryKey struct{}

type esimSwitchLeaseKey struct{}

// A lease spans the initiating switch, its live-ICCID verification, and any
// detached recovery. References are protected by esimRecoveryMu; the last
// holder releases the device's exclusive snapshot/auto-recovery gate.
type esimSwitchLease struct {
	state *managedDevice
	refs  int
}

func (manager *Manager) beginProfileSwitchLease(ctx context.Context, id string, fresh bool) (*esimSwitchLease, error) {
	state, err := manager.lookup(id)
	if err != nil {
		return nil, err
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		manager.esimRecoveryMu.Lock()
		existing := manager.esimSwitchLeases[id]
		if !fresh && existing != nil && existing.state == state {
			existing.refs++
			manager.esimRecoveryMu.Unlock()
			return existing, nil
		}
		_, pending := manager.esimSwitchPending[id]
		active := existing != nil || (fresh && (pending || manager.esimRecoveries[id] != nil))
		if active {
			manager.esimRecoveryMu.Unlock()
			return nil, errESIMRecovering
		}
		if !pending {
			if manager.esimSwitchPending == nil {
				manager.esimSwitchPending = make(map[string]struct{})
			}
			manager.esimSwitchPending[id] = struct{}{}
			manager.esimRecoveryMu.Unlock()
			break
		}
		manager.esimRecoveryMu.Unlock()
		// A direct recovery can race a fresh switch's reservation. Wait for
		// that switch to publish its lease or give way to this recovery.
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
	defer func() {
		manager.esimRecoveryMu.Lock()
		delete(manager.esimSwitchPending, id)
		manager.esimRecoveryMu.Unlock()
	}()
	// Reserving before draining readers gives the writer priority without
	// blocking nested readers behind RWMutex.Lock or holding recoveryMu.
	for !state.profileSwitchMu.TryLock() {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
	if err := ctx.Err(); err != nil {
		state.profileSwitchMu.Unlock()
		return nil, err
	}
	if err := manager.validateActive(id, state); err != nil {
		state.profileSwitchMu.Unlock()
		return nil, err
	}
	lease := &esimSwitchLease{state: state, refs: 1}
	manager.esimRecoveryMu.Lock()
	if manager.esimSwitchLeases[id] != nil || (fresh && manager.esimRecoveries[id] != nil) {
		manager.esimRecoveryMu.Unlock()
		state.profileSwitchMu.Unlock()
		return nil, errESIMRecovering
	}
	if manager.esimSwitchLeases == nil {
		manager.esimSwitchLeases = make(map[string]*esimSwitchLease)
	}
	manager.esimSwitchLeases[id] = lease
	if fresh {
		delete(manager.esimLastRecoveries, id)
	}
	manager.esimRecoveryMu.Unlock()
	return lease, nil
}

func (manager *Manager) releaseProfileSwitchLease(id string, lease *esimSwitchLease) {
	manager.esimRecoveryMu.Lock()
	manager.releaseProfileSwitchLeaseLocked(id, lease)
	manager.esimRecoveryMu.Unlock()
}

func (manager *Manager) releaseProfileSwitchLeaseLocked(id string, lease *esimSwitchLease) {
	lease.refs--
	finished := lease.refs == 0
	if finished && manager.esimSwitchLeases[id] == lease {
		delete(manager.esimSwitchLeases, id)
	}
	if finished {
		lease.state.profileSwitchMu.Unlock()
	}
}

// AcquireSIMRead protects a policy read and its resulting device changes from
// profile switches. Callers must read the current snapshot after acquiring it
// and release it when the decision and updates finish.
func (manager *Manager) AcquireSIMRead(ctx context.Context, id string) (func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	state, err := manager.lookup(id)
	if err != nil {
		return nil, err
	}
	return manager.lockProfileSwitchRead(ctx, id, state)
}

// Readers take the gate before opMu/QMI access; the switch takes its writer
// before esimMu/uiccMu. No reader waits for a writer while holding those locks.
// Only a live owner lease may bypass the gate, including through derived or
// detached contexts. A retained context cannot bypass a later transaction.
func (manager *Manager) lockProfileSwitchRead(ctx context.Context, id string, state *managedDevice) (func(), error) {
	lease, _ := ctx.Value(esimSwitchLeaseKey{}).(*esimSwitchLease)
	manager.esimRecoveryMu.Lock()
	owner := lease != nil && lease.state == state && manager.esimSwitchLeases[id] == lease
	_, pending := manager.esimSwitchPending[id]
	active := pending || manager.esimSwitchLeases[id] != nil || manager.esimRecoveries[id] != nil
	manager.esimRecoveryMu.Unlock()
	if owner {
		return func() {}, nil
	}
	if active || !state.profileSwitchMu.TryRLock() {
		return nil, errESIMRecovering
	}
	// Close the race with a writer reserving just after the first check.
	// Existing readers can finish; newly arriving work must let them drain.
	manager.esimRecoveryMu.Lock()
	_, pending = manager.esimSwitchPending[id]
	active = pending || manager.esimSwitchLeases[id] != nil || manager.esimRecoveries[id] != nil
	manager.esimRecoveryMu.Unlock()
	if active {
		state.profileSwitchMu.RUnlock()
		return nil, errESIMRecovering
	}
	return state.profileSwitchMu.RUnlock, nil
}

// esimRecovery retains an initiating operation's result after the active entry
// is removed. Closing done publishes err to all waiters.
type esimRecovery struct {
	done chan struct{}
	err  error
}

func (manager *Manager) startProfileSwitchRecovery(id string, expectedICCID ...string) *esimRecovery {
	recovery := &esimRecovery{done: make(chan struct{})}
	manager.esimRecoveryMu.Lock()
	if manager.esimRecoveries == nil {
		manager.esimRecoveries = make(map[string]*esimRecovery)
	}
	if active := manager.esimRecoveries[id]; active != nil {
		manager.esimRecoveryMu.Unlock()
		return active
	}
	manager.esimRecoveries[id] = recovery
	if manager.esimLastRecoveries == nil {
		manager.esimLastRecoveries = make(map[string]*esimRecovery)
	}
	manager.esimLastRecoveries[id] = recovery
	lease := manager.esimSwitchLeases[id]
	if lease != nil {
		lease.refs++
	}
	manager.esimRecoveryMu.Unlock()
	go func() {
		// Bound gate acquisition as well as the reset. Direct callers such as
		// DisableProfile have no switch lease and may still hold esimMu here;
		// never wait synchronously for an in-flight snapshot to finish.
		recoveryContext, cancelRecovery := context.WithTimeout(context.Background(), profileSwitchVerificationTimeout(manager))
		defer cancelRecovery()
		var err error
		if lease == nil {
			lease, err = manager.beginProfileSwitchLease(recoveryContext, id, false)
		}
		if err == nil {
			recoveryContext = context.WithValue(recoveryContext, esimSwitchLeaseKey{}, lease)
			err = manager.recoverAfterProfileSwitch(recoveryContext, id)
			if err == nil && len(expectedICCID) > 0 && strings.TrimSpace(expectedICCID[0]) != "" {
				err = manager.verifySwitchedICCID(recoveryContext, id, expectedICCID[0])
			}
		}
		manager.esimRecoveryMu.Lock()
		recovery.err = err
		if lease != nil {
			manager.releaseProfileSwitchLeaseLocked(id, lease)
		}
		if manager.esimRecoveries[id] == recovery {
			delete(manager.esimRecoveries, id)
		}
		close(recovery.done)
		manager.esimRecoveryMu.Unlock()
	}()
	return recovery
}

// WaitESIMRecovery waits for this device's most recent detached recovery,
// including a completed failure. It does not turn an uncertain EnableProfile
// transport error into success: the caller must retain that original error.
func (manager *Manager) WaitESIMRecovery(ctx context.Context, id string) error {
	manager.esimRecoveryMu.Lock()
	recovery := manager.esimLastRecoveries[id]
	if active := manager.esimRecoveries[id]; active != nil {
		recovery = active
	}
	manager.esimRecoveryMu.Unlock()
	return manager.waitForESIMRecoveryResult(ctx, recovery)
}

func (manager *Manager) waitForESIMRecovery(ctx context.Context, id string) error {
	manager.esimRecoveryMu.Lock()
	recovery := manager.esimRecoveries[id]
	manager.esimRecoveryMu.Unlock()
	return manager.waitForESIMRecoveryResult(ctx, recovery)
}

func (manager *Manager) waitForESIMRecoveryResult(ctx context.Context, recovery *esimRecovery) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("esim: wait for profile-switch recovery: %w", err)
	}
	if recovery == nil {
		return nil
	}
	select {
	case <-recovery.done:
		return recovery.err
	case <-ctx.Done():
		return fmt.Errorf("esim: wait for profile-switch recovery: %w", ctx.Err())
	}
}

func (manager *Manager) esimRecoveryActive(id string) bool {
	manager.esimRecoveryMu.Lock()
	active := manager.esimRecoveries[id] != nil
	manager.esimRecoveryMu.Unlock()
	return active
}

func cloneESIMInfo(info EsimInfo) EsimInfo {
	info.Profiles = append([]EsimProfile(nil), info.Profiles...)
	return info
}

func (manager *Manager) cachedESIMInfo(id string) (EsimInfo, bool) {
	manager.esimCacheMu.RLock()
	info, ok := manager.esimCache[id]
	manager.esimCacheMu.RUnlock()
	return cloneESIMInfo(info), ok
}

func (manager *Manager) cacheESIMInfo(id string, info EsimInfo) {
	manager.esimCacheMu.Lock()
	manager.esimCache[id] = cloneESIMInfo(info)
	manager.esimCacheMu.Unlock()
}

func (manager *Manager) markCachedProfileEnabled(id, iccid string) {
	manager.esimCacheMu.Lock()
	info, ok := manager.esimCache[id]
	if ok {
		clean := strings.TrimSpace(iccid)
		for index := range info.Profiles {
			p := &info.Profiles[index]
			if strings.TrimSpace(p.ICCID) == clean || (strings.TrimSpace(p.AID) != "" && strings.EqualFold(strings.TrimSpace(p.AID), clean)) {
				p.State = 1
				p.StateText = i18n.T("已启用")
			} else {
				p.State = 0
				p.StateText = i18n.T("已禁用")
			}
		}
		manager.esimCache[id] = info
	}
	manager.esimCacheMu.Unlock()
}

func (manager *Manager) markCachedProfileDisabled(id, iccid string) {
	manager.esimCacheMu.Lock()
	info, ok := manager.esimCache[id]
	if ok {
		clean := strings.TrimSpace(iccid)
		for index := range info.Profiles {
			p := &info.Profiles[index]
			if strings.TrimSpace(p.ICCID) == clean || (strings.TrimSpace(p.AID) != "" && strings.EqualFold(strings.TrimSpace(p.AID), clean)) {
				p.State = 0
				p.StateText = i18n.T("已禁用")
				break
			}
		}
		manager.esimCache[id] = info
	}
	manager.esimCacheMu.Unlock()
}

func (manager *Manager) removeCachedProfile(id, iccid string) {
	manager.esimCacheMu.Lock()
	info, ok := manager.esimCache[id]
	if ok {
		profiles := info.Profiles[:0]
		for _, profile := range info.Profiles {
			if profile.ICCID != iccid {
				profiles = append(profiles, profile)
			}
		}
		info.Profiles = profiles
		manager.esimCache[id] = info
	}
	manager.esimCacheMu.Unlock()
}

func (manager *Manager) renameCachedProfile(id, iccid, nickname string) {
	manager.esimCacheMu.Lock()
	info, ok := manager.esimCache[id]
	if ok {
		for index := range info.Profiles {
			if info.Profiles[index].ICCID == iccid {
				info.Profiles[index].Nickname = nickname
				break
			}
		}
		manager.esimCache[id] = info
	}
	manager.esimCacheMu.Unlock()
}

// recoverAfterProfileSwitch owns the post-commit SIM reset independently of the
// initiating HTTP request.
func (manager *Manager) recoverAfterProfileSwitch(ctx context.Context, id string) error {
	resetContext, cancelReset := context.WithTimeout(ctx, manager.longTimeout)
	if native, err := manager.powerCycleNativeQMISIM(resetContext, id); native {
		cancelReset()
		if err == nil {
			err = waitNativeQMIRecovery(ctx, time.Second)
		}
		// Native WWAN identity and profile verification are both QMI-backed.
		// Do not enter the AT refresh path: OpenStick firmware can accept the
		// switch while timing out every EC20-specific AT identity command.
		return err
	}
	cancelReset()
	var resetErr error
	if !manager.isPCSCDevice(id) {
		resetContext, cancelReset := context.WithTimeout(ctx, manager.commandTimeout*2)
		resetErr = manager.softResetForProfileSwitch(resetContext, id)
		cancelReset()
	}
	return errors.Join(resetErr, manager.refreshAfterProfileSwitchContext(ctx, id))
}

// refreshAfterProfileSwitch repopulates the device snapshot in the background
// after an eSIM profile switch.
func (manager *Manager) refreshAfterProfileSwitch(id string) {
	_ = manager.refreshAfterProfileSwitchContext(context.Background(), id)
}

func (manager *Manager) refreshAfterProfileSwitchContext(parent context.Context, id string) error {
	var lastErr error
	if manager.isPCSCDevice(id) {
		if err := waitNativeQMIRecovery(parent, 500*time.Millisecond); err != nil {
			return err
		}
		for attempt := 0; attempt < 5; attempt++ {
			ctx, cancel := context.WithTimeout(parent, manager.commandTimeout*2)
			_, _ = manager.Discover(ctx)
			_, err := manager.Refresh(ctx, id)
			cancel()
			if err == nil {
				return nil
			}
			lastErr = err
			if err := waitNativeQMIRecovery(parent, 500*time.Millisecond); err != nil {
				return err
			}
		}
		return fmt.Errorf("esim: refresh reader after profile recovery: %w", lastErr)
	}
	const (
		settle   = 1 * time.Second
		interval = 1 * time.Second
		attempts = 5
	)
	if err := waitNativeQMIRecovery(parent, settle); err != nil {
		return err
	}
	refreshTimeout := manager.longTimeout
	if refreshTimeout < manager.commandTimeout*2 {
		refreshTimeout = manager.commandTimeout * 2
	}
	for attempt := 0; attempt < attempts; attempt++ {
		ctx, cancel := context.WithTimeout(parent, refreshTimeout)
		_, err := manager.Refresh(ctx, id)
		cancel()
		if err == nil {
			return nil
		}
		lastErr = err
		if err := waitNativeQMIRecovery(parent, interval); err != nil {
			return err
		}
	}
	return fmt.Errorf("esim: refresh modem after profile recovery: %w", lastErr)
}

func (manager *Manager) isPCSCDevice(id string) bool {
	state, err := manager.lookup(id)
	if err != nil {
		return false
	}
	return manager.candidateFor(state).HardwareKind == pcsc.HardwareKind
}

// enableProfileResult extracts the EnableProfile result code (tag 80) from the
// ES10c response body. ok is false when no result code is present.
func enableProfileResult(payload []byte) (int, bool) {
	for _, node := range derFindAll(derParse(payload), 0x80) {
		if len(node.value) > 0 {
			return int(node.value[0]), true
		}
	}
	return 0, false
}

var (
	ErrESIMEnableProfileNotFound      = errors.New("esim: profile to enable was not found on the selected eUICC")
	ErrESIMProfileNotDisabled         = errors.New("esim: profile is not currently disabled")
	ErrESIMEnableDisallowedPolicy     = errors.New("esim: profile switch is not allowed by the active profile policy")
	ErrESIMWrongProfileReenabling     = errors.New("esim: profile cannot be re-enabled from the current profile state")
	ErrESIMEnableCATBusy              = errors.New("esim: card application toolkit is busy; retry enabling later")
	ErrESIMDisallowedByEnterpriseRule = errors.New("esim: profile switch is not allowed by enterprise rule")
	ErrESIMCommandError               = errors.New("esim: eUICC internal command error (commandError)")
	ErrESIMDisallowedForRPM           = errors.New("esim: profile switch is disallowed for roaming position management")
	ErrESIMNoEsimPortAvailable        = errors.New("esim: no eSIM port available on eUICC")
	ErrESIMEnableUndefined            = errors.New("esim: eUICC returned undefinedError while enabling this profile; the card did not provide a more specific reason")
)

// enableProfileResponseError maps the complete SGP.22 EnableProfileResult
// enumeration. In particular, 0x7F is undefinedError: it is a definite card
// rejection, but it does not prove that the subscription itself is unusable.
func enableProfileResponseError(result byte, payload []byte) error {
	raw := strings.ToUpper(hex.EncodeToString(payload))
	wrap := func(cause error) error {
		return fmt.Errorf("%w (result=0x%02X, raw %s)", cause, result, raw)
	}
	switch result {
	case 0:
		return nil
	case 1:
		return wrap(ErrESIMEnableProfileNotFound)
	case 2:
		return wrap(ErrESIMProfileNotDisabled)
	case 3:
		return wrap(ErrESIMEnableDisallowedPolicy)
	case 4:
		return wrap(ErrESIMWrongProfileReenabling)
	case 5:
		return wrap(ErrESIMEnableCATBusy)
	case 6:
		return wrap(ErrESIMDisallowedByEnterpriseRule)
	case 7:
		return wrap(ErrESIMCommandError)
	case 9:
		return wrap(ErrESIMDisallowedForRPM)
	case 10:
		return wrap(ErrESIMNoEsimPortAvailable)
	case 0x7F:
		return wrap(ErrESIMEnableUndefined)
	default:
		return fmt.Errorf("esim: eUICC rejected EnableProfile, result=0x%02X (raw %s)", result, raw)
	}
}

func profileSwitchVerificationTimeout(manager *Manager) time.Duration {
	// A slow EC20 can spend one long command timeout resetting, then several
	// snapshot attempts reopening its USB serial port. Keep the HTTP operation
	// alive for that recovery, with a practical floor for unusually slow hosts.
	timeout := manager.longTimeout*2 + 90*time.Second
	if timeout < 2*time.Minute {
		return 2 * time.Minute
	}
	return timeout
}

func profileSwitchRefreshProbeTimeout(manager *Manager) time.Duration {
	// Allow both standard ICCID commands to consume one ordinary command
	// timeout, plus a small window for the eUICC REFRESH to settle. Keep the
	// optimisation bounded so an older modem reaches its required reboot soon.
	timeout := manager.commandTimeout*2 + time.Second
	if timeout < 3*time.Second {
		return 3 * time.Second
	}
	if timeout > 10*time.Second {
		return 10 * time.Second
	}
	return timeout
}

func (manager *Manager) canVerifyProfileSwitchWithoutRestart(id string) bool {
	_, native, err := manager.nativeQMIControl(id)
	return err == nil && !native && !manager.isPCSCDevice(id)
}

// verifySwitchedICCID performs a fresh baseband read after recovery. An ES10c
// result of zero only means the eUICC accepted the operation; the state change
// is finalized by REFRESH/reset. The UI must not report success until the modem
// is actually exposing the requested ICCID.
func (manager *Manager) verifySwitchedICCID(ctx context.Context, id, expected string) error {
	return manager.verifySwitchedICCIDAttempts(ctx, id, expected, 6, 1*time.Second)
}

func (manager *Manager) verifySwitchedICCIDAttempts(
	ctx context.Context,
	id string,
	expected string,
	attempts int,
	interval time.Duration,
) error {
	expected = strings.TrimSpace(expected)
	var lastICCID string
	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		if control, native, nativeErr := manager.nativeQMIControl(id); native {
			if nativeErr != nil {
				lastErr = nativeErr
			} else {
				state, lookupErr := manager.lookup(id)
				if lookupErr != nil {
					lastErr = lookupErr
				} else {
					candidate := manager.candidateFor(state)
					candidate.QMIControl = control
					live, readErr := manager.readNativeQMIICCID(ctx, candidate)
					if readErr == nil {
						lastICCID = strings.TrimSpace(live)
						if lastICCID == expected {
							return nil
						}
						lastErr = fmt.Errorf("native QMI still reports ICCID %s", lastICCID)
					} else {
						lastErr = readErr
					}
				}
			}
		} else if nativeErr != nil {
			lastErr = nativeErr
		} else if manager.isPCSCDevice(id) {
			snapshot, err := manager.Refresh(ctx, id)
			if err == nil {
				lastICCID = strings.TrimSpace(snapshot.ICCID)
				if lastICCID == expected {
					return nil
				}
				err = fmt.Errorf("reader still reports ICCID %s", lastICCID)
			}
			lastErr = err
		} else {
			for _, command := range manager.identityICCIDCommands(id) {
				commandContext, cancel := context.WithTimeout(ctx, manager.commandTimeout)
				response, err := manager.ExecuteAT(commandContext, id, command)
				cancel()
				if err != nil {
					lastErr = err
					continue
				}
				live := parseICCIDIdentifier(response, iccidResponsePrefixes, 18, 22)
				if live == "" {
					lastErr = errors.New("modem response contained no valid ICCID")
					continue
				}
				lastICCID = live
				if live == expected {
					return nil
				}
				lastErr = fmt.Errorf("modem still reports ICCID %s", live)
				break
			}
		}
		if attempt+1 < attempts {
			select {
			case <-time.After(interval):
			case <-ctx.Done():
				return fmt.Errorf("esim: verify enabled profile %s: %w", expected, ctx.Err())
			}
		}
	}
	if lastICCID != "" {
		return fmt.Errorf("esim: EnableProfile was accepted but target ICCID %s did not become active after modem recovery (current ICCID %s)", expected, lastICCID)
	}
	return fmt.Errorf("esim: EnableProfile was accepted but target ICCID %s could not be verified after modem recovery: %w", expected, lastErr)
}
