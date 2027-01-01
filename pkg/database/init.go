package database

import (
	"crypto/tls"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/flaboy/aira-core/pkg/config"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/schema"
)

var db *gorm.DB

func Database() *gorm.DB {
	return db
}

// WithStartupSession 仅供单线程启动阶段使用。框架迁移通过 Database() 取库，
// 在回调结束（包括 panic）前将它固定到已持锁的会话，禁止在运行中切换。
func WithStartupSession(session *gorm.DB, run func() error) error {
	previous := db
	db = session
	defer func() { db = previous }()
	return run()
}

type DbInfo struct {
	DbType               string
	DbHost               string
	DbPort               int
	DbUser               string
	DbPassword           string
	DbName               string
	DbSchema             string
	DbSSLMode            string
	DbSSLRootCert        string
	DbSSLCert            string
	DbSSLKey             string
	DbTLSServerName      string
	DbMaxOpenConns       int
	DbMaxIdleConns       int
	DbConnMaxLifetimeSec int
	DbConnMaxIdleTimeSec int
}

func postgresConfig(params DbInfo) (*pgx.ConnConfig, error) {
	mode := params.DbSSLMode
	// pgx 会在 sslrootcert=system 时覆盖模式，先校验配置并保证本地默认禁用 TLS。
	switch mode {
	case "", "disable":
		mode = "disable"
		params.DbSSLRootCert, params.DbSSLCert, params.DbSSLKey = "", "", ""
	case "allow", "prefer", "require", "verify-ca", "verify-full":
	default:
		return nil, errors.New("invalid postgres sslmode")
	}
	// 交给 pgx 加载证书并配置验证链。密码不进入连接串及其解析错误。
	options := url.Values{
		"host": {params.DbHost}, "port": {strconv.Itoa(params.DbPort)},
		"sslmode": {mode}, "sslrootcert": {params.DbSSLRootCert},
		"sslcert": {params.DbSSLCert}, "sslkey": {params.DbSSLKey},
	}
	cfg, err := pgx.ParseConfig("postgres://?" + options.Encode())
	if err != nil {
		return nil, fmt.Errorf("parse postgres config: %w", err)
	}
	cfg.User, cfg.Password, cfg.Database = params.DbUser, params.DbPassword, params.DbName
	cfg.RuntimeParams["timezone"] = "UTC"
	if params.DbSchema != "" {
		cfg.RuntimeParams["search_path"] = params.DbSchema
	}
	if mode == "verify-full" || params.DbTLSServerName != "" {
		if err := verifyPostgresHosts(cfg, params.DbTLSServerName); err != nil {
			return nil, err
		}
	}
	return cfg, nil
}

var dnsLabel = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$`)

func verifyPostgresHosts(cfg *pgx.ConnConfig, name string) error {
	if name != "" {
		for _, part := range strings.Split(name, ".") {
			if len(name) > 253 || !dnsLabel.MatchString(part) {
				return errors.New("invalid postgres TLS server name")
			}
		}
	}
	check := func(host string, config *tls.Config) error {
		if strings.HasPrefix(host, "/") || config == nil || config.InsecureSkipVerify {
			return errors.New("postgres TLS requires TCP and sslmode=verify-full for every host")
		}
		if name != "" {
			config.ServerName = name
		}
		return nil
	}
	if err := check(cfg.Host, cfg.TLSConfig); err != nil {
		return err
	}
	for _, fallback := range cfg.Fallbacks {
		if err := check(fallback.Host, fallback.TLSConfig); err != nil {
			return err
		}
	}
	return nil
}

func configurePool(pool *sql.DB, params DbInfo) {
	if params.DbMaxOpenConns > 0 {
		pool.SetMaxOpenConns(params.DbMaxOpenConns)
	}
	if params.DbMaxIdleConns > 0 {
		pool.SetMaxIdleConns(params.DbMaxIdleConns)
	}
	if params.DbConnMaxLifetimeSec > 0 {
		pool.SetConnMaxLifetime(time.Duration(params.DbConnMaxLifetimeSec) * time.Second)
	}
	if params.DbConnMaxIdleTimeSec > 0 {
		pool.SetConnMaxIdleTime(time.Duration(params.DbConnMaxIdleTimeSec) * time.Second)
	}
}

func connectDatabase(params DbInfo) error {
	var driver gorm.Dialector
	var postgresPool *sql.DB
	options := &gorm.Config{
		DisableForeignKeyConstraintWhenMigrating: true,
		NamingStrategy:                           schema.NamingStrategy{SingularTable: false},
	}

	switch strings.ToLower(params.DbType) {
	case "pgsql", "postgresql", "postgres":
		cfg, err := postgresConfig(params)
		if err != nil {
			return err
		}
		postgresPool = stdlib.OpenDB(*cfg)
		driver = postgres.New(postgres.Config{Conn: postgresPool})
		options.TranslateError = true
	case "mysql":
		// 保持 MySQL 原有连接参数和驱动错误类型。
		dbInfo := fmt.Sprintf("%s:%s@tcp(%s:%d)/%s?charset=utf8mb4&parseTime=True&loc=Local",
			params.DbUser, params.DbPassword, params.DbHost, params.DbPort, params.DbName)
		driver = mysql.Open(dbInfo)
	default:
		return fmt.Errorf("unsupported database type: %s", params.DbType)
	}

	conn, err := gorm.Open(driver, options)
	if err != nil {
		if postgresPool != nil {
			err = errors.Join(err, postgresPool.Close())
		}
		return fmt.Errorf("open database: %w", err)
	}
	pool, err := conn.DB()
	if err != nil {
		return fmt.Errorf("get database pool: %w", err)
	}
	configurePool(pool, params)
	db = conn
	return nil
}

func Start() error {
	c := config.Config
	return connectDatabase(DbInfo{
		DbType: c.DB_TYPE, DbHost: c.DB_HOST, DbPort: c.DB_PORT,
		DbUser: c.DB_USER, DbPassword: c.DB_PASSWORD, DbName: c.DB_DBNAME, DbSchema: c.DB_SCHEMA,
		DbSSLMode: c.DB_SSLMODE, DbSSLRootCert: c.DB_SSLROOTCERT,
		DbSSLCert: c.DB_SSLCERT, DbSSLKey: c.DB_SSLKEY, DbTLSServerName: c.DB_TLS_SERVER_NAME,
		DbMaxOpenConns: c.DB_MAX_OPEN_CONNS, DbMaxIdleConns: c.DB_MAX_IDLE_CONNS,
		DbConnMaxLifetimeSec: c.DB_CONN_MAX_LIFETIME_SEC, DbConnMaxIdleTimeSec: c.DB_CONN_MAX_IDLE_TIME_SEC,
	})
}
