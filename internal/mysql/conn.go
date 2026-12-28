package mysql

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"fmt"
	"net"
	"os"
	"time"

	gomysql "github.com/go-sql-driver/mysql"

	"github.com/sriharip316/myhealthz/internal/config"
)

func buildTLSConfig(cfg *config.Config) (*tls.Config, error) {
	switch cfg.TLSMode {
	case "true", "skip-verify":
	default:
		return nil, nil
	}
	tlsConf := &tls.Config{ServerName: cfg.TLSServerName}
	if cfg.TLSMode == "skip-verify" {
		tlsConf.InsecureSkipVerify = true
	}
	if cfg.TLSCAFile != "" {
		pem, err := os.ReadFile(cfg.TLSCAFile)
		if err != nil {
			return nil, fmt.Errorf("read -tls-ca-file: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("-tls-ca-file contains no valid certificates")
		}
		tlsConf.RootCAs = pool
	}
	if cfg.TLSCertFile != "" {
		cert, err := tls.LoadX509KeyPair(cfg.TLSCertFile, cfg.TLSKeyFile)
		if err != nil {
			return nil, fmt.Errorf("load client certificate: %w", err)
		}
		tlsConf.Certificates = []tls.Certificate{cert}
	}
	return tlsConf, nil
}

// beforeConnect decides the endpoint again before every new connection: with
// no endpoint flag the sidecar may start before the database, when its socket
// does not exist yet. TLS is TCP-only, so a socket connection never uses it.
func beforeConnect(cfg *config.Config, tlsConf *tls.Config) func(context.Context, *gomysql.Config) error {
	return func(_ context.Context, c *gomysql.Config) error {
		ep := ResolveEndpoint(cfg)
		c.Net, c.Addr, c.TLS = ep.Network, ep.Addr, nil
		if ep.Network == "tcp" {
			// The driver names the server after the address only when the
			// pool is set up; the address is decided here, so fill it in.
			c.TLS = tlsConf
			if tlsConf != nil && tlsConf.ServerName == "" && !tlsConf.InsecureSkipVerify {
				c.TLS = tlsConf.Clone()
				c.TLS.ServerName, _, _ = net.SplitHostPort(c.Addr)
			}
		}
		return nil
	}
}

// Open returns a connection pool. The database may not be reachable yet;
// callers should Ping separately and tolerate failure.
func Open(cfg *config.Config) (*sql.DB, error) {
	mc := gomysql.NewConfig()
	mc.User = cfg.User
	mc.Passwd = cfg.Password
	mc.Timeout = cfg.ConnectTimeout
	mc.ReadTimeout = cfg.QueryTimeout
	mc.WriteTimeout = cfg.QueryTimeout
	var tlsConf *tls.Config
	if cfg.Socket == "" { // TLS is TCP-only; -socket never uses it
		var err error
		tlsConf, err = buildTLSConfig(cfg)
		if err != nil {
			return nil, err
		}
	}
	if err := mc.Apply(gomysql.BeforeConnect(beforeConnect(cfg, tlsConf))); err != nil {
		return nil, err
	}
	conn, err := gomysql.NewConnector(mc)
	if err != nil {
		return nil, err
	}
	db := sql.OpenDB(conn)
	// Health checks are cheap and frequent; a tiny pool is plenty.
	db.SetMaxOpenConns(2)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(5 * time.Minute)
	db.SetConnMaxIdleTime(30 * time.Second)
	return db, nil
}
