package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"vocat/internal/netguard"
	"vocat/internal/store"
)

func (s *Server) handleVoiceSettings(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	switch r.Method {
	case http.MethodGet:
	case http.MethodPut:
		var req struct {
			Audio       *int    `json:"audio_retention_days"`
			History     *int    `json:"history_retention_days"`
			DeleteAfter *bool   `json:"delete_after_transcription"`
			Enabled     *bool   `json:"transcription_enabled"`
			Account     *string `json:"cloudflare_account_id"`
			Token       string  `json:"cloudflare_token"`
		}
		if err := s.decodeJSON(w, r, &req); err != nil || req.Audio == nil || req.History == nil || req.Enabled == nil || req.DeleteAfter == nil || req.Account == nil {
			writeError(w, http.StatusBadRequest, "invalid_request", "Complete voice settings are required")
			return
		}
		v := store.VoiceSettings{AudioDays: *req.Audio, HistoryDays: *req.History, Enabled: *req.Enabled, DeleteAfter: *req.DeleteAfter, AccountID: *req.Account}
		err := s.updateVoiceSettings(r.Context(), v, req.Token)
		if errors.Is(err, store.ErrInvalidVoiceSettings) {
			writeError(w, http.StatusBadRequest, "invalid_voice_settings", "Check retention days, Cloudflare account ID and API token")
			return
		}
		if err != nil {
			s.writeStoreError(w, err)
			return
		}
		s.audit(r, "calls.settings.update", "settings", "voice", "success")
	default:
		w.Header().Set("Allow", "GET, PUT")
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		return
	}
	v, err := s.store.VoiceSettings(r.Context())
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": v})
}

// Serialize account changes with claims so an upload cannot start with the
// previous account between the settings commit and request cancellation.
func (s *Server) updateVoiceSettings(ctx context.Context, v store.VoiceSettings, token string) error {
	s.voiceUploadsMu.Lock()
	defer s.voiceUploadsMu.Unlock()
	previous, err := s.store.VoiceSettings(ctx)
	if err != nil {
		return err
	}
	if err := s.store.UpdateVoiceSettings(ctx, v, token); err != nil {
		return err
	}
	if !v.Enabled || previous.AccountID != strings.TrimSpace(v.AccountID) {
		for id, cancel := range s.voiceUploads {
			cancel()
			delete(s.voiceUploads, id)
		}
	}
	return nil
}

func (s *Server) StartVoiceRetention(ctx context.Context) {
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for {
		if err := s.store.PruneVoiceHistory(ctx, time.Now()); err != nil && ctx.Err() == nil {
			s.logger.Warn("voice retention failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (s *Server) StartVoiceTranscription(ctx context.Context) {
	if err := s.store.FailInterruptedTranscriptions(ctx); err != nil {
		s.logger.Warn("reset interrupted voice transcriptions", "error", err)
	}
	client := netguard.NewPublicHTTPClient(90*time.Second, true)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		if err := s.transcribeNextCall(ctx, client); err != nil && ctx.Err() == nil {
			// Only fixed error categories reach the logs. The request body,
			// credentials and provider response all contain private information.
			s.logger.Warn("voice transcription failed", "reason", err.Error())
		}
	}
}

// Register cancellation in the same critical section as claiming the job.
// A delete which races with the claim can then always reach the request.
// No lock is held over the network.
func (s *Server) startVoiceUpload(ctx context.Context) (store.VoiceJob, context.Context, error) {
	s.voiceUploadsMu.Lock()
	defer s.voiceUploadsMu.Unlock()
	job, err := s.store.ClaimVoiceJob(ctx, time.Now())
	if err != nil {
		return job, nil, err
	}
	uploadCtx, cancel := context.WithCancel(ctx)
	if s.voiceUploads == nil {
		s.voiceUploads = make(map[int64]context.CancelFunc)
	}
	s.voiceUploads[job.ID] = cancel
	return job, uploadCtx, nil
}

func (s *Server) stopVoiceUpload(id int64) {
	s.voiceUploadsMu.Lock()
	cancel := s.voiceUploads[id]
	delete(s.voiceUploads, id)
	s.voiceUploadsMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (s *Server) transcribeNextCall(ctx context.Context, client *http.Client) error {
	job, uploadCtx, err := s.startVoiceUpload(ctx)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return errors.New("unable to claim queued recording")
	}
	defer s.stopVoiceUpload(job.ID)
	text, recognitionErr := transcribeRecording(uploadCtx, client, job)
	if uploadCtx.Err() != nil && ctx.Err() == nil {
		return nil // Deletion or a settings change already invalidated this job.
	}
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := s.store.FinishVoiceJob(finishCtx, job.ID, text); err != nil {
		return errors.New("could not save transcription")
	}
	return recognitionErr
}

func transcribeRecording(ctx context.Context, client *http.Client, job store.VoiceJob) (string, error) {
	// A byte slice is encoded as base64 by encoding/json. Omit language for
	// auto-detection. No caller, subscriber, file name or device metadata.
	body, err := json.Marshal(map[string]any{
		"audio": job.Audio, "task": "transcribe", "vad_filter": true, "condition_on_previous_text": false,
	})
	if err != nil {
		return "", errors.New("invalid audio request")
	}
	endpoint := "https://api.cloudflare.com/client/v4/accounts/" + job.AccountID + "/ai/run/@cf/openai/whisper-large-v3-turbo"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return "", errors.New("invalid transcription configuration")
	}
	req.Header.Set("Authorization", "Bearer "+job.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return "", errors.New("transcription service unavailable")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", errors.New("transcription service returned " + http.StatusText(resp.StatusCode))
	}
	const limit = 2 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	var result struct {
		Success bool              `json:"success"`
		Errors  []json.RawMessage `json:"errors"`
		Result  struct {
			Text string `json:"text"`
		} `json:"result"`
	}
	if err != nil || len(data) > limit || json.Unmarshal(data, &result) != nil || !result.Success || len(result.Errors) != 0 {
		return "", errors.New("invalid transcription response")
	}
	text := strings.TrimSpace(result.Result.Text)
	if text == "" || len(text) > 65536 || strings.IndexByte(text, 0) >= 0 {
		return "", errors.New("no usable transcript")
	}
	return text, nil
}
