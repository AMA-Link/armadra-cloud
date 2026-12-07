package config_test

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/AMA-Link/armadra-cloud/go/internal/cloud/config"
	"github.com/AMA-Link/armadra-cloud/go/internal/core"
)

const key = "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff"

func base() config.MapEnv {
	return config.MapEnv{
		"ARMADRA_CLOUD_ISSUER":       "https://app.armadra.test",
		"ARMADRA_CLOUD_APP_ORIGIN":   "https://app.armadra.test",
		"ARMADRA_CLOUD_DATABASE_URL": "postgres://u:p@127.0.0.1:5432/db",
		"ARMADRA_CLOUD_REDIS_URL":    "redis://127.0.0.1:6379",
		"ARMADRA_CLOUD_MASTER_KEY":   key,
		"ARMADRA_CLOUD_RELAY_DOMAIN": "armadra.test",
	}
}

func with(changes map[string]string) config.MapEnv {
	env := base()
	for name, value := range changes {
		if value == "-" {
			delete(env, "ARMADRA_CLOUD_"+name)
		} else {
			env["ARMADRA_CLOUD_"+name] = value
		}
	}
	return env
}

func TestLoadDefaults(t *testing.T) {
	c, err := config.Load(base())
	if err != nil {
		t.Fatal(err)
	}
	if c.Listen != "0.0.0.0:8100" || !c.RequireEmailVerified || c.DBMaxConns != 10 || c.JobWorkers != 2 || c.TrafficRetentionDays != 400 || c.LogLevel != "info" {
		t.Fatalf("缺省值：%+v", c)
	}
	if c.SMTP != nil || c.Turnstile != nil || c.TrustedProxy != nil || len(c.MasterKey) != 32 || len(c.Warnings) != 0 {
		t.Fatalf("可选项缺省为空：%+v", c)
	}
	if !c.PasswordAuth || c.OAuth.GitHub != nil || c.OAuth.Google != nil || len(c.OAuth.Providers()) != 0 {
		t.Fatalf("口令登录缺省开、没有第三方登录：%+v", c)
	}
}

func TestLoadRejects(t *testing.T) {
	cases := []struct {
		name    string
		changes map[string]string
		want    string
	}{
		{"缺 ISSUER", map[string]string{"ISSUER": "-"}, "ISSUER 必填"},
		{"ISSUER 不是 https", map[string]string{"ISSUER": "http://app.armadra.test", "APP_ORIGIN": "http://app.armadra.test"}, "https 来源"},
		{"ISSUER 带路径", map[string]string{"ISSUER": "https://app.armadra.test/x", "APP_ORIGIN": "https://app.armadra.test/x"}, "不带路径"},
		{"APP_ORIGIN 不等于 ISSUER", map[string]string{"APP_ORIGIN": "https://console.armadra.test"}, "APP_ORIGIN 必须等于 ISSUER"},
		{"缺 DATABASE_URL", map[string]string{"DATABASE_URL": "-"}, "DATABASE_URL 必填"},
		{"远程库不带 sslmode", map[string]string{"DATABASE_URL": "postgres://u:p@db.example.com/db"}, "sslmode=verify-full 或 require"},
		{"远程库 sslmode=disable", map[string]string{"DATABASE_URL": "postgres://u:p@db.example.com/db?sslmode=disable"}, "sslmode=verify-full 或 require"},
		{"DATABASE_URL 不是 postgres", map[string]string{"DATABASE_URL": "mysql://u@h/db"}, "postgres://"},
		{"缺 REDIS_URL", map[string]string{"REDIS_URL": "-"}, "REDIS_URL 必填"},
		{"REDIS_URL 不合法", map[string]string{"REDIS_URL": "http://x"}, "REDIS_URL 不合法"},
		{"缺主密钥", map[string]string{"MASTER_KEY": "-"}, "MASTER_KEY 或 MASTER_KEY_FILE 必填"},
		{"主密钥太短", map[string]string{"MASTER_KEY": "abcd"}, "64 位十六进制"},
		{"缺 RELAY_DOMAIN", map[string]string{"RELAY_DOMAIN": "-"}, "RELAY_DOMAIN 必填"},
		{"RELAY_DOMAIN 不合法", map[string]string{"RELAY_DOMAIN": "-bad_.com"}, "RELAY_DOMAIN 不是合法的域名"},
		{"LISTEN 不合法", map[string]string{"LISTEN": "8100"}, "主机:端口"},
		{"REQUIRE_EMAIL_VERIFIED 不合法", map[string]string{"REQUIRE_EMAIL_VERIFIED": "maybe"}, "1 或 0"},
		{"JOB_WORKERS 不合法", map[string]string{"JOB_WORKERS": "0"}, "正整数"},
		{"DB_MAX_CONNS 不合法", map[string]string{"DB_MAX_CONNS": "0"}, "正整数"},
		{"LOG_LEVEL 不合法", map[string]string{"LOG_LEVEL": "trace"}, "LOG_LEVEL"},
		{"只配了 Turnstile 站点钥", map[string]string{"TURNSTILE_SITE_KEY": "k"}, "两个都配"},
		{"受信代理不合法", map[string]string{"TRUSTED_PROXY": "not-an-ip"}, "TRUSTED_PROXY 不合法"},
		{"受信代理偏好不合法", map[string]string{"TRUSTED_PROXY": "10.0.0.0/8", "TRUSTED_PROXY_PREFER": "x"}, "TRUSTED_PROXY_PREFER"},
		{"指标监听非回环且没有令牌", map[string]string{"METRICS_LISTEN": "0.0.0.0:9100"}, "不是回环地址时必须配"},
		{"SMTP none 非回环", map[string]string{"SMTP_HOST": "smtp.example.com", "SMTP_FROM": "a@b.c", "SMTP_TLS": "none"}, "只许回环"},
		{"SMTP 缺 From", map[string]string{"SMTP_HOST": "smtp.example.com"}, "SMTP_FROM 必填"},
		{"HIBP 不是 https", map[string]string{"HIBP_URL": "http://x"}, "HIBP_URL"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := config.Load(with(c.changes))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("want %q, got %v", c.want, err)
			}
			if strings.Contains(err.Error(), key) || strings.Contains(err.Error(), "u:p@") {
				t.Fatalf("错误里不该有秘密：%v", err)
			}
		})
	}
}

func TestLoopbackAllowsHTTPAndPlainDatabase(t *testing.T) {
	c, err := config.Load(with(map[string]string{
		"ISSUER": "http://127.0.0.1:8100", "APP_ORIGIN": "http://127.0.0.1:8100", "RELAY_DOMAIN": "src.localhost",
		"SMTP_HOST": "127.0.0.1", "SMTP_PORT": "1026", "SMTP_FROM": "noreply@armadra.test", "SMTP_TLS": "none",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if c.Issuer != "http://127.0.0.1:8100" || c.SMTP == nil || c.SMTP.Port != 1026 || c.SMTP.TLS != "none" {
		t.Fatalf("%+v", c)
	}
}

func TestRemoteDatabaseWithSSL(t *testing.T) {
	for _, mode := range []string{"verify-full", "require"} {
		if _, err := config.Load(with(map[string]string{"DATABASE_URL": "postgres://u:p@db.example.com/db?sslmode=" + mode})); err != nil {
			t.Fatalf("%s 应通过：%v", mode, err)
		}
	}
}

func TestSecretsFromFilesAndConflicts(t *testing.T) {
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "master")
	if err := os.WriteFile(keyFile, []byte(key+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := config.Load(with(map[string]string{"MASTER_KEY": "-", "MASTER_KEY_FILE": keyFile}))
	if err != nil || len(c.MasterKey) != 32 {
		t.Fatalf("从文件读主密钥：%v", err)
	}
	if _, err := config.Load(with(map[string]string{"MASTER_KEY_FILE": keyFile})); err == nil || !strings.Contains(err.Error(), "只能给一个") {
		t.Fatalf("MASTER_KEY 与 MASTER_KEY_FILE 同给应拒绝：%v", err)
	}
	if _, err := config.Load(with(map[string]string{"MASTER_KEY": "-", "MASTER_KEY_FILE": filepath.Join(dir, "none")})); err == nil {
		t.Fatal("文件不存在应拒绝")
	}
	secret := filepath.Join(dir, "smtp")
	if err := os.WriteFile(secret, []byte("hunter2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err = config.Load(with(map[string]string{"SMTP_HOST": "smtp.example.com", "SMTP_FROM": "a@b.c", "SMTP_PASSWORD_FILE": secret}))
	if err != nil || c.SMTP.Password != "hunter2" || c.SMTP.TLS != "starttls" || c.SMTP.Port != 587 {
		t.Fatalf("SMTP：%+v %v", c.SMTP, err)
	}
	// 配置对象的字符串形式不含秘密。
	for _, text := range []string{c.String(), strings.ReplaceAll(strings.ReplaceAll(c.String(), "Config", ""), "{", "")} {
		if strings.Contains(text, key) || strings.Contains(text, "hunter2") || strings.Contains(text, "u:p") {
			t.Fatalf("字符串里不该有秘密：%s", text)
		}
	}
}

func TestChallengeScopes(t *testing.T) {
	dir := t.TempDir()
	secret := filepath.Join(dir, "turnstile")
	if err := os.WriteFile(secret, []byte("s"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := config.Load(with(map[string]string{"TURNSTILE_SITE_KEY": "site", "TURNSTILE_SECRET_FILE": secret}))
	if err != nil {
		t.Fatal(err)
	}
	want := []core.ChallengeScope{core.ScopeLogin, core.ScopeRegister, core.ScopeResetStart, core.ScopeLinksAccept}
	if !reflect.DeepEqual(c.Turnstile.Scope, want) {
		t.Fatalf("缺省范围四项都生效：%v", c.Turnstile.Scope)
	}
	if len(c.Warnings) != 0 {
		t.Fatalf("缺省范围不再有启动警告：%v", c.Warnings)
	}
	if _, err := config.Load(with(map[string]string{"TURNSTILE_SITE_KEY": "site", "TURNSTILE_SECRET_FILE": secret, "CHALLENGE_SCOPE": "auth.nope"})); err == nil {
		t.Fatal("不认识的范围应拒绝")
	}
	c, err = config.Load(with(map[string]string{"TURNSTILE_SITE_KEY": "site", "TURNSTILE_SECRET_FILE": secret, "CHALLENGE_SCOPE": "auth.changePassword,auth.login"}))
	if err != nil || len(c.Turnstile.Scope) != 2 || len(c.Warnings) != 0 {
		t.Fatalf("显式范围：%+v %v", c.Turnstile, err)
	}
	if _, err := config.Load(with(map[string]string{"TURNSTILE_SITE_KEY": "site", "TURNSTILE_SECRET_FILE": filepath.Join(dir, "no")})); err == nil {
		t.Fatal("密钥文件不存在应拒绝")
	}
}

func TestTrustedProxyAndUnknownVariables(t *testing.T) {
	env := with(map[string]string{"TRUSTED_PROXY": "10.0.0.0/8, 127.0.0.1/32", "TRUSTED_PROXY_PREFER": "real-ip"})
	env["ARMADRA_CLOUD_OAUTH_GITHUB_ID"] = "x" // 不是 CLIENT_ID：仍是未知变量
	env["UNRELATED"] = "y"
	c, err := config.Load(env)
	if err != nil {
		t.Fatal(err)
	}
	if c.TrustedProxy == nil || len(c.TrustedProxy.Proxies) != 2 || c.TrustedProxy.Prefer != "real-ip" {
		t.Fatalf("受信代理：%+v", c.TrustedProxy)
	}
	if len(c.Warnings) != 1 || !strings.Contains(c.Warnings[0], "ARMADRA_CLOUD_OAUTH_GITHUB_ID") {
		t.Fatalf("未知变量只记一条警告：%v", c.Warnings)
	}
	c, _ = config.Load(with(map[string]string{"TRUSTED_PROXY": "10.0.0.1"}))
	if c.TrustedProxy.Prefer != "forwarded-for" {
		t.Fatalf("缺省偏好：%q", c.TrustedProxy.Prefer)
	}
}

// 连接串里带口令：DATABASE_URL 与 REDIS_URL 也可以用 *_FILE 给，两个都给是配错，错误不回显取值。
func TestConnectionStringsFromFiles(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "db")
	redis := filepath.Join(dir, "redis")
	if err := os.WriteFile(db, []byte("postgres://u:file-pass@127.0.0.1:5432/db\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(redis, []byte("redis://:redis-pass@127.0.0.1:6379\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := config.Load(with(map[string]string{"DATABASE_URL": "-", "DATABASE_URL_FILE": db, "REDIS_URL": "-", "REDIS_URL_FILE": redis}))
	if err != nil || !strings.Contains(c.DatabaseURL, "file-pass") || !strings.Contains(c.RedisURL, "redis-pass") {
		t.Fatalf("从文件读连接串：%v", err)
	}
	if _, err := config.Load(with(map[string]string{"DATABASE_URL_FILE": db})); err == nil || !strings.Contains(err.Error(), "只能给一个") {
		t.Fatalf("DATABASE_URL 与 DATABASE_URL_FILE 同给应拒绝：%v", err)
	}
	if _, err := config.Load(with(map[string]string{"REDIS_URL": "-", "REDIS_URL_FILE": filepath.Join(dir, "none")})); err == nil || strings.Contains(err.Error(), "redis-pass") {
		t.Fatalf("文件不存在应拒绝：%v", err)
	}
	env := with(map[string]string{"DATABASE_URL": "-", "DATABASE_URL_FILE": db, "REDIS_URL": "-", "REDIS_URL_FILE": redis})
	if dbURL, redisURL, err := config.LoadRedis(env); err != nil || !strings.Contains(dbURL, "file-pass") || !strings.Contains(redisURL, "redis-pass") {
		t.Fatalf("LoadRedis：%v", err)
	}
	if _, err := config.LoadDatabaseURL(env); err != nil {
		t.Fatal(err)
	}
}

// 指标监听：回环地址不要令牌；非回环（空主机 :端口、0.0.0.0、别的地址）必须配 METRICS_TOKEN_FILE，否则拒绝启动。
// 令牌文件是空的等于没配。
func TestMetricsListenNeedsTokenOffLoopback(t *testing.T) {
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "metrics_token")
	if err := os.WriteFile(tokenFile, []byte("metrics-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	emptyFile := filepath.Join(dir, "empty")
	if err := os.WriteFile(emptyFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		listen, token string
		ok            bool
	}{
		{":9100", "", false},
		{"0.0.0.0:9100", "", false},
		{"[::]:9100", "", false},
		{"10.0.0.5:9100", "", false},
		{":9100", emptyFile, false},
		{":9100", tokenFile, true},
		{"0.0.0.0:9100", tokenFile, true},
		{"127.0.0.1:9100", "", true},
		{"[::1]:9100", "", true},
		{"localhost:9100", "", true},
		{"127.0.0.1:9100", tokenFile, true},
	} {
		changes := map[string]string{"METRICS_LISTEN": c.listen}
		if c.token != "" {
			changes["METRICS_TOKEN_FILE"] = c.token
		}
		cfg, err := config.Load(with(changes))
		if c.ok {
			if err != nil || cfg.MetricsListen != c.listen {
				t.Errorf("%s（令牌 %q）应放行：%v", c.listen, c.token, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), "METRICS_LISTEN 不是回环地址时必须配 ARMADRA_CLOUD_METRICS_TOKEN_FILE") {
			t.Errorf("%s（令牌 %q）应拒绝：%v", c.listen, c.token, err)
		}
	}
}

// 第三方登录：CLIENT_ID 与 CLIENT_SECRET_FILE 成对给；配了哪个才开哪个；密钥从文件读，不进 String。
func TestOAuthProviders(t *testing.T) {
	dir := t.TempDir()
	secret := filepath.Join(dir, "secret")
	if err := os.WriteFile(secret, []byte("s3cret-value\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	empty := filepath.Join(dir, "empty")
	if err := os.WriteFile(empty, []byte("  \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := config.Load(with(map[string]string{"OAUTH_GITHUB_CLIENT_ID": "gh-id", "OAUTH_GITHUB_CLIENT_SECRET_FILE": secret}))
	if err != nil || c.OAuth.GitHub == nil || c.OAuth.GitHub.ClientID != "gh-id" || c.OAuth.GitHub.ClientSecret != "s3cret-value" || c.OAuth.Google != nil {
		t.Fatalf("只配 GitHub：%+v %v", c.OAuth, err)
	}
	if got := c.OAuth.Providers(); !reflect.DeepEqual(got, []string{"github"}) {
		t.Fatalf("提供方：%v", got)
	}
	if strings.Contains(c.String(), "s3cret") || strings.Contains(c.String(), "gh-id") {
		t.Fatalf("String 不该带凭据：%s", c.String())
	}
	c, err = config.Load(with(map[string]string{
		"OAUTH_GITHUB_CLIENT_ID": "gh-id", "OAUTH_GITHUB_CLIENT_SECRET_FILE": secret,
		"OAUTH_GOOGLE_CLIENT_ID": "g-id", "OAUTH_GOOGLE_CLIENT_SECRET_FILE": secret,
	}))
	if err != nil || !reflect.DeepEqual(c.OAuth.Providers(), []string{"github", "google"}) || len(c.Warnings) != 0 {
		t.Fatalf("两个都配：%+v %v", c.OAuth, err)
	}
	for name, changes := range map[string]map[string]string{
		"只给 ID":        {"OAUTH_GOOGLE_CLIENT_ID": "g-id"},
		"只给密钥文件":       {"OAUTH_GITHUB_CLIENT_SECRET_FILE": secret},
		"密钥文件不存在":      {"OAUTH_GITHUB_CLIENT_ID": "x", "OAUTH_GITHUB_CLIENT_SECRET_FILE": filepath.Join(dir, "none")},
		"密钥文件是空的":      {"OAUTH_GITHUB_CLIENT_ID": "x", "OAUTH_GITHUB_CLIENT_SECRET_FILE": empty},
		"Google 密钥是空的": {"OAUTH_GOOGLE_CLIENT_ID": "x", "OAUTH_GOOGLE_CLIENT_SECRET_FILE": empty},
	} {
		if _, err := config.Load(with(changes)); err == nil {
			t.Errorf("%s 应拒绝", name)
		} else if strings.Contains(err.Error(), "s3cret") {
			t.Errorf("%s 的错误不该回显密钥：%v", name, err)
		}
	}
}

// 口令登录开关：缺省 on；off 且没配第三方登录时警告（普通账号登不进来）。
func TestPasswordAuthSwitch(t *testing.T) {
	for value, want := range map[string]bool{"-": true, "on": true, "ON": true, "off": false, "Off": false} {
		c, err := config.Load(with(map[string]string{"PASSWORD_AUTH": value}))
		if err != nil || c.PasswordAuth != want {
			t.Errorf("PASSWORD_AUTH=%s：%v %v", value, c, err)
		}
	}
	for _, value := range []string{"false", "0", "no", "disabled"} {
		if _, err := config.Load(with(map[string]string{"PASSWORD_AUTH": value})); err == nil || !strings.Contains(err.Error(), "on | off") {
			t.Errorf("PASSWORD_AUTH=%s 应拒绝：%v", value, err)
		}
	}
	c, err := config.Load(with(map[string]string{"PASSWORD_AUTH": "off"}))
	if err != nil || len(c.Warnings) != 1 || !strings.Contains(c.Warnings[0], "没有配置任何第三方登录") {
		t.Fatalf("off 且没有第三方登录应警告：%v %v", c.Warnings, err)
	}
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err = config.Load(with(map[string]string{"PASSWORD_AUTH": "off", "OAUTH_GOOGLE_CLIENT_ID": "g", "OAUTH_GOOGLE_CLIENT_SECRET_FILE": secret}))
	if err != nil || len(c.Warnings) != 0 || c.PasswordAuth {
		t.Fatalf("off 且配了第三方登录不警告：%v %v", c.Warnings, err)
	}
}

func TestDBMaxConnsValidation(t *testing.T) {
	t.Run("缺省为 DefaultDBMaxConns", func(t *testing.T) {
		c, err := config.Load(base())
		if err != nil {
			t.Fatal(err)
		}
		if c.DBMaxConns != config.DefaultDBMaxConns {
			t.Fatalf("DBMaxConns=%d want=%d", c.DBMaxConns, config.DefaultDBMaxConns)
		}
	})

	t.Run("非正整数与非法取值全部拒绝", func(t *testing.T) {
		for _, bad := range []string{"0", "-1", "-42", "abc", "10.5", "10x", "1 2"} {
			t.Run(bad, func(t *testing.T) {
				_, err := config.Load(with(map[string]string{"DB_MAX_CONNS": bad}))
				if err == nil || !strings.Contains(err.Error(), "ARMADRA_CLOUD_DB_MAX_CONNS") || !strings.Contains(err.Error(), "正整数") {
					t.Fatalf("DB_MAX_CONNS=%q 应被拒绝：got %v", bad, err)
				}
			})
		}
	})

	t.Run("正整数被接受（含首尾空白）", func(t *testing.T) {
		for _, tc := range []struct {
			raw  string
			want int
		}{
			{"1", 1},
			{"10", 10},
			{"32", 32},
			{" 64 ", 64},
		} {
			c, err := config.Load(with(map[string]string{"DB_MAX_CONNS": tc.raw}))
			if err != nil {
				t.Fatalf("DB_MAX_CONNS=%q 应通过：%v", tc.raw, err)
			}
			if c.DBMaxConns != tc.want {
				t.Fatalf("DB_MAX_CONNS=%q -> %d, want %d", tc.raw, c.DBMaxConns, tc.want)
			}
		}
	})
}
