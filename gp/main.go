package main

import (
	"bufio"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	_ "time/tzdata"
)

//go:embed web/index.html
var embeddedFiles embed.FS

const (
	minIntervalMinutes = 5
	maxIntervalMinutes = 1440
)

type Config struct {
	Listen                 string `json:"listen"`
	Timezone               string `json:"timezone"`
	DeepSeekBaseURL        string `json:"deepseek_base_url"`
	RequestTimeoutSeconds  int    `json:"request_timeout_seconds"`
	DefaultIntervalMinutes int    `json:"default_interval_minutes"`
	HistoryRetentionDays   int    `json:"history_retention_days"`
	AppUsername            string `json:"app_username"`
	AppPassword            string `json:"app_password"`
}

type BalanceInfo struct {
	Currency        string `json:"currency"`
	TotalBalance    string `json:"total_balance"`
	GrantedBalance  string `json:"granted_balance"`
	ToppedUpBalance string `json:"topped_up_balance"`
}

type Snapshot struct {
	CheckedAt   time.Time     `json:"checked_at"`
	IsAvailable bool          `json:"is_available"`
	Balances    []BalanceInfo `json:"balances"`
}

type State struct {
	EncryptedAPIKey string     `json:"encrypted_api_key,omitempty"`
	KeyHint         string     `json:"key_hint,omitempty"`
	IntervalMinutes int        `json:"interval_minutes"`
	Enabled         bool       `json:"enabled"`
	LastCheckedAt   *time.Time `json:"last_checked_at,omitempty"`
	LastStatus      string     `json:"last_status,omitempty"`
	LastError       string     `json:"last_error,omitempty"`
	UpdatedAt       time.Time  `json:"updated_at"`
}

type Store struct {
	mu            sync.RWMutex
	statePath     string
	historyPath   string
	secret        []byte
	state         State
	history       []Snapshot
	retentionDays int
}

type App struct {
	cfg          Config
	location     *time.Location
	store        *Store
	client       *http.Client
	logger       *log.Logger
	checkMu      sync.Mutex
	scheduleWake chan struct{}
	indexHTML    []byte
}

type decimalAccumulator map[string]*big.Rat

type dailyAccumulator struct {
	Date       string
	Currency   string
	Opening    *big.Rat
	Closing    *big.Rat
	Consumed   *big.Rat
	Increased  *big.Rat
	CheckCount int
}

type previousBalance struct {
	Total *big.Rat
}

func defaultConfig() Config {
	return Config{
		Listen:                 "0.0.0.0:8787",
		Timezone:               "Asia/Shanghai",
		DeepSeekBaseURL:        "https://api.deepseek.com",
		RequestTimeoutSeconds:  20,
		DefaultIntervalMinutes: 60,
		HistoryRetentionDays:   400,
		AppUsername:            "admin",
	}
}

func loadConfig(path string) (Config, error) {
	cfg := defaultConfig()
	content, err := os.ReadFile(path)
	if err != nil {
		return cfg, fmt.Errorf("读取配置文件 %s: %w", path, err)
	}
	if err := json.Unmarshal(content, &cfg); err != nil {
		return cfg, fmt.Errorf("解析配置文件 %s: %w", path, err)
	}

	overrideString("LISTEN_ADDR", &cfg.Listen)
	overrideString("APP_TIMEZONE", &cfg.Timezone)
	overrideString("DEEPSEEK_BASE_URL", &cfg.DeepSeekBaseURL)
	overrideString("APP_USERNAME", &cfg.AppUsername)
	overrideString("APP_PASSWORD", &cfg.AppPassword)
	overrideInt("REQUEST_TIMEOUT_SECONDS", &cfg.RequestTimeoutSeconds)
	overrideInt("DEFAULT_INTERVAL_MINUTES", &cfg.DefaultIntervalMinutes)
	overrideInt("HISTORY_RETENTION_DAYS", &cfg.HistoryRetentionDays)

	cfg.Listen = strings.TrimSpace(cfg.Listen)
	cfg.Timezone = strings.TrimSpace(cfg.Timezone)
	cfg.DeepSeekBaseURL = strings.TrimRight(strings.TrimSpace(cfg.DeepSeekBaseURL), "/")
	cfg.AppUsername = strings.TrimSpace(cfg.AppUsername)
	if cfg.Listen == "" {
		return cfg, errors.New("listen 不能为空")
	}
	if cfg.DeepSeekBaseURL == "" {
		return cfg, errors.New("deepseek_base_url 不能为空")
	}
	if cfg.RequestTimeoutSeconds <= 0 {
		return cfg, errors.New("request_timeout_seconds 必须大于 0")
	}
	if cfg.DefaultIntervalMinutes < minIntervalMinutes || cfg.DefaultIntervalMinutes > maxIntervalMinutes {
		return cfg, fmt.Errorf("default_interval_minutes 必须在 %d-%d 之间", minIntervalMinutes, maxIntervalMinutes)
	}
	if cfg.HistoryRetentionDays < 1 {
		return cfg, errors.New("history_retention_days 必须大于 0")
	}
	if cfg.AppUsername == "" {
		cfg.AppUsername = "admin"
	}
	return cfg, nil
}

func overrideString(name string, target *string) {
	if value, ok := os.LookupEnv(name); ok {
		*target = value
	}
}

func overrideInt(name string, target *int) {
	value, ok := os.LookupEnv(name)
	if !ok || strings.TrimSpace(value) == "" {
		return
	}
	parsed, err := strconv.Atoi(value)
	if err == nil {
		*target = parsed
	}
}

func newStore(dataDir string, defaultInterval, retentionDays int) (*Store, error) {
	if err := os.MkdirAll(dataDir, 0o750); err != nil {
		return nil, fmt.Errorf("创建数据目录: %w", err)
	}
	store := &Store{
		statePath:     filepath.Join(dataDir, "state.json"),
		historyPath:   filepath.Join(dataDir, "history.jsonl"),
		retentionDays: retentionDays,
		state: State{
			IntervalMinutes: defaultInterval,
			Enabled:         true,
			UpdatedAt:       time.Now().UTC(),
		},
	}

	secret, err := loadOrCreateSecret(filepath.Join(dataDir, "secret.key"))
	if err != nil {
		return nil, err
	}
	store.secret = secret
	if err := store.loadState(); err != nil {
		return nil, err
	}
	if err := store.loadHistory(); err != nil {
		return nil, err
	}
	if store.state.IntervalMinutes < minIntervalMinutes || store.state.IntervalMinutes > maxIntervalMinutes {
		store.state.IntervalMinutes = defaultInterval
	}
	return store, nil
}

func loadOrCreateSecret(path string) ([]byte, error) {
	if content, err := os.ReadFile(path); err == nil {
		decoded, decodeErr := base64.RawStdEncoding.DecodeString(strings.TrimSpace(string(content)))
		if decodeErr != nil || len(decoded) != 32 {
			return nil, errors.New("secret.key 无效；请恢复原文件，或删除 state.json 后重新初始化")
		}
		return decoded, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("读取 secret.key: %w", err)
	}

	secret := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, secret); err != nil {
		return nil, fmt.Errorf("生成加密密钥: %w", err)
	}
	encoded := base64.RawStdEncoding.EncodeToString(secret)
	if err := os.WriteFile(path, []byte(encoded+"\n"), 0o600); err != nil {
		return nil, fmt.Errorf("保存 secret.key: %w", err)
	}
	return secret, nil
}

func (s *Store) loadState() error {
	content, err := os.ReadFile(s.statePath)
	if errors.Is(err, os.ErrNotExist) {
		return s.saveStateLocked()
	}
	if err != nil {
		return fmt.Errorf("读取 state.json: %w", err)
	}
	if err := json.Unmarshal(content, &s.state); err != nil {
		return fmt.Errorf("解析 state.json: %w", err)
	}
	return nil
}

func (s *Store) loadHistory() error {
	file, err := os.Open(s.historyPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("读取 history.jsonl: %w", err)
	}
	defer file.Close()

	scanner := bufio.NewScanner(file)
	buffer := make([]byte, 0, 64*1024)
	scanner.Buffer(buffer, 1024*1024)
	line := 0
	for scanner.Scan() {
		line++
		if strings.TrimSpace(scanner.Text()) == "" {
			continue
		}
		var snapshot Snapshot
		if err := json.Unmarshal(scanner.Bytes(), &snapshot); err != nil {
			return fmt.Errorf("解析 history.jsonl 第 %d 行: %w", line, err)
		}
		s.history = append(s.history, snapshot)
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("扫描 history.jsonl: %w", err)
	}
	sort.Slice(s.history, func(i, j int) bool {
		return s.history[i].CheckedAt.Before(s.history[j].CheckedAt)
	})

	s.mu.Lock()
	changed := s.pruneLocked(time.Now().UTC())
	if changed {
		err = s.rewriteHistoryLocked()
	}
	s.mu.Unlock()
	return err
}

func (s *Store) saveStateLocked() error {
	content, err := json.MarshalIndent(s.state, "", "  ")
	if err != nil {
		return err
	}
	return atomicWriteFile(s.statePath, append(content, '\n'), 0o600)
}

func (s *Store) rewriteHistoryLocked() error {
	var builder strings.Builder
	encoder := json.NewEncoder(&builder)
	encoder.SetEscapeHTML(false)
	for _, snapshot := range s.history {
		if err := encoder.Encode(snapshot); err != nil {
			return err
		}
	}
	return atomicWriteFile(s.historyPath, []byte(builder.String()), 0o600)
}

func atomicWriteFile(path string, content []byte, mode os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, content, mode); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func (s *Store) pruneLocked(now time.Time) bool {
	cutoff := now.AddDate(0, 0, -s.retentionDays)
	index := 0
	for index < len(s.history) && s.history[index].CheckedAt.Before(cutoff) {
		index++
	}
	if index == 0 {
		return false
	}
	remaining := make([]Snapshot, len(s.history)-index)
	copy(remaining, s.history[index:])
	s.history = remaining
	return true
}

func (s *Store) GetState() State {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return cloneState(s.state)
}

func cloneState(state State) State {
	copyState := state
	if state.LastCheckedAt != nil {
		value := *state.LastCheckedAt
		copyState.LastCheckedAt = &value
	}
	return copyState
}

func (s *Store) GetHistory() []Snapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	result := make([]Snapshot, len(s.history))
	copy(result, s.history)
	return result
}

func (s *Store) UpdateSettings(apiKey *string, interval int, enabled bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if apiKey != nil {
		cleaned := strings.TrimSpace(*apiKey)
		if cleaned == "" {
			return errors.New("API Key 不能为空")
		}
		encrypted, err := encryptSecret(s.secret, cleaned)
		if err != nil {
			return err
		}
		s.state.EncryptedAPIKey = encrypted
		s.state.KeyHint = makeKeyHint(cleaned)
		s.state.LastError = ""
	}
	s.state.IntervalMinutes = interval
	s.state.Enabled = enabled
	s.state.UpdatedAt = time.Now().UTC()
	return s.saveStateLocked()
}

func (s *Store) ClearAPIKey() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state.EncryptedAPIKey = ""
	s.state.KeyHint = ""
	s.state.LastStatus = ""
	s.state.LastError = ""
	s.state.LastCheckedAt = nil
	s.state.UpdatedAt = time.Now().UTC()
	return s.saveStateLocked()
}

func (s *Store) DecryptAPIKey() (string, error) {
	s.mu.RLock()
	encrypted := s.state.EncryptedAPIKey
	s.mu.RUnlock()
	if encrypted == "" {
		return "", errors.New("尚未保存 DeepSeek API Key")
	}
	return decryptSecret(s.secret, encrypted)
}

func (s *Store) RecordSuccess(snapshot Snapshot) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	file, err := os.OpenFile(s.historyPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("打开 history.jsonl: %w", err)
	}
	encoder := json.NewEncoder(file)
	encoder.SetEscapeHTML(false)
	encodeErr := encoder.Encode(snapshot)
	closeErr := file.Close()
	if encodeErr != nil {
		return fmt.Errorf("写入 history.jsonl: %w", encodeErr)
	}
	if closeErr != nil {
		return fmt.Errorf("关闭 history.jsonl: %w", closeErr)
	}

	s.history = append(s.history, snapshot)
	if s.pruneLocked(snapshot.CheckedAt) {
		if err := s.rewriteHistoryLocked(); err != nil {
			return err
		}
	}
	now := snapshot.CheckedAt.UTC()
	s.state.LastCheckedAt = &now
	s.state.LastStatus = "success"
	s.state.LastError = ""
	s.state.UpdatedAt = time.Now().UTC()
	return s.saveStateLocked()
}

func (s *Store) RecordFailure(message string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	s.state.LastCheckedAt = &now
	s.state.LastStatus = "error"
	s.state.LastError = message
	s.state.UpdatedAt = now
	return s.saveStateLocked()
}

func encryptSecret(secret []byte, plaintext string) (string, error) {
	block, err := aes.NewCipher(secret)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	ciphertext := gcm.Seal(nonce, nonce, []byte(plaintext), nil)
	return base64.RawStdEncoding.EncodeToString(ciphertext), nil
}

func decryptSecret(secret []byte, encoded string) (string, error) {
	ciphertext, err := base64.RawStdEncoding.DecodeString(encoded)
	if err != nil {
		return "", errors.New("已保存的 API Key 密文无效")
	}
	block, err := aes.NewCipher(secret)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	if len(ciphertext) < gcm.NonceSize() {
		return "", errors.New("已保存的 API Key 密文长度无效")
	}
	nonce, data := ciphertext[:gcm.NonceSize()], ciphertext[gcm.NonceSize():]
	plaintext, err := gcm.Open(nil, nonce, data, nil)
	if err != nil {
		return "", errors.New("无法解密已保存的 API Key，请检查 data/secret.key")
	}
	return string(plaintext), nil
}

func makeKeyHint(apiKey string) string {
	if len(apiKey) <= 8 {
		return "****"
	}
	return apiKey[:3] + "…" + apiKey[len(apiKey)-4:]
}

func newApp(cfg Config, store *Store, location *time.Location, logger *log.Logger) (*App, error) {
	indexHTML, err := embeddedFiles.ReadFile("web/index.html")
	if err != nil {
		return nil, err
	}
	return &App{
		cfg:          cfg,
		location:     location,
		store:        store,
		client:       &http.Client{Timeout: time.Duration(cfg.RequestTimeoutSeconds) * time.Second},
		logger:       logger,
		scheduleWake: make(chan struct{}, 1),
		indexHTML:    indexHTML,
	}, nil
}

func (a *App) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", a.handleHealth)
	mux.HandleFunc("/", a.auth(a.handleIndex))
	mux.HandleFunc("/api/status", a.auth(a.handleStatus))
	mux.HandleFunc("/api/settings", a.auth(a.handleSettings))
	mux.HandleFunc("/api/settings/key", a.auth(a.handleDeleteKey))
	mux.HandleFunc("/api/check", a.auth(a.handleCheck))
	return a.securityHeaders(mux)
}

func (a *App) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; script-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self'; frame-ancestors 'none'")
		w.Header().Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

func (a *App) auth(next http.HandlerFunc) http.HandlerFunc {
	if a.cfg.AppPassword == "" {
		return next
	}
	return func(w http.ResponseWriter, r *http.Request) {
		username, password, ok := r.BasicAuth()
		validUser := subtle.ConstantTimeCompare([]byte(username), []byte(a.cfg.AppUsername)) == 1
		validPassword := subtle.ConstantTimeCompare([]byte(password), []byte(a.cfg.AppPassword)) == 1
		if !ok || !validUser || !validPassword {
			w.Header().Set("WWW-Authenticate", `Basic realm="DeepSeek Balance Monitor", charset="UTF-8"`)
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}

func (a *App) handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, http.MethodGet)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (a *App) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet {
		methodNotAllowed(w, http.MethodGet)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(a.indexHTML)
}

func (a *App) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, http.MethodGet)
		return
	}
	writeJSON(w, http.StatusOK, a.buildStatus())
}

func (a *App) handleSettings(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, http.MethodPost)
		return
	}
	var input struct {
		APIKey          string `json:"api_key"`
		IntervalMinutes int    `json:"interval_minutes"`
		Enabled         bool   `json:"enabled"`
	}
	if err := decodeJSON(r, &input); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if input.IntervalMinutes < minIntervalMinutes || input.IntervalMinutes > maxIntervalMinutes {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("查询间隔必须在 %d-%d 分钟之间", minIntervalMinutes, maxIntervalMinutes))
		return
	}
	var apiKey *string
	if strings.TrimSpace(input.APIKey) != "" {
		apiKey = &input.APIKey
	}
	if err := a.store.UpdateSettings(apiKey, input.IntervalMinutes, input.Enabled); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	a.wakeScheduler()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "status": a.buildStatus()})
}

func (a *App) handleDeleteKey(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		methodNotAllowed(w, http.MethodDelete)
		return
	}
	if err := a.store.ClearAPIKey(); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	a.wakeScheduler()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (a *App) handleCheck(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, http.MethodPost)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Duration(a.cfg.RequestTimeoutSeconds+5)*time.Second)
	defer cancel()
	snapshot, err := a.performBalanceCheck(ctx)
	if err != nil {
		status := http.StatusBadGateway
		if strings.Contains(err.Error(), "尚未保存") || strings.Contains(err.Error(), "正在进行") {
			status = http.StatusBadRequest
		}
		writeError(w, status, err.Error())
		return
	}
	a.wakeScheduler()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "snapshot": snapshot, "status": a.buildStatus()})
}

func (a *App) performBalanceCheck(ctx context.Context) (Snapshot, error) {
	if !a.checkMu.TryLock() {
		return Snapshot{}, errors.New("已有一次余额查询正在进行")
	}
	defer a.checkMu.Unlock()

	apiKey, err := a.store.DecryptAPIKey()
	if err != nil {
		return Snapshot{}, err
	}

	request, err := http.NewRequestWithContext(ctx, http.MethodGet, a.cfg.DeepSeekBaseURL+"/user/balance", nil)
	if err != nil {
		return Snapshot{}, err
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Authorization", "Bearer "+apiKey)

	response, err := a.client.Do(request)
	if err != nil {
		message := "请求 DeepSeek 失败: " + err.Error()
		_ = a.store.RecordFailure(message)
		return Snapshot{}, errors.New(message)
	}
	defer response.Body.Close()

	body, err := io.ReadAll(io.LimitReader(response.Body, 1024*1024))
	if err != nil {
		message := "读取 DeepSeek 响应失败: " + err.Error()
		_ = a.store.RecordFailure(message)
		return Snapshot{}, errors.New(message)
	}
	if response.StatusCode != http.StatusOK {
		detail := strings.TrimSpace(string(body))
		if len(detail) > 400 {
			detail = detail[:400] + "…"
		}
		message := fmt.Sprintf("DeepSeek 返回 HTTP %d: %s", response.StatusCode, detail)
		_ = a.store.RecordFailure(message)
		return Snapshot{}, errors.New(message)
	}

	var payload struct {
		IsAvailable  bool `json:"is_available"`
		BalanceInfos []struct {
			Currency        string `json:"currency"`
			TotalBalance    string `json:"total_balance"`
			GrantedBalance  string `json:"granted_balance"`
			ToppedUpBalance string `json:"topped_up_balance"`
		} `json:"balance_infos"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		message := "DeepSeek 返回了无效 JSON: " + err.Error()
		_ = a.store.RecordFailure(message)
		return Snapshot{}, errors.New(message)
	}
	if len(payload.BalanceInfos) == 0 {
		message := "DeepSeek 响应中缺少 balance_infos"
		_ = a.store.RecordFailure(message)
		return Snapshot{}, errors.New(message)
	}

	snapshot := Snapshot{CheckedAt: time.Now().UTC(), IsAvailable: payload.IsAvailable}
	for _, item := range payload.BalanceInfos {
		currency := strings.ToUpper(strings.TrimSpace(item.Currency))
		if currency == "" {
			continue
		}
		values := []string{item.TotalBalance, item.GrantedBalance, item.ToppedUpBalance}
		for _, value := range values {
			if _, err := parseDecimal(value); err != nil {
				message := fmt.Sprintf("DeepSeek 返回了无效金额 %q", value)
				_ = a.store.RecordFailure(message)
				return Snapshot{}, errors.New(message)
			}
		}
		snapshot.Balances = append(snapshot.Balances, BalanceInfo{
			Currency:        currency,
			TotalBalance:    normalizeDecimal(item.TotalBalance),
			GrantedBalance:  normalizeDecimal(item.GrantedBalance),
			ToppedUpBalance: normalizeDecimal(item.ToppedUpBalance),
		})
	}
	if len(snapshot.Balances) == 0 {
		message := "DeepSeek 响应中没有有效余额数据"
		_ = a.store.RecordFailure(message)
		return Snapshot{}, errors.New(message)
	}
	sort.Slice(snapshot.Balances, func(i, j int) bool {
		return snapshot.Balances[i].Currency < snapshot.Balances[j].Currency
	})
	if err := a.store.RecordSuccess(snapshot); err != nil {
		return Snapshot{}, fmt.Errorf("保存余额记录: %w", err)
	}
	return snapshot, nil
}

func parseDecimal(value string) (*big.Rat, error) {
	cleaned := strings.TrimSpace(value)
	if cleaned == "" {
		cleaned = "0"
	}
	rat, ok := new(big.Rat).SetString(cleaned)
	if !ok {
		return nil, fmt.Errorf("无效金额 %q", value)
	}
	return rat, nil
}

func normalizeDecimal(value string) string {
	rat, err := parseDecimal(value)
	if err != nil {
		return value
	}
	return ratString(rat)
}

func ratString(value *big.Rat) string {
	if value == nil {
		return "0"
	}
	text := value.FloatString(8)
	text = strings.TrimRight(text, "0")
	text = strings.TrimRight(text, ".")
	if text == "-0" || text == "" {
		return "0"
	}
	return text
}

func newAccumulator() decimalAccumulator {
	return make(decimalAccumulator)
}

func (a decimalAccumulator) add(currency string, value *big.Rat) {
	if value == nil {
		return
	}
	if _, ok := a[currency]; !ok {
		a[currency] = new(big.Rat)
	}
	a[currency].Add(a[currency], value)
}

func accumulatorToStrings(values decimalAccumulator) map[string]string {
	result := make(map[string]string, len(values))
	for currency, value := range values {
		result[currency] = ratString(value)
	}
	return result
}

func (a *App) buildStatus() map[string]any {
	state := a.store.GetState()
	history := a.store.GetHistory()
	now := time.Now().UTC()
	today := now.In(a.location).Format("2006-01-02")
	cutoff24h := now.Add(-24 * time.Hour)

	todayConsumed := newAccumulator()
	last24hConsumed := newAccumulator()
	daily := make(map[string]*dailyAccumulator)
	previous := make(map[string]previousBalance)
	current := make([]map[string]any, 0)
	trend := make([]map[string]any, 0)

	for _, snapshot := range history {
		date := snapshot.CheckedAt.In(a.location).Format("2006-01-02")
		for _, balance := range snapshot.Balances {
			total, err := parseDecimal(balance.TotalBalance)
			if err != nil {
				continue
			}
			key := date + "\x00" + balance.Currency
			entry, ok := daily[key]
			if !ok {
				entry = &dailyAccumulator{
					Date:      date,
					Currency:  balance.Currency,
					Opening:   new(big.Rat).Set(total),
					Closing:   new(big.Rat).Set(total),
					Consumed:  new(big.Rat),
					Increased: new(big.Rat),
				}
				daily[key] = entry
			} else {
				entry.Closing.Set(total)
			}
			entry.CheckCount++

			if prev, ok := previous[balance.Currency]; ok {
				delta := new(big.Rat).Sub(prev.Total, total)
				if delta.Sign() > 0 {
					entry.Consumed.Add(entry.Consumed, delta)
					if date == today {
						todayConsumed.add(balance.Currency, delta)
					}
					if !snapshot.CheckedAt.Before(cutoff24h) {
						last24hConsumed.add(balance.Currency, delta)
					}
				} else if delta.Sign() < 0 {
					entry.Increased.Add(entry.Increased, new(big.Rat).Neg(delta))
				}
			}
			previous[balance.Currency] = previousBalance{Total: new(big.Rat).Set(total)}
			trend = append(trend, map[string]any{
				"checked_at": snapshot.CheckedAt,
				"currency":   balance.Currency,
				"total":      ratString(total),
			})
		}
	}

	if len(history) > 0 {
		latest := history[len(history)-1]
		for _, balance := range latest.Balances {
			current = append(current, map[string]any{
				"checked_at":        latest.CheckedAt,
				"is_available":      latest.IsAvailable,
				"currency":          balance.Currency,
				"total_balance":     balance.TotalBalance,
				"granted_balance":   balance.GrantedBalance,
				"topped_up_balance": balance.ToppedUpBalance,
			})
		}
	}

	dailyRows := make([]map[string]any, 0, len(daily))
	for _, entry := range daily {
		dailyRows = append(dailyRows, map[string]any{
			"date":            entry.Date,
			"currency":        entry.Currency,
			"opening_balance": ratString(entry.Opening),
			"closing_balance": ratString(entry.Closing),
			"consumption":     ratString(entry.Consumed),
			"increase":        ratString(entry.Increased),
			"checks":          entry.CheckCount,
		})
	}
	sort.Slice(dailyRows, func(i, j int) bool {
		dateI := dailyRows[i]["date"].(string)
		dateJ := dailyRows[j]["date"].(string)
		if dateI == dateJ {
			return dailyRows[i]["currency"].(string) < dailyRows[j]["currency"].(string)
		}
		return dateI > dateJ
	})
	if len(dailyRows) > 60 {
		dailyRows = dailyRows[:60]
	}
	if len(trend) > 240 {
		trend = trend[len(trend)-240:]
	}

	recent := history
	if len(recent) > 50 {
		recent = recent[len(recent)-50:]
	}
	recentCopy := make([]Snapshot, len(recent))
	for i := range recent {
		recentCopy[len(recent)-1-i] = recent[i]
	}

	settings := map[string]any{
		"key_configured":   state.EncryptedAPIKey != "",
		"key_hint":         state.KeyHint,
		"interval_minutes": state.IntervalMinutes,
		"enabled":          state.Enabled,
		"last_checked_at":  state.LastCheckedAt,
		"last_status":      state.LastStatus,
		"last_error":       state.LastError,
	}

	nextCheckAt := a.calculateNextCheckAt(state, now)
	return map[string]any{
		"ok":                   true,
		"server_time":          now,
		"timezone":             a.cfg.Timezone,
		"settings":             settings,
		"next_check_at":        nextCheckAt,
		"current":              current,
		"today_consumption":    accumulatorToStrings(todayConsumed),
		"last_24h_consumption": accumulatorToStrings(last24hConsumed),
		"daily":                dailyRows,
		"recent_snapshots":     recentCopy,
		"trend":                trend,
	}
}

func (a *App) calculateNextCheckAt(state State, now time.Time) *time.Time {
	if !state.Enabled || state.EncryptedAPIKey == "" {
		return nil
	}
	next := now.Add(3 * time.Second)
	if state.LastCheckedAt != nil {
		next = state.LastCheckedAt.Add(time.Duration(state.IntervalMinutes) * time.Minute)
		if !next.After(now) {
			next = now.Add(time.Second)
		}
	}
	next = next.UTC()
	return &next
}

func (a *App) runScheduler(ctx context.Context) {
	for {
		state := a.store.GetState()
		if !state.Enabled || state.EncryptedAPIKey == "" {
			select {
			case <-ctx.Done():
				return
			case <-a.scheduleWake:
				continue
			}
		}

		now := time.Now().UTC()
		next := now.Add(3 * time.Second)
		if state.LastCheckedAt != nil {
			next = state.LastCheckedAt.Add(time.Duration(state.IntervalMinutes) * time.Minute)
			if !next.After(now) {
				next = now.Add(time.Second)
			}
		}

		timer := time.NewTimer(time.Until(next))
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				<-timer.C
			}
			return
		case <-a.scheduleWake:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			continue
		case <-timer.C:
			checkCtx, cancel := context.WithTimeout(ctx, time.Duration(a.cfg.RequestTimeoutSeconds+5)*time.Second)
			_, err := a.performBalanceCheck(checkCtx)
			cancel()
			if err != nil {
				a.logger.Printf("定时查询失败: %v", err)
			} else {
				a.logger.Printf("定时查询完成")
			}
		}
	}
}

func (a *App) wakeScheduler() {
	select {
	case a.scheduleWake <- struct{}{}:
	default:
	}
}

func decodeJSON(r *http.Request, target any) error {
	defer r.Body.Close()
	decoder := json.NewDecoder(io.LimitReader(r.Body, 1024*1024))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return fmt.Errorf("请求参数无效: %w", err)
	}
	if decoder.Decode(&struct{}{}) != io.EOF {
		return errors.New("请求体只能包含一个 JSON 对象")
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]any{"ok": false, "error": message})
}

func methodNotAllowed(w http.ResponseWriter, methods ...string) {
	w.Header().Set("Allow", strings.Join(methods, ", "))
	writeError(w, http.StatusMethodNotAllowed, "请求方法不允许")
}

func runHealthcheck(cfg Config) error {
	host, port, err := net.SplitHostPort(cfg.Listen)
	if err != nil {
		return fmt.Errorf("解析 listen: %w", err)
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	url := "http://" + net.JoinHostPort(host, port) + "/healthz"
	client := &http.Client{Timeout: 3 * time.Second}
	response, err := client.Get(url)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", response.StatusCode)
	}
	return nil
}

func main() {
	configPath := flag.String("config", "./config.json", "配置文件路径")
	dataDir := flag.String("data", "./data", "数据目录")
	healthcheck := flag.Bool("healthcheck", false, "执行一次本机健康检查后退出")
	flag.Parse()

	logger := log.New(os.Stdout, "", log.LstdFlags|log.LUTC)
	cfg, err := loadConfig(*configPath)
	if err != nil {
		logger.Fatalf("加载配置失败: %v", err)
	}
	if *healthcheck {
		if err := runHealthcheck(cfg); err != nil {
			logger.Fatalf("健康检查失败: %v", err)
		}
		return
	}
	location, err := time.LoadLocation(cfg.Timezone)
	if err != nil {
		logger.Fatalf("无效时区 %q: %v", cfg.Timezone, err)
	}
	store, err := newStore(*dataDir, cfg.DefaultIntervalMinutes, cfg.HistoryRetentionDays)
	if err != nil {
		logger.Fatalf("初始化数据存储失败: %v", err)
	}
	app, err := newApp(cfg, store, location, logger)
	if err != nil {
		logger.Fatalf("初始化应用失败: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go app.runScheduler(ctx)

	server := &http.Server{
		Addr:              cfg.Listen,
		Handler:           app.routes(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       20 * time.Second,
		WriteTimeout:      35 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	errChannel := make(chan error, 1)
	go func() {
		logger.Printf("DeepSeek 余额监控已启动，监听 %s，时区 %s", cfg.Listen, cfg.Timezone)
		errChannel <- server.ListenAndServe()
	}()

	signalChannel := make(chan os.Signal, 1)
	notifySignals(signalChannel)
	select {
	case sig := <-signalChannel:
		logger.Printf("收到退出信号: %s", sig)
	case err := <-errChannel:
		if !errors.Is(err, http.ErrServerClosed) {
			logger.Fatalf("HTTP 服务异常退出: %v", err)
		}
	}

	cancel()
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutdownCancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		logger.Printf("服务关闭异常: %v", err)
	}
}
