package main

import (
	"os"
	"testing"
	"time"

	"github.com/kelseyhightower/envconfig"
)

func TestGitCacheDefaultsAreBounded(t *testing.T) {
	for _, k := range []string{"GIT_CACHE_MAX_SIZE", "GIT_CACHE_MIN_FREE", "GIT_CACHE_MAX_IDLE",
		"GIT_CACHE_MAX_CONCURRENT_UNPACKS", "GIT_CACHE_SWEEP_INTERVAL"} {
		t.Setenv(k, "") // restores any value at cleanup
		os.Unsetenv(k)  // envconfig skips defaults for set-but-empty vars
	}
	var cfg Config
	if err := envconfig.Process("", &cfg); err != nil {
		t.Fatal(err)
	}
	gc, err := gitCacheConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if gc.MaxBytes != 20<<30 || gc.MinFreeBytes != 10<<30 || gc.MaxIdle != 24*time.Hour ||
		gc.MaxConcurrentUnpacks != 4 || gc.Root != cfg.CachePath {
		t.Fatalf("defaults = %+v", gc)
	}
	if cfg.GitCacheSweepInterval != 5*time.Minute {
		t.Fatalf("sweep interval = %v", cfg.GitCacheSweepInterval)
	}
}

func TestGitCacheConfigFromEnv(t *testing.T) {
	t.Setenv("GIT_CACHE_MAX_SIZE", "50GiB")
	t.Setenv("GIT_CACHE_MIN_FREE", "100GiB")
	t.Setenv("GIT_CACHE_MAX_IDLE", "6h")
	var cfg Config
	if err := envconfig.Process("", &cfg); err != nil {
		t.Fatal(err)
	}
	gc, err := gitCacheConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if gc.MaxBytes != 50<<30 || gc.MinFreeBytes != 100<<30 || gc.MaxIdle != 6*time.Hour {
		t.Fatalf("config = %+v", gc)
	}

	cfg.GitCacheMaxSize = "lots"
	if _, err := gitCacheConfig(cfg); err == nil {
		t.Fatal("invalid GIT_CACHE_MAX_SIZE accepted")
	}
}
