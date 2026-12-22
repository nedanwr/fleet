package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/nedanwr/fleet/internal/gateway"
)

// Metrics retention: samples as sent for a day, then 5-minute averages for
// 30 days.
const (
	MetricsFull    = 24 * time.Hour
	MetricsRollup  = 5 * time.Minute
	MetricsHistory = 30 * 24 * time.Hour
)

// MetricsPoint is a node's average load over one step of its history, and
// its disks as of the step's last sample.
type MetricsPoint struct {
	At       time.Time      `json:"at"`
	CPU      *float64       `json:"cpu,omitempty"`
	Load1    *float64       `json:"load1,omitempty"`
	MemUsed  uint64         `json:"mem_used"`
	SwapUsed uint64         `json:"swap_used"`
	NetIn    float64        `json:"net_in"`
	NetOut   float64        `json:"net_out"`
	Disks    []gateway.Disk `json:"disks,omitempty"`
}

// PutMetrics stores a sample a node sent at at.
func (s *Store) PutMetrics(ctx context.Context, nodeID string, at time.Time, m gateway.Metrics) error {
	var load1 *float64
	if len(m.Load) > 0 {
		load1 = &m.Load[0]
	}
	data, _ := json.Marshal(m)
	_, err := s.db.ExecContext(ctx, `INSERT INTO metrics (node_id, at, cpu, cpu_n, load1, load1_n, mem_used, swap_used, net_in, net_out, data)
		VALUES (?1, ?2, ?3, ?3 IS NOT NULL, ?4, ?4 IS NOT NULL, ?5, ?6, ?7, ?8, ?9)`, nodeID, at.Unix(), m.CPU, load1, m.MemUsed, m.SwapUsed, m.NetIn, m.NetOut, string(data))
	return err
}

// LatestMetrics returns a node's newest sample and when it came, or
// ErrNotFound.
func (s *Store) LatestMetrics(ctx context.Context, nodeID string) (gateway.Metrics, time.Time, error) {
	var (
		m    gateway.Metrics
		at   int64
		data string
	)
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(last_at, at), data FROM metrics WHERE node_id = ? ORDER BY at DESC, rowid DESC LIMIT 1`, nodeID).Scan(&at, &data)
	if errors.Is(err, sql.ErrNoRows) {
		return m, time.Time{}, ErrNotFound
	} else if err != nil {
		return m, time.Time{}, err
	}
	return m, time.Unix(at, 0), json.Unmarshal([]byte(data), &m)
}

// MetricsHistory averages a node's samples from since on, in steps of step.
// Steps without samples are left out.
func (s *Store) MetricsHistory(ctx context.Context, nodeID string, since time.Time, step time.Duration) ([]MetricsPoint, error) {
	sec := int64(step.Seconds())
	// Weighted by sample count; x / 0 is NULL in SQLite. TOTAL, unlike SUM,
	// cannot overflow. The disks come from the data of each step's last row,
	// looked up once per step: grouping data with every row is 2-3x slower.
	rows, err := s.db.QueryContext(ctx, `WITH p (t, last, cpu, load1, mem_used, swap_used, net_in, net_out) AS (
			SELECT at / ?1 * ?1, MAX(at), SUM(cpu * cpu_n) / SUM(cpu_n), SUM(load1 * load1_n) / SUM(load1_n),
				CAST(TOTAL(mem_used * n) / SUM(n) AS INTEGER), CAST(TOTAL(swap_used * n) / SUM(n) AS INTEGER),
				SUM(net_in * n) / SUM(n), SUM(net_out * n) / SUM(n)
			FROM metrics WHERE node_id = ?2 AND at >= ?3 GROUP BY 1)
		SELECT t, cpu, load1, mem_used, swap_used, net_in, net_out, (SELECT data FROM metrics WHERE node_id = ?2 AND at = last ORDER BY rowid DESC LIMIT 1)
		FROM p ORDER BY t`, sec, nodeID, since.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []MetricsPoint{}
	for rows.Next() {
		var (
			p    MetricsPoint
			at   int64
			data []byte
			m    gateway.Metrics
		)
		if err := rows.Scan(&at, &p.CPU, &p.Load1, &p.MemUsed, &p.SwapUsed, &p.NetIn, &p.NetOut, &data); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(data, &m); err != nil {
			return nil, err
		}
		p.At, p.Disks = time.Unix(at, 0), m.Disks
		out = append(out, p)
	}
	return out, rows.Err()
}

// RollupMetrics replaces the samples in each 5-minute step that ended more
// than MetricsFull before now with their average, and deletes rows older
// than MetricsHistory.
func (s *Store) RollupMetrics(ctx context.Context, now time.Time) error {
	step := int64(MetricsRollup.Seconds())
	// Whole steps only, so no step is averaged twice or pruned early.
	cutoff := now.Add(-MetricsFull).Unix() / step * step
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// With a single max(), SQLite takes at from the step's last sample; of
	// samples in the same second, the last stored is the last, as elsewhere.
	if _, err := tx.ExecContext(ctx, `INSERT INTO metrics (node_id, at, last_at, n, cpu, cpu_n, load1, load1_n, mem_used, swap_used, net_in, net_out, data)
		SELECT node_id, at / ?1 * ?1, MAX(at), COUNT(*), AVG(cpu), COUNT(cpu), AVG(load1), COUNT(load1), CAST(AVG(mem_used) AS INTEGER),
			CAST(AVG(swap_used) AS INTEGER), AVG(net_in), AVG(net_out),
			(SELECT data FROM metrics AS l WHERE l.node_id = m.node_id AND l.at = m.at ORDER BY l.rowid DESC LIMIT 1)
		FROM metrics AS m WHERE last_at IS NULL AND at < ?2 GROUP BY node_id, at / ?1`, step, cutoff); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM metrics WHERE (last_at IS NULL AND at < ?) OR at < ?`,
		cutoff, now.Add(-MetricsHistory).Unix()/step*step); err != nil {
		return err
	}
	return tx.Commit()
}
