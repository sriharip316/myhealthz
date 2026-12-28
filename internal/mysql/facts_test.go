package mysql

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	gomysql "github.com/go-sql-driver/mysql"
)

// newMockCollector returns a Collector backed by a sqlmock database with
// exact query matching, so expectations must name the SQL verbatim and any
// unexpected query fails the test.
func newMockCollector(t *testing.T) (*Collector, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return NewCollector(db, time.Second), mock
}

var (
	parseError   = &gomysql.MySQLError{Number: 1064, Message: "You have an error in your SQL syntax"}
	unknownVar   = &gomysql.MySQLError{Number: 1193, Message: "Unknown system variable"}
	accessDenied = &gomysql.MySQLError{Number: 1227, Message: "Access denied; you need (at least one of) the REPLICA MONITOR privilege(s) for this operation"}
)

// notReplicaRows is a replication-status answer with no connection.
func notReplicaRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"Master_Host", "Slave_IO_Running"})
}

// replicaStatusRows builds replication connections: host, IO thread, SQL
// thread and lag (a nil lag is NULL).
func replicaStatusRows(conns ...[4]any) *sqlmock.Rows {
	rows := sqlmock.NewRows([]string{"Master_Host", "Slave_IO_Running", "Slave_SQL_Running", "Seconds_Behind_Master"})
	for _, c := range conns {
		rows.AddRow(c[0], c[1], c[2], c[3])
	}
	return rows
}

// expectFacts queues the four check queries for a server that is not a
// replica unless replicas says otherwise.
func expectFacts(m sqlmock.Sqlmock, readOnly int, replicas *sqlmock.Rows, connected int) {
	m.ExpectQuery("SELECT @@read_only").WillReturnRows(sqlmock.NewRows([]string{"@@read_only"}).AddRow(readOnly))
	m.ExpectQuery("SELECT @@super_read_only").WillReturnRows(sqlmock.NewRows([]string{"@@super_read_only"}).AddRow(0))
	m.ExpectQuery("SHOW ALL REPLICAS STATUS").WillReturnRows(replicas)
	m.ExpectQuery(countReplicasSQL).WillReturnRows(sqlmock.NewRows([]string{"COUNT(*)"}).AddRow(connected))
}

func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return &buf
}

func TestParseReplicaStatusMariaDBColumns(t *testing.T) {
	cols := []string{
		"Slave_IO_State", "Master_Host", "Master_User", "Slave_IO_Running",
		"Slave_SQL_Running", "Seconds_Behind_Master",
	}
	vals := []sql.RawBytes{
		[]byte("Waiting for master to send event"), []byte("db1"),
		[]byte("repl"), []byte("Yes"), []byte("Yes"), []byte("0"),
	}
	rs := parseReplicaStatus(cols, vals)
	if rs.SourceHost != "db1" || rs.IORunning != "Yes" || rs.SQLRunning != "Yes" {
		t.Fatalf("got %+v", rs)
	}
	if rs.SecondsBehind == nil || *rs.SecondsBehind != 0 {
		t.Fatalf("SecondsBehind = %v, want 0", rs.SecondsBehind)
	}
}

func TestParseReplicaStatusMySQLColumns(t *testing.T) {
	cols := []string{
		"Replica_IO_State", "Source_Host", "Source_User", "Replica_IO_Running",
		"Replica_SQL_Running", "Seconds_Behind_Source",
	}
	vals := []sql.RawBytes{
		[]byte("Connecting"), []byte("db1"), []byte("repl"),
		[]byte("Connecting"), []byte("Yes"), nil, // NULL lag
	}
	rs := parseReplicaStatus(cols, vals)
	if rs.SourceHost != "db1" || rs.IORunning != "Connecting" || rs.SQLRunning != "Yes" {
		t.Fatalf("got %+v", rs)
	}
	if rs.SecondsBehind != nil {
		t.Fatalf("SecondsBehind = %v, want nil for NULL", *rs.SecondsBehind)
	}
}

func TestParseReplicaStatusCaseInsensitiveLookup(t *testing.T) {
	// Drivers may return column names with varying case.
	cols := []string{"MASTER_HOST", "SLAVE_IO_RUNNING", "SLAVE_SQL_RUNNING"}
	vals := []sql.RawBytes{[]byte("db2"), []byte("No"), []byte("Yes")}
	rs := parseReplicaStatus(cols, vals)
	if rs.SourceHost != "db2" || rs.IORunning != "No" || rs.SQLRunning != "Yes" {
		t.Fatalf("got %+v", rs)
	}
}

func TestReplicaStatusUsesTheBestStatementTheServerHas(t *testing.T) {
	// Each server rejects the statements above its own with a parse error.
	cases := []struct {
		name     string
		rejected int
	}{
		{"MariaDB 10.5+", 0},
		{"older MariaDB", 1},
		{"MySQL 8.0.22+", 2},
		{"MySQL 8.0.21 and older", 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, m := newMockCollector(t)
			for _, stmt := range replicaStmts[:tc.rejected] {
				m.ExpectQuery(stmt).WillReturnError(parseError)
			}
			// The second call must go straight to the statement that worked.
			for range 2 {
				m.ExpectQuery(replicaStmts[tc.rejected]).WillReturnRows(replicaStatusRows([4]any{"db1", "Yes", "Yes", 0}))
			}
			for range 2 {
				all, err := c.replicaStatus(context.Background())
				if err != nil || len(all) != 1 || all[0].SourceHost != "db1" {
					t.Fatalf("replicaStatus = %+v, %v; want one connection from db1", all, err)
				}
			}
			if err := m.ExpectationsWereMet(); err != nil {
				t.Fatalf("expectations: %v", err)
			}
		})
	}
}

func TestFoldReplicaStatus(t *testing.T) {
	cases := []struct {
		name string
		all  []*ReplicaStatus
		want ReplicaStatus
	}{
		{
			name: "one healthy connection is itself",
			all:  []*ReplicaStatus{{"db1", "Yes", "Yes", new(int64(3))}},
			want: ReplicaStatus{"db1", "Yes", "Yes", new(int64(3))},
		},
		{
			name: "one broken connection is itself",
			all:  []*ReplicaStatus{{"db1", "Connecting", "Yes", nil}},
			want: ReplicaStatus{"db1", "Connecting", "Yes", nil},
		},
		{
			name: "all connections healthy: largest lag",
			all:  []*ReplicaStatus{{"db1", "Yes", "Yes", new(int64(1))}, {"db2", "Yes", "Yes", new(int64(9))}},
			want: ReplicaStatus{"db1, db2", "Yes", "Yes", new(int64(9))},
		},
		{
			name: "one stopped thread fails them all and is named",
			all:  []*ReplicaStatus{{"db1", "Yes", "Yes", new(int64(1))}, {"db2", "Yes", "No", new(int64(0))}},
			want: ReplicaStatus{"db1, db2", "Yes", "No", new(int64(1))},
		},
		{
			name: "one connection still connecting fails them all and is named",
			all:  []*ReplicaStatus{{"db1", "Connecting", "Yes", nil}, {"db2", "Yes", "Yes", new(int64(0))}},
			want: ReplicaStatus{"db1, db2", "Connecting", "Yes", nil},
		},
		{
			name: "one unknown lag makes the lag unknown",
			all:  []*ReplicaStatus{{"db1", "Yes", "Yes", nil}, {"db2", "Yes", "Yes", new(int64(0))}},
			want: ReplicaStatus{"db1, db2", "Yes", "Yes", nil},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := foldReplicaStatus(tc.all); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestFactsEveryReplicationConnectionMustBeHealthy(t *testing.T) {
	// A replica with several sources is healthy only when all of them are;
	// the broken one must show in the facts the decision reads.
	c, m := newMockCollector(t)
	expectFacts(m, 1, replicaStatusRows(
		[4]any{"db1", "Yes", "Yes", 1},
		[4]any{"db2", "Connecting", "Yes", nil},
	), 0)
	f, err := c.Facts(context.Background())
	if err != nil {
		t.Fatalf("Facts: %v", err)
	}
	if !f.ReplicaConfigured || f.SourceHost != "db1, db2" || f.IORunning != "Connecting" || f.SQLRunning != "Yes" || f.SecondsBehindSource != nil {
		t.Fatalf("facts = %+v", f)
	}
	if err := m.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

func TestFactsSuperReadOnlyUnsupported(t *testing.T) {
	// Every MariaDB server rejects this query; it must count as "off", not
	// as a failed check, and be logged once.
	c, m := newMockCollector(t)
	m.ExpectQuery("SELECT @@read_only").WillReturnRows(sqlmock.NewRows([]string{"@@read_only"}).AddRow(1))
	m.ExpectQuery("SELECT @@super_read_only").WillReturnError(unknownVar)
	m.ExpectQuery("SHOW ALL REPLICAS STATUS").WillReturnRows(notReplicaRows())
	m.ExpectQuery(countReplicasSQL).WillReturnRows(sqlmock.NewRows([]string{"COUNT(*)"}).AddRow(0))
	buf := captureLogs(t)
	f, err := c.Facts(context.Background())
	if err != nil {
		t.Fatalf("Facts: %v", err)
	}
	if !f.ReadOnly || f.SuperReadOnly || f.SuperReadOnlySupported {
		t.Fatalf("facts = %+v, want read-only with super_read_only unsupported", f)
	}
	if got := strings.Count(buf.String(), "does not support super_read_only"); got != 1 {
		t.Errorf("unsupported-variable message logged %d times, want 1 (log: %q)", got, buf.String())
	}
}

func TestFactsSuperReadOnlyOtherErrorFailsTheCheck(t *testing.T) {
	// Only the unknown-variable error means "off"; anything else is real.
	c, m := newMockCollector(t)
	m.ExpectQuery("SELECT @@read_only").WillReturnRows(sqlmock.NewRows([]string{"@@read_only"}).AddRow(0))
	m.ExpectQuery("SELECT @@super_read_only").WillReturnError(errors.New("something else"))
	if _, err := c.Facts(context.Background()); err == nil || !strings.Contains(err.Error(), "something else") {
		t.Fatalf("Facts error = %v, want the query error", err)
	}
}

func TestFactsReplicaStatusDeniedHint(t *testing.T) {
	c, m := newMockCollector(t)
	m.ExpectQuery("SELECT @@read_only").WillReturnRows(sqlmock.NewRows([]string{"@@read_only"}).AddRow(0))
	m.ExpectQuery("SELECT @@super_read_only").WillReturnRows(sqlmock.NewRows([]string{"@@super_read_only"}).AddRow(0))
	m.ExpectQuery("SHOW ALL REPLICAS STATUS").WillReturnError(accessDenied)
	_, err := c.Facts(context.Background())
	if err == nil {
		t.Fatal("want error")
	}
	// MySQL has no REPLICA MONITOR, MariaDB 10.5+ demands it: the hint must
	// send each to the right privilege.
	for _, want := range []string{"REPLICATION CLIENT (all MySQL, MariaDB before 10.5)", "REPLICA MONITOR (MariaDB 10.5+)"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
	if strings.Contains(err.Error(), "MySQL 8.0.22+") {
		t.Errorf("error %q still claims REPLICA MONITOR exists on MySQL", err)
	}
}

func TestFactsZeroReplicaWarningConditions(t *testing.T) {
	cases := []struct {
		name      string
		readOnly  int
		replicas  *sqlmock.Rows
		connected int
		wantWarn  bool
	}{
		{"writable primary with no replicas", 0, notReplicaRows(), 0, true},
		{"replica connected", 0, notReplicaRows(), 1, false},
		{"configured replica", 0, replicaStatusRows([4]any{"db1", "Yes", "Yes", 0}), 0, false},
		{"read-only", 1, notReplicaRows(), 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, m := newMockCollector(t)
			expectFacts(m, tc.readOnly, tc.replicas, tc.connected)
			buf := captureLogs(t)
			if _, err := c.Facts(context.Background()); err != nil {
				t.Fatalf("Facts: %v", err)
			}
			want := 0
			if tc.wantWarn {
				want = 1
			}
			if got := strings.Count(buf.String(), "PROCESS privilege"); got != want {
				t.Errorf("warning logged %d times, want %d (log: %q)", got, want, buf.String())
			}
		})
	}
}

func TestFactsZeroReplicaWarningOnce(t *testing.T) {
	c, m := newMockCollector(t)
	for range 2 {
		expectFacts(m, 0, notReplicaRows(), 0)
	}
	buf := captureLogs(t)
	for range 2 {
		if _, err := c.Facts(context.Background()); err != nil {
			t.Fatalf("Facts: %v", err)
		}
	}
	if got := strings.Count(buf.String(), "PROCESS privilege"); got != 1 {
		t.Errorf("warning logged %d times across 2 calls, want 1", got)
	}
}
