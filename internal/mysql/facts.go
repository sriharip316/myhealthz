package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	gomysql "github.com/go-sql-driver/mysql"
)

// Facts is a point-in-time snapshot of the replication state of a server.
// The replication fields fold every replication connection (a MySQL channel
// or a MariaDB connection) into one: a thread reads "Yes" only when it runs
// on every connection, and the lag is the largest one.
type Facts struct {
	ReadOnly               bool   `json:"read_only"`
	SuperReadOnly          bool   `json:"super_read_only"`
	SuperReadOnlySupported bool   `json:"super_read_only_supported"`
	ReplicaConfigured      bool   `json:"replica_configured"`
	SourceHost             string `json:"source_host,omitempty"`
	IORunning              string `json:"replica_io_running,omitempty"`
	SQLRunning             string `json:"replica_sql_running,omitempty"`
	SecondsBehindSource    *int64 `json:"seconds_behind_source,omitempty"`
	ConnectedReplicas      int    `json:"connected_replicas"`
}

// ReplicaStatus holds the replication fields myhealthz cares about, parsed
// from one row of SHOW ... STATUS: one replication connection.
type ReplicaStatus struct {
	SourceHost    string
	IORunning     string
	SQLRunning    string
	SecondsBehind *int64
}

// replicaStmts lists the replication-status statements from the most to the
// least capable, so the first one a server understands is the best it has.
// MariaDB answers with one row per replication connection, which a replica
// with several sources needs; MySQL has no such statement, but SHOW REPLICA
// STATUS already returns one row per channel.
var replicaStmts = []string{
	"SHOW ALL REPLICAS STATUS", // MariaDB 10.5+
	"SHOW ALL SLAVES STATUS",   // older MariaDB
	"SHOW REPLICA STATUS",      // MySQL 8.0.22+
	"SHOW SLAVE STATUS",        // older MySQL
}

// One dump thread per connected replica, on both MySQL and MariaDB.
const countReplicasSQL = "SELECT COUNT(*) FROM information_schema.PROCESSLIST WHERE COMMAND LIKE 'Binlog Dump%'"

// Collector gathers Facts from a server on demand.
type Collector struct {
	db           *sql.DB
	queryTimeout time.Duration
	// replicaStmt is the index into replicaStmts of the first statement the
	// server understands; it only ever moves toward less capable statements.
	replicaStmt atomic.Int32
	// superROUnknownLog and zeroReplicasWarned gate one-time log lines.
	superROUnknownLog  atomic.Bool
	zeroReplicasWarned atomic.Bool
}

// NewCollector wraps a *sql.DB opened with Open.
func NewCollector(db *sql.DB, queryTimeout time.Duration) *Collector {
	return &Collector{db: db, queryTimeout: queryTimeout}
}

// Facts runs every check query and returns the snapshot, or the first error.
func (c *Collector) Facts(ctx context.Context) (*Facts, error) {
	ctx, cancel := context.WithTimeout(ctx, c.queryTimeout)
	defer cancel()

	f := &Facts{}
	if err := c.collectReadOnly(ctx, f); err != nil {
		return nil, fmt.Errorf("read_only: %w", err)
	}
	rs, err := c.replicaStatus(ctx)
	if err != nil {
		return nil, fmt.Errorf("replica status: %w", wrapReplicaStatusErr(err))
	}
	if len(rs) > 0 {
		f.ReplicaConfigured = true
		folded := foldReplicaStatus(rs)
		f.SourceHost = folded.SourceHost
		f.IORunning = folded.IORunning
		f.SQLRunning = folded.SQLRunning
		f.SecondsBehindSource = folded.SecondsBehind
	}
	if err := c.db.QueryRowContext(ctx, countReplicasSQL).Scan(&f.ConnectedReplicas); err != nil {
		return nil, fmt.Errorf("connected replicas: %w", err)
	}
	// A writable server that is not a replica should have connected
	// replicas. If it reports none, the likeliest non-obvious cause is a
	// missing PROCESS privilege: the count query succeeds but cannot see
	// the replicas' binlog dump threads. Log once per process.
	if f.ConnectedReplicas == 0 && !f.ReadOnly && !f.SuperReadOnly && !f.ReplicaConfigured &&
		c.zeroReplicasWarned.CompareAndSwap(false, true) {
		log.Printf("myhealthz: warning: writable server that is not a replica reports 0 connected replicas; if replicas should be connected, the monitor user likely lacks the PROCESS privilege and cannot see their binlog dump threads (see README: Required database privileges)")
	}
	return f, nil
}

func (c *Collector) collectReadOnly(ctx context.Context, f *Facts) error {
	var ro int
	if err := c.db.QueryRowContext(ctx, "SELECT @@read_only").Scan(&ro); err != nil {
		return err
	}
	f.ReadOnly = ro != 0

	// super_read_only is MySQL-only (5.7.8+); MariaDB has no such variable.
	// Treating the unknown-variable error as "off" is safe: the health
	// decision then keys on read_only alone.
	var sro int
	err := c.db.QueryRowContext(ctx, "SELECT @@super_read_only").Scan(&sro)
	switch {
	case err == nil:
		f.SuperReadOnlySupported = true
		f.SuperReadOnly = sro != 0
	case isMySQLError(err, 1193): // ER_UNKNOWN_SYSTEM_VARIABLE
		if c.superROUnknownLog.CompareAndSwap(false, true) {
			log.Printf("myhealthz: server does not support super_read_only (MariaDB, or MySQL <5.7.8); relying on read_only")
		}
	default:
		return err
	}
	return nil
}

// replicaStatus returns every replication connection the server has, or none
// when it is not configured as a replica.
func (c *Collector) replicaStatus(ctx context.Context) ([]*ReplicaStatus, error) {
	rows, err := c.replicaRows(ctx)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	raw := make([]sql.RawBytes, len(cols))
	scan := make([]any, len(raw))
	for i := range raw {
		scan[i] = &raw[i]
	}
	var all []*ReplicaStatus
	for rows.Next() {
		if err := rows.Scan(scan...); err != nil {
			return nil, err
		}
		all = append(all, parseReplicaStatus(cols, raw))
	}
	return all, rows.Err()
}

// replicaRows runs the first statement in replicaStmts the server
// understands, and remembers it so the others are tried only once.
func (c *Collector) replicaRows(ctx context.Context) (*sql.Rows, error) {
	i := int(c.replicaStmt.Load())
	for {
		rows, err := c.db.QueryContext(ctx, replicaStmts[i])
		if err != nil && isMySQLError(err, 1064) && i+1 < len(replicaStmts) { // ER_PARSE_ERROR
			c.replicaStmt.Store(int32(i + 1))
			log.Printf("myhealthz: %s unsupported; falling back to %s", replicaStmts[i], replicaStmts[i+1])
			i++
			continue
		}
		return rows, err
	}
}

// parseReplicaStatus maps a result row to ReplicaStatus. MariaDB keeps the
// Master_*/Slave_* column names in every variant while MySQL 8.0.22+
// renamed them to Source_*/Replica_*, so both families are accepted and
// columns are looked up by name, never by position.
func parseReplicaStatus(cols []string, vals []sql.RawBytes) *ReplicaStatus {
	m := make(map[string]string, len(cols))
	for i, col := range cols {
		if vals[i] == nil {
			continue
		}
		m[strings.ToLower(col)] = string(vals[i])
	}
	pick := func(names ...string) (string, bool) {
		for _, n := range names {
			if v, ok := m[n]; ok {
				return v, true
			}
		}
		return "", false
	}
	rs := &ReplicaStatus{}
	rs.SourceHost, _ = pick("master_host", "source_host")
	rs.IORunning, _ = pick("slave_io_running", "replica_io_running")
	rs.SQLRunning, _ = pick("slave_sql_running", "replica_sql_running")
	if v, ok := pick("seconds_behind_master", "seconds_behind_source"); ok {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			rs.SecondsBehind = &n
		}
	}
	return rs
}

// foldReplicaStatus reduces every replication connection to the one set of
// fields the decision uses. A replica is healthy only when all of its
// connections are: any thread that is not running shows through, and the lag
// is unknown when any connection's is. A single connection yields itself.
func foldReplicaStatus(all []*ReplicaStatus) ReplicaStatus {
	folded := ReplicaStatus{IORunning: "Yes", SQLRunning: "Yes"}
	var hosts []string
	var maxLag int64
	lagKnown := true
	for _, rs := range all {
		if rs.SourceHost != "" {
			hosts = append(hosts, rs.SourceHost)
		}
		folded.IORunning = stoppedThread(folded.IORunning, rs.IORunning)
		folded.SQLRunning = stoppedThread(folded.SQLRunning, rs.SQLRunning)
		if rs.SecondsBehind == nil {
			lagKnown = false
		} else {
			maxLag = max(maxLag, *rs.SecondsBehind)
		}
	}
	folded.SourceHost = strings.Join(hosts, ", ")
	if lagKnown {
		folded.SecondsBehind = &maxLag
	}
	return folded
}

// stoppedThread keeps the first thread state that is not "Yes", so the
// reason names the connection that is broken.
func stoppedThread(current, next string) string {
	if current != "Yes" {
		return current
	}
	return next
}

func isMySQLError(err error, number uint16) bool {
	var myErr *gomysql.MySQLError
	return errors.As(err, &myErr) && myErr.Number == number
}

// wrapReplicaStatusErr annotates an access-denied error from the replication
// status statement with the required-privilege remediation, so the hint
// travels with every 503 response and log line; other errors pass through.
func wrapReplicaStatusErr(err error) error {
	if isMySQLError(err, 1227) { // ER_SPECIFIC_ACCESS_DENIED_ERROR
		return fmt.Errorf("monitor user cannot read replication status; needs REPLICATION CLIENT (all MySQL, MariaDB before 10.5) or REPLICA MONITOR (MariaDB 10.5+): %w", err)
	}
	return err
}
