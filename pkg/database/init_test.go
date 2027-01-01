package database

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"math/big"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/stdlib"
)

func TestPostgresConfig(t *testing.T) {
	t.Setenv("PGTZ", "Asia/Shanghai")
	t.Setenv("PGSSLMODE", "require")
	p := DbInfo{DbHost: "postgres", DbPort: 55432, DbUser: "test user", DbName: "db/测试", DbSSLRootCert: "system",
		DbPassword: "a' b@?%&=+\\ sslmode=require", DbSchema: `"a b",public`}
	cfg, err := postgresConfig(p)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Host != p.DbHost || cfg.Port != 55432 || cfg.User != p.DbUser ||
		cfg.Password != p.DbPassword || cfg.Database != p.DbName {
		t.Fatal("连接字段未按原值传递")
	}
	if cfg.TLSConfig != nil || len(cfg.Fallbacks) != 0 || cfg.RuntimeParams["timezone"] != "UTC" ||
		cfg.RuntimeParams["search_path"] != p.DbSchema {
		t.Fatal("未保留默认 TLS、UTC 或 schema 设置")
	}
	p.DbSSLMode = "invalid"
	if _, err := postgresConfig(p); err == nil || strings.Contains(err.Error(), p.DbPassword) {
		t.Fatal("错误的 SSL 模式必须报错且不得泄露密码")
	}
}

func TestPostgresTLS(t *testing.T) {
	p := DbInfo{DbHost: "postgres", DbPort: 5432, DbTLSServerName: "db.example.test"}
	for _, mode := range []string{"verify-full", "verify-ca", "require"} {
		p.DbSSLMode = mode
		// 低验证等级仍可独立配置，但不能与指定证书名组合。
		p.DbTLSServerName = "db.example.test"
		wantName := p.DbTLSServerName
		if mode != "verify-full" {
			if _, err := postgresConfig(p); err == nil {
				t.Fatal("低验证等级不应接受指定证书名")
			}
			p.DbTLSServerName = ""
			wantName = p.DbHost
		}
		cfg, err := postgresConfig(p)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.TLSConfig == nil || cfg.TLSConfig.ServerName != wantName ||
			cfg.Host != p.DbHost || len(cfg.Fallbacks) != 0 {
			t.Fatalf("%s 未使用指定验证域名或存在降级连接", mode)
		}
		if mode == "verify-full" && cfg.TLSConfig.InsecureSkipVerify {
			t.Fatal("verify-full 未开启主机名校验")
		}
		if mode == "verify-ca" && cfg.TLSConfig.VerifyPeerCertificate == nil {
			t.Fatal("verify-ca 未开启证书链校验")
		}
	}
}

func TestPostgresCertificates(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cert := &x509.Certificate{SerialNumber: big.NewInt(1)}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, pub, priv)
	if err != nil {
		t.Fatal(err)
	}
	key, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certPath, keyPath := filepath.Join(dir, "a & b.crt"), filepath.Join(dir, "a # b.key")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}), 0600); err != nil {
		t.Fatal(err)
	}
	p := DbInfo{DbHost: "postgres", DbPort: 5432, DbSSLMode: "verify-full",
		DbSSLRootCert: certPath, DbSSLCert: certPath, DbSSLKey: keyPath}
	cfg, err := postgresConfig(p)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.TLSConfig == nil || cfg.TLSConfig.RootCAs == nil || len(cfg.TLSConfig.Certificates) != 1 ||
		cfg.TLSConfig.ServerName != p.DbHost || cfg.TLSConfig.InsecureSkipVerify {
		t.Fatal("未加载 CA、客户端证书或默认主机名")
	}
	p.DbSSLKey = ""
	if _, err := postgresConfig(p); err == nil {
		t.Fatal("客户端证书缺少私钥时不应建连")
	}
}

func TestConfigurePool(t *testing.T) {
	cfg, err := postgresConfig(DbInfo{DbHost: "localhost", DbPort: 5432})
	if err != nil {
		t.Fatal(err)
	}
	pool := stdlib.OpenDB(*cfg)
	configurePool(pool, DbInfo{DbMaxOpenConns: 7})
	configurePool(pool, DbInfo{DbMaxOpenConns: -1})
	if n := pool.Stats().MaxOpenConnections; n != 7 {
		t.Errorf("最大连接数为 %d，期望 7", n)
	}
	if err := pool.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestPostgresVerifyAllHosts(t *testing.T) {
	p := DbInfo{DbHost: "proxy,backup", DbPort: 5432, DbSSLMode: "verify-full", DbTLSServerName: "db.example.test"}
	cfg, err := postgresConfig(p)
	if err != nil || len(cfg.Fallbacks) != 1 {
		t.Fatalf("主备地址解析失败 %v", err)
	}
	for _, candidate := range []*tls.Config{cfg.TLSConfig, cfg.Fallbacks[0].TLSConfig} {
		if candidate == nil || candidate.InsecureSkipVerify || candidate.ServerName != p.DbTLSServerName {
			t.Fatal("候选未严格验证域名")
		}
		cert := &x509.Certificate{DNSNames: []string{"other.example.test"}}
		if cert.VerifyHostname(candidate.ServerName) == nil {
			t.Fatal("接受了错误的证书名")
		}
	}
	for _, name := range []string{"bad..name", "*.test", "host:123", " x", ""} {
		p.DbTLSServerName = name
		for _, host := range []string{"/tmp", "/tmp,proxy", "proxy,/tmp", "proxy"} {
			if host == "proxy" && name == "" {
				continue
			}
			p.DbHost = host
			if _, err := postgresConfig(p); err == nil {
				t.Fatalf("接受了不安全配置 %s %s", host, name)
			}
		}
	}
}

func TestPostgresTLSHandshake(t *testing.T) {
	server := httptest.NewTLSServer(nil)
	defer server.Close()
	trusted := x509.NewCertPool()
	trusted.AddCert(server.Certificate())
	for _, name := range []string{"example.com", "wrong.example.invalid"} {
		cfg, err := postgresConfig(DbInfo{DbHost: "proxy", DbPort: 5432, DbSSLMode: "verify-full", DbTLSServerName: name})
		if err != nil {
			t.Fatal(err)
		}
		cfg.TLSConfig.RootCAs = trusted
		conn, err := tls.Dial("tcp", server.Listener.Addr().String(), cfg.TLSConfig)
		if conn != nil {
			if closeErr := conn.Close(); closeErr != nil {
				t.Error(closeErr)
			}
		}
		if name == "example.com" {
			if err != nil {
				t.Fatal(err)
			}
		} else {
			var mismatch x509.HostnameError
			if !errors.As(err, &mismatch) {
				t.Fatalf("错误域名未被证书验证拒绝 %v", err)
			}
		}
	}
}
