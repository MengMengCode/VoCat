package server

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"vocat/internal/store"
)

// QQ 机器人有两种绑定方式：
//
//   - 扫码绑定（qr）：在开放平台创建绑定任务，用户用手机 QQ 扫码选择机器人，
//     VoCat 轮询结果，得到机器人 AppID、加密的 AppSecret 和扫码用户的 openid。
//   - 绑定码（code）：已手动填写 AppID/AppSecret 时，VoCat 临时连接开放平台的
//     WebSocket 网关（出站连接，无需公网地址），等待用户把一次性绑定码私聊发给
//     机器人，从该消息事件中取得用户 openid。
//
// 两种方式都只在绑定期间访问开放平台，结束或超时后停止。
const (
	qqBotBindTTL = 5 * time.Minute
	// GROUP_AND_C2C_EVENT 包含单聊消息事件。
	qqBotGatewayIntents = 1 << 25
	qqBotBindReply      = "已绑定 VoCat 通知。"
	qqBotQRPollInterval = 2 * time.Second
	// 扫码页在机器人上线前一直显示“连接中”：绑定后短暂登录网关再断开。
	qqBotOnlineHold    = 10 * time.Second
	qqBotOnlineTimeout = 30 * time.Second
)

type qqBotBindStatus string

const (
	qqBotBindConnecting qqBotBindStatus = "connecting"
	qqBotBindWaiting    qqBotBindStatus = "waiting"
	qqBotBindBound      qqBotBindStatus = "bound"
	qqBotBindExpired    qqBotBindStatus = "expired"
	qqBotBindFailed     qqBotBindStatus = "failed"
	qqBotBindCanceled   qqBotBindStatus = "canceled"
)

type qqBotBindSession struct {
	ID        string          `json:"id"`
	Mode      string          `json:"mode"`
	Code      string          `json:"code,omitempty"`
	QRURL     string          `json:"qr_url,omitempty"`
	ExpiresAt time.Time       `json:"expires_at"`
	Status    qqBotBindStatus `json:"status"`
	Error     string          `json:"error,omitempty"`
	cancel    context.CancelFunc
}

// finished 报告绑定是否已结束（成功、过期、失败或取消）。
func (session *qqBotBindSession) finished() bool {
	switch session.Status {
	case qqBotBindBound, qqBotBindExpired, qqBotBindFailed, qqBotBindCanceled:
		return true
	}
	return false
}

// qqBotBindEnv 描述一次绑定使用的网络环境；测试中替换为本地服务。
type qqBotBindEnv struct {
	client    *http.Client
	endpoints qqBotEndpoints
	// checkGateway 校验网关返回的 WebSocket 地址；测试中允许本地 ws://。
	checkGateway func(context.Context, string) (string, error)
	retryDelay   time.Duration
	pollInterval time.Duration
	// onlineHold 是扫码绑定后机器人保持在线的时长。
	onlineHold time.Duration
}

var qqBotBindEnvironment = defaultQQBotBindEnv

// defaultQQBotBindEnv 返回连接真实开放平台的绑定环境，并校验各端点和代理。
func defaultQQBotBindEnv(ctx context.Context, config map[string]any) (qqBotBindEnv, error) {
	endpoints := defaultQQBotEndpoints
	for _, endpoint := range []string{endpoints.TokenURL, endpoints.APIBase, endpoints.ConnectBase} {
		if _, err := validateOutboundURL(ctx, endpoint, true); err != nil {
			return qqBotBindEnv{}, err
		}
	}
	client, err := persistentRestrictedHTTPClient(ctx, 10*time.Second, configString(config, "proxy"))
	if err != nil {
		return qqBotBindEnv{}, err
	}
	return qqBotBindEnv{
		client:       client,
		endpoints:    endpoints,
		checkGateway: checkQQBotGatewayURL,
		retryDelay:   2 * time.Second,
		pollInterval: qqBotQRPollInterval,
		onlineHold:   qqBotOnlineHold,
	}, nil
}

// checkQQBotGatewayURL 只接受指向公网地址的 wss:// 网关。
func checkQQBotGatewayURL(ctx context.Context, raw string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Scheme != "wss" {
		return "", errors.New("QQ bot gateway must be a wss:// URL")
	}
	probe := *parsed
	probe.Scheme = "https"
	if _, err := validateOutboundURL(ctx, probe.String(), true); err != nil {
		return "", err
	}
	return parsed.String(), nil
}

// qqBotBindCodeAlphabet 去掉了容易混淆的 0/O、1/I/L。
const qqBotBindCodeAlphabet = "23456789ABCDEFGHJKMNPQRSTUVWXYZ"

// newQQBotBindCode 生成 VOCAT-XXXXX-XXXXX：31^10 ≈ 8×10^14 种组合，
// 有效期内无法靠给机器人发消息猜中，把自己绑定成接收方。
func newQQBotBindCode() (string, error) {
	var code strings.Builder
	code.WriteString("VOCAT-")
	limit := big.NewInt(int64(len(qqBotBindCodeAlphabet)))
	for index := range 10 {
		if index == 5 {
			code.WriteByte('-')
		}
		number, err := rand.Int(rand.Reader, limit)
		if err != nil {
			return "", err
		}
		code.WriteByte(qqBotBindCodeAlphabet[number.Int64()])
	}
	return code.String(), nil
}

// handleQQBotBind 处理绑定状态查询（GET）、开始绑定（POST）和取消绑定（DELETE）。
func (s *Server) handleQQBotBind(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.qqBotBindMu.Lock()
		var view *qqBotBindSession
		if session := s.qqBotBind; session != nil {
			copied := *session
			copied.cancel = nil
			// 绑定码和二维码可以把接收方改成任何人：只读令牌只能看到状态。
			if principal, ok := bearerPrincipalFromRequest(r); ok && principal.ReadOnly {
				copied.Code, copied.QRURL = "", ""
			}
			view = &copied
		}
		s.qqBotBindMu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"data": view})
	case http.MethodPost:
		s.startQQBotBind(w, r)
	case http.MethodDelete:
		ids := r.URL.Query()["id"]
		if len(ids) != 1 || strings.TrimSpace(ids[0]) == "" {
			writeError(w, http.StatusBadRequest, "invalid_request", "a binding session id is required")
			return
		}
		// 返回取消后的实际状态：绑定已在取消前完成时为 bound，前端据此同步已保存的接收方。
		s.qqBotBindMu.Lock()
		session := s.qqBotBind
		if session == nil || session.ID != ids[0] {
			s.qqBotBindMu.Unlock()
			writeError(w, http.StatusConflict, "qqbot_bind_changed", "the binding session has changed; reload its current state")
			return
		}
		if !session.finished() {
			session.cancel()
			session.Status = qqBotBindCanceled
		}
		status := session.Status
		s.qqBotBindMu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"status": status}})
	default:
		w.Header().Set("Allow", "GET, POST, DELETE")
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
	}
}

// startQQBotBind 接受 {"mode":"qr"|"code", ...qqbot 配置草稿}。
func (s *Server) startQQBotBind(w http.ResponseWriter, r *http.Request) {
	var document map[string]json.RawMessage
	if err := s.decodeJSON(w, r, &document); err != nil || document == nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "request body must be a JSON object")
		return
	}
	mode := "code"
	if raw, ok := document["mode"]; ok {
		if json.Unmarshal(raw, &mode) != nil || (mode != "qr" && mode != "code") {
			writeError(w, http.StatusBadRequest, "invalid_request", "mode must be qr or code")
			return
		}
		delete(document, "mode")
	}
	s.qqBotBindMu.Lock()
	configRevision := s.qqBotConfigRevision
	stopping := s.qqBotStopping
	s.qqBotBindMu.Unlock()
	if stopping {
		writeError(w, http.StatusServiceUnavailable, "qqbot_bind_unavailable", "the server is shutting down")
		return
	}
	raw, _ := json.Marshal(document)
	_, incoming, err := decodeNotificationConfig("qqbot", raw, false)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_notification_config", err.Error())
		return
	}
	// 扫码绑定从扫码结果取得凭据，表单中的 AppID/AppSecret 不参与，只有绑定码需要检查。
	if mode == "code" && !s.qqBotSecretReentered(w, r, incoming) {
		return
	}
	// 与测试通知相同：表单回传的掩码从已保存配置中恢复。
	resolved, _, err := s.resolveNotificationTestConfig(r.Context(), "qqbot", incoming)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.writeStoreError(w, err)
		return
	}
	if resolved == nil {
		resolved = map[string]any{}
	}
	if mode == "code" {
		// 绑定前还没有 openid，只校验凭据。
		probe := map[string]any{}
		for key, value := range resolved {
			probe[key] = value
		}
		probe["target_openid"] = "pending"
		if err := validateQQBotNotificationConfig(probe); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_notification_config", err.Error())
			return
		}
	}
	env, err := qqBotBindEnvironment(s.notificationDestinationContext(r.Context()), resolved)
	if err != nil {
		if errors.Is(err, errUnsafeDestination) {
			writeError(w, http.StatusBadRequest, "unsafe_destination", "notification destination resolved to an unusable or protected system address")
			return
		}
		writeError(w, http.StatusBadRequest, "invalid_notification_config", err.Error())
		return
	}

	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		s.writeStoreError(w, err)
		return
	}
	var run func()
	ctx, cancel := context.WithTimeout(s.qqBotWorkContext(), qqBotBindTTL)
	session := &qqBotBindSession{
		ID:   base64.RawURLEncoding.EncodeToString(id),
		Mode: mode, ExpiresAt: time.Now().Add(qqBotBindTTL).UTC(),
		Status: qqBotBindConnecting, cancel: cancel,
	}
	if mode == "qr" {
		task, err := createQQBotQRTask(ctx, env)
		if err != nil {
			cancel()
			s.logger.Warn("QQ bot QR binding could not start", "error", err)
			writeError(w, http.StatusBadGateway, "qqbot_bind_unavailable", store.RedactText(err.Error(), store.NotificationSetting{}))
			return
		}
		session.QRURL = task.URL
		session.Status = qqBotBindWaiting
		run = func() { s.runQQBotQRBind(ctx, session, resolved, env, task) }
	} else {
		code, err := newQQBotBindCode()
		if err != nil {
			cancel()
			s.writeStoreError(w, err)
			return
		}
		session.Code = code
		run = func() { s.runQQBotCodeBind(ctx, session, resolved, env) }
	}

	s.qqBotBindMu.Lock()
	// 在同一把锁内登记协程：StopQQBotBinding 开始等待之后不再启动新的绑定。
	if s.qqBotStopping {
		s.qqBotBindMu.Unlock()
		cancel()
		writeError(w, http.StatusServiceUnavailable, "qqbot_bind_unavailable", "the server is shutting down")
		return
	}
	if s.qqBotConfigRevision != configRevision {
		s.qqBotBindMu.Unlock()
		cancel()
		writeError(w, http.StatusConflict, "qqbot_bind_changed", "QQ bot settings changed while starting the binding; reload them and retry")
		return
	}
	if previous := s.qqBotBind; previous != nil && !previous.finished() {
		previous.cancel()
		previous.Status = qqBotBindCanceled
	}
	s.qqBotBind = session
	s.qqBotBindWork.Go(run)
	view := *session
	view.cancel = nil
	s.qqBotBindMu.Unlock()
	writeJSON(w, http.StatusAccepted, map[string]any{"data": view})
}

// qqBotWorkContext 返回绑定协程的父 context；StopQQBotBinding 之后返回已取消的 context。
func (s *Server) qqBotWorkContext() context.Context {
	s.qqBotBindMu.Lock()
	defer s.qqBotBindMu.Unlock()
	if s.qqBotWorkCtx == nil {
		s.qqBotWorkCtx, s.qqBotWorkCancel = context.WithCancel(context.Background())
	}
	return s.qqBotWorkCtx
}

// StopQQBotBinding 取消进行中的绑定和扫码后的上线登录，并等待它们退出。
// 在关闭 HTTP 服务之后、关闭数据库之前调用，避免后台协程在关闭后访问存储。
func (s *Server) StopQQBotBinding() {
	s.qqBotWorkContext()
	s.qqBotBindMu.Lock()
	s.qqBotStopping = true
	s.qqBotWorkCancel()
	if session := s.qqBotBind; session != nil && !session.finished() {
		session.cancel()
		session.Status = qqBotBindCanceled
	}
	s.qqBotBindMu.Unlock()
	s.qqBotBindWork.Wait()
}

// startQQBotWork 在绑定锁内登记并启动后台协程；停止开始后不再启动，返回 false。
func (s *Server) startQQBotWork(work func()) bool {
	s.qqBotBindMu.Lock()
	defer s.qqBotBindMu.Unlock()
	if s.qqBotStopping {
		return false
	}
	s.qqBotBindWork.Go(work)
	return true
}

// qqBotGatewaySlots 保证同一 AppID 同时只有一条网关连接，由绑定码、扫码后的上线登录和远程控制共用。
type qqBotGatewaySlots struct {
	mu   sync.Mutex
	held map[string]*qqBotGatewaySlot
}

type qqBotGatewaySlot struct {
	yield    func()
	released chan struct{}
}

// acquire 等待 appID 的连接名额，返回的函数在连接关闭后调用以释放名额。
// preempt 为真时请当前持有者让出（调用它登记的 yield），否则等它自行结束。
func (slots *qqBotGatewaySlots) acquire(ctx context.Context, appID string, preempt bool, yield func()) (func(), error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		slots.mu.Lock()
		holder := slots.held[appID]
		if holder == nil {
			if slots.held == nil {
				slots.held = map[string]*qqBotGatewaySlot{}
			}
			slot := &qqBotGatewaySlot{yield: yield, released: make(chan struct{})}
			slots.held[appID] = slot
			slots.mu.Unlock()
			return sync.OnceFunc(func() {
				slots.mu.Lock()
				delete(slots.held, appID)
				slots.mu.Unlock()
				close(slot.released)
			}), nil
		}
		slots.mu.Unlock()
		if preempt && holder.yield != nil {
			holder.yield()
		}
		select {
		case <-ctx.Done():
		case <-holder.released:
		}
	}
}

// updateQQBotBind 在绑定锁内更新会话；已取消的会话不再变化。
func (s *Server) updateQQBotBind(session *qqBotBindSession, update func(*qqBotBindSession)) {
	s.qqBotBindMu.Lock()
	defer s.qqBotBindMu.Unlock()
	if session.Status == qqBotBindCanceled {
		return
	}
	update(session)
}

// failQQBotBind 把会话标记为失败并记录原因。
func (s *Server) failQQBotBind(session *qqBotBindSession, message string) {
	s.logger.Warn("QQ bot binding failed", "mode", session.Mode, "error", message)
	s.updateQQBotBind(session, func(session *qqBotBindSession) {
		session.Status = qqBotBindFailed
		session.Error = message
	})
}

// commitQQBotBind 在绑定锁内保存接收方并把会话标记为已绑定，与取消（DELETE 或新的绑定）串行：
// 已取消的会话不会再写入，已写入的绑定也不会被报告为已取消。返回是否已写入。
func (s *Server) commitQQBotBind(
	ctx context.Context,
	session *qqBotBindSession,
	config map[string]any,
	openID string,
) (bool, error) {
	s.qqBotBindMu.Lock()
	defer s.qqBotBindMu.Unlock()
	if s.qqBotBind != session || session.finished() {
		return false, nil
	}
	if err := s.saveQQBotBinding(ctx, config, openID); err != nil {
		return false, err
	}
	s.qqBotConfigRevision++
	session.Status, session.Error, session.QRURL = qqBotBindBound, "", ""
	return true, nil
}

// finishQQBotBindOnTimeout 在 ctx 结束时把未完成的绑定标记为过期。
func (s *Server) finishQQBotBindOnTimeout(session *qqBotBindSession) {
	s.updateQQBotBind(session, func(session *qqBotBindSession) {
		if !session.finished() {
			session.Status = qqBotBindExpired
		}
	})
}

// redactQQBotError 隐去错误信息中出现的 AppSecret 等敏感配置。
func redactQQBotError(err error, config map[string]any) string {
	encoded, _ := json.Marshal(config)
	return store.RedactText(err.Error(), store.NotificationSetting{
		Channel: "qqbot", Config: encoded, SensitiveFields: store.DefaultNotificationSensitiveFields("qqbot"),
	})
}

// ---- 扫码绑定 ----

type qqBotQRTask struct {
	ID  string
	Key []byte
	URL string
}

type qqBotConnectReply struct {
	Retcode int             `json:"retcode"`
	Msg     string          `json:"msg"`
	Data    json.RawMessage `json:"data"`
}

// postQQBotConnect 调用扫码绑定接口，并把返回的 data 解码到 data 中。
func postQQBotConnect(ctx context.Context, env qqBotBindEnv, path string, body any, data any) error {
	payload, err := json.Marshal(body)
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(env.endpoints.ConnectBase, "/")+path, strings.NewReader(string(payload)))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", "vocat-qqbot-notification/1")
	response, err := env.client.Do(request)
	if err != nil {
		return fmt.Errorf("QQ bot binding request failed: %w", unwrapURLError(err))
	}
	defer response.Body.Close()
	var reply qqBotConnectReply
	raw, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if response.StatusCode != http.StatusOK || json.Unmarshal(raw, &reply) != nil || reply.Retcode != 0 {
		message := []rune(strings.TrimSpace(reply.Msg))
		if len(message) > 200 {
			message = message[:200]
		}
		return fmt.Errorf("%w: QQ bot binding HTTP %d (retcode %d: %s)",
			errProviderRejected, response.StatusCode, reply.Retcode, string(message))
	}
	if data != nil && len(reply.Data) > 0 {
		if err := json.Unmarshal(reply.Data, data); err != nil {
			return fmt.Errorf("invalid QQ bot binding response: %w", err)
		}
	}
	return nil
}

// createQQBotQRTask 创建扫码绑定任务。key 只保存在内存中，用于解密返回的 AppSecret。
func createQQBotQRTask(ctx context.Context, env qqBotBindEnv) (qqBotQRTask, error) {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return qqBotQRTask{}, err
	}
	var data struct {
		TaskID string `json:"task_id"`
	}
	if err := postQQBotConnect(ctx, env, "/lite/create_bind_task",
		map[string]string{"key": base64.StdEncoding.EncodeToString(key)}, &data); err != nil {
		return qqBotQRTask{}, err
	}
	if strings.TrimSpace(data.TaskID) == "" {
		return qqBotQRTask{}, errors.New("QQ bot binding did not return a task")
	}
	connect := strings.TrimRight(env.endpoints.ConnectBase, "/") + "/qqbot/openclaw/connect.html?" +
		url.Values{"task_id": {data.TaskID}, "source": {""}, "_wv": {"2"}}.Encode()
	return qqBotQRTask{ID: data.TaskID, Key: key, URL: connect}, nil
}

const (
	qqBotQRPending   = 1
	qqBotQRCompleted = 2
	qqBotQRExpired   = 3
)

type qqBotQRResult struct {
	Status        int    `json:"status"`
	BotAppID      any    `json:"bot_appid"`
	EncryptSecret string `json:"bot_encrypt_secret"`
	UserOpenID    string `json:"user_openid"`
}

// decryptQQBotSecret 解密 AES-256-GCM 密文：12 字节 nonce + 密文 + 16 字节 tag。
func decryptQQBotSecret(encoded string, key []byte) (string, error) {
	sealed, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
	if err != nil || len(sealed) < 12+16 {
		return "", errors.New("QQ bot binding returned an invalid secret")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	plain, err := gcm.Open(nil, sealed[:12], sealed[12:], nil)
	if err != nil {
		return "", errors.New("QQ bot binding secret could not be decrypted")
	}
	return string(plain), nil
}

// runQQBotQRBind 轮询扫码结果，二维码过期时换新任务，直到完成、失败或会话结束。
func (s *Server) runQQBotQRBind(ctx context.Context, session *qqBotBindSession, config map[string]any, env qqBotBindEnv, task qqBotQRTask) {
	defer session.cancel()
	for {
		select {
		case <-ctx.Done():
			s.finishQQBotBindOnTimeout(session)
			return
		case <-time.After(env.pollInterval):
		}
		var result qqBotQRResult
		if err := postQQBotConnect(ctx, env, "/lite/poll_bind_result", map[string]string{"task_id": task.ID}, &result); err != nil {
			if ctx.Err() != nil {
				s.finishQQBotBindOnTimeout(session)
				return
			}
			// 轮询失败时继续重试。
			s.logger.Warn("QQ bot QR binding poll failed", "error", redactQQBotError(err, config))
			s.updateQQBotBind(session, func(session *qqBotBindSession) { session.Error = redactQQBotError(err, config) })
			continue
		}
		switch result.Status {
		case qqBotQRExpired:
			// 二维码过期后自动换新，直到绑定整体超时。
			next, err := createQQBotQRTask(ctx, env)
			if err != nil {
				if ctx.Err() == nil {
					s.failQQBotBind(session, redactQQBotError(err, config))
				} else {
					s.finishQQBotBindOnTimeout(session)
				}
				return
			}
			task = next
			s.updateQQBotBind(session, func(session *qqBotBindSession) { session.QRURL = next.URL })
		case qqBotQRCompleted:
			s.completeQQBotQRBind(ctx, session, config, env, task, result)
			return
		}
	}
}

// completeQQBotQRBind 解密扫码得到的凭据并保存绑定；没有返回接收方时改用绑定码。
func (s *Server) completeQQBotQRBind(
	ctx context.Context,
	session *qqBotBindSession,
	config map[string]any,
	env qqBotBindEnv,
	task qqBotQRTask,
	result qqBotQRResult,
) {
	appID := strings.TrimSpace(fmt.Sprint(result.BotAppID))
	if number, ok := result.BotAppID.(float64); ok {
		appID = fmt.Sprintf("%.0f", number)
	}
	secret, err := decryptQQBotSecret(result.EncryptSecret, task.Key)
	if err != nil || !qqBotAppIDPattern.MatchString(appID) || strings.TrimSpace(secret) == "" {
		s.logger.Warn("QQ bot QR binding returned unusable credentials",
			"app_id_valid", qqBotAppIDPattern.MatchString(appID), "decrypt_error", err, "secret_empty", strings.TrimSpace(secret) == "")
		s.failQQBotBind(session, "the scanned bot credentials were invalid")
		return
	}
	scanned := map[string]any{}
	for key, value := range config {
		scanned[key] = value
	}
	scanned["app_id"] = appID
	scanned["app_secret"] = secret

	openID := strings.TrimSpace(result.UserOpenID)
	if !qqBotOpenIDPattern.MatchString(openID) {
		// 平台未返回扫码用户：改用绑定码获取接收方。新凭据只保存在本次会话中，
		// 拿到接收方后与之一起写入，避免中途出现“新机器人 + 旧接收方”的配置。
		code, err := newQQBotBindCode()
		if err != nil {
			s.failQQBotBind(session, "the binding could not be saved")
			return
		}
		s.updateQQBotBind(session, func(session *qqBotBindSession) {
			session.Mode, session.Code, session.QRURL = "code", code, ""
			session.Status, session.Error = qqBotBindConnecting, ""
		})
		s.runQQBotCodeBind(ctx, session, scanned, env)
		return
	}
	// 保存前先取得连接名额：绑定一结束远程控制就会重连，它需要等上线登录断开后再连接。
	onlineCtx, cancelOnline := context.WithCancel(s.qqBotWorkContext())
	release, err := s.qqBotGateways.acquire(ctx, appID, true, cancelOnline)
	if err != nil {
		cancelOnline()
		s.finishQQBotBindOnTimeout(session)
		return
	}
	finishOnline := func() {
		release()
		cancelOnline()
	}
	onlineStarted := false
	defer func() {
		if !onlineStarted {
			finishOnline()
		}
	}()
	committed, err := s.commitQQBotBind(ctx, session, scanned, openID)
	if err != nil {
		s.logger.Error("save QQ bot binding", "error", err)
		s.failQQBotBind(session, "the binding could not be saved")
		return
	}
	if !committed {
		return
	}
	s.logger.Info("QQ bot notification recipient bound", "method", "qr")
	// 绑定会话随即结束，上线使用独立的超时。
	onlineStarted = s.startQQBotWork(func() {
		defer finishOnline()
		ctx, cancel := context.WithTimeout(onlineCtx, qqBotOnlineTimeout+env.onlineHold)
		defer cancel()
		if err := bringQQBotOnline(ctx, env, appID, secret); err != nil {
			s.logger.Warn("QQ bot could not come online after QR binding", "error", redactQQBotError(err, scanned))
			return
		}
		s.logger.Info("QQ bot came online after QR binding")
	})
}

// bringQQBotOnline 登录一次网关：收到 READY 后保持 env.onlineHold 再断开。
// 只用于让扫码页确认连接完成，不接收或处理任何消息。
func bringQQBotOnline(ctx context.Context, env qqBotBindEnv, appID, secret string) error {
	token, gateway, err := connectQQBotGateway(ctx, env, appID, secret)
	if err != nil {
		return err
	}
	dialClient := *env.client
	dialClient.Timeout = 0
	dialCtx, cancelDial := context.WithTimeout(ctx, 15*time.Second)
	conn, _, err := websocket.Dial(dialCtx, gateway, &websocket.DialOptions{HTTPClient: &dialClient})
	cancelDial()
	if err != nil {
		return fmt.Errorf("QQ bot gateway connection failed: %w", unwrapURLError(err))
	}
	defer conn.CloseNow()
	conn.SetReadLimit(1 << 20)
	readyCtx, cancelReady := context.WithTimeout(ctx, qqBotOnlineTimeout)
	defer cancelReady()
	for {
		_, raw, err := conn.Read(readyCtx)
		if err != nil {
			return fmt.Errorf("QQ bot gateway closed: %w", err)
		}
		var frame qqBotGatewayFrame
		if json.Unmarshal(raw, &frame) != nil {
			continue
		}
		switch frame.Op {
		case 10: // Hello
			payload, _ := json.Marshal(map[string]any{"op": 2, "d": map[string]any{
				"token": "QQBot " + token, "intents": qqBotGatewayIntents, "shard": []int{0, 1},
			}})
			if err := conn.Write(readyCtx, websocket.MessageText, payload); err != nil {
				return err
			}
		case 7, 9:
			return fmt.Errorf("QQ bot gateway ended the session (op %d)", frame.Op)
		case 0:
			if frame.T != "READY" {
				continue
			}
			// 保持在线一小段时间，让扫码页看到机器人上线；期间网关的心跳间隔远大于该时长。
			select {
			case <-ctx.Done():
			case <-time.After(env.onlineHold):
			}
			_ = conn.Close(websocket.StatusNormalClosure, "")
			return nil
		}
	}
}

// ---- 绑定码 ----

// runQQBotCodeBind 连接网关等待绑定码消息，连接断开时重试，直到完成、失败或会话结束。
func (s *Server) runQQBotCodeBind(ctx context.Context, session *qqBotBindSession, config map[string]any, env qqBotBindEnv) {
	defer session.cancel()
	appID := strings.TrimSpace(configString(config, "app_id"))
	secret := strings.TrimSpace(configString(config, "app_secret"))
	for {
		event, err := s.waitQQBotBindEvent(ctx, session, env, appID, secret)
		if err == nil {
			s.completeQQBotCodeBind(ctx, session, config, env, appID, secret, event)
			return
		}
		if ctx.Err() != nil {
			s.finishQQBotBindOnTimeout(session)
			return
		}
		// AppID/AppSecret 被拒绝时重试无意义，直接结束。
		if errors.Is(err, errProviderRejected) {
			s.failQQBotBind(session, redactQQBotError(err, config))
			return
		}
		s.updateQQBotBind(session, func(session *qqBotBindSession) {
			session.Status = qqBotBindConnecting
			session.Error = redactQQBotError(err, config)
		})
		s.logger.Warn("QQ bot gateway connection failed during binding", "error", redactQQBotError(err, config))
		select {
		case <-ctx.Done():
		case <-time.After(env.retryDelay):
		}
	}
}

// qqBotBindEvent 是包含绑定码的单聊消息事件。
type qqBotBindEvent struct {
	OpenID    string
	MessageID string
}

type qqBotGatewayFrame struct {
	Op int             `json:"op"`
	D  json.RawMessage `json:"d"`
	S  *int64          `json:"s,omitempty"`
	T  string          `json:"t,omitempty"`
}

// waitQQBotBindEvent 建立一次网关会话，直到收到包含绑定码的消息、会话结束或 ctx 取消。
func (s *Server) waitQQBotBindEvent(
	ctx context.Context,
	session *qqBotBindSession,
	env qqBotBindEnv,
	appID, secret string,
) (qqBotBindEvent, error) {
	s.qqBotBindMu.Lock()
	code := session.Code
	s.qqBotBindMu.Unlock()
	release, err := s.qqBotGateways.acquire(ctx, appID, true, nil)
	if err != nil {
		return qqBotBindEvent{}, err
	}
	defer release()
	var found qqBotBindEvent
	err = runQQBotGateway(ctx, env, appID, secret, nil, qqBotGatewayHandlers{
		ready: func() {
			s.updateQQBotBind(session, func(session *qqBotBindSession) {
				session.Status = qqBotBindWaiting
				session.Error = ""
			})
		},
		dispatch: func(kind string, data json.RawMessage) bool {
			event, ok := matchQQBotBindEvent(kind, data, code)
			if ok {
				found = event
			}
			return ok
		},
	})
	if err != nil {
		return qqBotBindEvent{}, err
	}
	return found, nil
}

// qqBotGatewayResume 记录可恢复的网关会话；重连时用 Resume 补收断线期间的事件。
type qqBotGatewayResume struct {
	SessionID string
	Sequence  int64
}

// qqBotGatewayHandlers 是网关会话的回调：ready 在会话就绪（READY 或 RESUMED）时调用，
// dispatch 处理其余事件，返回 true 时正常结束会话。
type qqBotGatewayHandlers struct {
	ready    func()
	dispatch func(kind string, data json.RawMessage) bool
}

// errQQBotGatewaySessionInvalid 表示网关拒绝了会话（op 9），需要丢弃可恢复的会话重新登录。
var errQQBotGatewaySessionInvalid = errors.New("QQ bot gateway rejected the session; check that the bot can receive direct messages")

// errQQBotGatewayUnresponsive 表示网关没有响应（未收到 Hello 或心跳确认）。网络半断开时读取不会自行返回，
// 需要主动断开；会话本身没有被拒绝，重连时仍可 Resume。
var errQQBotGatewayUnresponsive = errors.New("QQ bot gateway stopped responding")

// qqBotGatewayHelloTimeout 是连接建立后等待 Hello 的最长时间；之后由心跳检查连接。
var qqBotGatewayHelloTimeout = 30 * time.Second

// qqBotGatewayResumable 报告连接断开后能否用 Resume 继续会话。按开放平台文档，关闭码 4008（发送过快）
// 和 4009（连接过期）可以恢复；4006、4007、4900–4913 以及未列出的关闭码都要重新 Identify。
// 没有收到关闭码的断线（网络中断等）也可以恢复。
func qqBotGatewayResumable(err error) bool {
	switch websocket.CloseStatus(err) {
	case -1, 4008, 4009:
		return true
	}
	return false
}

// runQQBotGateway 登录一次网关并持续读取事件，直到 dispatch 返回 true（返回 nil）、
// 连接断开或不再响应、网关要求重连或 ctx 取消。resume 非空且带有会话时先尝试 Resume，
// 并在读取过程中更新其中的会话 ID 和序号；会话不能恢复时清空。
// 调用方需要先通过 qqBotGateways 取得该 AppID 的连接名额；返回时连接已关闭。
func runQQBotGateway(
	ctx context.Context,
	env qqBotBindEnv,
	appID, secret string,
	resume *qqBotGatewayResume,
	handlers qqBotGatewayHandlers,
) error {
	token, gateway, err := connectQQBotGateway(ctx, env, appID, secret)
	if err != nil {
		return err
	}
	// coder/websocket 要求用 ctx 控制超时，不能设置 http.Client.Timeout。
	dialClient := *env.client
	dialClient.Timeout = 0
	dialCtx, cancelDial := context.WithTimeout(ctx, 15*time.Second)
	conn, _, err := websocket.Dial(dialCtx, gateway, &websocket.DialOptions{HTTPClient: &dialClient})
	cancelDial()
	if err != nil {
		return fmt.Errorf("QQ bot gateway connection failed: %w", unwrapURLError(err))
	}
	defer conn.CloseNow()
	conn.SetReadLimit(1 << 20)

	var sequence atomic.Int64
	if resume != nil {
		sequence.Store(resume.Sequence)
	}
	// connCtx 在返回时结束，或在网关没有响应时带着原因结束，使下面的读取返回。
	connCtx, closeConn := context.WithCancelCause(ctx)
	defer closeConn(nil)
	helloTimer := time.AfterFunc(qqBotGatewayHelloTimeout, func() {
		closeConn(fmt.Errorf("%w: no Hello received", errQQBotGatewayUnresponsive))
	})
	defer helloTimer.Stop()
	// acknowledged 表示最近一次心跳已收到确认（op 11）。
	var acknowledged atomic.Bool
	acknowledged.Store(true)
	write := func(value any) error {
		payload, err := json.Marshal(value)
		if err != nil {
			return err
		}
		writeCtx, cancel := context.WithTimeout(connCtx, 10*time.Second)
		defer cancel()
		return conn.Write(writeCtx, websocket.MessageText, payload)
	}
	for {
		_, raw, err := conn.Read(connCtx)
		if err != nil {
			if resume != nil && !qqBotGatewayResumable(err) {
				*resume = qqBotGatewayResume{}
			}
			if cause := context.Cause(connCtx); errors.Is(cause, errQQBotGatewayUnresponsive) && websocket.CloseStatus(err) == -1 {
				return cause
			}
			return fmt.Errorf("QQ bot gateway closed: %w", err)
		}
		var frame qqBotGatewayFrame
		if json.Unmarshal(raw, &frame) != nil {
			continue
		}
		if frame.S != nil {
			sequence.Store(*frame.S)
			if resume != nil {
				resume.Sequence = *frame.S
			}
		}
		switch frame.Op {
		case 10: // Hello
			helloTimer.Stop()
			var hello struct {
				HeartbeatInterval int64 `json:"heartbeat_interval"`
			}
			_ = json.Unmarshal(frame.D, &hello)
			login := map[string]any{"op": 2, "d": map[string]any{
				"token": "QQBot " + token, "intents": qqBotGatewayIntents, "shard": []int{0, 1},
			}}
			if resume != nil && resume.SessionID != "" {
				login = map[string]any{"op": 6, "d": map[string]any{
					"token": "QQBot " + token, "session_id": resume.SessionID, "seq": resume.Sequence,
				}}
			}
			if err := write(login); err != nil {
				return err
			}
			if hello.HeartbeatInterval > 0 {
				interval := time.Duration(hello.HeartbeatInterval) * time.Millisecond
				go func() {
					ticker := time.NewTicker(interval)
					defer ticker.Stop()
					for {
						select {
						case <-connCtx.Done():
							return
						case <-ticker.C:
						}
						// 上一次心跳到现在仍未确认，说明连接已经失效。
						if !acknowledged.Swap(false) {
							closeConn(fmt.Errorf("%w: heartbeat was not acknowledged", errQQBotGatewayUnresponsive))
							return
						}
						if err := write(map[string]any{"op": 1, "d": sequence.Load()}); err != nil {
							closeConn(fmt.Errorf("%w: send heartbeat: %w", errQQBotGatewayUnresponsive, err))
							return
						}
					}
				}()
			}
		case 11: // Heartbeat ACK
			acknowledged.Store(true)
		case 7: // Reconnect
			return errors.New("QQ bot gateway requested a reconnect")
		case 9: // Invalid Session：通常是令牌无效、会话过期或缺少事件权限。
			qqBotTokens.invalidate(env.endpoints.TokenURL, appID, token)
			if resume != nil {
				*resume = qqBotGatewayResume{}
			}
			return errQQBotGatewaySessionInvalid
		case 0: // Dispatch
			switch frame.T {
			case "READY":
				if resume != nil {
					var ready struct {
						SessionID string `json:"session_id"`
					}
					_ = json.Unmarshal(frame.D, &ready)
					resume.SessionID = ready.SessionID
				}
				if handlers.ready != nil {
					handlers.ready()
				}
				continue
			case "RESUMED":
				if handlers.ready != nil {
					handlers.ready()
				}
				continue
			}
			if handlers.dispatch != nil && handlers.dispatch(frame.T, frame.D) {
				return nil
			}
		}
	}
}

// errQQBotTokenRejected 表示令牌在缓存期内被平台提前作废。
var errQQBotTokenRejected = errors.New("QQ bot access token was rejected")

// connectQQBotGateway 取得令牌和网关地址；网关拒绝令牌时丢弃缓存并用新令牌重试一次，
// 与发送消息时的处理一致。
func connectQQBotGateway(ctx context.Context, env qqBotBindEnv, appID, secret string) (string, string, error) {
	for attempt := 0; ; attempt++ {
		token, err := qqBotTokens.get(ctx, env.client, env.endpoints.TokenURL, appID, secret)
		if err != nil {
			return "", "", err
		}
		gateway, err := fetchQQBotGateway(ctx, env, token)
		if errors.Is(err, errQQBotTokenRejected) && attempt == 0 {
			qqBotTokens.invalidate(env.endpoints.TokenURL, appID, token)
			continue
		}
		return token, gateway, err
	}
}

// fetchQQBotGateway 查询 WebSocket 网关地址并校验。
func fetchQQBotGateway(ctx context.Context, env qqBotBindEnv, token string) (string, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(env.endpoints.APIBase, "/")+"/gateway", nil)
	if err != nil {
		return "", err
	}
	request.Header.Set("Authorization", "QQBot "+token)
	request.Header.Set("User-Agent", "vocat-qqbot-notification/1")
	response, err := env.client.Do(request)
	if err != nil {
		return "", fmt.Errorf("QQ bot gateway lookup failed: %w", unwrapURLError(err))
	}
	defer response.Body.Close()
	var reply struct {
		qqBotReply
		URL string `json:"url"`
	}
	body, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	decodeErr := json.Unmarshal(body, &reply)
	if response.StatusCode == http.StatusUnauthorized {
		return "", fmt.Errorf("%w: %w: QQ bot gateway lookup HTTP 401%s",
			errProviderRejected, errQQBotTokenRejected, reply.describe())
	}
	if decodeErr != nil || response.StatusCode != http.StatusOK || reply.errorCode() != 0 || reply.URL == "" {
		return "", fmt.Errorf("%w: QQ bot gateway lookup HTTP %d%s", errProviderRejected, response.StatusCode, reply.describe())
	}
	return env.checkGateway(ctx, reply.URL)
}

// matchQQBotBindEvent 识别包含绑定码的单聊消息。
func matchQQBotBindEvent(kind string, raw json.RawMessage, code string) (qqBotBindEvent, bool) {
	if kind != "C2C_MESSAGE_CREATE" || code == "" {
		return qqBotBindEvent{}, false
	}
	var event struct {
		ID      string `json:"id"`
		Content string `json:"content"`
		Author  struct {
			UserOpenID string `json:"user_openid"`
		} `json:"author"`
	}
	if json.Unmarshal(raw, &event) != nil || !strings.Contains(strings.ToUpper(event.Content), code) ||
		!qqBotOpenIDPattern.MatchString(event.Author.UserOpenID) {
		return qqBotBindEvent{}, false
	}
	return qqBotBindEvent{OpenID: event.Author.UserOpenID, MessageID: event.ID}, true
}

// completeQQBotCodeBind 保存发送绑定码的用户为接收方，并被动回复确认消息。
func (s *Server) completeQQBotCodeBind(
	ctx context.Context,
	session *qqBotBindSession,
	config map[string]any,
	env qqBotBindEnv,
	appID, secret string,
	event qqBotBindEvent,
) {
	committed, err := s.commitQQBotBind(ctx, session, config, event.OpenID)
	if err != nil {
		s.logger.Error("save QQ bot binding", "error", err)
		s.failQQBotBind(session, "the binding could not be saved")
		return
	}
	if !committed {
		return
	}
	s.logger.Info("QQ bot notification recipient bound", "method", "code")
	// 被动回复带 msg_id，不占用主动消息额度；失败不影响绑定结果。
	if err := replyQQBotBind(ctx, env, appID, secret, event); err != nil {
		s.logger.Warn("QQ bot binding confirmation reply failed", "error", err)
	}
}

// saveQQBotBinding 把凭据和接收方一起写入已保存的配置并启用通道，保留其他字段（如设备范围）。
func (s *Server) saveQQBotBinding(ctx context.Context, config map[string]any, openID string) error {
	stored := map[string]any{}
	current, err := s.store.NotificationSetting(ctx, "qqbot")
	switch {
	case err == nil:
		if err := json.Unmarshal(current.Config, &stored); err != nil {
			return fmt.Errorf("decode stored QQ bot config: %w", err)
		}
	case !errors.Is(err, store.ErrNotFound):
		return err
	}
	for _, key := range []string{"app_id", "app_secret", "proxy"} {
		if value, ok := config[key]; ok {
			stored[key] = value
		}
	}
	stored["target_openid"] = openID
	encoded, err := json.Marshal(stored)
	if err != nil {
		return err
	}
	return s.store.UpsertNotificationSetting(ctx, store.NotificationSetting{
		Channel:         "qqbot",
		Enabled:         true,
		Config:          encoded,
		SensitiveFields: store.DefaultNotificationSensitiveFields("qqbot"),
	})
}

// replyQQBotBind 以被动回复的方式告知用户绑定已完成。
func replyQQBotBind(ctx context.Context, env qqBotBindEnv, appID, secret string, event qqBotBindEvent) error {
	return replyQQBotMessage(ctx, env, appID, secret, event.OpenID, event.MessageID, 1, qqBotBindReply)
}
