package mysql

import (
	"context"
	"crypto/tls"
	"net"
	"path/filepath"
	"testing"
	"time"

	gomysql "github.com/go-sql-driver/mysql"

	"github.com/sriharip316/myhealthz/internal/config"
)

func TestOpenUsesSocketThatAppearsAfterStartup(t *testing.T) {
	// The sidecar starts first: no database socket exists anywhere.
	withSocketPaths(t, []string{"/nonexistent/mysql.sock"})
	db, err := Open(&config.Config{User: "u", Port: 3306})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	// Then the database comes up, on a socket only.
	sock := filepath.Join(t.TempDir(), "mysql.sock")
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: sock, Net: "unix"})
	if err != nil {
		t.Skipf("cannot create unix socket: %v", err)
	}
	defer ln.Close()
	_ = ln.SetDeadline(time.Now().Add(5 * time.Second))
	t.Setenv("MYSQL_UNIX_PORT", sock)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); _ = db.PingContext(ctx) }()
	conn, err := ln.Accept() // any listener will do: only the dial matters
	if err != nil {
		t.Fatalf("no connection arrived at the socket that appeared after startup: %v", err)
	}
	_ = conn.Close()
	_ = ln.Close()
	<-done // the hook reads the socket list, which the cleanup restores
}

func TestBeforeConnectSetsTLSOnlyForTCP(t *testing.T) {
	withSocketPaths(t, []string{"/nonexistent/mysql.sock"})
	sock := listenUnix(t)
	plain, skipVerify, named := &tls.Config{}, &tls.Config{InsecureSkipVerify: true}, &tls.Config{ServerName: "db.example"}
	cases := []struct {
		name, envSocket, host, wantNet, wantAddr, wantServerName string
		tlsConf                                                  *tls.Config
		wantTLS                                                  bool
	}{
		{name: "socket: no TLS", envSocket: sock, wantNet: "unix", wantAddr: sock, tlsConf: plain},
		{name: "tcp fallback: server named after the address", wantNet: "tcp", wantAddr: "127.0.0.1:3306", tlsConf: plain, wantTLS: true, wantServerName: "127.0.0.1"},
		{name: "tcp with explicit host: server named after -host", host: "db.example", wantNet: "tcp", wantAddr: "db.example:3306", tlsConf: plain, wantTLS: true, wantServerName: "db.example"},
		{name: "tcp with -tls-server-name: kept", wantNet: "tcp", wantAddr: "127.0.0.1:3306", tlsConf: named, wantTLS: true, wantServerName: "db.example"},
		{name: "tcp skip-verify: no server name needed", wantNet: "tcp", wantAddr: "127.0.0.1:3306", tlsConf: skipVerify, wantTLS: true},
		{name: "tcp without TLS configured", wantNet: "tcp", wantAddr: "127.0.0.1:3306"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("MYSQL_UNIX_PORT", tc.envSocket)
			c := &gomysql.Config{}
			cfg := &config.Config{Port: 3306, Host: tc.host}
			if err := beforeConnect(cfg, tc.tlsConf)(context.Background(), c); err != nil {
				t.Fatalf("beforeConnect: %v", err)
			}
			var gotServerName string
			if c.TLS != nil {
				gotServerName = c.TLS.ServerName
			}
			if c.Net != tc.wantNet || c.Addr != tc.wantAddr || (c.TLS != nil) != tc.wantTLS || gotServerName != tc.wantServerName {
				t.Fatalf("got %s://%s tls=%+v, want %s://%s tls=%v with server name %q",
					c.Net, c.Addr, c.TLS, tc.wantNet, tc.wantAddr, tc.wantTLS, tc.wantServerName)
			}
		})
	}
}
