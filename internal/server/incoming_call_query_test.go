package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"testing"

	"vocat/internal/store"
)

func TestIncomingCallListFilters(t *testing.T) {
	app, auth, db := newBearerTestApplication(t)
	ctx := context.Background()
	credential, err := auth.CreateAPIToken(ctx, "call-search", true, 0)
	if err != nil {
		t.Fatal(err)
	}
	add := func(device, iccid, caller string, action store.IncomingCallAction, status store.IncomingCallStatus) int64 {
		t.Helper()
		id, err := db.CreateIncomingCall(ctx, store.IncomingCall{
			DeviceID: device, ICCID: iccid, Caller: caller, Environment: "cellular",
			Action: action, Status: store.IncomingCallReceived,
		})
		if err != nil {
			t.Fatal(err)
		}
		var audio []byte
		if status == store.IncomingCallRecorded {
			audio = cellularPCMToWAV(make([]byte, 16000))
		}
		if status != store.IncomingCallReceived {
			if err := db.CompleteIncomingCall(ctx, id, status, audio); err != nil {
				t.Fatal(err)
			}
		}
		return id
	}
	first := add("sim-1", "890010001", "+1 (202) 555-0100", store.IncomingCallRecord, store.IncomingCallRecorded)
	rejected := add("sim-10", "890010002", "+12025550101", store.IncomingCallReject, store.IncomingCallRejected)
	failed := add("sim-1", "890010001", "caller_%", store.IncomingCallRecord, store.IncomingCallFailed)
	second := add("sim-1", "890010001", "+12025550102", store.IncomingCallRecord, store.IncomingCallRecorded)
	other := add("sim-10", "890010002", "+12025550103", store.IncomingCallRecord, store.IncomingCallRecorded)
	canceled := add("sim-1", "890010001", "", store.IncomingCallReject, store.IncomingCallCanceled)
	all := []int64{canceled, other, second, failed, rejected, first}
	endpoint := app.server.URL + "/api/calls"
	for _, tc := range []struct {
		query string
		want  []int64
	}{
		{"", all},
		{"?filter=", all},
		{"?filter=all", all},
		{"?filter=recorded", []int64{other, second, first}},
		{"?filter=rejected", []int64{rejected}},
		{"?device_id=sim-1", []int64{canceled, second, failed, first}},
		{"?device_id=sim", nil},
		{"?q=im-10", []int64{other, rejected}},
		{"?q=10002", []int64{other, rejected}},
		{"?q=2025550100", []int64{first}},
		{"?q=" + url.QueryEscape("+1 (202) 555-0101"), []int64{rejected}},
		{"?q=%25", []int64{failed}},
		{"?q=_", []int64{failed}},
		{"?q=%28", []int64{first}},
		{"?q=" + url.QueryEscape("' OR 1=1 --"), nil},
		{"?device_id=sim-1&q=202555&filter=recorded&limit=1", []int64{second}},
		{fmt.Sprintf("?device_id=sim-1&q=202555&filter=recorded&limit=1&before_id=%d", second), []int64{first}},
	} {
		t.Run("GET"+tc.query, func(t *testing.T) {
			response := bearerRequest(t, http.MethodGet, endpoint+tc.query, credential.Token)
			data, err := io.ReadAll(response.Body)
			if err != nil || response.StatusCode != http.StatusOK || response.Header.Get("Cache-Control") != "private, no-store" {
				t.Fatalf("list status=%d headers=%v err=%v", response.StatusCode, response.Header, err)
			}
			var body struct {
				Items []store.IncomingCall `json:"items"`
			}
			if err := json.Unmarshal(data, &body); err != nil || body.Items == nil || bytes.Contains(data, []byte(`"audio":`)) {
				t.Fatalf("expected metadata only, got %s (%v)", data, err)
			}
			var ids []int64
			for _, item := range body.Items {
				ids = append(ids, item.ID)
				if item.HasAudio && item.DurationMS != 1000 {
					t.Fatalf("WAV duration = %d ms, want 1000", item.DurationMS)
				}
			}
			if !slices.Equal(ids, tc.want) {
				t.Fatalf("got IDs %v, want %v", ids, tc.want)
			}
		})
	}
	bad := bearerRequest(t, http.MethodGet, endpoint+"?filter=recording", credential.Token)
	if bad.StatusCode != http.StatusBadRequest || apiErrorCode(t, bad) != "invalid_call_filter" {
		t.Fatalf("unexpected invalid filter response %d", bad.StatusCode)
	}
}

func TestIncomingCallListOmitsUnknownDuration(t *testing.T) {
	app, auth, db := newBearerTestApplication(t)
	ctx := context.Background()
	credential, err := auth.CreateAPIToken(ctx, "call-duration", true, 0)
	if err != nil {
		t.Fatal(err)
	}
	// The compressed fixtures exceed the WAV header size, so treating all
	// recordings as PCM would yield a spurious positive duration.
	frames := bytes.Repeat([]byte{0x7c}, 100)
	for _, audio := range [][]byte{
		cellularPCMToWAV([]byte{1, 2}),
		append([]byte("#!AMR\n"), frames...),
		append([]byte("#!AMR-WB\n"), frames...),
	} {
		id, err := db.CreateIncomingCall(ctx, store.IncomingCall{
			DeviceID: "sim-1", Environment: "vowifi", Action: store.IncomingCallRecord, Status: store.IncomingCallRecording,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := db.CompleteIncomingCall(ctx, id, store.IncomingCallRecorded, audio); err != nil {
			t.Fatal(err)
		}
	}
	response := bearerRequest(t, http.MethodGet, app.server.URL+"/api/calls?filter=recorded", credential.Token)
	data, err := io.ReadAll(response.Body)
	if err != nil || response.StatusCode != http.StatusOK || bytes.Count(data, []byte(`"audio_format"`)) != 3 || bytes.Contains(data, []byte(`"duration_ms"`)) {
		t.Fatalf("unexpected durations: %s (%v)", data, err)
	}
}
