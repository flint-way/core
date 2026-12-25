package scheduler

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Schedule 表示已解析的调度表达式，可计算指定时间之后的下一次触发时间。
type Schedule interface {
	Next(after time.Time) time.Time
}

type intervalSchedule struct {
	d time.Duration
}

func (s intervalSchedule) Next(after time.Time) time.Time {
	return after.Add(s.d)
}

type cronField struct {
	bits uint64
}

func (f cronField) match(v int) bool {
	if v < 0 || v > 63 {
		return false
	}
	return (f.bits & (uint64(1) << uint(v))) != 0
}

type cronSchedule struct {
	min   cronField
	hour  cronField
	dom   cronField
	month cronField
	dow   cronField
}

// ParseSchedule 解析 @every <duration>、@hourly/@daily/@weekly 或标准 5 段 Cron 表达式。
func ParseSchedule(spec string) (Schedule, error) {
	s := strings.TrimSpace(spec)
	if s == "" {
		return nil, fmt.Errorf("调度表达式不能为空")
	}

	low := strings.ToLower(s)
	switch low {
	case "@hourly":
		return ParseSchedule("0 * * * *")
	case "@daily", "@midnight":
		return ParseSchedule("0 0 * * *")
	case "@weekly":
		return ParseSchedule("0 0 * * 0")
	}

	if strings.HasPrefix(low, "@every ") {
		rawDur := strings.TrimSpace(s[7:])
		d, err := time.ParseDuration(rawDur)
		if err != nil {
			return nil, fmt.Errorf("无效间隔 %q: %w", rawDur, err)
		}
		if d <= 0 {
			return nil, fmt.Errorf("定时间隔必须大于 0")
		}
		return intervalSchedule{d: d}, nil
	}

	fields := strings.Fields(s)
	if len(fields) != 5 {
		return nil, fmt.Errorf("cron 表达式必须为 5 段 (分 时 日 月 周)，当前为 %d 段", len(fields))
	}

	minF, err := parseField(fields[0], 0, 59)
	if err != nil {
		return nil, fmt.Errorf("分钟字段无效: %w", err)
	}
	hourF, err := parseField(fields[1], 0, 23)
	if err != nil {
		return nil, fmt.Errorf("小时字段无效: %w", err)
	}
	domF, err := parseField(fields[2], 1, 31)
	if err != nil {
		return nil, fmt.Errorf("日期字段无效: %w", err)
	}
	monF, err := parseField(fields[3], 1, 12)
	if err != nil {
		return nil, fmt.Errorf("月份字段无效: %w", err)
	}
	dowF, err := parseField(fields[4], 0, 6)
	if err != nil {
		return nil, fmt.Errorf("星期字段无效: %w", err)
	}

	return cronSchedule{
		min:   minF,
		hour:  hourF,
		dom:   domF,
		month: monF,
		dow:   dowF,
	}, nil
}

func parseField(expr string, minVal, maxVal int) (cronField, error) {
	var bits uint64
	parts := strings.Split(expr, ",")
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			return cronField{}, fmt.Errorf("空字段片段")
		}
		step := 1
		rangePart := p
		hasSlash := false
		if slash := strings.IndexByte(p, '/'); slash >= 0 {
			hasSlash = true
			rangePart = p[:slash]
			stepStr := p[slash+1:]
			n, err := strconv.Atoi(stepStr)
			if err != nil || n <= 0 {
				return cronField{}, fmt.Errorf("无效步长 %q", stepStr)
			}
			step = n
		}

		lo, hi := minVal, maxVal
		if rangePart != "*" {
			if dash := strings.IndexByte(rangePart, '-'); dash >= 0 {
				a, err1 := strconv.Atoi(rangePart[:dash])
				b, err2 := strconv.Atoi(rangePart[dash+1:])
				if err1 != nil || err2 != nil || a > b || a < minVal || b > maxVal {
					return cronField{}, fmt.Errorf("无效范围 %q", rangePart)
				}
				lo, hi = a, b
			} else {
				v, err := strconv.Atoi(rangePart)
				if err != nil || v < minVal || v > maxVal {
					return cronField{}, fmt.Errorf("超出取值范围 [%d,%d]: %q", minVal, maxVal, rangePart)
				}
				lo = v
				if hasSlash {
					hi = maxVal
				} else {
					hi = v
				}
			}
		}

		for v := lo; v <= hi; v += step {
			bits |= uint64(1) << uint(v)
		}
	}
	return cronField{bits: bits}, nil
}

func (c cronSchedule) Next(after time.Time) time.Time {
	t := after.Truncate(time.Minute).Add(time.Minute)
	limit := t.Add(4 * 366 * 24 * time.Hour)
	for !t.After(limit) {
		if !c.month.match(int(t.Month())) {
			t = time.Date(t.Year(), t.Month()+1, 1, 0, 0, 0, 0, t.Location())
			continue
		}
		if !c.dom.match(t.Day()) || !c.dow.match(int(t.Weekday())) {
			t = time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, t.Location())
			continue
		}
		if !c.hour.match(t.Hour()) {
			t = t.Truncate(time.Hour).Add(time.Hour)
			continue
		}
		if !c.min.match(t.Minute()) {
			t = t.Add(time.Minute)
			continue
		}
		return t
	}
	return time.Time{}
}
