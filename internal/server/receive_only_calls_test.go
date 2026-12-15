package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"vocat/internal/modem"
	"vocat/internal/store"
)

func TestTelegramOldDialActionsAreRejected(t *testing.T) {
	ctx := context.Background()
	transport := &telegramUSSDTransport{}
	bot := &telegramBot{server: &Server{}, client: &http.Client{Transport: transport}}
	config := telegramRuntimeConfig{Token: "123456:test-token", BaseURL: "https://8.8.8.8", ChatID: "1", AdminID: 2}
	message := &telegramMessage{From: &telegramUser{ID: 2}, Chat: telegramChat{ID: 1}, Text: "/call dev1 12345 10"}
	bot.setInput(telegramInputState{Kind: "sms_text", ChatID: 1, AdminID: 2})
	bot.handleUpdate(ctx, config, telegramUpdate{Message: message})
	if input, ok := bot.input(1, 2); !ok || input.Kind != "sms_text" {
		t.Fatal("disabled call command affected pending SMS input")
	}
	token, err := bot.putPending(telegramPendingAction{Kind: "call", ChatID: 1, AdminID: 2, CreatedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	for _, data := range []string{"call:old-token:dial", "dur:old-token:10", "confirm:" + token} {
		bot.handleCallback(ctx, config, &telegramCallbackQuery{From: telegramUser{ID: 2}, Message: message, Data: data})
	}
	if len(transport.texts) != 4 {
		t.Fatalf("got %d Telegram replies, want 4", len(transport.texts))
	}
	for _, reply := range transport.texts {
		if reply != telegramVoiceReceiveOnly {
			t.Fatalf("unexpected dial reply: %q", reply)
		}
	}
	if _, ok := bot.getPending(token, 1, 2); ok {
		t.Fatal("old dial confirmation remained reusable")
	}
}

func TestAutomaticCallTaskIsRejectedAndQueuedLegacyWorkCannotRun(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.UpsertDevice(ctx, store.Device{ID: "dev1", Name: "VoCat test"}); err != nil {
		t.Fatal(err)
	}
	server := &Server{store: db, logger: regionTestLogger(), maxRequestBodyBytes: 1024}
	newTask := httptest.NewRecorder()
	server.handleAutomaticTasks(newTask, httptest.NewRequest(http.MethodPost, "/api/automatic/tasks",
		strings.NewReader(`{"task_type":"call","enabled":false}`)))
	assertDisabledVoiceResponse(t, newTask)

	now := time.Now().UTC()
	task, err := db.SaveAutomaticTask(ctx, store.AutomaticTask{
		Name: "legacy call", Enabled: true, DeviceID: "dev1", ProfileICCID: "test-profile",
		TaskType: "call", Environment: "vowifi", IntervalDays: 1, NextRunAt: now,
		StartDate: "2026-12-15", RunTime: "12:00", Timezone: "UTC",
		Payload: []byte(`{"phone":"12345","duration_seconds":10}`), RetryCount: 10, RevertProfile: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	path := fmt.Sprintf("/api/automatic/tasks/%d", task.ID)
	enable := httptest.NewRecorder()
	server.handleAutomaticTask(enable, httptest.NewRequest(http.MethodPut, path,
		strings.NewReader(`{"task_type":"call","enabled":true}`)), task.ID)
	assertDisabledVoiceResponse(t, enable)
	runNow := httptest.NewRecorder()
	server.handleAutomaticTaskRunNow(runNow, httptest.NewRequest(http.MethodPost, path+"/run", nil), task.ID)
	assertDisabledVoiceResponse(t, runNow)

	if _, err := server.executeAutomaticTask(ctx, task, func(string) {
		t.Fatal("retired voice task tried to prepare hardware or switch profiles")
	}); !errors.Is(err, modem.ErrOutboundVoiceDisabled) {
		t.Fatalf("outbound task execution error = %v", err)
	}
	queued, err := db.QueueAutomaticTaskNow(ctx, task)
	if err != nil {
		t.Fatal(err)
	}
	(&automaticTaskScheduler{server: server, ctx: ctx}).execute(queued)
	runs, err := db.ListAutomaticTaskRuns(ctx, 3)
	if err != nil || len(runs) != 1 || runs[0].Status != "failed" || runs[0].Attempts != 0 ||
		runs[0].Error != modem.ErrOutboundVoiceDisabled.Error() {
		t.Fatalf("unexpected legacy run history: %+v, %v", runs, err)
	}
	disable := httptest.NewRecorder()
	server.handleAutomaticTask(disable, httptest.NewRequest(http.MethodPut, path,
		strings.NewReader(`{"task_type":"call","enabled":false}`)), task.ID)
	retired, err := db.AutomaticTask(ctx, task.ID)
	if disable.Code != http.StatusOK || err != nil || retired.Enabled ||
		string(retired.Payload) != string(task.Payload) || retired.LastStatus != "failed" {
		t.Fatalf("retired schedule = %+v, %v (HTTP %d: %s)", retired, err, disable.Code, disable.Body)
	}
}

func assertDisabledVoiceResponse(t *testing.T, recorder *httptest.ResponseRecorder) {
	t.Helper()
	if recorder.Code != http.StatusForbidden || !strings.Contains(recorder.Body.String(), "outbound_voice_disabled") {
		t.Fatalf("voice operation HTTP %d: %s", recorder.Code, recorder.Body)
	}
}
