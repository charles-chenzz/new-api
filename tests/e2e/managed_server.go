//go:build e2e

package e2e

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/router"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
)

type managedServerConfig struct {
	sqlitePath string
	group      string
	chat       managedChannelConfig
	image      managedChannelConfig
}

type managedChannelConfig struct {
	channelType  int
	key          string
	baseURL      string
	modelMapping string
}

func loadManagedServerConfig(t *testing.T) managedServerConfig {
	t.Helper()

	upstreamType := envInt(t, "NEWAPI_E2E_UPSTREAM_CHANNEL_TYPE", constant.ChannelTypeOpenAI)
	upstreamKey := e2eEnv("NEWAPI_E2E_UPSTREAM_API_KEY")
	upstreamBaseURL := firstNonEmpty(
		e2eEnv("NEWAPI_E2E_UPSTREAM_BASE_URL"),
		"https://api.openai.com",
	)

	chatType := envInt(t, "NEWAPI_E2E_CHAT_CHANNEL_TYPE", upstreamType)
	chatKey := firstNonEmpty(e2eEnv("NEWAPI_E2E_CHAT_CHANNEL_KEY"), upstreamKey)
	chatBaseURL := firstNonEmpty(e2eEnv("NEWAPI_E2E_CHAT_CHANNEL_BASE_URL"), upstreamBaseURL)

	imageType := envInt(t, "NEWAPI_E2E_IMAGE_CHANNEL_TYPE", upstreamType)
	imageKey := firstNonEmpty(e2eEnv("NEWAPI_E2E_IMAGE_CHANNEL_KEY"), upstreamKey, chatKey)
	imageBaseURL := firstNonEmpty(e2eEnv("NEWAPI_E2E_IMAGE_CHANNEL_BASE_URL"), upstreamBaseURL, chatBaseURL)

	return managedServerConfig{
		sqlitePath: e2eEnv("NEWAPI_E2E_SQLITE_PATH"),
		group:      firstNonEmpty(e2eEnv("NEWAPI_E2E_GROUP"), "default"),
		chat: managedChannelConfig{
			channelType:  chatType,
			key:          chatKey,
			baseURL:      strings.TrimRight(chatBaseURL, "/"),
			modelMapping: e2eEnv("NEWAPI_E2E_CHAT_CHANNEL_MODEL_MAPPING"),
		},
		image: managedChannelConfig{
			channelType:  imageType,
			key:          imageKey,
			baseURL:      strings.TrimRight(imageBaseURL, "/"),
			modelMapping: e2eEnv("NEWAPI_E2E_IMAGE_CHANNEL_MODEL_MAPPING"),
		},
	}
}

func validateManagedE2EConfig(t *testing.T, cfg e2eConfig) {
	t.Helper()
	missing := make([]string, 0)
	if cfg.chatModel == "" {
		missing = append(missing, "NEWAPI_E2E_CHAT_MODEL")
	}
	if cfg.imageModel == "" {
		missing = append(missing, "NEWAPI_E2E_IMAGE_MODEL")
	}
	if cfg.apiKey == "" || normalizeNewAPITokenKey(cfg.apiKey) == "" {
		missing = append(missing, "NEWAPI_E2E_API_KEY")
	}
	if cfg.managed.chat.key == "" {
		missing = append(missing, "NEWAPI_E2E_CHAT_CHANNEL_KEY or NEWAPI_E2E_UPSTREAM_API_KEY")
	}
	if cfg.managed.image.key == "" {
		missing = append(missing, "NEWAPI_E2E_IMAGE_CHANNEL_KEY or NEWAPI_E2E_UPSTREAM_API_KEY")
	}
	if len(missing) > 0 {
		t.Skipf("missing managed E2E environment variables: %s", strings.Join(missing, ", "))
	}
	if cfg.managed.chat.channelType <= 0 {
		t.Fatalf("NEWAPI_E2E_CHAT_CHANNEL_TYPE must be a positive integer")
	}
	if cfg.managed.image.channelType <= 0 {
		t.Fatalf("NEWAPI_E2E_IMAGE_CHANNEL_TYPE must be a positive integer")
	}
	if cfg.managed.group == "" {
		t.Fatalf("NEWAPI_E2E_GROUP must not be empty")
	}
}

func startManagedNewAPIServer(t *testing.T, cfg e2eConfig) string {
	t.Helper()

	logPath := setupManagedE2ELogFile(t)
	t.Logf("managed E2E log file: %s", logPath)

	sqlitePath := cfg.managed.sqlitePath
	if sqlitePath == "" {
		sqlitePath = filepath.Join(t.TempDir(), "newapi-e2e.db")
	}

	initManagedRuntime(t, sqlitePath)
	seedManagedServerData(t, cfg)

	gin.SetMode(gin.TestMode)
	server := gin.New()
	server.Use(gin.Recovery())
	server.Use(middleware.RequestId())
	server.Use(middleware.PoweredBy())
	server.Use(middleware.I18n())
	middleware.SetUpLogger(server)
	router.SetRelayRouter(server)

	httpServer := httptest.NewServer(server)
	t.Cleanup(func() {
		httpServer.Close()
		if err := model.CloseDB(); err != nil {
			t.Logf("failed to close managed E2E database: %v", err)
		}
	})
	return httpServer.URL
}

func initManagedRuntime(t *testing.T, sqlitePath string) {
	t.Helper()
	debugEnabled := envBool("NEWAPI_E2E_DEBUG") || envBool("DEBUG")

	common.SQLitePath = sqliteDSN(sqlitePath)
	common.UsingSQLite = false
	common.UsingMySQL = false
	common.UsingPostgreSQL = false
	common.LogSqlType = common.DatabaseTypeSQLite
	common.RedisEnabled = false
	common.MemoryCacheEnabled = false
	common.IsMasterNode = true
	common.SyncFrequency = 60
	common.RelayMaxIdleConns = 500
	common.RelayMaxIdleConnsPerHost = 100
	common.RelayTimeout = 0
	common.GlobalApiRateLimitEnable = false
	common.CriticalRateLimitEnable = false
	common.DebugEnabled = false

	ratio_setting.InitRatioSettings()
	service.InitHttpClient()
	service.InitTokenEncoders()

	if err := model.InitDB(); err != nil {
		t.Fatalf("initialize managed E2E database: %v", err)
	}
	if err := model.InitLogDB(); err != nil {
		t.Fatalf("initialize managed E2E log database: %v", err)
	}
	model.InitOptionMap()
	if err := i18n.Init(); err != nil {
		t.Fatalf("initialize managed E2E i18n: %v", err)
	}
	common.DebugEnabled = debugEnabled
}

func seedManagedServerData(t *testing.T, cfg e2eConfig) {
	t.Helper()
	now := time.Now().Unix()

	passwordHash, err := common.Password2Hash("newapi-e2e-password")
	if err != nil {
		t.Fatalf("hash managed E2E root password: %v", err)
	}
	user := model.User{
		Id:          1,
		Username:    "e2e-root",
		Password:    passwordHash,
		Role:        common.RoleRootUser,
		Status:      common.UserStatusEnabled,
		DisplayName: "E2E Root",
		Quota:       1_000_000_000,
		Group:       cfg.managed.group,
		CreatedAt:   now,
	}
	if err := model.DB.Create(&user).Error; err != nil {
		t.Fatalf("seed managed E2E user: %v", err)
	}

	token := model.Token{
		UserId:         user.Id,
		Key:            normalizeNewAPITokenKey(cfg.apiKey),
		Status:         common.TokenStatusEnabled,
		Name:           "server-tools-e2e",
		CreatedTime:    now,
		AccessedTime:   now,
		ExpiredTime:    -1,
		RemainQuota:    1_000_000_000,
		UnlimitedQuota: true,
		Group:          cfg.managed.group,
	}
	if err := model.DB.Create(&token).Error; err != nil {
		t.Fatalf("seed managed E2E token: %v", err)
	}

	if err := seedManagedChannel(cfg.managed.chat, "server-tools-e2e-chat", cfg.chatModel, cfg.managed.group, now); err != nil {
		t.Fatalf("seed managed E2E chat channel: %v", err)
	}
	if err := seedManagedChannel(cfg.managed.image, "server-tools-e2e-image", cfg.imageModel, cfg.managed.group, now); err != nil {
		t.Fatalf("seed managed E2E image channel: %v", err)
	}

	setup := model.Setup{
		Version:       common.Version,
		InitializedAt: now,
	}
	if err := model.DB.Create(&setup).Error; err != nil {
		t.Fatalf("seed managed E2E setup: %v", err)
	}
	constant.Setup = true
	model.GetPricing()
}

func seedManagedChannel(channelCfg managedChannelConfig, name string, channelModel string, group string, now int64) error {
	baseURL := channelCfg.baseURL
	channel := model.Channel{
		Type:        channelCfg.channelType,
		Key:         channelCfg.key,
		Status:      common.ChannelStatusEnabled,
		Name:        name,
		CreatedTime: now,
		BaseURL:     &baseURL,
		Models:      channelModel,
		Group:       group,
	}
	if channelCfg.modelMapping != "" {
		channel.ModelMapping = &channelCfg.modelMapping
	}
	return channel.Insert()
}

func normalizeNewAPITokenKey(apiKey string) string {
	apiKey = strings.TrimSpace(apiKey)
	apiKey = strings.TrimPrefix(apiKey, "Bearer ")
	apiKey = strings.TrimPrefix(apiKey, "bearer ")
	apiKey = strings.TrimPrefix(apiKey, "sk-")
	if before, _, ok := strings.Cut(apiKey, "-"); ok {
		return before
	}
	return apiKey
}

func sqliteDSN(path string) string {
	if strings.Contains(path, "?") {
		return path
	}
	return fmt.Sprintf("%s?_busy_timeout=30000", path)
}

func envBool(name string) bool {
	value, _ := envBoolExplicit(name)
	return value
}

func envBoolExplicit(name string) (bool, bool) {
	rawValue, ok := os.LookupEnv(name)
	if !ok {
		return false, false
	}
	switch strings.ToLower(strings.TrimSpace(rawValue)) {
	case "1", "true", "yes", "y", "on":
		return true, true
	default:
		return false, true
	}
}

func e2eEnv(name string) string {
	value := strings.TrimSpace(os.Getenv(name))
	switch value {
	case "...", "sk-...", "sk-upstream-provider-key", "sk-your-real-upstream-key", "<key>", "<api-key>", "<newapi-token>", "<upstream-api-key>":
		return ""
	default:
		return value
	}
}

func e2eEnvDefault(name string, defaultValue string) string {
	if _, ok := os.LookupEnv(name); ok {
		return e2eEnv(name)
	}
	return defaultValue
}

func hasManagedE2EEnv() bool {
	for _, name := range []string{
		"NEWAPI_E2E_UPSTREAM_CHANNEL_TYPE",
		"NEWAPI_E2E_UPSTREAM_API_KEY",
		"NEWAPI_E2E_UPSTREAM_BASE_URL",
		"NEWAPI_E2E_CHAT_CHANNEL_TYPE",
		"NEWAPI_E2E_CHAT_CHANNEL_KEY",
		"NEWAPI_E2E_CHAT_CHANNEL_BASE_URL",
		"NEWAPI_E2E_CHAT_CHANNEL_MODEL_MAPPING",
		"NEWAPI_E2E_IMAGE_CHANNEL_TYPE",
		"NEWAPI_E2E_IMAGE_CHANNEL_KEY",
		"NEWAPI_E2E_IMAGE_CHANNEL_BASE_URL",
		"NEWAPI_E2E_IMAGE_CHANNEL_MODEL_MAPPING",
		"NEWAPI_E2E_SQLITE_PATH",
	} {
		if e2eEnv(name) != "" {
			return true
		}
	}
	return false
}

func envInt(t *testing.T, name string, defaultValue int) int {
	t.Helper()
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return defaultValue
	}
	parsed, err := strconv.Atoi(value)
	if err != nil {
		t.Fatalf("%s must be an integer: %v", name, err)
	}
	return parsed
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value != "" {
			return value
		}
	}
	return ""
}

func randomHex(t *testing.T, bytesLen int) string {
	t.Helper()
	buf := make([]byte, bytesLen)
	if _, err := rand.Read(buf); err != nil {
		t.Fatalf("generate random E2E token: %v", err)
	}
	return hex.EncodeToString(buf)
}

func setupManagedE2ELogFile(t *testing.T) string {
	t.Helper()
	logPath := e2eEnv("NEWAPI_E2E_LOG_FILE")
	if logPath == "" {
		logPath = filepath.Join("tests", "e2e", "server-tools.log")
	}
	logPath = resolveE2EPath(t, logPath)
	if err := os.MkdirAll(filepath.Dir(logPath), 0755); err != nil {
		t.Fatalf("create managed E2E log directory: %v", err)
	}
	fd, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		t.Fatalf("open managed E2E log file %q: %v", logPath, err)
	}
	_, _ = fmt.Fprintf(fd, "\n=== managed E2E %s %s ===\n", t.Name(), time.Now().Format(time.RFC3339))

	common.LogWriterMu.Lock()
	previousWriter := gin.DefaultWriter
	previousErrorWriter := gin.DefaultErrorWriter
	gin.DefaultWriter = io.MultiWriter(previousWriter, fd)
	gin.DefaultErrorWriter = io.MultiWriter(previousErrorWriter, fd)
	common.LogWriterMu.Unlock()

	t.Cleanup(func() {
		common.LogWriterMu.Lock()
		gin.DefaultWriter = previousWriter
		gin.DefaultErrorWriter = previousErrorWriter
		common.LogWriterMu.Unlock()
		_ = fd.Close()
	})
	return logPath
}

func resolveE2EPath(t *testing.T, path string) string {
	t.Helper()
	if filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(findRepoRoot(t), path)
}

func findRepoRoot(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("get working directory: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(wd, "go.mod")); err == nil {
			return wd
		}
		parent := filepath.Dir(wd)
		if parent == wd {
			t.Fatalf("failed to find repository root from %q", wd)
		}
		wd = parent
	}
}
