package postgres

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/AMA-Link/armadra-cloud/go/internal/store"
)

func TestConnectPoolOptions(t *testing.T) {
	const dsn = "postgres://u:s3cret@127.0.0.1:5432/db"
	ctx := context.Background()

	t.Run("缺省连接池上限与生命周期参数", func(t *testing.T) {
		pool, err := connect(ctx, Options{URL: dsn})
		if err != nil {
			t.Fatal(err)
		}
		defer pool.Close()

		cfg := pool.Config()
		if cfg.MaxConns != 10 {
			t.Fatalf("default MaxConns=%d want=10", cfg.MaxConns)
		}
		if cfg.MaxConnIdleTime != 5*time.Minute {
			t.Fatalf("default MaxConnIdleTime=%v want=5m", cfg.MaxConnIdleTime)
		}
		if cfg.MaxConnLifetime != 30*time.Minute {
			t.Fatalf("default MaxConnLifetime=%v want=30m", cfg.MaxConnLifetime)
		}
	})

	t.Run("零值或负值回落到缺省值", func(t *testing.T) {
		pool, err := connect(ctx, Options{
			URL:             dsn,
			MaxConns:        -5,
			MaxConnIdleTime: -time.Second,
			MaxConnLifetime: -time.Minute,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer pool.Close()

		cfg := pool.Config()
		if cfg.MaxConns != 10 || cfg.MaxConnIdleTime != 5*time.Minute || cfg.MaxConnLifetime != 30*time.Minute {
			t.Fatalf("negative options should fall back to defaults: maxConns=%d idle=%v life=%v",
				cfg.MaxConns, cfg.MaxConnIdleTime, cfg.MaxConnLifetime)
		}
	})

	t.Run("正数显式配置生效并保留运行时参数", func(t *testing.T) {
		pool, err := connect(ctx, Options{
			URL:             dsn,
			MaxConns:        24,
			MaxConnIdleTime: 2 * time.Minute,
			MaxConnLifetime: 15 * time.Minute,
			Schema:          "tenant_alpha",
			ApplicationName: "armadra-test",
		})
		if err != nil {
			t.Fatal(err)
		}
		defer pool.Close()

		cfg := pool.Config()
		if cfg.MaxConns != 24 {
			t.Fatalf("MaxConns=%d want=24", cfg.MaxConns)
		}
		if cfg.MaxConnIdleTime != 2*time.Minute {
			t.Fatalf("MaxConnIdleTime=%v want=2m", cfg.MaxConnIdleTime)
		}
		if cfg.MaxConnLifetime != 15*time.Minute {
			t.Fatalf("MaxConnLifetime=%v want=15m", cfg.MaxConnLifetime)
		}
		if got := cfg.ConnConfig.RuntimeParams["search_path"]; got != "tenant_alpha" {
			t.Fatalf("search_path=%q want=tenant_alpha", got)
		}
		if got := cfg.ConnConfig.RuntimeParams["application_name"]; got != "armadra-test" {
			t.Fatalf("application_name=%q want=armadra-test", got)
		}
	})

	t.Run("非法 schema 与坏连接串不泄露口令", func(t *testing.T) {
		if _, err := connect(ctx, Options{URL: dsn, Schema: "Bad-Schema"}); store.KindOf(err) != store.KindUnknown {
			t.Fatalf("bad schema err=%v want KindUnknown", err)
		}
		_, err := connect(ctx, Options{URL: "://bad s3cret-pass"})
		if store.KindOf(err) != store.KindUnreachable || strings.Contains(err.Error(), "s3cret-pass") {
			t.Fatalf("bad url err=%v", err)
		}
	})
}
