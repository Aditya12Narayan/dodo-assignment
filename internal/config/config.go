// Package config loads runtime configuration from environment variables.
// No flags, no config files. 12-factor.
package config

import (
	"fmt"
	"os"
	"strconv"
	"time"
)

type Config struct {
	APIPort              int
	DatabaseURL          string
	PSPBaseURL           string
	PSPTimeout           time.Duration
	WebhookWorkerInterval time.Duration
	LogLevel             string
}

type MockPSPConfig struct {
	Port int
}

func Load() (*Config, error) {
	port, err := atoiDefault("API_PORT", 8080)
	if err != nil {
		return nil, err
	}
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		return nil, fmt.Errorf("config: DATABASE_URL is required")
	}
	pspURL := os.Getenv("PSP_BASE_URL")
	if pspURL == "" {
		return nil, fmt.Errorf("config: PSP_BASE_URL is required")
	}
	pspTimeoutMs, err := atoiDefault("PSP_TIMEOUT_MS", 5000)
	if err != nil {
		return nil, err
	}
	workerMs, err := atoiDefault("WEBHOOK_WORKER_INTERVAL_MS", 2000)
	if err != nil {
		return nil, err
	}
	logLevel := os.Getenv("LOG_LEVEL")
	if logLevel == "" {
		logLevel = "info"
	}
	return &Config{
		APIPort:              port,
		DatabaseURL:          dbURL,
		PSPBaseURL:           pspURL,
		PSPTimeout:           time.Duration(pspTimeoutMs) * time.Millisecond,
		WebhookWorkerInterval: time.Duration(workerMs) * time.Millisecond,
		LogLevel:             logLevel,
	}, nil
}

func LoadMockPSP() (*MockPSPConfig, error) {
	port, err := atoiDefault("MOCK_PSP_PORT", 9090)
	if err != nil {
		return nil, err
	}
	return &MockPSPConfig{Port: port}, nil
}

func atoiDefault(key string, def int) (int, error) {
	v := os.Getenv(key)
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("config: %s must be int: %w", key, err)
	}
	return n, nil
}
