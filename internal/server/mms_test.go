package server

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"vocat/internal/store"
	"vocat/internal/vowifi"
)

const (
	testMMSIMSI = "310260123456789"
	testMMSPNG  = "\x89PNG\r\n\x1a\n0000"
)

type testMMSTunnel struct {
	address string
	closed  *int
}

func (tunnel testMMSTunnel) DialContext(ctx context.Context, _, _ string) (net.Conn, error) {
	return new(net.Dialer).DialContext(ctx, "tcp", tunnel.address)
}

func (tunnel testMMSTunnel) Close(context.Context) error {
	*tunnel.closed++
	return nil
}

func testMMSNotification(expirySeconds byte) []byte {
	payload := append([]byte{1, 6, 1, 0xbe, 0x8c, 0x82, 0x98}, "T1\x00\x8d\x92"...)
	payload = append(payload, 0x88, 3, 0x81, 1, expirySeconds, 0x83)
	return append(payload, "http://mmsc4:8002/x\x00"...)
}

func testMMSContent() []byte {
	part := func(headers, data string) string {
		return string([]byte{byte(len(headers)), byte(len(data))}) + headers + data
	}
	return []byte("\x8c\x84\x98T1\x00\x8d\x92\x89\x0e\x80+15551230000\x00\x96Photo\x00\x84\xa3\x03" +
		part("\x03\x83\x81\xea", "hello 图") +
		part("image/png\x00\x8epic.png\x00", testMMSPNG) +
		part("text/html\x00\x8ex.html\x00", "<script>"))
}

// saveTestMMSSMS stores a notification the way an IMS delivery does: the
// readable body has already lost the download address.
func saveTestMMSSMS(t *testing.T, database *store.Store, id string, expirySeconds byte) store.SMSMessage {
	t.Helper()
	userData := testMMSNotification(expirySeconds)
	tpdu := append([]byte{0x04, 0x04, 0x81, 0x32, 0x00, 0x00, 0x04, 0x62, 0x21, 0x22, 0x90, 0x25, 0x54, 0x00, byte(len(userData))}, userData...)
	extra, _ := json.Marshal(map[string]any{"encoding": "wap_push", "raw_tpdu": strings.ToUpper(hex.EncodeToString(tpdu))})
	message, err := database.SaveSMSMessage(context.Background(), store.SMSMessage{
		MessageID: id, DeviceID: "ec20", ICCID: testProfileICCID, IMSI: testMMSIMSI, Peer: "2300",
		Direction: "inbound", Body: "MMS", Timestamp: time.Now().UTC(), Source: "ims", Extra: extra,
	})
	if err != nil {
		t.Fatal(err)
	}
	return message
}

func testMMSThread(t *testing.T, server *Server) []map[string]any {
	t.Helper()
	response := httptest.NewRecorder()
	server.routeSMSAPI(response, httptest.NewRequest(http.MethodGet, "/api/sms/thread?peer=2300", nil), "sms/thread")
	var body struct{ Data []map[string]any }
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil || response.Code != http.StatusOK {
		t.Fatalf("thread = %d %s", response.Code, response.Body)
	}
	return body.Data
}

func runMMSPass(t *testing.T, server *Server) {
	t.Helper()
	if err := errors.Join(server.trackMMSNotifications(context.Background()), server.downloadDueMMS(context.Background())); err != nil {
		t.Fatal(err)
	}
}

func TestMMSIsRetrievedOverVoWiFiAndShownInThread(t *testing.T) {
	server, database, controller := newProfileBindingTestServer(t)
	server.mmsWake = make(chan struct{}, 1)
	var acknowledged []byte
	mmsc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			acknowledged, _ = io.ReadAll(r.Body)
			return
		}
		_, _ = w.Write(testMMSContent())
	}))
	defer mmsc.Close()
	var apns []string
	closed := 0
	server.openMMSTunnel = func(_ context.Context, deviceID, apn string) (MMSTunnel, error) {
		apns = append(apns, deviceID+"/"+apn)
		if len(apns) == 1 {
			return nil, errors.New("APN refused")
		}
		return testMMSTunnel{address: mmsc.Listener.Addr().String(), closed: &closed}, nil
	}
	saved := saveTestMMSSMS(t, database, "mms-1", 200)

	// VoWiFi is still connecting: wait without spending an attempt.
	runMMSPass(t, server)
	item := testMMSThread(t, server)[0]["mms"].(map[string]any)
	if item["status"] != "pending" || item["reason"] != mmsReasonVoWiFiWait || len(apns) != 0 {
		t.Fatalf("waiting MMS = %v, tunnels = %v", item, apns)
	}

	controller.state.IMSReady = true
	response := httptest.NewRecorder()
	server.routeSMSAPI(response, httptest.NewRequest(http.MethodPost, "/", nil), fmt.Sprintf("sms/messages/%d/mms", saved.ID))
	if response.Code != http.StatusAccepted || len(server.mmsWake) != 1 {
		t.Fatalf("request = %d %s", response.Code, response.Body)
	}
	runMMSPass(t, server)
	thread := testMMSThread(t, server)
	item = thread[0]["mms"].(map[string]any)
	parts := item["parts"].([]any)
	if thread[0]["type"] != "mms" || item["status"] != "ready" || item["sender"] != "+15551230000" || item["subject"] != "Photo" || len(parts) != 3 {
		t.Fatalf("retrieved MMS = %v", thread[0])
	}
	if len(apns) != 2 || apns[0] != "ec20/fast.t-mobile.com" || closed != 1 {
		t.Fatalf("tunnels = %v, closed = %d", apns, closed)
	}
	if !bytes.HasPrefix(acknowledged, []byte("\x8c\x83\x98T1\x00")) {
		t.Fatalf("acknowledgement = %x", acknowledged)
	}
	if text := parts[0].(map[string]any)["text"]; text != "hello 图" {
		t.Fatalf("text = %v", text)
	}

	get := func(part any) *httptest.ResponseRecorder {
		response := httptest.NewRecorder()
		path := fmt.Sprintf("sms/mms/parts/%.0f", part.(map[string]any)["id"])
		server.routeSMSAPI(response, httptest.NewRequest(http.MethodGet, "/", nil), path)
		return response
	}
	if picture := get(parts[1]); picture.Body.String() != testMMSPNG || picture.Header().Get("Content-Type") != "image/png" ||
		!strings.HasPrefix(picture.Header().Get("Content-Disposition"), "inline") {
		t.Fatalf("picture = %v %q", picture.Header(), picture.Body)
	}
	if page := get(parts[2]); page.Header().Get("Content-Type") != "application/octet-stream" ||
		!strings.HasPrefix(page.Header().Get("Content-Disposition"), "attachment") {
		t.Fatalf("HTML part = %v", page.Header())
	}

	if err := database.DeleteSMSMessage(context.Background(), saved.ID); err != nil {
		t.Fatal(err)
	}
	if gone := get(parts[1]); gone.Code != http.StatusNotFound {
		t.Fatalf("picture survived its message: %d", gone.Code)
	}
}

func TestMMSFailureIsRetriedLaterAndExpiryStops(t *testing.T) {
	server, database, controller := newProfileBindingTestServer(t)
	controller.state = vowifi.State{ICCID: testProfileICCID, Enabled: true, IMSReady: true}
	opened := 0
	server.openMMSTunnel = func(context.Context, string, string) (MMSTunnel, error) {
		opened++
		return nil, errors.New("APN refused")
	}
	saved := saveTestMMSSMS(t, database, "mms-1", 200)
	runMMSPass(t, server)
	after := opened
	runMMSPass(t, server) // Not due yet.
	found, err := database.MMSForSMS(context.Background(), []int64{saved.ID})
	if err != nil {
		t.Fatal(err)
	}
	item := found[saved.ID]
	if after == 0 || after > maxMMSTunnelAPNs || opened != after || item.Status != store.MMSPending || item.Attempts != 1 ||
		item.Reason != mmsReasonUnreachable || !strings.Contains(item.Error, "APN refused") {
		t.Fatalf("opened %d then %d, item = %+v", after, opened, item)
	}

	expired := saveTestMMSSMS(t, database, "mms-2", 0)
	time.Sleep(1100 * time.Millisecond)
	runMMSPass(t, server)
	found, _ = database.MMSForSMS(context.Background(), []int64{expired.ID})
	if found[expired.ID].Status != store.MMSExpired || opened != after {
		t.Fatalf("expired item = %+v, opened = %d", found[expired.ID], opened)
	}
}

func TestMMSWaitsForTheSIMThatReceivedIt(t *testing.T) {
	server, database, controller := newProfileBindingTestServer(t)
	controller.state = vowifi.State{ICCID: "8944100000000000002", Enabled: true, IMSReady: true}
	server.openMMSTunnel = func(context.Context, string, string) (MMSTunnel, error) {
		t.Fatal("another SIM was signed in")
		return nil, nil
	}
	saveTestMMSSMS(t, database, "mms-1", 200)
	runMMSPass(t, server)
	if item := testMMSThread(t, server)[0]["mms"].(map[string]any); item["reason"] != mmsReasonSIMChanged {
		t.Fatalf("item = %v", item)
	}
}

func TestMMSNotificationFromConcatenatedSMS(t *testing.T) {
	encoded := strings.ToUpper(hex.EncodeToString(testMMSNotification(200)))
	extra, _ := json.Marshal(map[string]any{
		"encoding": "wap_push", "concat_complete": true,
		"concat_parts": map[string]string{"1": encoded[:40], "2": encoded[40:]},
	})
	got, ok := mmsNotificationFromSMS(store.SMSMessage{Timestamp: time.Now(), Extra: extra})
	if !ok || got.ContentLocation != "http://mmsc4:8002/x" {
		t.Fatalf("notification = %+v, %v", got, ok)
	}
}
