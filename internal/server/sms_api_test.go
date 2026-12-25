package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"vocat/internal/developer"
	"vocat/internal/device"
	"vocat/internal/loghub"
	"vocat/internal/store"
)

type smsDeletionController struct {
	fakeDeviceController
	mu             sync.Mutex
	storedMessages []device.SMSMessage
	deleted        []string
}

func (controller *smsDeletionController) DeleteSMSFromStorageIfMatches(ctx context.Context, id, storage string, index int, rawPDU string) error {
	controller.mu.Lock()
	matched := false
	for _, message := range controller.storedMessages {
		if message.Storage == storage && message.Index == index && message.RawPDU == rawPDU {
			matched = true
		}
	}
	controller.mu.Unlock()
	if !matched {
		return errors.New("modem SMS slot changed before deletion")
	}
	return controller.DeleteSMSFromStorage(ctx, id, storage, index)
}

func (controller *smsDeletionController) ListSMS(context.Context, string) (device.SMSListing, error) {
	controller.mu.Lock()
	defer controller.mu.Unlock()
	return device.SMSListing{Messages: append([]device.SMSMessage(nil), controller.storedMessages...)}, nil
}

func (controller *smsDeletionController) DeleteSMSFromStorage(
	_ context.Context,
	_ string,
	storageName string,
	index int,
) error {
	controller.mu.Lock()
	defer controller.mu.Unlock()
	key := storageName + ":" + strconv.Itoa(index)
	controller.deleted = append(controller.deleted, key)
	remaining := controller.storedMessages[:0]
	for _, message := range controller.storedMessages {
		if message.Storage == storageName && message.Index == index {
			continue
		}
		remaining = append(remaining, message)
	}
	controller.storedMessages = remaining
	return nil
}

func TestSMSThreadAllDevicesUsesIMSIFilter(t *testing.T) {
	ctx := context.Background()
	database, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	for index, imsi := range []string{"imsi-a", "imsi-b"} {
		if _, err := database.SaveSMSMessage(ctx, store.SMSMessage{
			MessageID: "message-" + imsi,
			DeviceID:  "ec20",
			IMSI:      imsi,
			Peer:      "VOXI",
			Direction: "inbound",
			Body:      imsi,
			Timestamp: time.Unix(1_700_000_000+int64(index), 0),
		}); err != nil {
			t.Fatal(err)
		}
	}

	server := &Server{store: database}
	request := httptest.NewRequest(
		http.MethodGet,
		"/api/sms/thread?device_id=all&imsi=imsi-a&peer=VOXI",
		nil,
	)
	response := httptest.NewRecorder()
	server.handleSMSThread(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
	}
	var envelope struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	if len(envelope.Data) != 1 || envelope.Data[0]["imsi"] != "imsi-a" {
		t.Fatalf("thread data = %#v", envelope.Data)
	}
}

func TestNative410DoesNotUseModemSMSStorage(t *testing.T) {
	if supportsModemSMSStorage(store.Device{DeviceType: store.DeviceTypeWiFi410}) {
		t.Fatal("native OpenStick 410 unexpectedly enabled modem SMS storage polling")
	}
	if !supportsModemSMSStorage(store.Device{DeviceType: store.DeviceTypePCIeEC20EC25}) {
		t.Fatal("EC20 modem SMS storage polling was disabled")
	}
}

func TestSyncModemSMSDoesNotRelabelStoredMessageAfterProfileSwitch(t *testing.T) {
	ctx := context.Background()
	database, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	const (
		deviceID = "ec20-1"
		imei     = "867394042309830"
	)
	if err := database.UpsertDevice(ctx, store.Device{
		ID: deviceID, Name: "EC20", DeviceType: store.DeviceTypePCIeEC20EC25,
		ModemIMEI: imei, SMSEnabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	receivedAt := time.Unix(1_700_000_000, 0).UTC()
	storedMessage := device.SMSMessage{
		Index: 7, Storage: "ME", StorageStatus: device.SMSStatusReceivedUnread,
		Direction: device.SMSDirectionReceived, From: "JETPAC", Text: "hello",
		ServiceCenterTimestamp: &receivedAt, RawPDU: "001122334455",
	}
	server := &Server{store: database, logger: regionTestLogger()}
	server.devices = fakeDeviceController{
		entry: device.Device{ID: deviceID, Discovered: true, Snapshot: &device.Snapshot{
			DeviceID: deviceID, IMEI: imei, ICCID: "iccid-a", IMSI: "imsi-a",
			Phone: device.PhoneNumber{Number: "+441111"},
		}},
		smsMessages: []device.SMSMessage{storedMessage},
	}
	server.syncModemSMS(ctx, deviceID)

	server.devices = fakeDeviceController{
		entry: device.Device{ID: deviceID, Discovered: true, Snapshot: &device.Snapshot{
			DeviceID: deviceID, IMEI: imei, ICCID: "iccid-b", IMSI: "imsi-b",
			Phone: device.PhoneNumber{Number: "+442222"},
		}},
		smsMessages: []device.SMSMessage{storedMessage},
	}
	server.syncModemSMS(ctx, deviceID)

	messages, err := database.ListSMSMessages(ctx, store.SMSFilter{DeviceID: deviceID})
	if err != nil {
		t.Fatal(err)
	}
	if len(messages) != 1 || messages[0].ICCID != "iccid-a" ||
		messages[0].IMSI != "imsi-a" || messages[0].LocalPhone != "+441111" {
		t.Fatalf("message identity after profile B rescan = %#v", messages)
	}
}

func TestSMSThreadConfiguredDeviceUsesStableIMEI(t *testing.T) {
	ctx := context.Background()
	database, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	const imei = "867394042309830"
	if err := database.UpsertDevice(ctx, store.Device{
		ID: "ec20_2", Name: "EC20 renamed", ModemIMEI: imei,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := database.SaveSMSMessage(ctx, store.SMSMessage{
		MessageID: "before-rename", DeviceID: "ec20_1", ModemIMEI: imei,
		IMSI: "imsi-a", Peer: "VOXI", Direction: "inbound", Body: "history",
	}); err != nil {
		t.Fatal(err)
	}

	server := &Server{store: database}
	request := httptest.NewRequest(
		http.MethodGet,
		"/api/sms/thread?device_id=ec20_2&imsi=imsi-a&peer=VOXI",
		nil,
	)
	response := httptest.NewRecorder()
	server.handleSMSThread(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
	}
	var envelope struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	if len(envelope.Data) != 1 || envelope.Data[0]["modem_imei"] != imei {
		t.Fatalf("thread data = %#v", envelope.Data)
	}
}

func TestNormalizeSMSDeviceFilter(t *testing.T) {
	if got := normalizeSMSDeviceFilter(" ALL "); got != "" {
		t.Fatalf("all filter = %q", got)
	}
	if got := normalizeSMSDeviceFilter("EC20"); got != "EC20" {
		t.Fatalf("device filter = %q", got)
	}
}

func TestSupportsModemSMSStorageRejectsUSBReader(t *testing.T) {
	if supportsModemSMSStorage(store.Device{DeviceType: store.DeviceTypeUSBSIMReader}) {
		t.Fatal("USB SIM reader must not be polled with modem SMS AT commands")
	}
	if !supportsModemSMSStorage(store.Device{DeviceType: store.DeviceTypePCIeEC20EC25}) {
		t.Fatal("cellular modem should retain modem SMS storage synchronization")
	}
}

func TestSyncModemSMSLogsMultipartMessageOnlyOnceAcrossStoragesAndPolls(t *testing.T) {
	ctx := context.Background()
	database, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	const (
		deviceID = "ec20-1"
		imei     = "867394042309830"
	)
	if err := database.UpsertDevice(ctx, store.Device{
		ID: deviceID, Name: "EC20", DeviceType: store.DeviceTypePCIeEC20EC25,
		ModemIMEI: imei, SMSEnabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	receivedAt := time.Unix(1_700_000_000, 0).UTC()
	messages := make([]device.SMSMessage, 0, 6)
	for _, storageName := range []string{"SM", "ME"} {
		for sequence, body := range []string{"part one ", "part two ", "part three"} {
			messages = append(messages, device.SMSMessage{
				Index:                  sequence + 1,
				Storage:                storageName,
				StorageStatus:          device.SMSStatusReceivedUnread,
				Direction:              device.SMSDirectionReceived,
				From:                   "+447700900123",
				Text:                   body,
				Encoding:               device.SMSEncodingGSM7PDU,
				ServiceCenterTimestamp: &receivedAt,
				Concat: &device.SMSConcatInfo{
					Reference: 23,
					Total:     3,
					Sequence:  sequence + 1,
				},
				RawPDU: storageName + body,
			})
		}
	}
	hub := loghub.New(slog.NewTextHandler(io.Discard, nil), 100)
	server := &Server{
		store:  database,
		logger: slog.New(hub),
		devices: fakeDeviceController{
			entry: device.Device{
				ID: deviceID, Discovered: true,
				Snapshot: &device.Snapshot{DeviceID: deviceID, IMEI: imei, IMSI: "23433"},
			},
			smsMessages: messages,
		},
	}

	server.syncModemSMS(ctx, deviceID)
	server.syncModemSMS(ctx, deviceID)

	receivedLogs := hub.History(100, slog.LevelInfo, "cellular SMS received")
	if len(receivedLogs) != 1 {
		t.Fatalf("sms.received logs = %d, want 1: %#v", len(receivedLogs), receivedLogs)
	}
	parts := receivedLogs[0].Fields["parts"]
	if receivedLogs[0].Fields["event"] != "sms.received" || (parts != int64(3) && parts != 3) {
		t.Fatalf("received log fields = %#v", receivedLogs[0].Fields)
	}
	stored, err := database.ListSMSMessages(ctx, store.SMSFilter{DeviceID: deviceID})
	if err != nil {
		t.Fatal(err)
	}
	if len(stored) != 1 || stored[0].Body != "part one part two part three" {
		t.Fatalf("stored messages = %#v", stored)
	}
}

func TestSyncModemSMSSeparatesReusedConcatReferencesWithoutCursorChurn(t *testing.T) {
	ctx := context.Background()
	database, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	const (
		deviceID = "ec20-1"
		imei     = "867394042309830"
		peer     = "+447700900123"
	)
	if err := database.UpsertDevice(ctx, store.Device{
		ID: deviceID, Name: "EC20", DeviceType: store.DeviceTypePCIeEC20EC25,
		ModemIMEI: imei, SMSEnabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	receivedAt := time.Unix(1_700_000_000, 0).UTC()
	part := func(index, sequence int, body string) device.SMSMessage {
		return device.SMSMessage{
			Index: index, Storage: "SM", StorageStatus: device.SMSStatusReceivedUnread,
			Direction: device.SMSDirectionReceived, From: peer, Text: body,
			Encoding: device.SMSEncodingGSM7PDU, ServiceCenterTimestamp: &receivedAt,
			Concat: &device.SMSConcatInfo{Reference: 7, Total: 2, Sequence: sequence},
			RawPDU: body,
		}
	}
	messages := []device.SMSMessage{
		// Storage slot 21 and 43 contain unrelated messages that the modem did
		// not return in this filtered view. Multipart segments still belong to
		// the first segment's actual slot, rather than an inferred consecutive
		// slot number.
		part(20, 1, "old-a "), part(25, 2, "old-b"),
		part(42, 1, "new-a "), part(47, 2, "new-b"),
	}
	server := &Server{
		store: database, logger: regionTestLogger(),
		devices: fakeDeviceController{
			entry: device.Device{ID: deviceID, Discovered: true,
				Snapshot: &device.Snapshot{DeviceID: deviceID, IMEI: imei, IMSI: "23433"}},
			smsMessages: messages,
		},
	}

	server.syncModemSMS(ctx, deviceID)
	first, err := database.ListSMSMessages(ctx, store.SMSFilter{DeviceID: deviceID})
	if err != nil || len(first) != 2 {
		t.Fatalf("first sync messages = %#v, %v", first, err)
	}
	latest, err := database.LatestSMSMessageID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	server.syncModemSMS(ctx, deviceID)
	second, err := database.ListSMSMessages(ctx, store.SMSFilter{DeviceID: deviceID})
	if err != nil || len(second) != 2 {
		t.Fatalf("second sync messages = %#v, %v", second, err)
	}
	fresh, err := database.ListInboundSMSAfterID(ctx, latest, 10)
	if err != nil || len(fresh) != 0 {
		t.Fatalf("notification rows after repeated scan = %#v, %v", fresh, err)
	}
}

func TestDeleteSMSRemovesModemCopyBeforeDatabaseRow(t *testing.T) {
	ctx := context.Background()
	database, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	const (
		deviceID = "ec20-1"
		imei     = "867394042309830"
	)
	if err := database.UpsertDevice(ctx, store.Device{
		ID: deviceID, Name: "EC20", DeviceType: store.DeviceTypePCIeEC20EC25,
		ModemIMEI: imei, SMSEnabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	receivedAt := time.Unix(1_700_000_000, 0).UTC()
	modemMessages := make([]device.SMSMessage, 0, 6)
	for _, storageName := range []string{"SM", "ME"} {
		for sequence, body := range []string{"cloud offer ", "claim link ", "reply R"} {
			modemMessages = append(modemMessages, device.SMSMessage{
				Index: sequence + 1, Storage: storageName,
				StorageStatus: device.SMSStatusReceivedUnread,
				Direction:     device.SMSDirectionReceived,
				From:          "+447700900123", Text: body,
				Encoding:               device.SMSEncodingGSM7PDU,
				ServiceCenterTimestamp: &receivedAt,
				Concat: &device.SMSConcatInfo{
					Reference: 23, Total: 3, Sequence: sequence + 1,
				},
				RawPDU: storageName + body,
			})
		}
	}
	controller := &smsDeletionController{
		fakeDeviceController: fakeDeviceController{entry: device.Device{
			ID: deviceID, Discovered: true,
			Snapshot: &device.Snapshot{DeviceID: deviceID, IMEI: imei, IMSI: "23433"},
		}},
		storedMessages: modemMessages,
	}
	hub := loghub.New(slog.NewTextHandler(io.Discard, nil), 100)
	server := &Server{store: database, logger: slog.New(hub), devices: controller}
	server.syncModemSMS(ctx, deviceID)
	stored, err := database.ListSMSMessages(ctx, store.SMSFilter{DeviceID: deviceID})
	if err != nil || len(stored) != 1 {
		t.Fatalf("initial stored messages = %#v, %v", stored, err)
	}
	deletedID := stored[0].ID
	controller.mu.Lock()
	syncDeleted := append([]string(nil), controller.deleted...)
	remainingAfterSync := len(controller.storedMessages)
	controller.mu.Unlock()
	sort.Strings(syncDeleted)
	wantDeleted := []string{"ME:1", "ME:2", "ME:3", "SM:1", "SM:2", "SM:3"}
	if strings.Join(syncDeleted, ",") != strings.Join(wantDeleted, ",") || remainingAfterSync != 0 {
		t.Fatalf("sync modem deletion = %v, remaining = %d", syncDeleted, remainingAfterSync)
	}

	request := httptest.NewRequest(http.MethodDelete, "/api/sms/messages/"+strconv.FormatInt(deletedID, 10), nil)
	response := httptest.NewRecorder()
	server.handleSMSMessage(response, request, strconv.FormatInt(deletedID, 10))
	if response.Code != http.StatusOK {
		t.Fatalf("delete status = %d, body = %s", response.Code, response.Body.String())
	}

	server.syncModemSMS(ctx, deviceID)
	stored, err = database.ListSMSMessages(ctx, store.SMSFilter{DeviceID: deviceID})
	if err != nil || len(stored) != 0 {
		t.Fatalf("messages after delete and resync = %#v, %v", stored, err)
	}
	fresh, err := database.ListInboundSMSAfterID(ctx, deletedID, 10)
	if err != nil || len(fresh) != 0 {
		t.Fatalf("notification rows after delete and resync = %#v, %v", fresh, err)
	}
	if logs := hub.History(100, slog.LevelInfo, "cellular SMS received"); len(logs) != 1 {
		t.Fatalf("sms.received logs after delete and resync = %d, want 1", len(logs))
	}
}

func TestDeleteSMSWithoutDeviceConfig(t *testing.T) {
	ctx := context.Background()
	database, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	message, err := database.SaveSMSMessage(ctx, store.SMSMessage{
		DeviceID: "removed-device", ModemIMEI: "867394042309830",
		MessageID: "modem:history", Source: "cellular_at",
		Peer: "VOXI", Direction: "inbound", Body: "history",
	})
	if err != nil {
		t.Fatal(err)
	}
	server := &Server{store: database, devices: fakeDeviceController{}}
	if err := server.deleteSMSMessages(ctx, []store.SMSMessage{message}); err != nil {
		t.Fatal(err)
	}
	if _, err := database.SMSMessage(ctx, message.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("SMS after deletion: %v, want store.ErrNotFound", err)
	}
}

func TestSyncModemSMSClearsPersistedModemSlots(t *testing.T) {
	ctx := context.Background()
	database, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	const (
		deviceID = "ec20-1"
		imei     = "867394042309830"
	)
	if err := database.UpsertDevice(ctx, store.Device{
		ID: deviceID, Name: "EC20", DeviceType: store.DeviceTypePCIeEC20EC25,
		ModemIMEI: imei, SMSEnabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	receivedAt := time.Unix(1_700_000_000, 0).UTC()
	controller := &smsDeletionController{
		fakeDeviceController: fakeDeviceController{entry: device.Device{
			ID: deviceID, Discovered: true,
			Snapshot: &device.Snapshot{DeviceID: deviceID, IMEI: imei, IMSI: "23433"},
		}},
		storedMessages: []device.SMSMessage{{
			Index: 4, Storage: "ME", StorageStatus: device.SMSStatusReceivedUnread,
			Direction: device.SMSDirectionReceived, From: "+447700900123", Text: "hello",
			Encoding: device.SMSEncodingGSM7PDU, ServiceCenterTimestamp: &receivedAt, RawPDU: "ME-hello",
		}},
	}
	server := &Server{store: database, logger: regionTestLogger(), devices: controller}
	server.syncModemSMS(ctx, deviceID)
	controller.mu.Lock()
	remaining := len(controller.storedMessages)
	deleted := append([]string(nil), controller.deleted...)
	controller.mu.Unlock()
	if remaining != 0 || strings.Join(deleted, ",") != "ME:4" {
		t.Fatalf("remaining = %d, deleted = %v", remaining, deleted)
	}
	stored, err := database.ListSMSMessages(ctx, store.SMSFilter{DeviceID: deviceID})
	if err != nil || len(stored) != 1 || stored[0].Body != "hello" {
		t.Fatalf("stored = %#v, %v", stored, err)
	}
}

func TestSyncModemSMSKeepsModemSlotsWhenAutoClearDisabled(t *testing.T) {
	ctx := context.Background()
	database, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if err := developer.SetAutoClearModemStorage(ctx, database, false); err != nil {
		t.Fatal(err)
	}
	const deviceID = "ec20-1"
	if err := database.UpsertDevice(ctx, store.Device{
		ID: deviceID, Name: "EC20", DeviceType: store.DeviceTypePCIeEC20EC25,
		ModemIMEI: "867394042309830", SMSEnabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	receivedAt := time.Unix(1_700_000_000, 0).UTC()
	controller := &smsDeletionController{
		fakeDeviceController: fakeDeviceController{entry: device.Device{
			ID: deviceID, Discovered: true,
			Snapshot: &device.Snapshot{DeviceID: deviceID, IMEI: "867394042309830", IMSI: "23433"},
		}},
		storedMessages: []device.SMSMessage{{
			Index: 4, Storage: "ME", StorageStatus: device.SMSStatusReceivedUnread,
			Direction: device.SMSDirectionReceived, From: "+447700900123", Text: "hello",
			Encoding: device.SMSEncodingGSM7PDU, ServiceCenterTimestamp: &receivedAt, RawPDU: "ME-hello",
		}},
	}
	server := &Server{store: database, logger: regionTestLogger(), devices: controller}
	server.syncModemSMS(ctx, deviceID)
	controller.mu.Lock()
	remaining := len(controller.storedMessages)
	deleted := len(controller.deleted)
	controller.mu.Unlock()
	if remaining != 1 || deleted != 0 {
		t.Fatalf("remaining = %d, deleted = %d", remaining, deleted)
	}
}

func TestSyncModemSMSPreservesUnknownSenderAndModemCopy(t *testing.T) {
	ctx := context.Background()
	database, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	const deviceID = "ec20-1"
	if err := database.UpsertDevice(ctx, store.Device{
		ID: deviceID, Name: "EC20", DeviceType: store.DeviceTypePCIeEC20EC25, SMSEnabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	controller := &smsDeletionController{
		fakeDeviceController: fakeDeviceController{entry: device.Device{
			ID: deviceID, Discovered: true,
			Snapshot: &device.Snapshot{DeviceID: deviceID, IMEI: "867394042309830"},
		}},
		storedMessages: []device.SMSMessage{{
			Index: 9, Storage: "ME", StorageStatus: device.SMSStatusReceivedUnread,
			Direction: device.SMSDirectionReceived, Text: "no peer",
			Encoding: device.SMSEncodingGSM7PDU, RawPDU: "orphan",
		}},
	}
	server := &Server{store: database, logger: regionTestLogger(), devices: controller}
	server.syncModemSMS(ctx, deviceID)
	controller.mu.Lock()
	remaining := len(controller.storedMessages)
	deleted := len(controller.deleted)
	controller.mu.Unlock()
	if remaining != 1 || deleted != 0 {
		t.Fatalf("remaining = %d, deleted = %d", remaining, deleted)
	}
	stored, err := database.ListSMSMessages(ctx, store.SMSFilter{DeviceID: deviceID})
	if err != nil || len(stored) != 1 || stored[0].Peer != "未知发送方" || store.SMSDecodeError(stored[0].Extra) == "" {
		t.Fatalf("stored = %#v, %v", stored, err)
	}
}

func TestSyncModemSMSKeepsUnmatchedDeliveryReports(t *testing.T) {
	ctx := context.Background()
	database, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	const (
		deviceID = "ec20-1"
		imei     = "867394042309830"
	)
	if err := database.UpsertDevice(ctx, store.Device{
		ID: deviceID, Name: "EC20", DeviceType: store.DeviceTypePCIeEC20EC25,
		ModemIMEI: imei, SMSEnabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	reference := 42
	status := 0
	controller := &smsDeletionController{
		fakeDeviceController: fakeDeviceController{entry: device.Device{
			ID: deviceID, Discovered: true,
			Snapshot: &device.Snapshot{DeviceID: deviceID, IMEI: imei, IMSI: "23433"},
		}},
		storedMessages: []device.SMSMessage{{
			Index: 8, Storage: "ME", StorageStatus: device.SMSStatusReceivedUnread,
			Direction: device.SMSDirectionStatusReport, To: "+447700900123",
			MessageReference: &reference, StatusCode: &status, DeliveryStatus: "delivered",
			Encoding: device.SMSEncodingGSM7PDU, RawPDU: "report-unmatched",
		}},
	}
	server := &Server{store: database, logger: regionTestLogger(), devices: controller}
	server.syncModemSMS(ctx, deviceID)
	controller.mu.Lock()
	remaining := len(controller.storedMessages)
	deleted := len(controller.deleted)
	controller.mu.Unlock()
	if remaining != 1 || deleted != 0 {
		t.Fatalf("remaining = %d, deleted = %d", remaining, deleted)
	}
}

func TestSyncModemSMSClearsMatchedDeliveryReports(t *testing.T) {
	ctx := context.Background()
	database, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	const (
		deviceID = "ec20-1"
		imei     = "867394042309830"
		imsi     = "23433"
		peer     = "+447700900123"
	)
	if err := database.UpsertDevice(ctx, store.Device{
		ID: deviceID, Name: "EC20", DeviceType: store.DeviceTypePCIeEC20EC25,
		ModemIMEI: imei, SMSEnabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := database.SaveSMSMessage(ctx, store.SMSMessage{
		MessageID: "outbound-1", DeviceID: deviceID, ModemIMEI: imei, IMSI: imsi,
		Peer: peer, Direction: "outbound", Body: "ping", Source: "cellular_at",
		Timestamp: time.Unix(1_700_000_000, 0).UTC(), Extra: json.RawMessage(`{"message_reference":42}`),
	}); err != nil {
		t.Fatal(err)
	}
	reference := 42
	status := 0
	controller := &smsDeletionController{
		fakeDeviceController: fakeDeviceController{entry: device.Device{
			ID: deviceID, Discovered: true,
			Snapshot: &device.Snapshot{DeviceID: deviceID, IMEI: imei, IMSI: imsi},
		}},
		storedMessages: []device.SMSMessage{{
			Index: 8, Storage: "ME", StorageStatus: device.SMSStatusReceivedUnread,
			Direction: device.SMSDirectionStatusReport, To: peer,
			MessageReference: &reference, StatusCode: &status, DeliveryStatus: "delivered",
			Encoding: device.SMSEncodingGSM7PDU, RawPDU: "report-matched",
		}},
	}
	server := &Server{store: database, logger: regionTestLogger(), devices: controller}
	server.syncModemSMS(ctx, deviceID)
	controller.mu.Lock()
	remaining := len(controller.storedMessages)
	deleted := append([]string(nil), controller.deleted...)
	controller.mu.Unlock()
	if remaining != 0 || strings.Join(deleted, ",") != "ME:8" {
		t.Fatalf("remaining = %d, deleted = %v", remaining, deleted)
	}
}

func TestSMSSettingsAPITogglesAutoClear(t *testing.T) {
	ctx := context.Background()
	database, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	server := &Server{store: database, logger: regionTestLogger(), maxRequestBodyBytes: 4096}
	get := httptest.NewRecorder()
	server.handleSMSSettings(get, httptest.NewRequest(http.MethodGet, "/api/settings/sms", nil))
	if get.Code != http.StatusOK || !strings.Contains(get.Body.String(), `"auto_clear_modem_storage":true`) {
		t.Fatalf("default GET = %d %s", get.Code, get.Body.String())
	}
	put := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPut, "/api/settings/sms", strings.NewReader(`{"auto_clear_modem_storage":false}`))
	request.Header.Set("Content-Type", "application/json")
	server.handleSMSSettings(put, request)
	if put.Code != http.StatusOK {
		t.Fatalf("PUT status = %d, body=%s", put.Code, put.Body.String())
	}
	if developer.AutoClearModemStorage(ctx, database) {
		t.Fatal("auto-clear should be disabled after PUT")
	}
}

func TestSMSSendOutcome(t *testing.T) {
	tests := []struct {
		name      string
		all       bool
		accepted  int
		total     int
		delivered bool
		want      string
	}{
		{name: "delivered", all: true, accepted: 1, total: 1, delivered: true, want: "delivered"},
		{name: "accepted but unconfirmed", all: true, accepted: 2, total: 2, want: "accepted_unconfirmed"},
		{name: "partial", accepted: 1, total: 2, want: "partial"},
		{name: "failed", total: 1, want: "failed"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := smsSendOutcome(test.all, test.accepted, test.total, test.delivered); got != test.want {
				t.Fatalf("smsSendOutcome() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestBlockedSMSDestination(t *testing.T) {
	tests := []struct {
		name  string
		phone string
		block bool
	}{
		{"e164 china", "+8613800138000", true},
		{"no plus china", "8613800138000", true},
		{"international prefix china", "008613800138000", true},
		{"spaced china", "+86 138 0013 8000", true},
		{"dashed china", "+86-138-0013-8000", true},
		{"us e164", "+12025550177", false},
		{"us no plus", "12025550177", false},
		{"uk e164", "+447700900123", false},
		{"italy", "+393331234567", false},
		{"russia", "+79161234567", false},
		{"japan", "+819012345678", false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			blocked, _ := device.BlockedSMSDestination(test.phone)
			if blocked != test.block {
				t.Fatalf("device.BlockedSMSDestination(%q) blocked = %v, want %v", test.phone, blocked, test.block)
			}
		})
	}
}

func TestHandleSMSSendEnforcesGlobalHourlyLimit(t *testing.T) {
	ctx := context.Background()
	database, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if err := developer.SetSMSHourlyLimit(ctx, database, 1); err != nil {
		t.Fatal(err)
	}
	if err := database.UpsertDevice(ctx, store.Device{ID: "ec20_1", Name: "EC20"}); err != nil {
		t.Fatal(err)
	}
	if reservation, err := database.ReserveSMSSend(ctx, "another-device", 1, time.Now().UTC()); err != nil || !reservation.Allowed {
		t.Fatalf("seed global SMS reservation = %+v, %v", reservation, err)
	}
	server := &Server{
		store:               database,
		logger:              regionTestLogger(),
		maxRequestBodyBytes: 4096,
		devices: fakeDeviceController{entry: device.Device{
			ID:         "ec20_1",
			Discovered: true,
			Snapshot:   &device.Snapshot{DeviceID: "ec20_1"},
		}},
	}
	request := httptest.NewRequest(
		http.MethodPost,
		"/api/sms/send",
		strings.NewReader(`{"device_id":"ec20_1","phone":"+447700900123","message":"hello"}`),
	)
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	server.handleSMSSend(response, request)
	if response.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429; body=%s", response.Code, response.Body.String())
	}
	if response.Header().Get("Retry-After") == "" {
		t.Fatal("Retry-After header is missing")
	}
	var envelope errorEnvelope
	if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	if envelope.Error.Code != "sms_rate_limited" {
		t.Fatalf("error code = %q, want sms_rate_limited", envelope.Error.Code)
	}
}

type smsArrivalController struct {
	fakeDeviceController
	arrivals chan struct{}
	listed   chan string
}

func (controller smsArrivalController) SMSArrivals() <-chan struct{} {
	return controller.arrivals
}

func (controller smsArrivalController) ListSMS(_ context.Context, physicalID string) (device.SMSListing, error) {
	controller.listed <- physicalID
	return device.SMSListing{}, nil
}

func TestSMSSyncLoopScansModemOnArrivalEvent(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	database, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	const deviceID = "ec20-1"
	if err := database.UpsertDevice(ctx, store.Device{
		ID: deviceID, Name: "EC20", DeviceType: store.DeviceTypePCIeEC20EC25, SMSEnabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	controller := smsArrivalController{
		fakeDeviceController: fakeDeviceController{entry: device.Device{
			ID: deviceID, Discovered: true, Snapshot: &device.Snapshot{DeviceID: deviceID},
		}},
		arrivals: make(chan struct{}, 1),
		listed:   make(chan string, 4),
	}
	server := &Server{store: database, logger: regionTestLogger(), devices: controller}
	done := make(chan struct{})
	go func() {
		defer close(done)
		server.StartSMSSyncLoop(ctx, time.Hour)
	}()

	controller.arrivals <- struct{}{}
	select {
	case physicalID := <-controller.listed:
		if physicalID != deviceID {
			t.Fatalf("scanned %q, want %q", physicalID, deviceID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("SMS arrival event did not trigger a modem scan")
	}
	cancel()
	<-done
}

const (
	multipartDeviceID = "ec20-1"
	multipartIMEI     = "867394042309830"
	multipartPeer     = "+447700900123"
)

type multipartSyncFixture struct {
	t          *testing.T
	ctx        context.Context
	database   *store.Store
	controller *smsDeletionController
	server     *Server
}

func newMultipartSyncFixture(t *testing.T, stored ...device.SMSMessage) *multipartSyncFixture {
	t.Helper()
	ctx := context.Background()
	database, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if err := database.UpsertDevice(ctx, store.Device{
		ID: multipartDeviceID, Name: "EC20", DeviceType: store.DeviceTypePCIeEC20EC25,
		ModemIMEI: multipartIMEI, SMSEnabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	controller := &smsDeletionController{
		fakeDeviceController: fakeDeviceController{entry: device.Device{
			ID: multipartDeviceID, Discovered: true,
			Snapshot: &device.Snapshot{DeviceID: multipartDeviceID, IMEI: multipartIMEI, IMSI: "23433"},
		}},
		storedMessages: stored,
	}
	return &multipartSyncFixture{
		t: t, ctx: ctx, database: database, controller: controller,
		server: &Server{store: database, logger: regionTestLogger(), devices: controller},
	}
}

// scan runs one modem sync and returns every slot deleted so far, sorted.
func (fixture *multipartSyncFixture) scan() []string {
	fixture.server.syncModemSMS(fixture.ctx, multipartDeviceID)
	fixture.controller.mu.Lock()
	defer fixture.controller.mu.Unlock()
	deleted := append([]string(nil), fixture.controller.deleted...)
	sort.Strings(deleted)
	return deleted
}

func (fixture *multipartSyncFixture) stored() []store.SMSMessage {
	fixture.t.Helper()
	stored, err := fixture.database.ListSMSMessages(fixture.ctx, store.SMSFilter{DeviceID: multipartDeviceID})
	if err != nil {
		fixture.t.Fatal(err)
	}
	return stored
}

func multipartSegment(index, sequence int, body string, scts *time.Time) device.SMSMessage {
	return device.SMSMessage{
		Index: index, Storage: "SM", StorageStatus: device.SMSStatusReceivedUnread,
		Direction: device.SMSDirectionReceived, From: multipartPeer, Text: body,
		Encoding: device.SMSEncodingGSM7PDU, ServiceCenterTimestamp: scts,
		Concat: &device.SMSConcatInfo{Reference: 41, Total: 2, Sequence: sequence},
		RawPDU: "SM-" + body,
	}
}

func TestSyncModemSMSKeepsIncompleteMultipartSegmentsUntilMerged(t *testing.T) {
	// An old SCTS must not expire the hold: it counts from when VoCat first
	// stored the group.
	receivedAt := time.Unix(1_700_000_000, 0).UTC()
	plain := device.SMSMessage{
		Index: 2, Storage: "SM", StorageStatus: device.SMSStatusReceivedUnread,
		Direction: device.SMSDirectionReceived, From: "+447700900999", Text: "plain",
		Encoding: device.SMSEncodingGSM7PDU, ServiceCenterTimestamp: &receivedAt,
		RawPDU: "SM-plain",
	}
	fixture := newMultipartSyncFixture(t, plain, multipartSegment(3, 1, "part one ", &receivedAt))

	// An arrival-triggered scan can run before the second segment is stored.
	// A complete single-part SMS in the same scan is still cleared.
	if deleted := fixture.scan(); strings.Join(deleted, ",") != "SM:2" {
		t.Fatalf("first scan deleted %v, want only the single-part SM:2", deleted)
	}
	fixture.controller.mu.Lock()
	fixture.controller.storedMessages = append(fixture.controller.storedMessages, multipartSegment(4, 2, "part two", &receivedAt))
	fixture.controller.mu.Unlock()
	if deleted := fixture.scan(); strings.Join(deleted, ",") != "SM:2,SM:3,SM:4" {
		t.Fatalf("second scan deleted %v", deleted)
	}
	stored := fixture.stored()
	var multipart []store.SMSMessage
	for _, message := range stored {
		if message.Peer == multipartPeer {
			multipart = append(multipart, message)
		}
	}
	if len(stored) != 2 || len(multipart) != 1 || multipart[0].Body != "part one part two" ||
		!store.ConcatSMSReadyToNotify(multipart[0].MessageID, multipart[0].Extra) {
		t.Fatalf("stored messages = %#v", stored)
	}
}

func TestSyncModemSMSMergesSegmentStoredBelowItsFirstSegment(t *testing.T) {
	// Segment 2 arrives first and takes the lower slot; segment 1 lands above it
	// in the next arrival-triggered scan.
	receivedAt := time.Unix(1_700_000_000, 0).UTC()
	fixture := newMultipartSyncFixture(t, multipartSegment(0, 2, "part two", &receivedAt))
	if deleted := fixture.scan(); len(deleted) != 0 {
		t.Fatalf("first scan deleted %v, want the lone segment kept", deleted)
	}
	fixture.controller.mu.Lock()
	fixture.controller.storedMessages = append(fixture.controller.storedMessages, multipartSegment(1, 1, "part one ", &receivedAt))
	fixture.controller.mu.Unlock()
	if deleted := fixture.scan(); strings.Join(deleted, ",") != "SM:0,SM:1" {
		t.Fatalf("second scan deleted %v", deleted)
	}
	stored := fixture.stored()
	if len(stored) != 1 || stored[0].Body != "part one part two" ||
		!store.ConcatSMSReadyToNotify(stored[0].MessageID, stored[0].Extra) {
		t.Fatalf("stored messages = %#v", stored)
	}
}

func TestSyncModemSMSKeepsReadStateOfSupersededPendingSegment(t *testing.T) {
	receivedAt := time.Unix(1_700_000_000, 0).UTC()
	fixture := newMultipartSyncFixture(t, multipartSegment(0, 2, "part two", &receivedAt))
	fixture.scan()
	pending := fixture.stored()
	if len(pending) != 1 {
		t.Fatalf("stored messages = %#v, want the pending segment", pending)
	}
	if err := fixture.database.MarkSMSMessagesRead(fixture.ctx, []int64{pending[0].ID}); err != nil {
		t.Fatal(err)
	}
	fixture.controller.mu.Lock()
	fixture.controller.storedMessages = append(fixture.controller.storedMessages, multipartSegment(1, 1, "part one ", &receivedAt))
	fixture.controller.mu.Unlock()
	fixture.scan()
	if stored := fixture.stored(); len(stored) != 1 || !stored[0].Read {
		t.Fatalf("stored messages = %#v, want one read row", stored)
	}
}

func TestSyncModemSMSMergesSegmentBelowFirstSegmentWithoutAutoClear(t *testing.T) {
	receivedAt := time.Unix(1_700_000_000, 0).UTC()
	fixture := newMultipartSyncFixture(t, multipartSegment(0, 2, "part two", &receivedAt))
	if err := developer.SetAutoClearModemStorage(fixture.ctx, fixture.database, false); err != nil {
		t.Fatal(err)
	}
	fixture.scan()
	fixture.controller.mu.Lock()
	fixture.controller.storedMessages = append(fixture.controller.storedMessages, multipartSegment(1, 1, "part one ", &receivedAt))
	fixture.controller.mu.Unlock()
	if deleted := fixture.scan(); len(deleted) != 0 {
		t.Fatalf("deleted %v with auto-clear off", deleted)
	}
	if stored := fixture.stored(); len(stored) != 1 || stored[0].Body != "part one part two" {
		t.Fatalf("stored messages = %#v, want the pending copy gone", stored)
	}
}

func TestSyncModemSMSKeepsLowerSegmentOfAnotherSubmissionApart(t *testing.T) {
	// Segment 2 of an older message that reused the reference waits in slot 0;
	// segment 1 of a newer one lands in slot 1. They must not be merged.
	older := time.Unix(1_700_000_000, 0).UTC()
	newer := older.Add(3 * time.Hour)
	fixture := newMultipartSyncFixture(t, multipartSegment(0, 2, "old two", &older))
	fixture.scan()
	fixture.controller.mu.Lock()
	fixture.controller.storedMessages = append(fixture.controller.storedMessages, multipartSegment(1, 1, "new one ", &newer))
	fixture.controller.mu.Unlock()
	if deleted := fixture.scan(); len(deleted) != 0 {
		t.Fatalf("deleted %v, want both incomplete segments kept", deleted)
	}
	stored := fixture.stored()
	if len(stored) != 2 {
		t.Fatalf("stored messages = %#v, want two separate incomplete rows", stored)
	}
	for _, message := range stored {
		if store.ConcatSMSReadyToNotify(message.MessageID, message.Extra) {
			t.Fatalf("row %q marked complete", message.MessageID)
		}
	}
}

func TestSyncModemSMSKeepsFirstSeenTimeOfSupersededPendingSegment(t *testing.T) {
	// A 3-part message: segment 2 was saved under a pending id long ago; segment 1
	// arrives below it while segment 3 is still missing. The hold counts from the
	// pending row's first sighting.
	receivedAt := time.Unix(1_700_000_000, 0).UTC()
	part := func(index, sequence int, body string) device.SMSMessage {
		segment := multipartSegment(index, sequence, body, &receivedAt)
		segment.Concat = &device.SMSConcatInfo{Reference: 41, Total: 3, Sequence: sequence}
		return segment
	}
	two := part(0, 2, "two ")
	fixture := newMultipartSyncFixture(t, two)
	pendingSource := modemSMSConcatSources([]device.SMSMessage{two})[modemSMSStorageKey(two)]
	firstSeen := time.Now().Add(-2 * time.Hour).Truncate(time.Second).UTC()
	extra, err := json.Marshal(map[string]any{"concat": two.Concat, "modem_record_id": modemSMSRecordID(two)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.database.SaveModemSMSMessage(fixture.ctx, store.SMSMessage{
		MessageID: modemSMSMessageID(two, multipartIMEI, multipartDeviceID, multipartPeer, pendingSource),
		DeviceID:  multipartDeviceID, ModemIMEI: multipartIMEI, Peer: multipartPeer, Direction: "inbound",
		Body: two.Text, Source: "cellular_at", PartsTotal: 3, Extra: extra, CreatedAt: firstSeen,
	}, modemSMSRecordID(two)); err != nil {
		t.Fatal(err)
	}
	fixture.controller.mu.Lock()
	fixture.controller.storedMessages = append(fixture.controller.storedMessages, part(1, 1, "one "))
	fixture.controller.mu.Unlock()
	fixture.scan()
	stored := fixture.stored()
	if len(stored) != 1 || !stored[0].CreatedAt.Equal(firstSeen) {
		t.Fatalf("stored messages = %#v, want one row first seen at %v", stored, firstSeen)
	}
}

func TestSyncModemSMSClearsStaleIncompleteMultipart(t *testing.T) {
	// The carrier lost segment 2 and segment 1's SCTS failed to decode. VoCat
	// first stored the group longer ago than the default hold limit.
	segment := multipartSegment(3, 1, "part one ", nil)
	fixture := newMultipartSyncFixture(t, segment)
	concatSource := modemSMSConcatSources([]device.SMSMessage{segment})[modemSMSStorageKey(segment)]
	extra, err := json.Marshal(map[string]any{"concat": segment.Concat})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.database.SaveSMSMessage(fixture.ctx, store.SMSMessage{
		MessageID: modemSMSMessageID(segment, multipartIMEI, multipartDeviceID, multipartPeer, concatSource),
		DeviceID:  multipartDeviceID, ModemIMEI: multipartIMEI, Peer: multipartPeer, Direction: "inbound",
		Body: segment.Text, Source: "cellular_at", PartsTotal: 2, Extra: extra,
		CreatedAt: time.Now().Add(-modemSMSIncompleteHoldLimit - time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	if deleted := fixture.scan(); strings.Join(deleted, ",") != "SM:3" {
		t.Fatalf("deleted = %v, want the stale incomplete segment SM:3", deleted)
	}
	if stored := fixture.stored(); len(stored) != 1 || store.ConcatSMSReadyToNotify(stored[0].MessageID, stored[0].Extra) {
		t.Fatalf("stored messages = %#v, want one incomplete, non-notifiable row", stored)
	}
}
