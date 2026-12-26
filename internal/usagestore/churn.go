package usagestore

import (
	"context"
	"database/sql"
	"errors"
	"math/bits"
	"slices"

	"github.com/ninjaz0/oliver-helper-accts/internal/usage"
)

// ChurnUsage is deliberately conservative. An incomplete history is never a
// reason to contact a customer. Estimated or ambiguous activity can veto a
// reminder, but cannot establish a habit.
type ChurnUsage struct {
	Empty                        bool
	Last                         int64
	Days, MedianTwice, Threshold int
	Device                       string
}

const churnLimit = 4096

func (s *Store) ChurnUsage(ctx context.Context, id string, start, now int64) (out ChurnUsage, err error) {
	from := max(start, now-56*86400)
	// A cleared history cannot establish that a customer never used the service.
	var erased bool
	err = s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tenant_erasure_tombstones WHERE tenant_id=? AND erased_before_ms>=?)`, id, from*1000).Scan(&erased)
	if err != nil || erased {
		return out, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT hour_utc,device_id,quality,event_count FROM usage_hourly
 WHERE tenant_id=? AND hour_utc>=? ORDER BY hour_utc DESC LIMIT ?`, id, from/3600*3600, churnLimit+1)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	var days uint32
	devices := map[string]uint32{}
	count := 0
	for rows.Next() {
		var hour int64
		var device string
		var quality, events int
		if err = rows.Scan(&hour, &device, &quality, &events); err != nil {
			return out, err
		}
		count++
		if count > churnLimit || events <= 0 || hour > now || device == usage.ConflictDeviceID {
			return ChurnUsage{}, nil
		}
		if count == 1 {
			if quality != usage.QualityObservedHigh {
				return out, nil
			}
			// Round up, never claim a full extra day before the last hour ends.
			out.Last = hour + 3599
			if now-out.Last < 7*86400 || now-out.Last > 28*86400 {
				return ChurnUsage{}, nil
			}
		}
		age := (out.Last+8*3600)/86400 - (hour+8*3600)/86400
		if age >= 28 {
			break
		}
		if quality != usage.QualityObservedHigh || hour < start {
			continue
		}
		days |= 1 << age
		devices[device] |= 1 << age
	}
	if err = rows.Err(); err != nil {
		return ChurnUsage{}, err
	}
	if err = rows.Close(); err != nil {
		return ChurnUsage{}, err
	}
	if count == 0 {
		return ChurnUsage{Empty: start >= from}, nil
	}
	if days&1 == 0 {
		return ChurnUsage{}, nil
	}
	out.Days = bits.OnesCount32(days)
	if out.Days < 8 {
		return ChurnUsage{}, nil
	}
	var weeks uint
	var gaps []int
	prev := 0
	for day := 0; day < 28; day++ {
		if days&(1<<day) == 0 {
			continue
		}
		weeks |= 1 << (day / 7)
		if day > 0 {
			gaps = append(gaps, day-prev)
		}
		prev = day
	}
	if bits.OnesCount(weeks) < 3 {
		return ChurnUsage{}, nil
	}
	slices.Sort(gaps)
	out.MedianTwice = gaps[len(gaps)/2] + gaps[(len(gaps)-1)/2]
	out.Threshold = max(7, (3*out.MedianTwice+1)/2, gaps[len(gaps)-1]+2)
	if now-out.Last < int64(out.Threshold)*86400 {
		return ChurnUsage{}, nil
	}
	for d, mask := range devices {
		if bits.OnesCount32(mask) > bits.OnesCount32(devices[out.Device]) || bits.OnesCount32(mask) == bits.OnesCount32(devices[out.Device]) && d < out.Device {
			out.Device = d
		}
	}
	var healthy bool
	err = s.db.QueryRowContext(ctx, `SELECT `+effectiveStateSQL+`=? AND status_reported_at<=? AND covered_seconds_24h>0 AND unknown_format=0 AND oversize_lines=0 AND dropped_outbox=0
 FROM usage_device_status WHERE tenant_id=? AND device_id=?`, now-int64(collectorTimeout.Seconds()), usage.StateActive, now, id, out.Device).Scan(&healthy)
	if errors.Is(err, sql.ErrNoRows) {
		return ChurnUsage{}, nil
	}
	if !healthy {
		return ChurnUsage{}, err
	}
	return out, err
}
