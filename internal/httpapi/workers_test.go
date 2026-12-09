package httpapi_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/acmpjob/ai-agent-platform/internal/domain"
)

type workerPayload struct {
	ID           string  `json:"id"`
	Name         string  `json:"name"`
	Platform     string  `json:"platform"`
	Hostname     string  `json:"hostname"`
	Status       string  `json:"status"`
	TokenVersion int     `json:"token_version"`
	LastSeenAt   *string `json:"last_seen_at"`
	RevokedAt    *string `json:"revoked_at"`
	CreatedAt    string  `json:"created_at"`
	UpdatedAt    string  `json:"updated_at"`
}

type workerListPayload struct {
	Items  []workerPayload `json:"items"`
	Total  int             `json:"total"`
	Limit  int             `json:"limit"`
	Offset int             `json:"offset"`
}

type pairingPayload struct {
	PairingID   string `json:"pairing_id"`
	PairingCode string `json:"pairing_code"`
	ExpiresAt   string `json:"expires_at"`
}

type pairWorkerPayload struct {
	Worker workerPayload `json:"worker"`
	Token  string        `json:"token"`
}

type rotatePayload struct {
	Worker workerPayload `json:"worker"`
	Token  string        `json:"token"`
}

type heartbeatPayload struct {
	Status     string `json:"status"`
	ServerTime string `json:"server_time"`
	WorkerID   string `json:"worker_id"`
}

func decodeWorker(t *testing.T, recorder *httptest.ResponseRecorder) workerPayload {
	t.Helper()
	var payload workerPayload
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode worker %q: %v", recorder.Body.String(), err)
	}
	return payload
}

// doWorker 发送带 Bearer Token 的请求；不依赖 testing.T，便于并发用例。
func (env *apiEnv) doWorker(
	method, path, token string, body []byte,
) *httptest.ResponseRecorder {
	var reader *bytes.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	var request *http.Request
	if reader != nil {
		request = httptest.NewRequest(method, "http://127.0.0.1:8765"+path, reader)
		request.Header.Set("Content-Type", "application/json")
	} else {
		request = httptest.NewRequest(method, "http://127.0.0.1:8765"+path, nil)
	}
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	recorder := httptest.NewRecorder()
	env.handler.ServeHTTP(recorder, request)
	return recorder
}

func (env *apiEnv) createPairingHTTP(
	t *testing.T, name, platform, hostname string,
) pairingPayload {
	t.Helper()
	recorder := env.do(t, http.MethodPost, "/api/v1/workers/pairing", map[string]any{
		"name": name, "platform": platform, "hostname": hostname,
	})
	if recorder.Code != http.StatusCreated {
		t.Fatalf("create pairing status = %d, body = %s",
			recorder.Code, recorder.Body.String())
	}
	var payload pairingPayload
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode pairing: %v", err)
	}
	return payload
}

func (env *apiEnv) pairWorkerHTTP(
	t *testing.T, pairingCode string,
) pairWorkerPayload {
	t.Helper()
	recorder := env.do(t, http.MethodPost, "/api/v1/workers/pair",
		map[string]any{"pairing_code": pairingCode})
	if recorder.Code != http.StatusCreated {
		t.Fatalf("pair status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	var payload pairWorkerPayload
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode paired worker: %v", err)
	}
	return payload
}

func (env *apiEnv) heartbeat(t *testing.T, token string) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"version": "0.1.0", "runtime": "opencode", "runtime_version": "2.2.5",
	})
	if err != nil {
		t.Fatalf("marshal heartbeat: %v", err)
	}
	return env.doWorker(http.MethodPost, "/api/v1/worker/heartbeat", token, body)
}

func TestWorkerPairingAndHeartbeatHTTP(t *testing.T) {
	env := newAPIEnv(t)
	pairing := env.createPairingHTTP(t, "desktop-worker-01", "windows", "DESKTOP-01")
	if pairing.PairingID == "" || pairing.PairingCode == "" || pairing.ExpiresAt == "" {
		t.Fatalf("incomplete pairing response: %+v", pairing)
	}
	if _, err := domain.ParseTime(pairing.ExpiresAt); err != nil {
		t.Errorf("expires_at not in project format: %v", err)
	}

	paired := env.pairWorkerHTTP(t, pairing.PairingCode)
	if paired.Worker.Status != "active" {
		t.Errorf("worker status = %q, want active", paired.Worker.Status)
	}
	if paired.Worker.Name != "desktop-worker-01" || paired.Worker.Platform != "windows" {
		t.Errorf("worker = %+v", paired.Worker)
	}
	if paired.Token == "" || !strings.HasPrefix(paired.Token, "agent_") {
		t.Errorf("token format = %q", paired.Token)
	}
	heartbeat := env.heartbeat(t, paired.Token)
	if heartbeat.Code != http.StatusOK {
		t.Fatalf("heartbeat status = %d, body = %s",
			heartbeat.Code, heartbeat.Body.String())
	}
	var heartbeatBody heartbeatPayload
	if err := json.Unmarshal(heartbeat.Body.Bytes(), &heartbeatBody); err != nil {
		t.Fatalf("decode heartbeat: %v", err)
	}
	if heartbeatBody.Status != "ok" || heartbeatBody.WorkerID != paired.Worker.ID {
		t.Errorf("heartbeat = %+v", heartbeatBody)
	}
	if _, err := domain.ParseTime(heartbeatBody.ServerTime); err != nil {
		t.Errorf("server_time invalid: %v", err)
	}

	listRecorder := env.do(t, http.MethodGet, "/api/v1/workers", nil)
	if listRecorder.Code != http.StatusOK {
		t.Fatalf("list status = %d", listRecorder.Code)
	}
	var list workerListPayload
	if err := json.Unmarshal(listRecorder.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode worker list: %v", err)
	}
	if list.Total != 1 || len(list.Items) != 1 || list.Items[0].ID != paired.Worker.ID {
		t.Fatalf("worker list = %+v", list)
	}
	body := listRecorder.Body.String()
	if strings.Contains(body, "token_hash") ||
		strings.Contains(body, "pairing_code") || strings.Contains(body, "machine_id") {
		t.Errorf("worker list leaked internal fields: %s", body)
	}

	detail := decodeWorker(t, env.do(t, http.MethodGet,
		"/api/v1/workers/"+paired.Worker.ID, nil))
	if detail.ID != paired.Worker.ID || detail.Status != "active" {
		t.Errorf("detail = %+v", detail)
	}
}

func TestWorkerAuthHTTP(t *testing.T) {
	env := newAPIEnv(t)
	pairing := env.createPairingHTTP(t, "auth-worker", "windows", "")
	paired := env.pairWorkerHTTP(t, pairing.PairingCode)

	if recorder := env.doWorker(http.MethodPost, "/api/v1/worker/heartbeat", "", nil); recorder.Code != http.StatusUnauthorized {
		t.Fatalf("no token heartbeat status = %d, want 401", recorder.Code)
	}
	if recorder := env.doWorker(http.MethodPost, "/api/v1/worker/heartbeat", "agent_wrong", nil); recorder.Code != http.StatusUnauthorized {
		t.Fatalf("bad token heartbeat status = %d, want 401", recorder.Code)
	}
	if recorder := env.doWorker(http.MethodGet, "/api/v1/workers", "", nil); recorder.Code != http.StatusOK {
		t.Fatalf("admin list should not require worker token, got %d", recorder.Code)
	}

	// 请求体伪造 worker_id 会被严格 JSON 拒绝
	spoofBody, err := json.Marshal(map[string]any{
		"worker_id": "someone-else", "version": "0.1.0",
	})
	if err != nil {
		t.Fatalf("marshal spoof body: %v", err)
	}
	spoof := env.doWorker(http.MethodPost, "/api/v1/worker/heartbeat", paired.Token, spoofBody)
	if spoof.Code != http.StatusBadRequest {
		t.Fatalf("spoofed worker_id status = %d, want 400", spoof.Code)
	}

	// 自定义 Header 不能改变身份
	request := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8765/api/v1/worker/heartbeat",
		strings.NewReader(`{"version":"0.1.0"}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+paired.Token)
	request.Header.Set("X-Worker-Id", "someone-else")
	recorder := httptest.NewRecorder()
	env.handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("custom header heartbeat status = %d", recorder.Code)
	}
	var heartbeat heartbeatPayload
	if err := json.Unmarshal(recorder.Body.Bytes(), &heartbeat); err != nil {
		t.Fatalf("decode heartbeat: %v", err)
	}
	if heartbeat.WorkerID != paired.Worker.ID {
		t.Errorf("worker id = %q, want %q", heartbeat.WorkerID, paired.Worker.ID)
	}

	// 两个 Worker 的 Token 各自绑定自己的 ID，不能互相冒用
	secondPairing := env.createPairingHTTP(t, "auth-worker-2", "windows", "")
	second := env.pairWorkerHTTP(t, secondPairing.PairingCode)
	secondHeartbeat := env.heartbeat(t, second.Token)
	if secondHeartbeat.Code != http.StatusOK {
		t.Fatalf("second heartbeat status = %d", secondHeartbeat.Code)
	}
	var secondBody heartbeatPayload
	if err := json.Unmarshal(secondHeartbeat.Body.Bytes(), &secondBody); err != nil {
		t.Fatalf("decode second heartbeat: %v", err)
	}
	if secondBody.WorkerID != second.Worker.ID {
		t.Errorf("second worker id = %q, want %q", secondBody.WorkerID, second.Worker.ID)
	}
	firstAgain := env.heartbeat(t, paired.Token)
	var firstBody heartbeatPayload
	if err := json.Unmarshal(firstAgain.Body.Bytes(), &firstBody); err != nil {
		t.Fatalf("decode first heartbeat: %v", err)
	}
	if firstBody.WorkerID != paired.Worker.ID {
		t.Errorf("first worker id = %q, want %q", firstBody.WorkerID, paired.Worker.ID)
	}
}

func TestWorkerLifecycleHTTP(t *testing.T) {
	env := newAPIEnv(t)
	pairing := env.createPairingHTTP(t, "lifecycle-worker", "windows", "")
	paired := env.pairWorkerHTTP(t, pairing.PairingCode)
	workerPath := "/api/v1/workers/" + paired.Worker.ID

	disabled := decodeWorker(t, env.do(t, http.MethodPost, workerPath+"/disable", nil))
	if disabled.Status != "disabled" {
		t.Errorf("disabled status = %q", disabled.Status)
	}
	if recorder := env.heartbeat(t, paired.Token); recorder.Code != http.StatusUnauthorized {
		t.Errorf("disabled heartbeat status = %d, want 401", recorder.Code)
	}

	enabled := decodeWorker(t, env.do(t, http.MethodPost, workerPath+"/enable", nil))
	if enabled.Status != "active" {
		t.Errorf("enabled status = %q", enabled.Status)
	}
	if recorder := env.heartbeat(t, paired.Token); recorder.Code != http.StatusOK {
		t.Errorf("heartbeat after enable status = %d", recorder.Code)
	}

	rotateRecorder := env.do(t, http.MethodPost, workerPath+"/rotate-token", nil)
	if rotateRecorder.Code != http.StatusOK {
		t.Fatalf("rotate status = %d, body = %s",
			rotateRecorder.Code, rotateRecorder.Body.String())
	}
	var rotated rotatePayload
	if err := json.Unmarshal(rotateRecorder.Body.Bytes(), &rotated); err != nil {
		t.Fatalf("decode rotate: %v", err)
	}
	if rotated.Token == "" || rotated.Token == paired.Token {
		t.Errorf("rotated token = %q", rotated.Token)
	}
	if rotated.Worker.TokenVersion != 2 {
		t.Errorf("token_version = %d, want 2", rotated.Worker.TokenVersion)
	}
	if recorder := env.heartbeat(t, paired.Token); recorder.Code != http.StatusUnauthorized {
		t.Errorf("old token heartbeat status = %d, want 401", recorder.Code)
	}
	if recorder := env.heartbeat(t, rotated.Token); recorder.Code != http.StatusOK {
		t.Errorf("new token heartbeat status = %d", recorder.Code)
	}
	if strings.Contains(rotateRecorder.Body.String(), "token_hash") {
		t.Error("rotate response leaked token_hash")
	}

	revoked := decodeWorker(t, env.do(t, http.MethodPost, workerPath+"/revoke", nil))
	if revoked.Status != "revoked" || revoked.RevokedAt == nil {
		t.Errorf("revoked worker = %+v", revoked)
	}
	if recorder := env.heartbeat(t, rotated.Token); recorder.Code != http.StatusUnauthorized {
		t.Errorf("revoked heartbeat status = %d, want 401", recorder.Code)
	}
	for _, action := range []string{"enable", "rotate-token", "disable"} {
		recorder := env.do(t, http.MethodPost, workerPath+"/"+action, nil)
		if recorder.Code != http.StatusConflict {
			t.Errorf("%s on revoked worker status = %d, want 409", action, recorder.Code)
		}
		if payload := decodeError(t, recorder); payload.Error.Code != "worker_revoked" {
			t.Errorf("%s error code = %q", action, payload.Error.Code)
		}
	}
}

func TestWorkerPairingErrorsHTTP(t *testing.T) {
	env := newAPIEnv(t)

	wrong := env.do(t, http.MethodPost, "/api/v1/workers/pair",
		map[string]any{"pairing_code": "pair_invalid"})
	if wrong.Code != http.StatusBadRequest {
		t.Fatalf("invalid pairing status = %d, want 400", wrong.Code)
	}
	if payload := decodeError(t, wrong); payload.Error.Code != "invalid_pairing_code" {
		t.Fatalf("invalid pairing code = %q", payload.Error.Code)
	}

	pairing := env.createPairingHTTP(t, "reuse-http", "windows", "")
	env.pairWorkerHTTP(t, pairing.PairingCode)
	reused := env.do(t, http.MethodPost, "/api/v1/workers/pair",
		map[string]any{"pairing_code": pairing.PairingCode})
	if reused.Code != http.StatusConflict {
		t.Fatalf("reused pairing status = %d, want 409", reused.Code)
	}
	if payload := decodeError(t, reused); payload.Error.Code != "pairing_consumed" {
		t.Fatalf("reused code = %q", payload.Error.Code)
	}

	expiring := env.createPairingHTTP(t, "expired-http", "windows", "")
	past := domain.FormatTime(time.Now().UTC().Add(-time.Minute))
	if _, err := env.db.Exec(
		`UPDATE worker_pairing_tokens SET expires_at = ? WHERE id = ?`,
		past, expiring.PairingID); err != nil {
		t.Fatalf("expire pairing: %v", err)
	}
	expired := env.do(t, http.MethodPost, "/api/v1/workers/pair",
		map[string]any{"pairing_code": expiring.PairingCode})
	if expired.Code != http.StatusGone {
		t.Fatalf("expired pairing status = %d, want 410", expired.Code)
	}
	if payload := decodeError(t, expired); payload.Error.Code != "pairing_expired" {
		t.Fatalf("expired code = %q", payload.Error.Code)
	}

	// 名称冲突
	env.createPairingHTTP(t, "duplicate-http", "windows", "")
	namePairing := env.createPairingHTTP(t, "duplicate-http-2", "windows", "")
	env.pairWorkerHTTP(t, namePairing.PairingCode)
	duplicate := env.do(t, http.MethodPost, "/api/v1/workers/pairing",
		map[string]any{"name": "duplicate-http-2"})
	if duplicate.Code != http.StatusConflict {
		t.Fatalf("duplicate name status = %d, want 409", duplicate.Code)
	}
	if payload := decodeError(t, duplicate); payload.Error.Code != "worker_name_taken" {
		t.Fatalf("duplicate name code = %q", payload.Error.Code)
	}

	invalid := env.do(t, http.MethodPost, "/api/v1/workers/pairing", `{"name":`)
	if invalid.Code != http.StatusBadRequest {
		t.Fatalf("invalid json status = %d", invalid.Code)
	}
	emptyName := env.do(t, http.MethodPost, "/api/v1/workers/pairing", map[string]any{})
	if emptyName.Code != http.StatusBadRequest {
		t.Fatalf("empty name status = %d", emptyName.Code)
	}
}

func TestWorkerListPaginationHTTP(t *testing.T) {
	env := newAPIEnv(t)
	for _, name := range []string{"page-a", "page-b", "page-c"} {
		pairing := env.createPairingHTTP(t, name, "windows", "")
		env.pairWorkerHTTP(t, pairing.PairingCode)
	}

	page := env.do(t, http.MethodGet, "/api/v1/workers?limit=2&offset=1", nil)
	var payload workerListPayload
	if err := json.Unmarshal(page.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode page: %v", err)
	}
	if payload.Total != 3 || len(payload.Items) != 2 || payload.Limit != 2 || payload.Offset != 1 {
		t.Fatalf("page = %+v", payload)
	}

	capped := env.do(t, http.MethodGet, "/api/v1/workers?limit=9999", nil)
	if err := json.Unmarshal(capped.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode capped: %v", err)
	}
	if payload.Limit != 200 {
		t.Errorf("limit=9999 should cap at 200, got %d", payload.Limit)
	}

	negativeOffset := env.do(t, http.MethodGet, "/api/v1/workers?offset=-5", nil)
	if err := json.Unmarshal(negativeOffset.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode negative offset: %v", err)
	}
	if payload.Offset != 0 {
		t.Errorf("offset=-5 should normalize to 0, got %d", payload.Offset)
	}

	for _, query := range []string{"?limit=0", "?limit=-1", "?limit=abc", "?offset=abc"} {
		recorder := env.do(t, http.MethodGet, "/api/v1/workers"+query, nil)
		if recorder.Code != http.StatusBadRequest {
			t.Errorf("%s status = %d, want 400", query, recorder.Code)
		}
	}

	missing := env.do(t, http.MethodGet, "/api/v1/workers/missing-worker", nil)
	if missing.Code != http.StatusNotFound {
		t.Fatalf("missing worker status = %d", missing.Code)
	}
	if payload := decodeError(t, missing); payload.Error.Code != "worker_not_found" {
		t.Fatalf("missing worker code = %q", payload.Error.Code)
	}
}
