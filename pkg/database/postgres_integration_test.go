//go:build pg17

package database

import (
	"crypto/rand"
	"fmt"
	"github.com/jackc/pgx/v5/stdlib"
	"os"
	"testing"

	"github.com/flaboy/aira-core/pkg/config"
)

func TestPostgres17Start(t *testing.T) {
	prevConfig, prevDB := config.Config, db
	t.Cleanup(func() { config.Config, db = prevConfig, prevDB })
	cfg, err := postgresConfig(DbInfo{DbHost: "127.0.0.1", DbPort: 55432, DbUser: "postgres", DbPassword: os.Getenv("AIRA_TEST_PG_PASSWORD"), DbName: "postgres"})
	if err != nil {
		t.Fatal(err)
	}
	admin := stdlib.OpenDB(*cfg)
	t.Cleanup(func() {
		if err := admin.Close(); err != nil {
			t.Error(err)
		}
	})
	var version int
	if err := admin.QueryRow("SHOW server_version_num").Scan(&version); err != nil || version/10000 != 17 {
		t.Fatalf("expected PG17: %v", err)
	}
	var nonce [12]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("aira_core_test_%x", nonce)
	if _, err := admin.Exec("CREATE DATABASE " + name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec("DROP DATABASE " + name + " WITH (FORCE)"); err != nil {
			t.Error(err)
		}
	})
	for _, alias := range []string{"postgres", "PgSQL", "postgresql"} {
		t.Run(alias, func(t *testing.T) {
			config.Config = &config.InfraConfig{
				DB_TYPE: alias, DB_HOST: "127.0.0.1", DB_PORT: 55432, DB_USER: "postgres",
				DB_PASSWORD: os.Getenv("AIRA_TEST_PG_PASSWORD"), DB_DBNAME: name,
				DB_SCHEMA: "pg_catalog", DefaultTimezone: "Asia/Shanghai",
				DB_MAX_OPEN_CONNS: 3, DB_MAX_IDLE_CONNS: 1,
				DB_CONN_MAX_LIFETIME_SEC: 60, DB_CONN_MAX_IDLE_TIME_SEC: 30,
			}
			if err := Start(); err != nil {
				t.Fatal(err)
			}
			pool, err := Database().DB()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := pool.Close(); err != nil {
					t.Error(err)
				}
			})
			if !db.TranslateError || !db.DisableForeignKeyConstraintWhenMigrating || pool.Stats().MaxOpenConnections != 3 {
				t.Fatal("GORM 配置或连接池透传错误")
			}
			conn, err := pool.Conn(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			var zone, schema string
			var version int
			if err := pool.QueryRow("SHOW TIMEZONE").Scan(&zone); err != nil {
				t.Fatal(err)
			}
			if err := conn.QueryRowContext(t.Context(), "SELECT current_schema(), current_setting('server_version_num')::int").Scan(&schema, &version); err != nil {
				t.Fatal(err)
			}
			if err := conn.Close(); err != nil {
				t.Fatal(err)
			}
			if version/10000 != 17 || zone != "UTC" || schema != "pg_catalog" || pool.Stats().Idle != 1 {
				t.Fatalf("版本=%d 时区=%s schema=%s 空闲连接=%d", version, zone, schema, pool.Stats().Idle)
			}
			t.Logf("PostgreSQL %d SHOW TIMEZONE=%s", version, zone)
		})
	}
}
